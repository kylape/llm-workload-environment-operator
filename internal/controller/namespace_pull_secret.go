package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	environmentv1alpha1 "github.com/kylape/llm-workload-environment-operator/api/v1alpha1"
)

// Namespace-mode environments run their workload pods on the host cluster
// under credentials nothing provisions: fresh environment namespaces carry no
// ServiceAccount dockercfg, so pods pull images with the node's global pull
// secret alone. Where that account cannot pull a repository (private
// pre-release lanes such as registry.redhat.io/rhaii), the pods die in
// ErrImagePull no matter what the workload manifest references.
//
// NAMESPACE_PULL_SECRET closes that gap. It names one administrator-managed
// Docker config Secret ("namespace/name") that is copied into every
// Namespace-mode environment's namespace under the same name. Workload
// manifests referencing that name — the conformance suite's rhai-pull-secret,
// for example — then work unmodified. The source Secret carries the
// credential data; this operator only moves it.
//
// A per-environment override is also available: spec.namespace.pullSecret
// names a Secret in the LWE's own namespace (the same contract as
// spec.hypershift.pullSecret) and takes precedence over the operator-wide
// default. The override resolving only in the LWE's namespace is deliberate:
// it keeps this field from naming arbitrary cluster Secrets. An explicitly
// empty override name disables the credential for the environment — no
// Secret is copied and an operator-owned copy from an earlier reconcile is
// removed — overriding both the operator-wide default and a prior copy.
const namespacePullSecretEnvVar = "NAMESPACE_PULL_SECRET"

var (
	// ErrNamespacePullSecretMissing reports a configured source Secret that
	// does not exist (yet); it is retried, not fatal.
	ErrNamespacePullSecretMissing = errors.New("configured pull secret is not available")
	// ErrNamespacePullSecretCollision reports a target name in the
	// environment namespace controlled by someone else.
	ErrNamespacePullSecretCollision = errors.New("environment pull secret already exists and is not controlled by this environment")
)

// pullSecretMode describes how an environment resolves its registry
// credential.
type pullSecretMode uint8

const (
	// pullSecretDefaultDisabled: no per-environment override and no operator
	// default — the operator takes no position, and any previously copied
	// Secret is left in place.
	pullSecretDefaultDisabled pullSecretMode = iota
	// pullSecretCopy: copy the resolved source (override, otherwise the
	// operator default) into the environment namespace.
	pullSecretCopy
	// pullSecretExplicitlyDisabled: the per-environment override is set to an
	// empty name — the administrator of this environment wants no credential
	// here, so an operator-owned copy from an earlier reconcile is removed.
	pullSecretExplicitlyDisabled
)

// resolveNamespacePullSecret resolves the effective policy for an
// environment. A per-environment override names a Secret in the LWE's own
// namespace — the same contract as spec.hypershift.pullSecret — so it can
// never reach for an arbitrary cluster Secret; the operator's configured
// default (which the administrator trusts to name any namespace) applies
// when the override is absent. An explicitly empty override name disables
// the credential for this environment, overriding the operator default.
func (r *LLMWorkloadEnvironmentReconciler) resolveNamespacePullSecret(environment *environmentv1alpha1.LLMWorkloadEnvironment) (pullSecretMode, string, string, error) {
	if environment.Spec.Namespace != nil && environment.Spec.Namespace.PullSecret != nil {
		name := strings.TrimSpace(environment.Spec.Namespace.PullSecret.Name)
		if name == "" {
			return pullSecretExplicitlyDisabled, "", "", nil
		}
		if strings.ContainsAny(name, "/ \t\n") {
			return 0, "", "", fmt.Errorf("spec.namespace.pullSecret.name must be a Secret name, got %q", name)
		}
		return pullSecretCopy, environment.Namespace, name, nil
	}
	if r.NamespacePullSecret == "" {
		return pullSecretDefaultDisabled, "", "", nil
	}
	ns, name, err := splitNamespacePullSecret(r.NamespacePullSecret)
	if err != nil {
		return 0, "", "", fmt.Errorf("invalid pull secret configuration: %w", err)
	}
	return pullSecretCopy, ns, name, nil
}

