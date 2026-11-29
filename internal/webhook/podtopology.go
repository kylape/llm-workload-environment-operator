// Package webhook serves admission endpoints that keep pods created inside
// LWE environments schedulable under the host cluster's Kueue policy.
package webhook

import (
	"context"
	"encoding/json"
	"net/http"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	// PodsetRequiredTopology is the Kueue annotation through which a podset
	// opts into TopologyAwareScheduling. TAS-only ResourceFlavors are
	// skipped for workloads without it ("Flavor %q supports only
	// TopologyAwareScheduling").
	PodsetRequiredTopology = "kueue.x-k8s.io/podset-required-topology"

	// IBResourceName is the InfiniBand device resource exposed on the GPU
	// nodes. Its quota is restricted to the TAS flavors, so a pod
	// requesting it without a topology request can never be admitted.
	IBResourceName = "rdma/ib"

	// HostnameTopology is the coarsest topology level: it requires the
	// podset's GPUs and IB devices to be co-located on a single node.
	HostnameTopology = "kubernetes.io/hostname"
)

// PodTopology injects the Kueue topology request annotation into pods that
// request InfiniBand devices, so that GPU and IB resources land on the same
// node via TopologyAwareScheduling. Pods that already carry the annotation
// are left untouched: the author may have chosen a different level
// (leafgroup, superpod) or a preferred rather than required constraint.
type PodTopology struct{}

// Handle implements admission.Handler.
func (h *PodTopology) Handle(ctx context.Context, req admission.Request) admission.Response {
	logger := log.FromContext(ctx)

	pod := corev1.Pod{}
	if err := json.Unmarshal(req.Object.Raw, &pod); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if _, ok := pod.Annotations[PodsetRequiredTopology]; ok {
		return admission.Allowed("podset topology already set")
	}
	if !requestsIB(&pod) {
		return admission.Allowed("no InfiniBand request")
	}

	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[PodsetRequiredTopology] = HostnameTopology

	marshaled, err := json.Marshal(&pod)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	logger.Info("injected podset topology request", "pod", pod.Name, "namespace", pod.Namespace, "level", HostnameTopology)
	return admission.PatchResponseFromRaw(req.Object.Raw, marshaled)
}

// requestsIB reports whether any container in the pod requests the
// InfiniBand resource in limits or requests.
func requestsIB(pod *corev1.Pod) bool {
	for i := range pod.Spec.Containers {
		resources := pod.Spec.Containers[i].Resources
		if _, ok := resources.Limits[corev1.ResourceName(IBResourceName)]; ok {
			return true
		}
		if _, ok := resources.Requests[corev1.ResourceName(IBResourceName)]; ok {
			return true
		}
	}
	return false
}
