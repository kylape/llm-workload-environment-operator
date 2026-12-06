package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	environmentv1alpha1 "github.com/kylape/llm-workload-environment-operator/api/v1alpha1"
)

func TestVClusterNodeSelectorFromEnv(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		want    string
		wantErr bool
	}{
		{"unset", "", "", false},
		{"spaces only", "   ", "", false},
		{"arch selector", "kubernetes.io/arch=amd64", "kubernetes.io/arch=amd64", false},
		{"two terms", "kubernetes.io/arch=amd64,example.com/pool=build", "kubernetes.io/arch=amd64,example.com/pool=build", false},
		{"invalid selector", "not-a-selector", "", true},
		{"set based operator", "kubernetes.io/arch in (amd64,arm64)", "", true},
		{"not equals operator", "kubernetes.io/arch!=arm64", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := VClusterNodeSelectorFromEnv(func(string) string { return tc.value })
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got selector %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("selector = %q, want %q", got, tc.want)
			}
		})
	}
}

func vClusterSelectorEnvironment() *environmentv1alpha1.LLMWorkloadEnvironment {
	return &environmentv1alpha1.LLMWorkloadEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "selector-env", UID: "selector-env-uid"},
		Spec:       environmentv1alpha1.LLMWorkloadEnvironmentSpec{Mode: environmentv1alpha1.EnvironmentModeVCluster},
	}
}

func TestApplyVClusterNodeSelector(t *testing.T) {
	const selector = "kubernetes.io/arch=amd64"
	cases := []struct {
		name        string
		mode        environmentv1alpha1.EnvironmentMode
		configured  string
		annotations map[string]string
		want        map[string]string
	}{
		{
			name:       "stamps selector on vcluster namespace",
			mode:       environmentv1alpha1.EnvironmentModeVCluster,
			configured: selector,
			want:       map[string]string{vClusterNodeSelectorAnnotation: selector, vClusterNodeSelectorRecordAnnotation: selector},
		},
		{
			name:       "leaves placement unconstrained when unset",
			mode:       environmentv1alpha1.EnvironmentModeVCluster,
			configured: "",
			want:       nil,
		},
		{
			name:       "ignores other modes",
			mode:       environmentv1alpha1.EnvironmentModeNamespace,
			configured: selector,
			want:       nil,
		},
		{
			name:       "updates recorded selector",
			mode:       environmentv1alpha1.EnvironmentModeVCluster,
			configured: "example.com/pool=build",
			annotations: map[string]string{
				vClusterNodeSelectorAnnotation:       selector,
				vClusterNodeSelectorRecordAnnotation: selector,
			},
			want: map[string]string{vClusterNodeSelectorAnnotation: "example.com/pool=build", vClusterNodeSelectorRecordAnnotation: "example.com/pool=build"},
		},
		{
			name:       "removes recorded selector when cleared",
			mode:       environmentv1alpha1.EnvironmentModeVCluster,
			configured: "",
			annotations: map[string]string{
				vClusterNodeSelectorAnnotation:       selector,
				vClusterNodeSelectorRecordAnnotation: selector,
			},
			want: nil,
		},
		{
			name:       "preserves administrator edit when cleared",
			mode:       environmentv1alpha1.EnvironmentModeVCluster,
			configured: "",
			annotations: map[string]string{
				vClusterNodeSelectorAnnotation:       "example.com/admin=chosen",
				vClusterNodeSelectorRecordAnnotation: selector,
			},
			want: map[string]string{vClusterNodeSelectorAnnotation: "example.com/admin=chosen"},
		},
		{
			name:       "does not overwrite administrator edit",
			mode:       environmentv1alpha1.EnvironmentModeVCluster,
			configured: selector,
			annotations: map[string]string{
				vClusterNodeSelectorAnnotation: "example.com/admin=chosen",
			},
			want: map[string]string{
				vClusterNodeSelectorAnnotation:       "example.com/admin=chosen",
				vClusterNodeSelectorRecordAnnotation: selector,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &LLMWorkloadEnvironmentReconciler{VClusterNodeSelector: tc.configured}
			environment := vClusterSelectorEnvironment()
			environment.Spec.Mode = tc.mode
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name:        "env-selector-env",
				Annotations: tc.annotations,
			}}
			if err := r.applyVClusterNodeSelector(namespace, environment); err != nil {
				t.Fatalf("applyVClusterNodeSelector: %v", err)
			}
			if len(namespace.Annotations) != len(tc.want) {
				t.Fatalf("annotations = %v, want %v", namespace.Annotations, tc.want)
			}
			for key, value := range tc.want {
				if namespace.Annotations[key] != value {
					t.Fatalf("annotation %q = %q, want %q; all: %v", key, namespace.Annotations[key], value, namespace.Annotations)
				}
			}
		})
	}
}

