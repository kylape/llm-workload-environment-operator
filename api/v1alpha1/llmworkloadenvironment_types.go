package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	ReadyCondition            = "Ready"
	APIAccessibleCondition    = "APIAccessible"
	ArgoCDRegisteredCondition = "ArgoCDRegistered"
	ExpirationReadyCondition  = "ExpirationReady"
	ExpiredCondition          = "Expired"
)

type EnvironmentMode string

const (
	EnvironmentModeNamespace  EnvironmentMode = "Namespace"
	EnvironmentModeVCluster   EnvironmentMode = "VCluster"
	EnvironmentModeHyperShift EnvironmentMode = "HyperShift"
	EnvironmentModeSNO        EnvironmentMode = "SNO"
)

type SNOEnvironmentSpec struct {
	// ImageProfile selects an administrator-qualified preinstalled SNO image.
	// +kubebuilder:default=default
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	ImageProfile string `json:"imageProfile,omitempty"`

	// Size selects the SNO VM's CPU, memory, and workload disk capacity.
	// +kubebuilder:default=small
	// +kubebuilder:validation:Enum=small;medium;large
	Size SNOSize `json:"size,omitempty"`

	// MaxPods optionally overrides the size-based maximum pods per guest node.
	// When omitted, the SNO provider chooses 500, 1,000, or 2,000 from the CPU tier.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=2000
	MaxPods *int32 `json:"maxPods,omitempty"`
}

// NamespaceEnvironmentSpec holds Namespace-mode options.
type NamespaceEnvironmentSpec struct {
	// PullSecret optionally selects a Docker config Secret in the LWE's
	// namespace. The operator copies it into the environment namespace
	// under the same name, overriding the operator's configured default
	// (NAMESPACE_PULL_SECRET); when both are omitted, no credential copy
	// is made. Set an empty name (`pullSecret: {}` or `name: ""`) to
	// explicitly disable the credential for this environment: no Secret is
	// copied, and an operator-owned copy from an earlier reconcile is
	// removed. Empty-name disabling overrides the operator-wide default.
	// The reference resolves only in the LWE's own namespace, the same
	// contract as spec.hypershift.pullSecret: a per-environment credential
	// policy this environment wants, or that the operator-wide default must
	// not apply to.
	// +optional
	PullSecret *corev1.LocalObjectReference `json:"pullSecret,omitempty"`
}

// VClusterEnvironmentSpec holds vCluster-mode options.
type VClusterEnvironmentSpec struct {
	// NodeSelector overrides the operator's configured default
	// (VCLUSTER_NODE_SELECTOR) for this environment. The value is applied as
	// the openshift.io/node-selector annotation on the backing namespace, so
	// OpenShift admission injects it as a nodeSelector on every pod created
	// there, including all host pods the vCluster syncer creates.
	// When omitted, the operator default applies. An explicit empty string
	// requests no selector even when a default is configured. Otherwise it
	// is a comma-separated key=value selector such as
	// kubernetes.io/arch=amd64; set-based requirements are not supported.
	// The value replaces the default entirely rather than merging with it.
	// +optional
	NodeSelector *string `json:"nodeSelector,omitempty"`
}

// SNOSize selects a coarse-grained CPU, memory, and workload disk shape for SNO.
type SNOSize string

const (
	SNOSizeSmall  SNOSize = "small"
	SNOSizeMedium SNOSize = "medium"
	SNOSizeLarge  SNOSize = "large"
)

type HyperShiftEnvironmentSpec struct {
	// Profile selects administrator-managed release, placement and worker sizing.
	// +kubebuilder:default=default
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Profile string `json:"profile,omitempty"`

	// Size selects the administrator-configured CPU and memory shape for each worker.
	// +kubebuilder:default=small
	// +kubebuilder:validation:Enum=small;medium;large
	Size HyperShiftSize `json:"size,omitempty"`

	// Replicas is the desired number of KubeVirt worker nodes, bounded by the profile.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	Replicas *int32 `json:"replicas,omitempty"`

	// PullSecret optionally selects a Docker config Secret in the LWE's
	// namespace to copy into the managed pull Secret for the HostedCluster.
	// When omitted, the administrator profile's pullSecret is used. Set an
	// empty name (`pullSecret: {}` or `name: ""`) to explicitly disable the
	// credential for this environment: no Secret is copied, the managed
	// HostedCluster pullSecret is omitted on creation, and an operator-owned
	// copy from an earlier reconcile is removed. Disabling only affects
	// creation and the managed copy — an already-provisioned HostedCluster
	// keeps the pullSecret reference it was created with, and removing the
	// managed copy makes its future image pulls fail unless the release
	// image is anonymously pullable or mirrored (see
	// spec.hypershift.imageDigestMirrorSet). Use an empty pullSecret for
	// mirrored or public-registry installs; the default redhat.io release
	// image requires a credential.
	// +optional
	PullSecret *corev1.LocalObjectReference `json:"pullSecret,omitempty"`

	// ImageDigestMirrorSet configures the digest-only image mirrors on HyperShift workers.
	// +optional
	ImageDigestMirrorSet *ImageDigestMirrorSetSpec `json:"imageDigestMirrorSet,omitempty"`
}

