package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	environmentv1alpha1 "github.com/kylape/llm-workload-environment-operator/api/v1alpha1"
	clusterplatform "github.com/kylape/llm-workload-environment-operator/internal/platform"
	environmentvcluster "github.com/kylape/llm-workload-environment-operator/internal/vcluster"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	FinalizerName                         = "llm.redhat.com/environment-cleanup"
	NamespacePrefix                       = "env-"
	EnvironmentOwnerAnnotation            = "llm.redhat.com/environment-owner"
	EnvironmentUIDAnnotation              = "llm.redhat.com/environment-uid"
	ExpirationExemptAnnotation            = "llm.redhat.com/expiration-exempt"
	AllowedClusterQueuesAnnotation        = "llm.redhat.com/allowed-cluster-queues"
	AccessBindingName                     = "environment-access"
	EnvironmentRoleName                   = "llm-workload-environment-user"
	VClusterRoleName                      = "llm-workload-environment-vcluster"
	NamespaceKubeconfigServiceAccountName = "environment-kubeconfig"
	NamespaceKubeconfigTokenSecretName    = "environment-kubeconfig-token"
	LocalQueueName                        = "default"
	DefaultClusterQueueName               = "inference-workspaces"
	KueueManagedLabel                     = "kueue.openshift.io/managed"
	VClusterKubeconfigKey                 = "config"
)

var ErrNamespaceCollision = errors.New("environment namespace already exists and is not controlled by this environment")
var ErrVClusterBindingCollision = errors.New("vCluster ClusterRoleBinding already exists and is not controlled by this environment")
var ErrVClusterPlatformNotConfigured = errors.New("vCluster platform is not configured; set PLATFORM=openshift or PLATFORM=coreweave")
var ErrAccessBindingCollision = errors.New("environment access RoleBinding already exists and is not controlled by this environment")
var ErrLocalQueueCollision = errors.New("environment LocalQueue already exists and is not controlled by this environment")
var ErrNamespaceKubeconfigServiceAccountCollision = errors.New("environment kubeconfig ServiceAccount already exists and is not controlled by this environment")
var ErrNamespaceKubeconfigTokenSecretCollision = errors.New("environment kubeconfig token Secret already exists and is not controlled by this environment")

type LLMWorkloadEnvironmentReconciler struct {
	client.Client
	APIReader         client.Reader
	Scheme            *runtime.Scheme
	Kueue             KueueClient
	VClusterInstaller environmentvcluster.Installer
	Platform          clusterplatform.Platform
	// OpenShift retains compatibility for tests and callers that construct the
	// reconciler directly. Production setup uses Platform.
	OpenShift       bool
	APIServerURL    string
	ArgoCDNamespace string
	KueueAdmission  *KueueAdmissionConfig
	HyperShift      *HyperShiftConfig
	Expiration      *ExpirationConfig
	// GatewayNamespaces lists the namespaces that hold the shared inference
	// gateway infrastructure; environment credentials get read and
	// port-forward access there. Empty means DefaultGatewayNamespaces.
	GatewayNamespaces []string
	// VClusterNodeSelector is stamped as the openshift.io/node-selector
	// annotation on vCluster backing namespaces; the syncer's host pods then
	// carry it as a nodeSelector. Empty leaves placement unconstrained.
	VClusterNodeSelector string
	// NamespacePullSecret names an administrator-managed Docker config Secret
	// ("namespace/name") copied into every Namespace-mode environment's
	// namespace so workload pods can authenticate to private image registries
	// the node's global pull secret cannot pull. A per-environment
	// spec.namespace.pullSecret overrides it (resolved in the LWE's own
	// namespace; an empty override name disables the credential for that
	// environment). Empty (unset) makes the operator take no position for
	// environments without an override — it neither copies nor removes.
	NamespacePullSecret string
	SNOAPIProbe         func(context.Context, []byte) error
}

func (r *LLMWorkloadEnvironmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	environment := &environmentv1alpha1.LLMWorkloadEnvironment{}
	if err := r.Get(ctx, req.NamespacedName, environment); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	namespaceName := NamespacePrefix + environment.Name
	if environment.DeletionTimestamp != nil {
		return r.finalize(ctx, environment, namespaceName)
	}

	if !controllerutil.ContainsFinalizer(environment, FinalizerName) {
		controllerutil.AddFinalizer(environment, FinalizerName)
		if err := r.Update(ctx, environment); err != nil {
			return ctrl.Result{}, err
		}
		// Requeue rather than proceeding in the same pass: provisioning
		// must not start until the finalizer claim is persisted.
		// (RequeueAfter because bare Requeue is deprecated.)
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if apimeta.IsStatusConditionTrue(environment.Status.Conditions, environmentv1alpha1.ExpiredCondition) {
		done, err := r.cleanupEnvironmentResources(ctx, environment, namespaceName)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !done {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		return ctrl.Result{}, nil
	}
	if isEnvironmentExpired(environment, time.Now()) && !expirationExempt(environment) {
		return ctrl.Result{}, markEnvironmentExpired(ctx, r.Client, r.apiReader(), environment, namespaceName, time.Now())
	}
	// Cleanup is independent of provisioning. A revoked queue must not stop
	// label removal from unregistering an environment.
	preparationErr := r.prepareArgoCDRegistration(ctx, environment)
	result, provisionErr := r.reconcileEnvironment(ctx, environment, namespaceName)
	registrationErr := r.reconcileArgoCDRegistration(ctx, environment, preparationErr, provisionErr)
	if registrationErr == errArgoCDCleanupPending {
		if result.RequeueAfter == 0 || result.RequeueAfter > 2*time.Second {
			result.RequeueAfter = 2 * time.Second
		}
		registrationErr = nil
	}
	if provisionErr == nil && registrationErr == nil && result.RequeueAfter == 0 &&
		apimeta.IsStatusConditionTrue(environment.Status.Conditions, environmentv1alpha1.ArgoCDRegisteredCondition) {
		// Repair missed watch events, including a transient lookup failure in a
		// cross-namespace Secret event mapper.
		result.RequeueAfter = 5 * time.Minute
	}
	return result, errors.Join(provisionErr, registrationErr)
}

func (r *LLMWorkloadEnvironmentReconciler) reconcileEnvironment(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespaceName string,
) (ctrl.Result, error) {
	invalidDuration, err := r.reconcileExpiration(ctx, environment)
	if err != nil {
		return ctrl.Result{}, err
	}
	if invalidDuration && environment.Status.ExpirationTimestamp == nil {
		return r.notReady(ctx, environment, namespaceName, "InvalidDuration", "The requested duration is invalid; no namespace was created", 0, nil)
	}
	if err := ValidateVClusterNodeSelector(environment); err != nil {
		return r.notReady(ctx, environment, namespaceName, "InvalidVClusterNodeSelector", err.Error(), 30*time.Second, nil)
	}

	if err := r.removeLegacyKubeconfigSecret(ctx, environment); err != nil {
		return ctrl.Result{}, err
	}

	reason, message, err := r.validateClusterQueue(ctx, environment)
	if err != nil {
		if errors.Is(err, ErrKueueAPIUnavailable) {
			return r.notReady(ctx, environment, namespaceName, "KueueAPINotAvailable", err.Error(), 30*time.Second, nil)
		}
		return r.notReady(ctx, environment, namespaceName, "ReconciliationFailed", err.Error(), 0, err)
	}
	if reason != "" {
		return r.notReady(ctx, environment, namespaceName, reason, message, 30*time.Second, nil)
	}

	if err := r.ensureNamespace(ctx, environment, namespaceName); err != nil {
		if errors.Is(err, ErrNamespaceCollision) {
			return r.notReady(ctx, environment, namespaceName, "NamespaceCollision", err.Error(), 30*time.Second, nil)
		}
		return r.notReady(ctx, environment, namespaceName, "ReconciliationFailed", err.Error(), 0, err)
	}
	if reason, err := r.validateKueueAdmission(ctx, namespaceName); err != nil {
		return r.notReady(ctx, environment, namespaceName, reason, err.Error(), 30*time.Second, nil)
	}
	if environmentMode(environment) == environmentv1alpha1.EnvironmentModeNamespace {
		if err := r.ensureNamespaceKubeconfigServiceAccount(ctx, environment, namespaceName); err != nil {
			return r.notReady(ctx, environment, namespaceName, "ReconciliationFailed", err.Error(), 0, err)
		}
	}
	if environmentMode(environment) == environmentv1alpha1.EnvironmentModeNamespace {
		if err := r.ensureNamespaceServiceAccountAccess(ctx, environment, namespaceName); err != nil {
			return r.notReady(ctx, environment, namespaceName, "ReconciliationFailed", err.Error(), 0, err)
		}
		if err := r.ensureGatewayAccess(ctx, environment, namespaceName); err != nil {
			return r.notReady(ctx, environment, namespaceName, "ReconciliationFailed", err.Error(), 0, err)
		}
		if err := r.ensureNodeViewAccess(ctx, environment, namespaceName); err != nil {
			return r.notReady(ctx, environment, namespaceName, "ReconciliationFailed", err.Error(), 0, err)
		}
		if err := r.ensureNamespacePullSecret(ctx, environment, namespaceName); err != nil {
			if errors.Is(err, ErrNamespacePullSecretMissing) {
				return r.notReady(ctx, environment, namespaceName, "PullSecretNotAvailable", err.Error(), 30*time.Second, nil)
			}
			return r.notReady(ctx, environment, namespaceName, "ReconciliationFailed", err.Error(), 0, err)
		}
	} else if err := r.removeLegacyVClusterAccess(ctx, environment, namespaceName); err != nil {
		return r.notReady(ctx, environment, namespaceName, "ReconciliationFailed", err.Error(), 0, err)
	}

	queueActive, err := r.ensureLocalQueue(ctx, environment, namespaceName)
	if err != nil {
		if errors.Is(err, ErrKueueAPIUnavailable) {
			return r.notReady(ctx, environment, namespaceName, "KueueAPINotAvailable", err.Error(), 30*time.Second, nil)
		}
		return r.notReady(ctx, environment, namespaceName, "ReconciliationFailed", err.Error(), 0, err)
	}
	if !queueActive {
		return r.notReady(ctx, environment, namespaceName, "QueueNotReady", "Default LocalQueue is waiting for its ClusterQueue", 5*time.Second, nil)
	}

	var kubeconfig []byte
	if environmentMode(environment) == environmentv1alpha1.EnvironmentModeHyperShift {
		config, ready, err := r.ensureHyperShift(ctx, environment, namespaceName)
		if err != nil {
			if len(config) != 0 {
				if statusErr := r.setReady(ctx, environment, namespaceName, config, metav1.ConditionFalse, "HyperShiftProvisioningFailed", err.Error()); statusErr != nil {
					return ctrl.Result{}, statusErr
				}
				return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
			}
			return r.notReady(ctx, environment, namespaceName, "HyperShiftProvisioningFailed", err.Error(), 30*time.Second, nil)
		}
		if !ready {
			if len(config) != 0 {
				if err := r.setReady(ctx, environment, namespaceName, config, metav1.ConditionFalse, "HyperShiftNotReady", "Guest API is accessible; workers, OpenShift installation, or worker-lvm StorageClass are still being reconciled"); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}
			return r.notReady(ctx, environment, namespaceName, "HyperShiftNotReady", "Hosted control plane or authenticated API access is starting", 5*time.Second, nil)
		}
		kubeconfig = config
	} else if environmentMode(environment) == environmentv1alpha1.EnvironmentModeVCluster {
		config, ready, err := r.ensureVCluster(ctx, environment, namespaceName)
		if err != nil {
			if errors.Is(err, ErrVClusterPlatformNotConfigured) {
				return r.notReady(ctx, environment, namespaceName, "VClusterPlatformNotConfigured", err.Error(), 30*time.Second, nil)
			}
			return r.notReady(ctx, environment, namespaceName, "ReconciliationFailed", err.Error(), 0, err)
		}
		if !ready {
			return r.notReady(ctx, environment, namespaceName, "VClusterNotReady", "vCluster control plane or public API LoadBalancer is starting", 5*time.Second, nil)
		}
		kubeconfig = config
	} else if environmentMode(environment) == environmentv1alpha1.EnvironmentModeSNO {
		observation, err := r.ensureSNO(ctx, environment, namespaceName)
		if err != nil {
			return r.notReady(ctx, environment, namespaceName, "SNOProvisioningFailed", err.Error(), 30*time.Second, err)
		}
		if !observation.Ready {
			return r.notReady(ctx, environment, namespaceName, observation.Reason, observation.Message, 5*time.Second, nil)
		}
		kubeconfig = observation.Kubeconfig
	} else {
		config, ready, err := r.ensureNamespaceKubeconfig(ctx, environment, namespaceName)
		if err != nil {
			return r.notReady(ctx, environment, namespaceName, "ReconciliationFailed", err.Error(), 0, err)
		}
		if !ready {
			return r.notReady(ctx, environment, namespaceName, "KubeconfigNotReady", "Service account token Secret is still being populated", 5*time.Second, nil)
		}
		kubeconfig = config
	}

	if err := r.setReady(ctx, environment, namespaceName, kubeconfig, metav1.ConditionTrue, "Ready", "Environment is ready"); err != nil {
		return ctrl.Result{}, err
	}
	if mode := environmentMode(environment); mode == environmentv1alpha1.EnvironmentModeHyperShift || mode == environmentv1alpha1.EnvironmentModeSNO {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	if config := r.kueueAdmissionConfig(); config.Enabled && config.ValidationEnabled {
		// Revalidate configuration drift even when no Argo CD profile is present.
		return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
	}
	return ctrl.Result{}, nil
}

func (r *LLMWorkloadEnvironmentReconciler) expirationConfig() ExpirationConfig {
	if r.Expiration != nil {
		return *r.Expiration
	}
	return ExpirationConfig{Minimum: DefaultMinimumEnvironmentDuration, Maximum: DefaultMaximumEnvironmentDuration}
}

// reconcileExpiration stores an absolute expiration time when a requested duration
// is first observed or changes. The deadline is always the environment's creation
// time plus the requested duration, so a duration update reschedules the deadline
// relative to the original creation, never the moment of the update, and never
// slides during ordinary reconciles. Invalid updates are recorded, but leave an
// existing timestamp intact.
func (r *LLMWorkloadEnvironmentReconciler) reconcileExpiration(ctx context.Context, environment *environmentv1alpha1.LLMWorkloadEnvironment) (bool, error) {
	requested := environment.Spec.Duration
	if requested == environment.Status.LastObservedDuration && environment.Status.ExpirationTimestamp != nil {
		return false, nil
	}

	duration, err := r.expirationConfig().durationFor(requested)
	if err != nil {
		before := environment.DeepCopy()
		environment.Status.LastObservedDuration = requested
		apimeta.SetStatusCondition(&environment.Status.Conditions, metav1.Condition{
			Type: environmentv1alpha1.ExpirationReadyCondition, Status: metav1.ConditionFalse,
			ObservedGeneration: environment.Generation, Reason: "InvalidDuration", Message: err.Error(),
		})
		return true, r.patchEnvironmentStatus(ctx, environment, before)
	}

	before := environment.DeepCopy()
	now := time.Now()
	expiresAt := metav1.NewTime(expirationAnchor(environment, now).Add(duration))
	environment.Status.ExpirationTimestamp = &expiresAt
	environment.Status.ExpirationRemaining = expirationRemaining(now, expiresAt.Time)
	environment.Status.LastObservedDuration = requested
	apimeta.SetStatusCondition(&environment.Status.Conditions, metav1.Condition{
		Type: environmentv1alpha1.ExpirationReadyCondition, Status: metav1.ConditionTrue,
		ObservedGeneration: environment.Generation, Reason: "Scheduled",
		Message: fmt.Sprintf("Environment expires at %s", expiresAt.UTC().Format(time.RFC3339)),
	})
	return false, r.patchEnvironmentStatus(ctx, environment, before)
}

func (r *LLMWorkloadEnvironmentReconciler) ensureNamespace(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	name string,
) error {
	namespace := &corev1.Namespace{}
	err := r.Get(ctx, types.NamespacedName{Name: name}, namespace)
	if apierrors.IsNotFound(err) {
		namespace = &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Labels:      environmentNamespaceLabels(environment),
				Annotations: environmentOwnershipAnnotations(environment),
			},
		}
		if err := r.applyKueueNamespaceLabels(namespace); err != nil {
			return err
		}
		if err := r.applyVClusterNodeSelector(namespace, environment); err != nil {
			return err
		}
		return r.Create(ctx, namespace)
	}
	if err != nil {
		return err
	}
	if !environmentOwns(namespace, environment) {
		return fmt.Errorf("%w: %s", ErrNamespaceCollision, name)
	}
	before := namespace.DeepCopy()
	if namespace.Labels == nil {
		namespace.Labels = make(map[string]string)
	}
	changed := false
	for key, value := range environmentNamespaceLabels(environment) {
		if namespace.Labels[key] != value {
			namespace.Labels[key] = value
			changed = true
		}
	}
	for key, value := range environmentOwnershipAnnotations(environment) {
		if namespace.Annotations == nil || namespace.Annotations[key] != value {
			if namespace.Annotations == nil {
				namespace.Annotations = make(map[string]string)
			}
			namespace.Annotations[key] = value
			changed = true
		}
	}
	if err := r.applyKueueNamespaceLabels(namespace); err != nil {
		return err
	}
	if err := r.applyVClusterNodeSelector(namespace, environment); err != nil {
		return err
	}
	changed = changed || !reflect.DeepEqual(before.Labels, namespace.Labels) || !reflect.DeepEqual(before.Annotations, namespace.Annotations)
	if changed {
		return r.Update(ctx, namespace)
	}
	return nil
}

func environmentNamespaceLabels(environment *environmentv1alpha1.LLMWorkloadEnvironment) map[string]string {
	labels := map[string]string{
		"app.kubernetes.io/managed-by": "llm-workload-environment-operator",
		"llm.redhat.com/environment":   environment.Name,
		// RHOAI 3.5+ inference gateways accept routes only from namespaces
		// carrying this label (odh-gitops PR#156).
		"inference-gateway-access": "true",
	}
	if environmentMode(environment) == environmentv1alpha1.EnvironmentModeSNO {
		labels["sno.klape.io/enabled"] = "true"
	}
	return labels
}

func environmentOwnershipAnnotations(environment *environmentv1alpha1.LLMWorkloadEnvironment) map[string]string {
	return map[string]string{
		EnvironmentOwnerAnnotation: environment.Namespace + "/" + environment.Name,
		EnvironmentUIDAnnotation:   string(environment.UID),
	}
}

func environmentOwns(object metav1.Object, environment *environmentv1alpha1.LLMWorkloadEnvironment) bool {
	annotations := object.GetAnnotations()
	return annotations[EnvironmentOwnerAnnotation] == environment.Namespace+"/"+environment.Name &&
		annotations[EnvironmentUIDAnnotation] == string(environment.UID)
}

func markEnvironmentOwned(object metav1.Object, environment *environmentv1alpha1.LLMWorkloadEnvironment) {
	annotations := object.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	for key, value := range environmentOwnershipAnnotations(environment) {
		annotations[key] = value
	}
	object.SetAnnotations(annotations)
}

func (r *LLMWorkloadEnvironmentReconciler) ensureNamespaceServiceAccountAccess(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespace string,
) error {
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: AccessBindingName, Namespace: namespace}}
	if err := r.Get(ctx, types.NamespacedName{Name: AccessBindingName, Namespace: namespace}, binding); err != nil && !apierrors.IsNotFound(err) {
		return err
	} else if err == nil && !environmentOwns(binding, environment) {
		return fmt.Errorf("%w: %s/%s", ErrAccessBindingCollision, namespace, AccessBindingName)
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, binding, func() error {
		binding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: EnvironmentRoleName}
		binding.Subjects = []rbacv1.Subject{{
			Kind: "ServiceAccount", Name: NamespaceKubeconfigServiceAccountName, Namespace: namespace,
		}}
		markEnvironmentOwned(binding, environment)
		return nil
	})
	return err
}