func TestValidateVClusterNodeSelector(t *testing.T) {
	cases := []struct {
		name     string
		override *string
		wantErr  bool
	}{
		{"absent", nil, false},
		{"empty string", strptr(""), false},
		{"valid", strptr("kubernetes.io/arch=amd64"), false},
		{"two terms", strptr("kubernetes.io/arch=amd64,example.com/pool=build"), false},
		{"invalid syntax", strptr("not-a-selector"), true},
		{"set based", strptr("kubernetes.io/arch in (amd64)"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			environment := vClusterSelectorEnvironment()
			if tc.override != nil {
				environment.Spec.VCluster = &environmentv1alpha1.VClusterEnvironmentSpec{NodeSelector: tc.override}
			}
			err := ValidateVClusterNodeSelector(environment)
			if tc.wantErr && err == nil {
				t.Fatal("expected an error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func strptr(value string) *string { return &value }

func TestApplyVClusterNodeSelectorOverridePrecedence(t *testing.T) {
	const selector = "kubernetes.io/arch=amd64"
	cases := []struct {
		name        string
		defaultSel  string
		override    *string
		annotations map[string]string
		want        map[string]string
	}{
		{
			name:       "override replaces default",
			defaultSel: selector,
			override:   strptr("example.com/pool=build"),
			want:       map[string]string{vClusterNodeSelectorAnnotation: "example.com/pool=build", vClusterNodeSelectorRecordAnnotation: "example.com/pool=build"},
		},
		{
			name:       "omitted override inherits default",
			defaultSel: selector,
			override:   nil,
			want:       map[string]string{vClusterNodeSelectorAnnotation: selector, vClusterNodeSelectorRecordAnnotation: selector},
		},
		{
			name:       "empty override selects no selector",
			defaultSel: selector,
			override:   strptr(""),
			annotations: map[string]string{
				vClusterNodeSelectorAnnotation:       selector,
				vClusterNodeSelectorRecordAnnotation: selector,
			},
			want: nil,
		},
		{
			name:       "override with no default still applies",
			defaultSel: "",
			override:   strptr(selector),
			want:       map[string]string{vClusterNodeSelectorAnnotation: selector, vClusterNodeSelectorRecordAnnotation: selector},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &LLMWorkloadEnvironmentReconciler{VClusterNodeSelector: tc.defaultSel}
			environment := vClusterSelectorEnvironment()
			environment.Spec.VCluster = &environmentv1alpha1.VClusterEnvironmentSpec{NodeSelector: tc.override}
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name:        "env-selector-env",
				Annotations: tc.annotations,
			}}
			if err := r.applyVClusterNodeSelector(namespace, environment); err != nil {
				t.Fatalf("applyVClusterNodeSelector: %v", err)
			}
			if len(namespace.Annotations) != len(tc.want) {
				t.Fatalf("annotations = %v, want %v", namespace.Annotations, tc.want)
			}
			for key, value := range tc.want {
				if namespace.Annotations[key] != value {
					t.Fatalf("annotation %q = %q, want %q", key, namespace.Annotations[key], value)
				}
			}
		})
	}
}

func TestInvalidVClusterNodeSelectorPreventsNamespaceCreation(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	environment := &environmentv1alpha1.LLMWorkloadEnvironment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "invalid-selector", Namespace: "requests", UID: types.UID("environment-uid"),
			Finalizers: []string{FinalizerName},
		},
		Spec: environmentv1alpha1.LLMWorkloadEnvironmentSpec{
			Mode:     environmentv1alpha1.EnvironmentModeVCluster,
			VCluster: &environmentv1alpha1.VClusterEnvironmentSpec{NodeSelector: strptr("kubernetes.io/arch in (amd64)")},
		},
	}
	client := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(environment).
		WithObjects(environment).
		Build()
	reconciler := &LLMWorkloadEnvironmentReconciler{Client: client, APIReader: client}
	if _, err := reconciler.reconcileEnvironment(ctx, environment, NamespacePrefix+environment.Name); err != nil {
		t.Fatalf("reconcile invalid node selector: %v", err)
	}
	if err := client.Get(ctx, types.NamespacedName{Name: NamespacePrefix + environment.Name}, &corev1.Namespace{}); err == nil {
		t.Fatal("namespace was created for an invalid node selector")
	}
	current := &environmentv1alpha1.LLMWorkloadEnvironment{}
	if err := client.Get(ctx, types.NamespacedName{Namespace: environment.Namespace, Name: environment.Name}, current); err != nil {
		t.Fatalf("get LWE: %v", err)
	}
	condition := apimeta.FindStatusCondition(current.Status.Conditions, environmentv1alpha1.ReadyCondition)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "InvalidVClusterNodeSelector" {
		t.Fatalf("invalid node selector did not set Ready=False: %#v", condition)
	}
}

func TestEnsureNamespaceStampsVClusterNodeSelector(t *testing.T) {
	ctx := context.Background()
	environment := vClusterSelectorEnvironment()
	environment.Finalizers = []string{FinalizerName}
	r := &LLMWorkloadEnvironmentReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).
			WithStatusSubresource(environment).WithObjects(environment).Build(),
		VClusterNodeSelector: "kubernetes.io/arch=amd64",
	}
	if err := r.ensureNamespace(ctx, environment, "env-selector-env"); err != nil {
		t.Fatalf("ensureNamespace: %v", err)
	}
	namespace := &corev1.Namespace{}
	if err := r.Get(ctx, types.NamespacedName{Name: "env-selector-env"}, namespace); err != nil {
		t.Fatalf("read namespace: %v", err)
	}
	if got := namespace.Annotations[vClusterNodeSelectorAnnotation]; got != "kubernetes.io/arch=amd64" {
		t.Fatalf("node selector annotation = %q, want kubernetes.io/arch=amd64", got)
	}

	// Clearing the configuration removes a previously written selector.
	r.VClusterNodeSelector = ""
	if err := r.ensureNamespace(ctx, environment, "env-selector-env"); err != nil {
		t.Fatalf("ensureNamespace (clear): %v", err)
	}
	namespace = &corev1.Namespace{}
	if err := r.Get(ctx, types.NamespacedName{Name: "env-selector-env"}, namespace); err != nil {
		t.Fatalf("read namespace (clear): %v", err)
	}
	if _, exists := namespace.Annotations[vClusterNodeSelectorAnnotation]; exists {
		t.Fatalf("node selector annotation still present: %v", namespace.Annotations)
	}
}
