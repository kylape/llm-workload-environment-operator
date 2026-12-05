package controller

import (
	"context"
	"errors"
	"os"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	environmentv1alpha1 "github.com/kylape/llm-workload-environment-operator/api/v1alpha1"
)

func TestEnsureNodeViewAccessBindsEnvironmentServiceAccount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := testScheme(t)
	environment := &environmentv1alpha1.LLMWorkloadEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "requests", UID: types.UID("environment-uid")},
	}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(environment).Build()
	reconciler := testReconciler(t, client, scheme)
	namespace := NamespacePrefix + environment.Name

	// Reconciling twice proves the existing binding is adopted rather than
	// colliding with itself.
	for range 2 {
		if err := reconciler.ensureNodeViewAccess(ctx, environment, namespace); err != nil {
			t.Fatal(err)
		}
	}
	binding := &rbacv1.ClusterRoleBinding{}
	if err := client.Get(ctx, types.NamespacedName{Name: nodeViewBindingName(environment)}, binding); err != nil {
		t.Fatal(err)
	}
	if binding.RoleRef.Kind != "ClusterRole" || binding.RoleRef.Name != NodeViewerRoleName {
		t.Fatalf("unexpected node-view roleRef: %#v", binding.RoleRef)
	}
	if len(binding.Subjects) != 1 ||
		binding.Subjects[0].Kind != "ServiceAccount" ||
		binding.Subjects[0].Name != NamespaceKubeconfigServiceAccountName ||
		binding.Subjects[0].Namespace != namespace {
		t.Fatalf("unexpected node-view subjects: %#v", binding.Subjects)
	}
	if !environmentOwns(binding, environment) || len(binding.OwnerReferences) != 0 {
		t.Fatalf("node-view binding has unexpected ownership metadata: annotations=%#v owners=%#v", binding.Annotations, binding.OwnerReferences)
	}
}

func TestEnsureNodeViewAccessRejectsForeignBinding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := testScheme(t)
	environment := &environmentv1alpha1.LLMWorkloadEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "requests", UID: types.UID("environment-uid")},
	}
	foreign := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: nodeViewBindingName(environment)}}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(environment, foreign).Build()
	reconciler := testReconciler(t, client, scheme)

	err := reconciler.ensureNodeViewAccess(ctx, environment, NamespacePrefix+environment.Name)
	if !errors.Is(err, ErrNodeViewBindingCollision) {
		t.Fatalf("expected a node-view binding collision, got %v", err)
	}
}

func TestCleanupRemovesNodeViewAccessBinding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := testScheme(t)
	environment := &environmentv1alpha1.LLMWorkloadEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "requests", UID: types.UID("environment-uid")},
	}
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{
		Name:        nodeViewBindingName(environment),
		Annotations: environmentOwnershipAnnotations(environment),
	}}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(environment, binding).Build()
	reconciler := testReconciler(t, client, scheme)

	done, err := reconciler.cleanupEnvironmentResources(ctx, environment, NamespacePrefix+environment.Name)
	if err != nil {
		t.Fatal(err)
	}
	if !done {
		t.Fatal("cleanup did not finish")
	}
	remaining := &rbacv1.ClusterRoleBinding{}
	if err := client.Get(ctx, types.NamespacedName{Name: nodeViewBindingName(environment)}, remaining); !apierrors.IsNotFound(err) {
		t.Fatalf("node-view binding survived cleanup: err=%v binding=%#v", err, remaining)
	}
}

func TestNodeViewerRoleOnlyReadsNodes(t *testing.T) {
	t.Parallel()
	manifest, err := os.ReadFile("../../config/rbac/node_viewer_role.yaml")
	if err != nil {
		t.Fatal(err)
	}
	role := &rbacv1.ClusterRole{}
	if err := yaml.Unmarshal(manifest, role); err != nil {
		t.Fatal(err)
	}
	if role.Name != NodeViewerRoleName || len(role.Rules) != 1 {
		t.Fatalf("unexpected node-viewer role: %#v", role)
	}
	rule := role.Rules[0]
	if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "" ||
		len(rule.Resources) != 1 || rule.Resources[0] != "nodes" {
		t.Fatalf("unexpected node-viewer role resources: %#v", rule)
	}
	for _, verb := range rule.Verbs {
		if verb != "get" && verb != "list" && verb != "watch" {
			t.Fatalf("node-viewer role grants mutating verb %q", verb)
		}
	}
}

// The fake client does not enforce RBAC, so nothing else catches a role the
// operator binds but cannot: on a real cluster the apiserver's escalation
// guard rejects the ClusterRoleBinding with Forbidden.
func TestOperatorRoleCanBindManagedClusterRoles(t *testing.T) {
	t.Parallel()
	manifest, err := os.ReadFile("../../config/rbac/role.yaml")
	if err != nil {
		t.Fatal(err)
	}
	role := &rbacv1.ClusterRole{}
	if err := yaml.Unmarshal(manifest, role); err != nil {
		t.Fatal(err)
	}
	bindable := map[string]bool{}
	for _, rule := range role.Rules {
		if !contains(rule.APIGroups, rbacv1.GroupName) || !contains(rule.Resources, "clusterroles") || !contains(rule.Verbs, "bind") {
			continue
		}
		for _, name := range rule.ResourceNames {
			bindable[name] = true
		}
	}
	for _, name := range []string{EnvironmentRoleName, GatewayAccessRoleName, VClusterRoleName, NodeViewerRoleName} {
		if !bindable[name] {
			t.Fatalf("operator role cannot bind %s; add it to the bind rule's resourceNames", name)
		}
	}
}