func (r *LLMWorkloadEnvironmentReconciler) removeLegacyVClusterAccess(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespace string,
) error {
	binding := &rbacv1.RoleBinding{}
	if err := r.Get(ctx, types.NamespacedName{Name: AccessBindingName, Namespace: namespace}, binding); err == nil {
		if environmentOwns(binding, environment) {
			if err := r.Delete(ctx, binding); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	} else if !apierrors.IsNotFound(err) {
		return err
	}

	role := &rbacv1.Role{}
	if err := r.Get(ctx, types.NamespacedName{Name: "environment-kubeconfig-reader", Namespace: namespace}, role); err == nil {
		if environmentOwns(role, environment) {
			if err := r.Delete(ctx, role); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (r *LLMWorkloadEnvironmentReconciler) legacyKubeconfigSecretName(environment *environmentv1alpha1.LLMWorkloadEnvironment) string {
	if environmentMode(environment) == environmentv1alpha1.EnvironmentModeNamespace {
		return "environment-" + environment.Name + "-kubeconfig"
	}
	if r.isOpenShift() && environmentMode(environment) == environmentv1alpha1.EnvironmentModeVCluster {
		return "vc-" + environment.Name + "-external"
	}
	return "vc-" + environment.Name
}

func (r *LLMWorkloadEnvironmentReconciler) removeLegacyKubeconfigSecret(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
) error {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Name: r.legacyKubeconfigSecretName(environment), Namespace: environment.Namespace}
	if err := r.Get(ctx, key, secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !environmentOwns(secret, environment) {
		return nil
	}
	if err := r.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete legacy kubeconfig Secret %s/%s: %w", key.Namespace, key.Name, err)
	}
	return nil
}

func (r *LLMWorkloadEnvironmentReconciler) ensureNamespaceKubeconfigServiceAccount(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespace string,
) error {
	serviceAccount := &corev1.ServiceAccount{}
	key := types.NamespacedName{Name: NamespaceKubeconfigServiceAccountName, Namespace: namespace}
	if err := r.Get(ctx, key, serviceAccount); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		serviceAccount = &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
			Name: NamespaceKubeconfigServiceAccountName, Namespace: namespace,
		}}
	} else if !environmentOwns(serviceAccount, environment) {
		return fmt.Errorf("%w: %s/%s", ErrNamespaceKubeconfigServiceAccountCollision, namespace, NamespaceKubeconfigServiceAccountName)
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, serviceAccount, func() error {
		markEnvironmentOwned(serviceAccount, environment)
		return nil
	})
	return err
}