// deleteOwnedDockerConfigSecrets removes every operator-owned Docker config
// Secret in namespace. Explicit per-environment disables use it so clearing
// an override actually withdraws the credential this environment previously
// received; foreign Secrets are never touched.
func (r *LLMWorkloadEnvironmentReconciler) deleteOwnedDockerConfigSecrets(ctx context.Context, environment *environmentv1alpha1.LLMWorkloadEnvironment, namespace string) error {
	list := &corev1.SecretList{}
	if err := r.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return err
	}
	for i := range list.Items {
		secret := &list.Items[i]
		if secret.Type != corev1.SecretTypeDockerConfigJson {
			continue
		}
		if !environmentOwns(secret, environment) {
			continue
		}
		if err := r.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// NamespacePullSecretFromEnv validates the source reference before the
// manager starts, mirroring the other operator-level configuration.
func NamespacePullSecretFromEnv(getenv func(string) string) (string, error) {
	value := strings.TrimSpace(getenv(namespacePullSecretEnvVar))
	if value == "" {
		return "", nil
	}
	if _, _, err := splitNamespacePullSecret(value); err != nil {
		return "", fmt.Errorf("%s %w", namespacePullSecretEnvVar, err)
	}
	return value, nil
}

// splitNamespacePullSecret parses a "namespace/name" reference. Namespaces
// and Secret names are DNS subdomains and cannot contain a slash, so the
// split is unambiguous.
func splitNamespacePullSecret(value string) (namespace, name string, err error) {
	namespace, name, found := strings.Cut(value, "/")
	if !found || namespace == "" || name == "" || strings.Contains(name, "/") {
		return "", "", fmt.Errorf("must be namespace/name, got %q", value)
	}
	return namespace, name, nil
}

// secretSourceReader reads Secrets the operator copies from rather than
// manages. The API reader bypasses the manager cache, matching the HyperShift
// source-secret reads (hyperShiftReader).
func (r *LLMWorkloadEnvironmentReconciler) secretSourceReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// validateDockerConfigAuths rejects a Secret whose .dockerconfigjson carries
// no registry entries. Copying such a Secret would satisfy the name
// reference while authenticating nothing, pushing the failure to a far less
// diagnosable image-pull error. ensureHyperShiftCredentials applies the same
// check inline for the HostedCluster pull secret.
func validateDockerConfigAuths(data []byte) error {
	var parsed struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil || len(parsed.Auths) == 0 {
		return fmt.Errorf("must contain a nonempty .dockerconfigjson auths map")
	}
	return nil
}

// ensureNamespacePullSecret copies the configured Docker config Secret into a
// Namespace-mode environment's namespace. Other modes are untouched: vCluster
// environments receive their registry credentials from the platform installed
// inside them, and HyperShift manages its own pull secret. The copy keeps the
// source name, carries environment ownership annotations, and is patched when
// the source data changes so credential rotation propagates on the next
// reconcile. The environment namespace is deleted with the environment, so no
// explicit cleanup is needed.
func (r *LLMWorkloadEnvironmentReconciler) ensureNamespacePullSecret(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespace string,
) error {
	if environmentMode(environment) != environmentv1alpha1.EnvironmentModeNamespace {
		return nil
	}
	mode, sourceNamespace, sourceName, err := r.resolveNamespacePullSecret(environment)
	if err != nil {
		return err
	}
	if mode == pullSecretDefaultDisabled {
		return nil
	}
	if mode == pullSecretExplicitlyDisabled {
		if err := r.deleteOwnedDockerConfigSecrets(ctx, environment, namespace); err != nil {
			return fmt.Errorf("remove environment pull secret: %w", err)
		}
		return nil
	}
	sourceRef := sourceNamespace + "/" + sourceName
	source := &corev1.Secret{}
	if err := r.secretSourceReader().Get(ctx, types.NamespacedName{Namespace: sourceNamespace, Name: sourceName}, source); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%w: %s", ErrNamespacePullSecretMissing, sourceRef)
		}
		return fmt.Errorf("read configured pull secret %s: %w", sourceRef, err)
	}
	data := source.Data[corev1.DockerConfigJsonKey]
	if err := validateDockerConfigAuths(data); err != nil {
		return fmt.Errorf("configured pull secret %s: %w", sourceRef, err)
	}
	target := &corev1.Secret{}
	err = r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: sourceName}, target)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: sourceName, Namespace: namespace, Annotations: environmentOwnershipAnnotations(environment)},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data:       map[string][]byte{corev1.DockerConfigJsonKey: data},
		})
	}
	if err != nil {
		return err
	}
	if !environmentOwns(target, environment) {
		return fmt.Errorf("%w: %s/%s", ErrNamespacePullSecretCollision, namespace, sourceName)
	}
	if target.Type == corev1.SecretTypeDockerConfigJson && bytes.Equal(target.Data[corev1.DockerConfigJsonKey], data) {
		return nil
	}
	before := target.DeepCopy()
	target.Type = corev1.SecretTypeDockerConfigJson
	target.Data = map[string][]byte{corev1.DockerConfigJsonKey: data}
	return r.Patch(ctx, target, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}
