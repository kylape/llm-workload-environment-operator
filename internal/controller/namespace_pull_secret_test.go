package controller

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	environmentv1alpha1 "github.com/kylape/llm-workload-environment-operator/api/v1alpha1"
	clusterplatform "github.com/kylape/llm-workload-environment-operator/internal/platform"
)

const pullSecretConfig = "requests/rhai-pull-secret"

var pullSecretAuthData = []byte(`{"auths":{"registry.redhat.io":{"auth":"dXNlcjpwYXNz"}}}`)

func pullSecretEnvironment(mode environmentv1alpha1.EnvironmentMode) *environmentv1alpha1.LLMWorkloadEnvironment {
	return &environmentv1alpha1.LLMWorkloadEnvironment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pull-secret-env", Namespace: "requests", UID: types.UID("pull-secret-env-uid"), Finalizers: []string{FinalizerName},
		},
		Spec: environmentv1alpha1.LLMWorkloadEnvironmentSpec{Mode: mode},
	}
}

func pullSecretEnvironmentWithOverride(name string) *environmentv1alpha1.LLMWorkloadEnvironment {
	environment := pullSecretEnvironment(environmentv1alpha1.EnvironmentModeNamespace)
	environment.Spec.Namespace = &environmentv1alpha1.NamespaceEnvironmentSpec{
		PullSecret: &corev1.LocalObjectReference{Name: name},
	}
	return environment
}

func pullSecretReconciler(t *testing.T, environment *environmentv1alpha1.LLMWorkloadEnvironment, objects ...client.Object) *LLMWorkloadEnvironmentReconciler {
	t.Helper()
	objects = append(objects, environment)
	return &LLMWorkloadEnvironmentReconciler{
		Client:              fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(environment).WithObjects(objects...).Build(),
		Platform:            clusterplatform.PlatformOpenShift,
		NamespacePullSecret: pullSecretConfig,
	}
}

func pullSecretSource(namespace, name string, data []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: data},
	}
}

func TestNamespacePullSecretFromEnv(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		want    string
		wantErr bool
	}{
		{name: "empty disables", value: "", want: ""},
		{name: "valid reference", value: "klape-dev/rhai-pull-secret", want: "klape-dev/rhai-pull-secret"},
		{name: "surrounding space trimmed", value: " klape-dev/rhai-pull-secret ", want: "klape-dev/rhai-pull-secret"},
		{name: "missing name", value: "klape-dev/", wantErr: true},
		{name: "missing namespace", value: "/rhai-pull-secret", wantErr: true},
		{name: "no slash", value: "rhai-pull-secret", wantErr: true},
		{name: "extra slash", value: "klape-dev/nested/name", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NamespacePullSecretFromEnv(func(string) string { return tc.value })
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("NamespacePullSecretFromEnv: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEnsureNamespacePullSecretCopiesSource(t *testing.T) {
	ctx := context.Background()
	environment := pullSecretEnvironment(environmentv1alpha1.EnvironmentModeNamespace)
	r := pullSecretReconciler(t, environment, pullSecretSource("requests", "rhai-pull-secret", pullSecretAuthData))

	if err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env"); err != nil {
		t.Fatalf("ensureNamespacePullSecret: %v", err)
	}

	copied := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "env-pull-secret-env", Name: "rhai-pull-secret"}, copied); err != nil {
		t.Fatalf("read copied secret: %v", err)
	}
	if copied.Type != corev1.SecretTypeDockerConfigJson {
		t.Fatalf("type = %v, want %v", copied.Type, corev1.SecretTypeDockerConfigJson)
	}
	if string(copied.Data[corev1.DockerConfigJsonKey]) != string(pullSecretAuthData) {
		t.Fatalf("data = %q, want the source auths", copied.Data[corev1.DockerConfigJsonKey])
	}
	if !environmentOwns(copied, environment) {
		t.Fatalf("copied secret is not owned by the environment: %v", copied.Annotations)
	}
}