func (r *LLMWorkloadEnvironmentReconciler) ensureNamespaceKubeconfig(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespace string,
) ([]byte, bool, error) {
	tokenSecret := &corev1.Secret{}
	tokenKey := types.NamespacedName{Name: NamespaceKubeconfigTokenSecretName, Namespace: namespace}
	if err := r.Get(ctx, tokenKey, tokenSecret); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, false, err
		}
		tokenSecret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name:      NamespaceKubeconfigTokenSecretName,
			Namespace: namespace,
			Annotations: map[string]string{
				corev1.ServiceAccountNameKey: NamespaceKubeconfigServiceAccountName,
			},
		}, Type: corev1.SecretTypeServiceAccountToken}
	} else if !environmentOwns(tokenSecret, environment) {
		return nil, false, fmt.Errorf("%w: %s/%s", ErrNamespaceKubeconfigTokenSecretCollision, namespace, NamespaceKubeconfigTokenSecretName)
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, tokenSecret, func() error {
		if tokenSecret.Annotations == nil {
			tokenSecret.Annotations = make(map[string]string)
		}
		tokenSecret.Annotations[corev1.ServiceAccountNameKey] = NamespaceKubeconfigServiceAccountName
		tokenSecret.Type = corev1.SecretTypeServiceAccountToken
		markEnvironmentOwned(tokenSecret, environment)
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if len(tokenSecret.Data[corev1.ServiceAccountTokenKey]) == 0 || len(tokenSecret.Data[corev1.ServiceAccountRootCAKey]) == 0 {
		return nil, false, nil
	}
	server, err := r.clusterAPIServerURL(ctx)
	if err != nil {
		return nil, false, err
	}
	kubeconfig, err := buildServiceAccountKubeconfig(
		server,
		tokenSecret.Data[corev1.ServiceAccountRootCAKey],
		tokenSecret.Data[corev1.ServiceAccountTokenKey],
		environment.Name,
		environment.Name,
	)
	if err != nil {
		return nil, false, err
	}
	return kubeconfig, true, nil
}

func (r *LLMWorkloadEnvironmentReconciler) clusterAPIServerURL(ctx context.Context) (string, error) {
	if r.isOpenShift() {
		url, found, err := r.openShiftAPIServerURL(ctx)
		if err != nil {
			return "", err
		}
		if found {
			return url, nil
		}
	}
	if r.APIServerURL == "" {
		return "", errors.New("cluster API server URL is not configured")
	}
	return strings.TrimRight(r.APIServerURL, "/"), nil
}

func (r *LLMWorkloadEnvironmentReconciler) ensureClusterQueueExists(ctx context.Context, environment *environmentv1alpha1.LLMWorkloadEnvironment) error {
	if !r.kueueAdmissionConfig().Enabled {
		return nil
	}
	if r.Kueue == nil {
		return fmt.Errorf("%w: Kueue client is not configured", ErrKueueAPIUnavailable)
	}
	return r.Kueue.EnsureClusterQueueExists(ctx, requestedClusterQueue(environment))
}

func (r *LLMWorkloadEnvironmentReconciler) validateClusterQueue(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
) (string, string, error) {
	if !r.kueueAdmissionConfig().Enabled {
		return "", "", nil
	}
	landingNamespace := &corev1.Namespace{}
	if err := r.Get(ctx, types.NamespacedName{Name: environment.Namespace}, landingNamespace); err != nil {
		if apierrors.IsNotFound(err) {
			return "LandingNamespaceNotFound", fmt.Sprintf("Landing namespace %q does not exist", environment.Namespace), nil
		}
		return "", "", err
	}

	requestedQueue := string(requestedClusterQueue(environment))
	if !clusterQueueAllowed(landingNamespace.Annotations[AllowedClusterQueuesAnnotation], requestedQueue) {
		return "ClusterQueueNotAllowed", fmt.Sprintf(
			"ClusterQueue %q is not allowed in landing namespace %q; annotate it with %s containing this queue",
			requestedQueue,
			environment.Namespace,
			AllowedClusterQueuesAnnotation,
		), nil
	}

	if err := r.ensureClusterQueueExists(ctx, environment); err != nil {
		if errors.Is(err, ErrKueueAPIUnavailable) {
			return "KueueAPINotAvailable", err.Error(), nil
		}
		if apierrors.IsNotFound(err) {
			return "ClusterQueueNotFound", fmt.Sprintf("ClusterQueue %q does not exist", requestedQueue), nil
		}
		return "", "", err
	}
	return "", "", nil
}

func clusterQueueAllowed(annotation, requestedQueue string) bool {
	for _, queue := range strings.Split(annotation, ",") {
		if strings.TrimSpace(queue) == requestedQueue {
			return true
		}
	}
	return false
}

func (r *LLMWorkloadEnvironmentReconciler) ensureLocalQueue(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespace string,
) (bool, error) {
	if !r.kueueAdmissionConfig().Enabled {
		return true, nil
	}
	if r.Kueue == nil {
		return false, fmt.Errorf("%w: Kueue client is not configured", ErrKueueAPIUnavailable)
	}
	return r.Kueue.EnsureLocalQueue(ctx, environment, namespace, LocalQueueName)
}

func requestedClusterQueue(environment *environmentv1alpha1.LLMWorkloadEnvironment) string {
	if environment.Spec.ClusterQueue == "" {
		return DefaultClusterQueueName
	}
	return environment.Spec.ClusterQueue
}

func environmentMode(environment *environmentv1alpha1.LLMWorkloadEnvironment) environmentv1alpha1.EnvironmentMode {
	if environment.Spec.Mode == "" {
		return environmentv1alpha1.EnvironmentModeNamespace
	}
	return environment.Spec.Mode
}

func (r *LLMWorkloadEnvironmentReconciler) ensureVCluster(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespace string,
) ([]byte, bool, error) {
	if r.VClusterInstaller == nil {
		return nil, false, errors.New("vCluster installer is not configured")
	}
	bindingName := environment.Name + "-vcluster"
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: bindingName}}
	if err := r.Get(ctx, types.NamespacedName{Name: bindingName}, binding); err != nil && !apierrors.IsNotFound(err) {
		return nil, false, fmt.Errorf("get vCluster CSI capacity binding: %w", err)
	} else if err == nil && !environmentOwns(binding, environment) {
		return nil, false, fmt.Errorf("%w: %s", ErrVClusterBindingCollision, bindingName)
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, binding, func() error {
		binding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: VClusterRoleName}
		binding.Subjects = []rbacv1.Subject{{Kind: "ServiceAccount", Name: "vc-" + environment.Name, Namespace: namespace}}
		markEnvironmentOwned(binding, environment)
		return nil
	})
	if err != nil {
		return nil, false, fmt.Errorf("ensure vCluster CSI capacity binding: %w", err)
	}
	if err := r.ensureVClusterSCCAccess(ctx, environment, namespace); err != nil {
		return nil, false, err
	}
	publicHost := ""
	var externalService *corev1.Service
	if r.isOpenShift() {
		if err := r.removeCoreWeaveVClusterAPIService(ctx, environment, namespace); err != nil {
			return nil, false, err
		}
		publicHost, err = r.openShiftVClusterHost(ctx, environment)
		if err != nil {
			return nil, false, fmt.Errorf("discover OpenShift vCluster hostname: %w", err)
		}
	} else {
		if r.Platform != clusterplatform.PlatformCoreWeave {
			if err := r.removeCoreWeaveVClusterAPIService(ctx, environment, namespace); err != nil {
				return nil, false, err
			}
			return nil, false, ErrVClusterPlatformNotConfigured
		}
		externalService, err = r.ensureCoreWeaveVClusterAPIService(ctx, environment, namespace)
		if err != nil {
			return nil, false, err
		}
		publicHost = vClusterAPIServiceAddress(externalService)
	}
	if err := r.VClusterInstaller.Ensure(ctx, environment.Name, namespace, r.isOpenShift(), publicHost); err != nil {
		return nil, false, err
	}

	if !r.isOpenShift() && publicHost == "" {
		return nil, false, nil
	}

	statefulSet := &appsv1.StatefulSet{}
	if err := r.Get(ctx, types.NamespacedName{Name: environment.Name, Namespace: namespace}, statefulSet); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if statefulSet.Status.ReadyReplicas < 1 || (!r.isOpenShift() && publicHost != "" &&
		(statefulSet.Status.UpdatedReplicas < 1 || statefulSet.Status.CurrentRevision != statefulSet.Status.UpdateRevision)) {
		return nil, false, nil
	}
	secretName := "vc-" + environment.Name
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: secretName, Namespace: namespace}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	secretKey := kubeconfigSecretKey(secret)
	if secretKey == "" {
		return nil, false, fmt.Errorf("vCluster Secret %s/%s does not contain a kubeconfig in %q or %q", secret.Namespace, secret.Name, VClusterKubeconfigKey, "kubeconfig")
	}
	kubeconfig := append([]byte(nil), secret.Data[secretKey]...)
	if r.isOpenShift() {
		kubeconfig, err = r.ensureOpenShiftVClusterEndpoint(ctx, environment, namespace, kubeconfig)
		if err != nil {
			return nil, false, err
		}
	} else if externalService != nil {
		server, err := vClusterExternalServer(publicHost)
		if err != nil {
			return nil, false, err
		}
		kubeconfig, err = rewriteKubeconfigServer(kubeconfig, server)
		if err != nil {
			return nil, false, fmt.Errorf("rewrite vCluster kubeconfig for public endpoint %s: %w", server, err)
		}
	}
	// Name the published context, cluster, and user after the LWE so merged
	// kubeconfigs cannot collide on vCluster's generic identity names.
	kubeconfig, err = renameKubeconfigIdentity(kubeconfig, environment.Name)
	if err != nil {
		return nil, false, fmt.Errorf("rename vCluster kubeconfig identity: %w", err)
	}
	return kubeconfig, true, nil
}

