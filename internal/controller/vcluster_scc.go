package controller

import (
	"context"
	"fmt"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	environmentv1alpha1 "github.com/kylape/llm-workload-environment-operator/api/v1alpha1"
)

// VClusterSCCName is the operator-managed SecurityContextConstraints object
// that admits fixed non-root user IDs (for example istio's 1337) in vCluster
// environments on OpenShift. The SCC itself is installed with the chart; the
// operator only grants each environment's syncer service account permission
// to use it.
const VClusterSCCName = "llm-workload-environment-vcluster"

// VClusterSCCRoleName is the per-environment namespaced Role and RoleBinding
// granting use of the SCC. Both live in the backing namespace and are removed
// with it, so no explicit cleanup or finalizer is required.
const VClusterSCCRoleName = "llm-workload-environment-vcluster-scc"

// ErrVClusterSCCCollision reports a per-environment SCC access object that
// exists but is not owned by the requesting environment.
var ErrVClusterSCCCollision = fmt.Errorf("vCluster SCC access object is owned by another environment")

// ensureVClusterSCCAccess grants the environment's vCluster syncer service
// account (vc-<environment>) permission to use VClusterSCCName. The syncer
// creates every host pod with that service account, so the grant covers all
// synced workloads. Without it, fixed-UID pods such as the istio gateway are
// rejected by restricted SCCs and never start.
//
// The SCC is restricted-v2's profile with runAsUser MustRunAsNonRoot: pods
// that request an explicit non-root UID are admitted (anyuid is not needed),
// while pods without one keep falling through to restricted-v2 and its
// namespace-allocated UID ranges. Verified empirically against a live
// OpenShift host: explicit UID 1337 runs, UID-less pods keep their injected
// namespace UIDs, and explicit UID 0 is rejected.
func (r *LLMWorkloadEnvironmentReconciler) ensureVClusterSCCAccess(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespace string,
) error {
	if !r.isOpenShift() {
		return nil
	}

	role := &rbacv1.Role{}
	roleKey := types.NamespacedName{Name: VClusterSCCRoleName, Namespace: namespace}
	if err := r.Get(ctx, roleKey, role); err != nil && !apierrors.IsNotFound(err) {
		return err
	} else if err == nil && !environmentOwns(role, environment) {
		return fmt.Errorf("%w: %s/%s", ErrVClusterSCCCollision, namespace, VClusterSCCRoleName)
	}
	role = &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: VClusterSCCRoleName, Namespace: namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, role, func() error {
		role.Rules = []rbacv1.PolicyRule{{
			APIGroups:     []string{"security.openshift.io"},
			Resources:     []string{"securitycontextconstraints"},
			ResourceNames: []string{VClusterSCCName},
			Verbs:         []string{"use"},
		}}
		markEnvironmentOwned(role, environment)
		return nil
	}); err != nil {
		return fmt.Errorf("ensure vCluster SCC role: %w", err)
	}

	binding := &rbacv1.RoleBinding{}
	if err := r.Get(ctx, roleKey, binding); err != nil && !apierrors.IsNotFound(err) {
		return err
	} else if err == nil && !environmentOwns(binding, environment) {
		return fmt.Errorf("%w: %s/%s", ErrVClusterSCCCollision, namespace, VClusterSCCRoleName)
	}
	binding = &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: VClusterSCCRoleName, Namespace: namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, binding, func() error {
		binding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: VClusterSCCRoleName}
		binding.Subjects = []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      "vc-" + environment.Name,
			Namespace: namespace,
		}}
		markEnvironmentOwned(binding, environment)
		return nil
	}); err != nil {
		return fmt.Errorf("ensure vCluster SCC binding: %w", err)
	}
	return nil
}
