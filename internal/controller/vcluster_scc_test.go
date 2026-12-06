package controller

import (
	"context"
	"errors"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	environmentv1alpha1 "github.com/kylape/llm-workload-environment-operator/api/v1alpha1"
	clusterplatform "github.com/kylape/llm-workload-environment-operator/internal/platform"
)

func sccTestEnvironment() *environmentv1alpha1.LLMWorkloadEnvironment {
	return &environmentv1alpha1.LLMWorkloadEnvironment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "scc-env", Namespace: "requests", UID: types.UID("scc-env-uid"), Finalizers: []string{FinalizerName},
		},
		Spec: environmentv1alpha1.LLMWorkloadEnvironmentSpec{Mode: environmentv1alpha1.EnvironmentModeVCluster},
	}
}

func sccTestReconciler(t *testing.T, environment *environmentv1alpha1.LLMWorkloadEnvironment, objects ...client.Object) *LLMWorkloadEnvironmentReconciler {
	t.Helper()
	objects = append(objects, environment)
	return &LLMWorkloadEnvironmentReconciler{
		Client:   fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(environment).WithObjects(objects...).Build(),
		Platform: clusterplatform.PlatformOpenShift,
	}
}

func TestEnsureVClusterSCCAccessCreatesRoleAndBinding(t *testing.T) {
	ctx := context.Background()
	environment := sccTestEnvironment()
	r := sccTestReconciler(t, environment)

	if err := r.ensureVClusterSCCAccess(ctx, environment, "env-scc-env"); err != nil {
		t.Fatalf("ensureVClusterSCCAccess: %v", err)
	}

	role := &rbacv1.Role{}
	if err := r.Get(ctx, types.NamespacedName{Name: VClusterSCCRoleName, Namespace: "env-scc-env"}, role); err != nil {
		t.Fatalf("read role: %v", err)
	}
	if !environmentOwns(role, environment) {
		t.Fatalf("role is not owned by the environment: %v", role.Annotations)
	}
	if len(role.Rules) != 1 {
		t.Fatalf("role rules = %v, want exactly one", role.Rules)
	}
	rule := role.Rules[0]
	if len(rule.ResourceNames) != 1 || rule.ResourceNames[0] != VClusterSCCName {
		t.Fatalf("role resourceNames = %v, want [%s]", rule.ResourceNames, VClusterSCCName)
	}
	if len(rule.Verbs) != 1 || rule.Verbs[0] != "use" {
		t.Fatalf("role verbs = %v, want [use]", rule.Verbs)
	}

	binding := &rbacv1.RoleBinding{}
	if err := r.Get(ctx, types.NamespacedName{Name: VClusterSCCRoleName, Namespace: "env-scc-env"}, binding); err != nil {
		t.Fatalf("read binding: %v", err)
	}
	if !environmentOwns(binding, environment) {
		t.Fatalf("binding is not owned by the environment: %v", binding.Annotations)
	}
	if binding.RoleRef.Kind != "Role" || binding.RoleRef.Name != VClusterSCCRoleName {
		t.Fatalf("binding roleRef = %v", binding.RoleRef)
	}
	if len(binding.Subjects) != 1 || binding.Subjects[0].Name != "vc-scc-env" || binding.Subjects[0].Namespace != "env-scc-env" {
		t.Fatalf("binding subjects = %v", binding.Subjects)
	}

	// Idempotent: a second pass converges without errors or duplication.
	if err := r.ensureVClusterSCCAccess(ctx, environment, "env-scc-env"); err != nil {
		t.Fatalf("ensureVClusterSCCAccess (second): %v", err)
	}
}

func TestEnsureVClusterSCCAccessSkipsNonOpenShift(t *testing.T) {
	ctx := context.Background()
	environment := sccTestEnvironment()
	for _, platform := range []clusterplatform.Platform{"", clusterplatform.PlatformCoreWeave} {
		r := sccTestReconciler(t, environment)
		r.Platform = platform
		r.OpenShift = false
		if err := r.ensureVClusterSCCAccess(ctx, environment, "env-scc-env"); err != nil {
			t.Fatalf("platform %q: %v", platform, err)
		}
		role := &rbacv1.Role{}
		err := r.Get(ctx, types.NamespacedName{Name: VClusterSCCRoleName, Namespace: "env-scc-env"}, role)
		if !apierrors.IsNotFound(err) {
			t.Fatalf("platform %q: role unexpectedly present (err=%v)", platform, err)
		}
	}
}

func TestEnsureVClusterSCCAccessCollision(t *testing.T) {
	ctx := context.Background()
	environment := sccTestEnvironment()
	foreign := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      VClusterSCCRoleName,
			Namespace: "env-scc-env",
			UID:       types.UID("foreign-uid"),
			Annotations: map[string]string{
				EnvironmentOwnerAnnotation: "requests/other-env",
				EnvironmentUIDAnnotation:   "other-env-uid",
			},
		},
	}
	r := sccTestReconciler(t, environment, foreign)
	err := r.ensureVClusterSCCAccess(ctx, environment, "env-scc-env")
	if !errors.Is(err, ErrVClusterSCCCollision) {
		t.Fatalf("error = %v, want ErrVClusterSCCCollision", err)
	}
}