func kubeconfigSecretKey(secret *corev1.Secret) string {
	if _, found := secret.Data[VClusterKubeconfigKey]; found {
		return VClusterKubeconfigKey
	}
	if _, found := secret.Data["kubeconfig"]; found {
		return "kubeconfig"
	}
	return ""
}

func (r *LLMWorkloadEnvironmentReconciler) notReady(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespaceName string,
	reason string,
	message string,
	requeueAfter time.Duration,
	reconcileErr error,
) (ctrl.Result, error) {
	if err := r.setReady(ctx, environment, namespaceName, nil, metav1.ConditionFalse, reason, message); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueAfter}, reconcileErr
}

func (r *LLMWorkloadEnvironmentReconciler) setReady(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespaceName string,
	kubeconfig []byte,
	status metav1.ConditionStatus,
	reason string,
	message string,
) error {
	before := environment.DeepCopy()
	environment.Status.NamespaceRef = &corev1.LocalObjectReference{Name: namespaceName}
	environment.Status.Kubeconfig = append([]byte(nil), kubeconfig...) //nolint:staticcheck // SA1019: intentional migration-window write; removed with the field
	if len(kubeconfig) != 0 {
		secret, err := r.ensureKubeconfigSecret(ctx, environment, kubeconfig)
		if err != nil {
			return err
		}
		environment.Status.KubeconfigSecretRef = &corev1.LocalObjectReference{Name: secret.Name}
	} else if environment.Status.KubeconfigSecretRef != nil {
		// Withdraw the credentials when the environment is not ready,
		// mirroring the inline field being cleared above.
		if err := r.deleteKubeconfigSecret(ctx, environment); err != nil {
			return err
		}
		environment.Status.KubeconfigSecretRef = nil
	}
	apimeta.SetStatusCondition(&environment.Status.Conditions, metav1.Condition{
		Type:               environmentv1alpha1.ReadyCondition,
		Status:             status,
		ObservedGeneration: environment.Generation,
		Reason:             reason,
		Message:            message,
	})
	mode := environmentMode(environment)
	if mode == environmentv1alpha1.EnvironmentModeHyperShift || mode == environmentv1alpha1.EnvironmentModeSNO {
		apiStatus, apiReason, apiMessage := metav1.ConditionFalse, "APIUnavailable", "Verified guest API credentials are not available"
		if len(kubeconfig) != 0 {
			apiMessage = "Authenticated guest API is accessible; kubeconfig is available"
			if mode == environmentv1alpha1.EnvironmentModeSNO {
				apiMessage = "Authenticated SNO guest API is accessible; kubeconfig is available"
			}
			apiStatus, apiReason = metav1.ConditionTrue, "APIReachable"
		}
		apimeta.SetStatusCondition(&environment.Status.Conditions, metav1.Condition{
			Type: environmentv1alpha1.APIAccessibleCondition, Status: apiStatus,
			ObservedGeneration: environment.Generation, Reason: apiReason, Message: apiMessage,
		})
	}
	return r.patchEnvironmentStatus(ctx, environment, before)
}

