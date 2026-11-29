package webhook

import (
	"context"
	"encoding/json"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func ibPod(annotations map[string]string, gpu, ib string) corev1.Pod {
	limits := corev1.ResourceList{}
	if gpu != "" {
		limits[corev1.ResourceName("nvidia.com/gpu")] = resource.MustParse(gpu)
	}
	if ib != "" {
		limits[corev1.ResourceName("rdma/ib")] = resource.MustParse(ib)
	}
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "env-test", Annotations: annotations},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{Limits: limits}}},
		},
	}
}

func handle(t *testing.T, pod corev1.Pod) admission.Response {
	t.Helper()
	raw, err := json.Marshal(&pod)
	if err != nil {
		t.Fatalf("marshal pod: %v", err)
	}
	return (&PodTopology{}).Handle(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Object: runtime.RawExtension{Raw: raw},
		},
	})
}

func TestPodTopologyInjectsForIBRequests(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pod       corev1.Pod
		wantPatch bool
		wantLevel string
	}{
		{
			name:      "GPU and IB request gets hostname topology",
			pod:       ibPod(nil, "8", "1"),
			wantPatch: true,
			wantLevel: "kubernetes.io/hostname",
		},
		{
			name:      "IB request only gets hostname topology",
			pod:       ibPod(nil, "", "1"),
			wantPatch: true,
			wantLevel: "kubernetes.io/hostname",
		},
		{
			name:      "GPU only pod is not mutated",
			pod:       ibPod(nil, "8", ""),
			wantPatch: false,
		},
		{
			name: "existing annotation is preserved",
			pod: ibPod(map[string]string{
				PodsetRequiredTopology: "ib.coreweave.cloud/leafgroup",
			}, "8", "1"),
			wantPatch: false,
		},
		{
			name:      "pod with no containers is allowed unmutated",
			pod:       corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "empty"}},
			wantPatch: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := handle(t, tc.pod)
			if !response.Allowed {
				t.Fatalf("response not allowed: %v", response.Result)
			}
			if !tc.wantPatch {
				if len(response.Patches) != 0 {
					t.Fatalf("unexpected patches: %v", response.Patches)
				}
				return
			}
			// PatchResponseFromRaw may emit either a per-key add (path
			// /metadata/annotations/<escaped-key>) or a whole-map add when
			// the pod had no annotations at all. Accept both shapes.
			escaped := "/metadata/annotations/kueue.x-k8s.io~1podset-required-topology"
			found := false
			for _, op := range response.Patches {
				if op.Path == escaped && op.Value == tc.wantLevel {
					found = true
				}
				if op.Path == "/metadata/annotations" {
					if m, ok := op.Value.(map[string]interface{}); ok && m[PodsetRequiredTopology] == tc.wantLevel {
						found = true
					}
				}
			}
			if !found {
				t.Errorf("no patch adding %q at %s; patches: %v", tc.wantLevel, escaped, response.Patches)
			}
		})
	}
}

func TestRequestsIBCoversRequestsField(t *testing.T) {
	pod := corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "main",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceName("rdma/ib"): resource.MustParse("1"),
					},
				},
			}},
		},
	}
	if !requestsIB(&pod) {
		t.Error("requestsIB should honor the requests field, not only limits")
	}
}

func TestHandleRejectsMalformedObject(t *testing.T) {
	response := (&PodTopology{}).Handle(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Object: runtime.RawExtension{Raw: []byte("{not json")},
		},
	})
	if response.Allowed {
		t.Fatal("malformed object should not be allowed")
	}
}
