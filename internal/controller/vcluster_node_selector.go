package controller

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"

	environmentv1alpha1 "github.com/kylape/llm-workload-environment-operator/api/v1alpha1"
)

// OpenShift admission injects this annotation's value as a nodeSelector on
// every pod created in the namespace. The vcluster syncer creates all host
// pods in the backing namespace, so one annotation constrains every synced
// workload without touching guest pod specs.
const vClusterNodeSelectorAnnotation = "openshift.io/node-selector"

// Records the node selector this operator last wrote, so a later config
// change removes only what the operator wrote and preserves administrator
// edits, mirroring the Kueue namespace-label bookkeeping.
const vClusterNodeSelectorRecordAnnotation = "llm.redhat.com/vcluster-node-selector"

// VClusterNodeSelectorFromEnv validates the selector before the manager
// starts. Only equality-based requirements are accepted: that is the syntax
// the OpenShift namespace node-selector annotation supports.
func VClusterNodeSelectorFromEnv(getenv func(string) string) (string, error) {
	value := strings.TrimSpace(getenv("VCLUSTER_NODE_SELECTOR"))
	if value == "" {
		return "", nil
	}
	selector, err := labels.Parse(value)
	if err != nil {
		return "", fmt.Errorf("VCLUSTER_NODE_SELECTOR must be a comma-separated key=value node selector (e.g. kubernetes.io/arch=amd64): %w", err)
	}
	requirements, _ := selector.Requirements()
	for _, requirement := range requirements {
		if requirement.Operator() != selection.Equals {
			return "", fmt.Errorf("VCLUSTER_NODE_SELECTOR only supports key=value requirements; %q is not allowed", requirement.String())
		}
	}
	return value, nil
}

// applyVClusterNodeSelector manages the node-selector annotation on vCluster
// backing namespaces. Other modes are untouched: namespace-mode pods are
// scheduled by the host directly and already respect the platform's own
// placement controls. An empty configured selector removes a previously
// written annotation but never one the operator did not record.
func (r *LLMWorkloadEnvironmentReconciler) applyVClusterNodeSelector(
	namespace *corev1.Namespace,
	environment *environmentv1alpha1.LLMWorkloadEnvironment,
) error {
	if environmentMode(environment) != environmentv1alpha1.EnvironmentModeVCluster {
		return nil
	}
	desired := strings.TrimSpace(r.VClusterNodeSelector)
	if namespace.Annotations == nil {
		namespace.Annotations = map[string]string{}
	}
	recorded, recordedPresent := namespace.Annotations[vClusterNodeSelectorRecordAnnotation]
	current := namespace.Annotations[vClusterNodeSelectorAnnotation]
	if desired != "" {
		if current == "" || current == recorded {
			namespace.Annotations[vClusterNodeSelectorAnnotation] = desired
		}
		namespace.Annotations[vClusterNodeSelectorRecordAnnotation] = desired
		return nil
	}
	if !recordedPresent {
		return nil
	}
	if current == recorded {
		delete(namespace.Annotations, vClusterNodeSelectorAnnotation)
	}
	delete(namespace.Annotations, vClusterNodeSelectorRecordAnnotation)
	return nil
}