// HyperShiftSize selects a coarse-grained worker size configured by the administrator.
type HyperShiftSize string

const (
	HyperShiftSizeSmall  HyperShiftSize = "small"
	HyperShiftSizeMedium HyperShiftSize = "medium"
	HyperShiftSizeLarge  HyperShiftSize = "large"
)

// ImageDigestMirrorSetSpec contains the spec fields for an ImageDigestMirrorSet
// delivered to the HyperShift worker NodePool.
type ImageDigestMirrorSetSpec struct {
	// ImageDigestMirrors lists the source repositories and their digest mirrors.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=255
	// +listType=atomic
	ImageDigestMirrors []ImageDigestMirror `json:"imageDigestMirrors"`
}

// ImageDigestMirror defines one source repository and its ordered mirror list.
type ImageDigestMirror struct {
	// Source is the registry or repository used in image references.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	Source string `json:"source"`

	// Mirrors are tried in order when pulling an image by digest.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=255
	// +listType=atomic
	Mirrors []string `json:"mirrors"`

	// MirrorSourcePolicy controls whether image pulls may fall back to Source.
	// It defaults to NeverContactSource so pulls fail if all mirrors fail.
	// +kubebuilder:default=NeverContactSource
	MirrorSourcePolicy MirrorSourcePolicy `json:"mirrorSourcePolicy,omitempty"`
}

// MirrorSourcePolicy controls whether a digest pull can fall back to its source.
// +kubebuilder:validation:Enum=NeverContactSource;AllowContactingSource
type MirrorSourcePolicy string

const (
	// NeverContactSource prevents fallback to the original source repository.
	NeverContactSource MirrorSourcePolicy = "NeverContactSource"
	// AllowContactingSource permits fallback to the original source repository.
	AllowContactingSource MirrorSourcePolicy = "AllowContactingSource"
)

// +kubebuilder:validation:XValidation:rule="!has(self.hypershift) || self.mode == 'HyperShift'",message="hypershift options require HyperShift mode"
// +kubebuilder:validation:XValidation:rule="!has(self.sno) || self.mode == 'SNO'",message="sno options require SNO mode"
// +kubebuilder:validation:XValidation:rule="!has(self.namespace) || self.mode == 'Namespace'",message="namespace options require Namespace mode"
// +kubebuilder:validation:XValidation:rule="self.mode != 'HyperShift' || (has(self.hypershift) && has(self.hypershift.profile) ? self.hypershift.profile : 'default') == (has(oldSelf.hypershift) && has(oldSelf.hypershift.profile) ? oldSelf.hypershift.profile : 'default')",message="HyperShift profile is immutable"
// +kubebuilder:validation:XValidation:rule="self.mode != 'HyperShift' || (has(self.hypershift) && has(self.hypershift.size) ? self.hypershift.size : 'small') == (has(oldSelf.hypershift) && has(oldSelf.hypershift.size) ? oldSelf.hypershift.size : 'small')",message="HyperShift size is immutable"
// +kubebuilder:validation:XValidation:rule="self.mode != 'SNO' || ((!has(self.sno) && !has(oldSelf.sno)) || (has(self.sno) && has(oldSelf.sno) && self.sno == oldSelf.sno))",message="SNO options are immutable"
type LLMWorkloadEnvironmentSpec struct {
	// Mode selects a host namespace, vCluster, hosted OpenShift cluster, or SNO VM.
	// +kubebuilder:default=Namespace
	// +kubebuilder:validation:Enum=Namespace;VCluster;HyperShift;SNO
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="mode is immutable"
	Mode EnvironmentMode `json:"mode,omitempty"`

	// Duration is the requested lifetime of the environment, using Go time.Duration syntax.
	// The lifetime is measured from the environment's creation time, so changing
	// the duration reschedules the expiration deadline relative to creation
	// rather than extending it from the moment of the update.
	// If omitted, the operator uses its configured minimum duration.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Duration string `json:"duration,omitempty"`

	// Namespace configures a host namespace environment.
	// +optional
	Namespace *NamespaceEnvironmentSpec `json:"namespace,omitempty"`

	// HyperShift configures a hosted OpenShift cluster with KubeVirt workers.
	// +optional
	HyperShift *HyperShiftEnvironmentSpec `json:"hypershift,omitempty"`

	// SNO configures an independent preinstalled Single Node OpenShift VM through the SNO provider.
	// +optional
	SNO *SNOEnvironmentSpec `json:"sno,omitempty"`

	// VCluster configures a vCluster-mode environment.
	// +optional
	VCluster *VClusterEnvironmentSpec `json:"vcluster,omitempty"`

	// ClusterQueue is the Kueue ClusterQueue that backs the environment's
	// default LocalQueue.
	// +kubebuilder:default=inference-workspaces
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="clusterQueue is immutable"
	ClusterQueue string `json:"clusterQueue,omitempty"`
}