func TestEnsureNamespacePullSecretIdempotent(t *testing.T) {
	ctx := context.Background()
	environment := pullSecretEnvironment(environmentv1alpha1.EnvironmentModeNamespace)
	r := pullSecretReconciler(t, environment, pullSecretSource("requests", "rhai-pull-secret", pullSecretAuthData))

	for i := 0; i < 2; i++ {
		if err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env"); err != nil {
			t.Fatalf("ensureNamespacePullSecret pass %d: %v", i+1, err)
		}
	}
}

func TestEnsureNamespacePullSecretUpdatesDriftedData(t *testing.T) {
	ctx := context.Background()
	environment := pullSecretEnvironment(environmentv1alpha1.EnvironmentModeNamespace)
	stale := pullSecretSource("requests", "rhai-pull-secret", []byte(`{"auths":{"old.example.com":{"auth":"b2xk"}}}`))
	r := pullSecretReconciler(t, environment, stale)

	if err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env"); err != nil {
		t.Fatalf("initial copy: %v", err)
	}

	rotated := pullSecretSource("requests", "rhai-pull-secret", pullSecretAuthData)
	r2 := pullSecretReconciler(t, environment, rotated)
	if err := r2.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env"); err != nil {
		t.Fatalf("rotation copy: %v", err)
	}

	copied := &corev1.Secret{}
	if err := r2.Get(ctx, types.NamespacedName{Namespace: "env-pull-secret-env", Name: "rhai-pull-secret"}, copied); err != nil {
		t.Fatalf("read copied secret: %v", err)
	}
	if string(copied.Data[corev1.DockerConfigJsonKey]) != string(pullSecretAuthData) {
		t.Fatalf("data = %q, want the rotated auths", copied.Data[corev1.DockerConfigJsonKey])
	}
}

func TestEnsureNamespacePullSecretSkipsWhenUnconfigured(t *testing.T) {
	ctx := context.Background()
	environment := pullSecretEnvironment(environmentv1alpha1.EnvironmentModeNamespace)
	r := pullSecretReconciler(t, environment)
	r.NamespacePullSecret = ""

	if err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env"); err != nil {
		t.Fatalf("ensureNamespacePullSecret: %v", err)
	}
	err := r.Get(ctx, types.NamespacedName{Namespace: "env-pull-secret-env", Name: "rhai-pull-secret"}, &corev1.Secret{})
	if err == nil {
		t.Fatal("expected no secret copy for unconfigured operator")
	}
}

func TestEnsureNamespacePullSecretSkipsOtherModes(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []environmentv1alpha1.EnvironmentMode{
		environmentv1alpha1.EnvironmentModeVCluster,
		environmentv1alpha1.EnvironmentModeHyperShift,
	} {
		environment := pullSecretEnvironment(mode)
		r := pullSecretReconciler(t, environment, pullSecretSource("requests", "rhai-pull-secret", pullSecretAuthData))

		if err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env"); err != nil {
			t.Fatalf("mode %s: %v", mode, err)
		}
		err := r.Get(ctx, types.NamespacedName{Namespace: "env-pull-secret-env", Name: "rhai-pull-secret"}, &corev1.Secret{})
		if err == nil {
			t.Fatalf("mode %s: expected no secret copy", mode)
		}
	}
}

func TestEnsureNamespacePullSecretMissingSource(t *testing.T) {
	ctx := context.Background()
	environment := pullSecretEnvironment(environmentv1alpha1.EnvironmentModeNamespace)
	r := pullSecretReconciler(t, environment)

	err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env")
	if !errors.Is(err, ErrNamespacePullSecretMissing) {
		t.Fatalf("error = %v, want ErrNamespacePullSecretMissing", err)
	}
}

