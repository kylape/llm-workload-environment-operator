package controller

import (
	"context"
	"errors"
	"fmt"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	environmentv1alpha1 "github.com/kylape/llm-workload-environment-operator/api/v1alpha1"
)

// ErrNodeViewBindingCollision is returned when a node-view ClusterRoleBinding
// exists but is not controlled by this environment.
var ErrNodeViewBindingCollision = errors.New("node-view ClusterRoleBinding already exists and is not controlled by this environment")

const (
	// NodeViewerRoleName is the ClusterRole that grants environment
	// credentials read-only visibility of host cluster Nodes.
	NodeViewerRoleName = "llm-workload-environment-node-viewer"
	// nodeViewBindingSuffix is appended to the environment name to form the
	// per-environment node-view ClusterRoleBinding name.
	nodeViewBindingSuffix = "-node-viewer"
)

// nodeViewBindingName is the ClusterRoleBinding name an environment owns for
// node visibility. It is derived from the environment name (like the vCluster
// ClusterRoleBinding) so concurrent environments each get their own binding.
func nodeViewBindingName(environment *environmentv1alpha1.LLMWorkloadEnvironment) string {
	return environment.Name + nodeViewBindingSuffix
}

// ensureNodeViewAccess binds the environment kubeconfig ServiceAccount to
// NodeViewerRoleName so environment credentials can inspect host cluster
// Nodes — capacity, GPU inventory labels, taints, and allocation.
//
// Nodes are cluster-scoped, so the environment role, bound with a namespaced
// RoleBinding, cannot grant this. The dedicated read-only ClusterRole keeps
// node visibility separate from the environment role, and the
// per-environment ClusterRoleBinding is removed with the environment.
func (r *LLMWorkloadEnvironmentReconciler) ensureNodeViewAccess(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
	namespaceName string,
) error {
	bindingName := nodeViewBindingName(environment)
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: bindingName}}
	if err := r.Get(ctx, types.NamespacedName{Name: bindingName}, binding); err != nil && !apierrors.IsNotFound(err) {
		return err
	} else if err == nil && !environmentOwns(binding, environment) {
		return fmt.Errorf("%w: %s", ErrNodeViewBindingCollision, bindingName)
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, binding, func() error {
		binding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: NodeViewerRoleName}
		binding.Subjects = []rbacv1.Subject{{
			Kind:      "ServiceAccount",
			Name:      NamespaceKubeconfigServiceAccountName,
			Namespace: namespaceName,
		}}
		markEnvironmentOwned(binding, environment)
		return nil
	})
	return err
}

// removeNodeViewAccess deletes the environment's node-view
// ClusterRoleBinding. The binding is cluster-scoped, so deleting the backing
// namespace does not collect it.
func (r *LLMWorkloadEnvironmentReconciler) removeNodeViewAccess(
	ctx context.Context,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
) error {
	binding := &rbacv1.ClusterRoleBinding{}
	if err := r.Get(ctx, types.NamespacedName{Name: nodeViewBindingName(environment)}, binding); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if environmentOwns(binding, environment) {
		if err := r.Delete(ctx, binding); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}