type LLMWorkloadEnvironmentStatus struct {
	// ExpirationTimestamp is the absolute expiration time currently enforced by the operator.
	// It is always the environment's creation time plus the requested duration;
	// changing spec.duration updates this timestamp only when the new duration is valid.
	ExpirationTimestamp *metav1.Time `json:"expirationTimestamp,omitempty"`

	// ExpirationRemaining is the rounded-up time until expiration, refreshed by the expiration monitor.
	ExpirationRemaining string `json:"expirationRemaining,omitempty"`

	// LastObservedDuration records the last requested duration evaluated by the operator,
	// including invalid values that did not change ExpirationTimestamp.
	LastObservedDuration string `json:"lastObservedDuration,omitempty"`

	// NamespaceRef identifies the backing host-cluster namespace.
	NamespaceRef *corev1.LocalObjectReference `json:"namespaceRef,omitempty"`

	// HostedClusterRef records the established hosted cluster identity.
	HostedClusterRef *corev1.ObjectReference `json:"hostedClusterRef,omitempty"`

	// NodePoolRef records the established worker pool identity.
	NodePoolRef *corev1.ObjectReference `json:"nodePoolRef,omitempty"`

	// SNOVirtualMachineRef identifies the provider request for a Single Node OpenShift VM.
	SNOVirtualMachineRef *corev1.ObjectReference `json:"snoVirtualMachineRef,omitempty"`

	// Kubeconfig contains a base64-encoded kubeconfig for verified API access.
	// HyperShift may publish it before workers and full installation are Ready.
	// SNO publishes it after the provider verifies guest readiness and identity.
	//
	// Deprecated: credentials belong in the Secret referenced by
	// KubeconfigSecretRef, not inline in status, where every reader of the
	// object can see them. This field remains populated during the migration
	// window and will be removed once consumers have moved. New consumers
	// must read the Secret.
	Kubeconfig []byte `json:"kubeconfig,omitempty"`

	// KubeconfigSecretRef identifies the Secret, in the environment's own
	// namespace, that holds the verified kubeconfig under the "kubeconfig"
	// key. It is set at the same points the inline field is — HyperShift may
	// publish before workers and full installation are Ready; SNO after the
	// provider verifies guest readiness and identity — and cleared when
	// credentials are withdrawn. Reading it requires Secret access in the
	// environment's namespace, separate from the ability to observe status.
	// +optional
	KubeconfigSecretRef *corev1.LocalObjectReference `json:"kubeconfigSecretRef,omitempty"`

	// ArgoCDClusterSecretRef records the registration Secret to reconcile or clean
	// up, including when the integration is disabled or its namespace changes.
	// The reference is persisted before Secret creation; use ArgoCDRegistered
	// to determine whether registration has succeeded.
	ArgoCDClusterSecretRef *corev1.SecretReference `json:"argoCDClusterSecretRef,omitempty"`

	// Conditions contains environment readiness and Argo CD registration status.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=llmwe;lwe
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 52",message="environment names must be at most 52 characters to allow the env- prefix and the kubeconfig Secret suffix"
// +kubebuilder:validation:XValidation:rule="!has(self.spec) || !has(self.spec.mode) || self.spec.mode != 'HyperShift' || size(self.metadata.name) <= 51",message="HyperShift environment names must be at most 51 characters for the hosted control-plane namespace"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Namespace",type="string",JSONPath=".status.namespaceRef.name"
// +kubebuilder:printcolumn:name="Expires",type="string",JSONPath=".status.expirationRemaining"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type LLMWorkloadEnvironment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   LLMWorkloadEnvironmentSpec   `json:"spec,omitempty"`
	Status LLMWorkloadEnvironmentStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type LLMWorkloadEnvironmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []LLMWorkloadEnvironment `json:"items"`
}

func init() {
	SchemeBuilder.Register(&LLMWorkloadEnvironment{}, &LLMWorkloadEnvironmentList{})
}