func TestEnsureNamespacePullSecretRejectsEmptyAuths(t *testing.T) {
	ctx := context.Background()
	environment := pullSecretEnvironment(environmentv1alpha1.EnvironmentModeNamespace)
	for _, data := range [][]byte{
		nil,
		[]byte(`{"auths":{}}`),
		[]byte(`not json`),
	} {
		r := pullSecretReconciler(t, environment, pullSecretSource("requests", "rhai-pull-secret", data))
		err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env")
		if err == nil {
			t.Fatalf("data %q: expected validation error", data)
		}
		if errors.Is(err, ErrNamespacePullSecretMissing) {
			t.Fatalf("data %q: got missing-source error, want validation error", data)
		}
	}
}

func TestEnsureNamespacePullSecretSpecOverrideWins(t *testing.T) {
	ctx := context.Background()
	environment := pullSecretEnvironmentWithOverride("override-secret")
	operatorSource := pullSecretSource("requests", "operator-secret", pullSecretAuthData)
	overrideSource := pullSecretSource("requests", "override-secret", []byte(`{"auths":{"override.example.com":{"auth":"b3Zlcg=="}}}`))
	r := pullSecretReconciler(t, environment, operatorSource, overrideSource)
	r.NamespacePullSecret = "requests/operator-secret"

	if err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env"); err != nil {
		t.Fatalf("ensureNamespacePullSecret: %v", err)
	}

	copied := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "env-pull-secret-env", Name: "override-secret"}, copied); err != nil {
		t.Fatalf("read copied override secret: %v", err)
	}
	if string(copied.Data[corev1.DockerConfigJsonKey]) != string(overrideSource.Data[corev1.DockerConfigJsonKey]) {
		t.Fatalf("data = %q, want the override source data", copied.Data[corev1.DockerConfigJsonKey])
	}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "env-pull-secret-env", Name: "operator-secret"}, &corev1.Secret{}); err == nil {
		t.Fatal("operator default was copied despite the spec override")
	}
}

func TestEnsureNamespacePullSecretSpecOverrideIgnoresOperatorDefaultNamespace(t *testing.T) {
	ctx := context.Background()
	environment := pullSecretEnvironmentWithOverride("override-secret")
	r := pullSecretReconciler(t, environment, pullSecretSource("requests", "override-secret", pullSecretAuthData))
	// The operator default points at a namespace the override must ignore;
	// the override always resolves in the LWE's own namespace.
	r.NamespacePullSecret = "some-other-namespace/other-secret"

	if err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env"); err != nil {
		t.Fatalf("ensureNamespacePullSecret: %v", err)
	}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "env-pull-secret-env", Name: "override-secret"}, &corev1.Secret{}); err != nil {
		t.Fatalf("override secret was not copied from the LWE namespace: %v", err)
	}
}

func TestEnsureNamespacePullSecretSpecOverrideWithoutOperatorDefault(t *testing.T) {
	ctx := context.Background()
	environment := pullSecretEnvironmentWithOverride("override-secret")
	r := pullSecretReconciler(t, environment, pullSecretSource("requests", "override-secret", pullSecretAuthData))
	r.NamespacePullSecret = ""

	if err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env"); err != nil {
		t.Fatalf("ensureNamespacePullSecret: %v", err)
	}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "env-pull-secret-env", Name: "override-secret"}, &corev1.Secret{}); err != nil {
		t.Fatalf("override secret was not copied: %v", err)
	}
}