func (r *LLMWorkloadEnvironmentReconciler) patchEnvironmentStatus(ctx context.Context, environment, before *environmentv1alpha1.LLMWorkloadEnvironment) error {
	if reflect.DeepEqual(before.Status, environment.Status) {
		return nil
	}
	if err := r.Status().Patch(ctx, environment, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	current := &environmentv1alpha1.LLMWorkloadEnvironment{}
	if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: environment.Namespace, Name: environment.Name}, current); err != nil {
		return err
	}
	*environment = *current
	return nil
}

func (r *LLMWorkloadEnvironmentReconciler) finalize(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespaceName string,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(environment, FinalizerName) {
		return ctrl.Result{}, nil
	}

	done, err := r.cleanupEnvironmentResources(ctx, environment, namespaceName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !done {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	controllerutil.RemoveFinalizer(environment, FinalizerName)
	return ctrl.Result{}, r.Update(ctx, environment)
}

// cleanupEnvironmentResources is shared by deletion and expiration. In SNO mode
// it drains the provider request before removing the backing namespace.
func (r *LLMWorkloadEnvironmentReconciler) cleanupEnvironmentResources(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespaceName string,
) (bool, error) {

	if err := r.finalizeArgoCDRegistration(ctx, environment); err != nil {
		if errors.Is(err, errArgoCDCleanupPending) {
			return false, nil
		}
		return false, err
	}

	if err := r.removeLegacyKubeconfigSecret(ctx, environment); err != nil {
		return false, err
	}
	if environmentMode(environment) == environmentv1alpha1.EnvironmentModeNamespace {
		if err := r.removeGatewayAccess(ctx, environment); err != nil {
			return false, err
		}
		if err := r.removeNodeViewAccess(ctx, environment); err != nil {
			return false, err
		}
	}
	if environmentMode(environment) == environmentv1alpha1.EnvironmentModeHyperShift {
		done, err := r.finalizeHyperShift(ctx, environment, namespaceName)
		if err != nil {
			return false, err
		}
		if !done {
			return false, nil
		}
	}
	if environmentMode(environment) == environmentv1alpha1.EnvironmentModeSNO {
		done, err := r.finalizeSNO(ctx, environment, namespaceName)
		if err != nil {
			return false, err
		}
		if !done {
			return false, nil
		}
	}

	binding := &rbacv1.ClusterRoleBinding{}
	bindingName := environment.Name + "-vcluster"
	err := r.Get(ctx, types.NamespacedName{Name: bindingName}, binding)
	if err == nil && environmentOwns(binding, environment) {
		if err := r.Delete(ctx, binding); err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
		return false, nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}

	namespace := &corev1.Namespace{}
	err = r.Get(ctx, types.NamespacedName{Name: namespaceName}, namespace)
	if err == nil && environmentOwns(namespace, environment) {
		if namespace.DeletionTimestamp == nil {
			if err := r.Delete(ctx, namespace); err != nil && !apierrors.IsNotFound(err) {
				return false, err
			}
		}
		return false, nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	return true, nil
}

func (r *LLMWorkloadEnvironmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&environmentv1alpha1.LLMWorkloadEnvironment{}).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.mapArgoCDSecret),
			builder.WithPredicates(argoCDSecretPredicate()),
		).
		Watches(
			&corev1.Service{},
			handler.EnqueueRequestsFromMapFunc(r.mapVClusterAPIService),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(object client.Object) bool {
				return isVClusterAPIService(object)
			})),
		).
		Complete(r)
}