func TestEnsureNamespacePullSecretExplicitlyDisabled(t *testing.T) {
	ctx := context.Background()
	environment := pullSecretEnvironmentWithOverride("")
	r := pullSecretReconciler(t, environment,
		pullSecretSource("requests", "operator-secret", pullSecretAuthData),
		&corev1.Secret{ // an operator-owned copy from an earlier reconcile
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   "env-pull-secret-env",
				Name:        "rhai-pull-secret",
				Annotations: environmentOwnershipAnnotations(environment),
			},
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{corev1.DockerConfigJsonKey: pullSecretAuthData},
		},
		&corev1.Secret{ // a foreign copy the environment admin made by hand
			ObjectMeta: metav1.ObjectMeta{Namespace: "env-pull-secret-env", Name: "foreign-pull-secret"},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data:       map[string][]byte{corev1.DockerConfigJsonKey: pullSecretAuthData},
		},
		&corev1.Secret{ // an operator-owned non-registry Secret, e.g. the token Secret
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   "env-pull-secret-env",
				Name:        "environment-kubeconfig-token",
				Annotations: environmentOwnershipAnnotations(environment),
			},
			Type: corev1.SecretTypeServiceAccountToken,
			Data: map[string][]byte{"token": []byte("tok")},
		},
	)
	r.NamespacePullSecret = "requests/operator-secret"

	if err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env"); err != nil {
		t.Fatalf("ensureNamespacePullSecret: %v", err)
	}

	// The explicit disable must withdraw the credential: no copy is made...
	for _, name := range []string{"rhai-pull-secret", "operator-secret", "override-secret"} {
		if err := r.Get(ctx, types.NamespacedName{Namespace: "env-pull-secret-env", Name: name}, &corev1.Secret{}); err == nil {
			t.Fatalf("secret %q must not exist after an explicit disable", name)
		}
	}
	// ...but foreign and non-registry Secrets are untouched.
	for _, name := range []string{"foreign-pull-secret", "environment-kubeconfig-token"} {
		if err := r.Get(ctx, types.NamespacedName{Namespace: "env-pull-secret-env", Name: name}, &corev1.Secret{}); err != nil {
			t.Fatalf("secret %q must survive an explicit disable: %v", name, err)
		}
	}
}

func TestEnsureNamespacePullSecretEmptyOverrideWithoutCopy(t *testing.T) {
	ctx := context.Background()
	environment := pullSecretEnvironmentWithOverride("")
	r := pullSecretReconciler(t, environment, pullSecretSource("requests", "operator-secret", pullSecretAuthData))
	r.NamespacePullSecret = "requests/operator-secret"

	if err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env"); err != nil {
		t.Fatalf("explicit disable with nothing to withdraw must be a no-op: %v", err)
	}
}

func TestEnsureNamespacePullSecretSpecOverrideInvalidName(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"nested/name", "with space", "with\ttab"} {
		environment := pullSecretEnvironmentWithOverride(name)
		r := pullSecretReconciler(t, environment)
		r.NamespacePullSecret = ""

		if err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env"); err == nil {
			t.Fatalf("override name %q: expected a validation error", name)
		}
	}
}

func TestEnsureNamespacePullSecretSpecOverrideMissingSource(t *testing.T) {
	ctx := context.Background()
	environment := pullSecretEnvironmentWithOverride("override-secret")
	r := pullSecretReconciler(t, environment)
	r.NamespacePullSecret = ""

	err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env")
	if !errors.Is(err, ErrNamespacePullSecretMissing) {
		t.Fatalf("error = %v, want ErrNamespacePullSecretMissing", err)
	}
}

func TestEnsureNamespacePullSecretCollision(t *testing.T) {
	ctx := context.Background()
	environment := pullSecretEnvironment(environmentv1alpha1.EnvironmentModeNamespace)
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "env-pull-secret-env",
			Name:      "rhai-pull-secret",
			UID:       types.UID("foreign-uid"),
			Annotations: map[string]string{
				EnvironmentOwnerAnnotation: "requests/another-env",
				EnvironmentUIDAnnotation:   "another-env-uid",
			},
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: pullSecretAuthData},
	}
	r := pullSecretReconciler(t, environment, foreign, pullSecretSource("requests", "rhai-pull-secret", pullSecretAuthData))

	err := r.ensureNamespacePullSecret(ctx, environment, "env-pull-secret-env")
	if !errors.Is(err, ErrNamespacePullSecretCollision) {
		t.Fatalf("error = %v, want ErrNamespacePullSecretCollision", err)
	}
}
