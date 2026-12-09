# Hosted OpenShift environments

`spec.mode: HyperShift` provisions a hosted OpenShift control plane and a
KubeVirt worker NodePool through an existing HyperShift installation. It uses
the same LWE request, readiness condition, kubeconfig status field, optional
Argo CD registration, and deletion flow as other environment modes.

This replaces the proposed SNO integration. It does not require a SNO operator,
seed image, recert, or an independently maintained OpenShift cloning flow.

## Administrator setup

Install HyperShift and OpenShift Virtualization on the OpenShift management
cluster first. Verify that the selected release, KubeVirt worker disks, API
NodePorts, and host ingress passthrough work on this host. LWE does not install
or upgrade those components. SharedIngress profiles also require cert-manager
with its Certificate and Issuer APIs available.

Create an administrator-owned pull Secret in the operator namespace. It must
contain the OpenShift pull secret as `.dockerconfigjson`. Reference this Secret
from a profile; never put credentials in Helm values or environment requests.
An optional SSH Secret contains the public key under `id_rsa.pub`.

An LWE may optionally set `spec.hypershift.pullSecret.name` to a Docker config
Secret in the same namespace as the LWE. The Secret must contain a nonempty
`.dockerconfigjson` `auths` map. When set, this Secret supplies the
HostedCluster's global pull secret instead of the administrator profile's
`pullSecret`; the operator copies its data to the HostedCluster namespace under
its managed Secret name. When omitted, the profile Secret remains the source.
This lets a request use registry credentials without placing credential data in
the LWE manifest.

Set `pullSecret: {}` (an explicitly empty name) to disable the credential for
an environment entirely: no Secret is copied, the managed `hypershift-pull-secret`
is withdrawn, and the HostedCluster is created without `spec.pullSecret`. This
is the mirrored-registry configuration — pair it with
`spec.hypershift.imageDigestMirrorSet` (or an anonymously pullable release
image). Disabling after a cluster is already running removes the managed copy
while the existing HostedCluster keeps its `pullSecret` reference, so new
control-plane pods and worker nodes can no longer pull the release image;
prefer enabling mirrors before switching a running environment to blank. The
guest cluster's release image requires a credential unless it is mirrored or
publicly pullable.

Example Helm values for the validated lab configuration:

```yaml
platform: openshift
hypershift:
  enabled: true
  profiles:
    default:
      releaseImage: quay.io/openshift-release-dev/ocp-release@sha256:4ebbe67679969175b6be1626a64eeab44191117abba298e43742d72b26bf2ecd
      pullSecret:
        namespace: llm-workload-environment-operator
        name: hypershift-pull-secret
      baseDomain: apps.openshift.nm.rdu4.corp.redhat.com
      apiServerPublishingStrategy: SharedIngress
      apiServerAddress: 10.14.217.16
      etcdStorageClass: lvms-a100-tier1-storage
      workerStorageClass: lvms-a100-tier1-storage
      controlPlaneNodeSelector:
        kubernetes.io/hostname: a100-03
      workerNodeSelector:
        node-role.kubernetes.io/a100-gpu: ""
      workerSizes:
        small:
          cores: 16
          memory: 128Gi
        medium:
          cores: 32
          memory: 256Gi
        large:
          cores: 64
          memory: 512Gi
      workerRootDisk: 258Gi
      maxReplicas: 10
      clusterNetwork: 10.244.0.0/16
      serviceNetwork: 172.29.0.0/16
```

Each profile can configure the per-worker CPU and memory for `small`, `medium`,
and `large`. The defaults are 16 CPU / 128Gi, 32 CPU / 256Gi, and 64 CPU /
512Gi respectively. `workerRootDisk` remains profile-wide. A request selects one
size and `replicas` determines how many workers use it; defaults are one `small`
worker per request, 258Gi root disks, 8Gi etcd storage, a profile maximum of ten
workers, and the guest CIDRs above. Existing profiles without `workerSizes` keep
their configured `workerCores` and `workerMemory` for `small` and receive the
standard `medium` and `large` sizes.
Choose guest networks that do not overlap the management cluster's machine,
pod, service or other routed networks. Guest pod networks need room for /23
node subnets. Release images must be pinned by digest. The initial implementation
uses amd64 workers, a single control-plane replica, local block storage, manual
guest-to-host storage-class mapping (`worker-lvm`), and replacement upgrades.
It does not offer high availability or VM live migration with local LVM.

The HostedCluster storage mapping does not mark the guest class as default, so
LWE enforces `storageclass.kubernetes.io/is-default-class: "true"` on
`worker-lvm` in the guest cluster and clears that annotation from competing
defaults. `Ready=True` waits until `worker-lvm` exists and is the only default;
the guest kubeconfig remains available while this is being reconciled.

For a manifest-based installation, set `HYPERSHIFT_CONFIG` on the manager to
the JSON equivalent of `hypershift` in these values. Invalid profiles fail
manager startup. Empty configuration disables HyperShift without requiring its
CRDs for the other modes. Apply the updated LWE CRD and ClusterRole along with
the operator image.

## User flow

Create a request in an authorized landing namespace:

```yaml
apiVersion: llm.redhat.com/v1alpha1
kind: LLMWorkloadEnvironment
metadata:
  name: my-openshift
  namespace: workload-requests
spec:
  mode: HyperShift
  clusterQueue: inference-workspaces
  hypershift:
    profile: default
    size: small
    replicas: 1
    imageDigestMirrorSet:
      imageDigestMirrors:
        - source: registry.redhat.io/rhoai
          mirrors:
            - quay.io/rhoai
          mirrorSourcePolicy: NeverContactSource
        - source: registry.redhat.io/rhaii
          mirrors:
            - registry.stage.redhat.io/rhaii
          mirrorSourcePolicy: NeverContactSource
        - source: registry.redhat.io/rhaii-early-access
          mirrors:
            - registry.stage.redhat.io/rhaii-early-access
          mirrorSourcePolicy: NeverContactSource
        - source: registry.redhat.io/rhaii-fast
          mirrors:
            - registry.stage.redhat.io/rhaii-fast
          mirrorSourcePolicy: NeverContactSource
```

`hypershift.imageDigestMirrorSet` accepts the `ImageDigestMirrorSet` spec. LWE
delivers it to HyperShift workers through the NodePool `config` reference. Each
mirror entry defaults to `mirrorSourcePolicy: NeverContactSource`; if all mirrors
fail, the worker does not fall back to the source registry. Updating this
configuration changes the NodePool config reference and triggers a worker
rollout.

The mode, profile, and size are immutable. `replicas` can be changed within the
profile limit. HyperShift environment names are limited to 51 characters so
the generated control-plane namespace fits Kubernetes naming limits.

```bash
kubectl wait llmworkloadenvironment/my-openshift -n workload-requests \
  --for=condition=APIAccessible --timeout=10m
umask 077
kubectl get llmworkloadenvironment my-openshift -n workload-requests \
  -o jsonpath='{.status.kubeconfig}' > guest.kubeconfig.b64
base64 --decode guest.kubeconfig.b64 > guest.kubeconfig
kubectl apply -f application.yaml --kubeconfig guest.kubeconfig
# Wait separately when the client needs Ready workers and full installation.
kubectl wait llmworkloadenvironment/my-openshift -n workload-requests \
  --for=condition=Ready --timeout=15m
kubectl get nodes --kubeconfig guest.kubeconfig
kubectl patch llmworkloadenvironment my-openshift -n workload-requests \
  --type=merge -p '{"spec":{"hypershift":{"replicas":2}}}'
kubectl delete llmworkloadenvironment my-openshift -n workload-requests
```

`status.kubeconfig` grants guest cluster administrator access. Restrict read
access to LWE resources accordingly. LWE publishes only the provider's current
context, with embedded CA and credentials, after verifying the API endpoint,
TLS trust and authenticated API access. The published kubeconfig names its
context, cluster, and user after the LWE's `metadata.name` (for example
`my-openshift`) and sets `current-context` to that name, so merging several
LWE kubeconfigs through `KUBECONFIG` cannot collide: generic names such as
`admin` would otherwise make the first file's definitions silently win and
point one context at the wrong cluster with the wrong credentials. Names are
stable across re-fetches. `APIAccessible=True` and the kubeconfig
can appear while there are zero workers or installation is still progressing.
Clients can apply available resource types immediately; Pods remain Pending
until capacity is ready, and APIs supplied by operators might not exist yet.
`Ready=True` separately requires current provider readiness, full OpenShift
installation availability and the requested number of Ready workers.

It rejects credential plugins, external credential files and host credentials.
Healthy API credentials remain published during worker startup and scaling.
API probe failure, invalid credentials, ownership/policy violations, or missing
endpoint/certificate prerequisites withdraw the kubeconfig and set
`APIAccessible=False`. Argo CD registration still waits for `Ready=True`.

The controller creates `HostedCluster/cluster` and `NodePool/workers` in
`env-my-openshift`. HyperShift creates the separate
`env-my-openshift-cluster` control-plane namespace. References in LWE status
record the provider resource UIDs. Names are intentionally scoped to each
environment namespace.

`apiServerPublishingStrategy: SharedIngress` exposes client API access through
an LWE-owned TLS-passthrough Route on the host's existing ingress controller.
Its hostname is `api-lwe-<identity>.<baseDomain>` and its port is 443. The base
domain must resolve to the host ingress. Native APIServer publishing stays
NodePort: `apiServerAddress` is still required for worker connectivity.

LWE provisions a namespaced self-signed Issuer, a separate root CA Certificate,
a CA Issuer, and a serving Certificate for each environment. It waits for
current-generation Ready conditions and valid populated TLS Secrets **before
creating the HostedCluster**. The HostedCluster references that issued Secret
through `configuration.apiServer.servingCerts.namedCertificates` and sets
`kubeAPIServerDNSName`. Once HyperShift creates the matching control plane,
LWE creates a Route to its `kube-apiserver` Service and waits for admission.
It then publishes and probes a portable port-443 kubeconfig using the
cert-manager CA and HyperShift's administrator client credentials.

All private keys are generated by cert-manager. CA keys stay in the backing
namespace; LWE never imports HyperShift's signing key. The CA Certificate has
a ten-year duration and renews one year before expiry with the same key. The
API serving Certificate lasts 90 days, renews 30 days before expiry, and rotates
its key. Leaf renewal preserves the CA embedded in client kubeconfigs.
HyperShift propagates serving Secret changes to the guest API server. Root CA
rollover requires clients to retrieve updated trust data; saved kubeconfigs do
not update themselves. Issuers, Certificates and Secrets are removed with the
backing namespace; the Route belongs to the current HostedControlPlane.

The operator refuses foreign resources and target Secrets instead of adopting
them. Certificate or Route drift fails closed. Namespace and VCluster modes,
and HyperShift NodePort profiles, do not require cert-manager.

`apiServerPublishingStrategy: NodePort` publishes the original native API
kubeconfig. It requires `apiServerAddress` and allocates a separate NodePort per
cluster. Omitting the strategy also selects NodePort. Native
`apiServerPublishingStrategy: Route` instead requests HyperShift's dedicated
HCP router and requires a LoadBalancer provider on KubeVirt; it does not select
shared host ingress. Guest application Routes use HyperShift's existing host
ingress passthrough independently of the client API strategy.

The Pirate values preserve the existing `default` NodePort profile and add a
`shared-ingress` profile. Select `spec.hypershift.profile: shared-ingress` in new
requests to use cert-manager and host ingress. Existing environments keep their
original profile and provider identity; changing established profiles remains
unsupported. In particular, this does not automatically adopt or replace the
manual Route/certificate experiment on `ai-grid-hub`.

Pirate's worker selector targets the empty-valued
`node-role.kubernetes.io/a100-gpu` role label, allowing scheduling on all seven
A100 nodes. Its `lvms-a100-tier1-storage` class uses `WaitForFirstConsumer` and
provides node-local volumes across that pool. Each bound worker disk remains
tied to its selected node. Control-plane placement remains on `a100-03`.
The complete administrator values are in
[`config/examples/hypershift-pirate-values.yaml`](../config/examples/hypershift-pirate-values.yaml).

`baseDomainPassthrough: true` lets HyperShift publish guest application routes
through the management cluster's ingress. Each guest receives an immutable base
domain `<LWE-name>-<UID-hash>.<profile-base-domain>`, preventing collisions
between hosted clusters that use the same local resource name. The default
cluster-name prefix remains `cluster`; application routes therefore live beneath
`apps.cluster.<LWE-name>-<UID-hash>.<profile-base-domain>`. This deliberately
avoids `baseDomainPrefix`: HyperShift 4.22 automatic passthrough routes derive
their hostnames from the cluster name and base domain. Deploy Services and Routes inside
the guest normally. Wildcard DNS and network access for the host's ingress
domain must already exist. HyperShift owns the resulting host routes and router
NodePorts. LWE does not create a route for every guest application. In the
validated deployment, HyperShift provides the guest default ingress certificate
using the same root CA embedded in its native HyperShift administrator
kubeconfig; use that CA for HTTPS verification, or configure your own guest
ingress certificate. SharedIngress LWE kubeconfigs trust the separate
cert-manager API CA; that CA does not sign guest application certificates. The
guest operator's separately generated `router-ca` is not necessarily its
active ingress trust root.

Add the existing `llm.redhat.com/application-profile` label to request Argo CD
registration when `ARGOCD_NAMESPACE` is configured. Profile ApplicationSets
can select the same registration labels used for VCluster environments.

## Capacity, reconciliation and cleanup

Existing LWE Kueue policy remains in effect: when enabled, the landing namespace
must allow the requested ClusterQueue and the backing namespace must match the
host's queue selectors. Configure `kueue.namespaceLabels` and `kueue.configRef`
to match the host. Disable Kueue only if that is the intended installation policy.

The backing namespace's LocalQueue does **not** reserve capacity for HyperShift
control-plane pods or worker VMs in the separate control-plane namespace, nor
does it install Kueue in the guest. Worker count and sizing are bounded by the
administrator profile; host quota, guest GPU passthrough and guest workload
admission remain separate concerns.

LWE polls provider readiness every five seconds during provisioning and every
30 seconds when ready, avoiding a hard watch dependency on optional CRDs.
It does not replace a missing or externally replaced established cluster.
Provider configuration drift or changed administrator profiles require operator
attention; use a new profile and environment for release or sizing changes.
Scaling the worker count is the supported mutable operation.

Deletion removes any Argo CD registration and requests HostedCluster deletion.
HyperShift destroys the CAPI cluster and its workers together. LWE waits for the
HostedCluster, NodePool and control-plane namespace to disappear before deleting
the backing namespace and releasing its finalizer. Deleting the last NodePool
first would leave drains waiting on guest disruption budgets, so LWE delegates
the cluster destruction sequence to HyperShift. Do not strip
provider finalizers or delete encryption material to accelerate cleanup.
An independent random 32-byte etcd encryption key is persisted before each
cluster is created and retained across reconciliation. Foreign resources and
replaced identities stop reconciliation and cleanup rather than being adopted.

## Peer groups (cross-guest reachability)

HyperShift's control-plane operator applies a managed NetworkPolicy named
`virt-launcher` in each guest's control-plane namespace
(`env-<LWE-name>-cluster`). Its egress rule allows `0.0.0.0/0` **except**
`10.128.0.0/14` (host pod network) and `172.30.0.0/16` (host service network),
with narrow carve-outs for same-guest traffic, DNS, the ingress router and the
API NodePort node. Direct pod-network traffic between two guests is therefore
dropped, which blocks encapsulated tunnels between guest nodes — for example
Submariner IPsec cables between LWE guests whose gateways run on the host pod
network.

An LWE in HyperShift mode may carry the label:

```yaml
metadata:
  labels:
    llm.redhat.com/peer-group: <value>
```

All LWEs sharing the same value form a peer group. For each labelled LWE, the
operator:

1. Labels the guest's control-plane namespace `env-<LWE-name>-cluster` with the
   same `llm.redhat.com/peer-group` label and value.
2. Ensures an additive NetworkPolicy named `allow-inter-peer-group` in that
   namespace. The policy selects `kubevirt.io: virt-launcher` pods and permits
   egress to `kubevirt.io: virt-launcher` pods in namespaces labelled with the
   same peer-group value, on UDP ports 500 (IKE), 4500 (NAT-T, the Submariner
   cable) and 4490 (NAT discovery).

NetworkPolicies are additive, so the extra policy unions with HyperShift's
managed `virt-launcher` policy without modifying or fighting it. The operator
never touches the managed policy. Removing the label from the LWE, or deleting
the LWE, removes the namespace label and the `allow-inter-peer-group` policy.

The label convention is domain-neutral: any set of HyperShift LWEs that needs
encapsulated-UDP reachability between its guest nodes can share a peer-group
value. Guests in different groups stay isolated from each other.

**UDP encapsulation only.** The peer group permits a fixed set of UDP ports;
NetworkPolicy cannot express native ESP (IP protocol 50). Consumers building
tunnels between peers must therefore force UDP encapsulation. For Submariner,
set `forceUDPEncaps: true` on the site's SubmarinerConfig — a consumer-side
setting that LWE does not manage. Cross-guest HTTP(S) does not need a peer
group: it already works through host routes, which the managed policy permits.
UDP 4800 (VXLAN) is a possible future port addition; it is not opened today.

## Validation

Unit tests cover creation, scaling readiness, profile policy, durable identity,
encryption key stability, portable credential validation, TLS API probing,
cleanup ordering, certificate-before-cluster sequencing, foreign certificate
resource rejection, stable trust across leaf renewal, shared Route admission,
peer-group label and policy lifecycle, and HyperShift Argo CD registration.
Helm tests validate the
disabled default, profile serialization and malformed input rejection.

```bash
go test -race ./...
go vet ./...
make test-chart
# Optional: Kubernetes 1.35 envtest binaries, local control plane only.
KUBEBUILDER_ASSETS=/path/to/envtest go test ./api/v1alpha1 -count=1
```

The Tekton pipeline tests and builds an exact Git revision and records its
source SHA and pushed image digest. Use the resulting digest when deploying.


## Reference validation: 2026-10-29

Tekton PipelineRun `lwe-hypershift-build-8kwjz` tested and built source revision
`7a4c581bdb19a27b6d5d51016f277185a1e14c87`. The deployed public operator image is
`quay.io/klape/llm-workload-environment-operator@sha256:af6c42f0f79026c38ea264d2803a2255f7064dab9394fa2e75b19a910a4df859`.

A fresh LWE request on Pirate used the original profile: OpenShift 4.22.18,
KubeVirt workers on `a100-03`, local LVM, 4 cores / 16Gi / 64Gi per worker,
and 8Gi for etcd. Observations measured from the LWE request:

| Checkpoint | Observed time |
| --- | --- |
| HostedCluster created | 1 second |
| Guest API available | 47 seconds |
| First worker Ready | 5 minutes 42 seconds |
| LWE Ready with published kubeconfig | 9 minutes 35 seconds |

LWE readiness included full OpenShift installation; monitoring was the final
operator to complete. These are observations from one run on a shared host.
Image caches were not cleared; each worker received a fresh LVM root volume.
They are not a cold-host benchmark or a provisioning SLA.

Using the kubeconfig published by LWE, the test deployed an application in the
guest and received `Hello OpenShift!` over HTTPS through host ingress. Certificate
trust and hostname verification passed using the guest CA from that kubeconfig.

Changing the LWE worker count from one to two completed in approximately
4 minutes 30 seconds. Readiness and published credentials were withdrawn at
the new request generation, then restored once both workers were Ready. The
application remained available during scale-out and after it completed.
The current implementation preserves healthy API credentials during scaling;
the credential withdrawal above describes the original validation run.

Deleting the LWE completed provider cleanup in approximately 4 minutes 30
seconds, including both VMs, the HostedCluster, NodePool, control-plane namespace,
backing namespace and associated PVs. All lifecycle actions in the final run
went through LWE. HyperShift managed the provider resources and ingress routes.

Management API lease-renewal requests timed out during cleanup and caused one
controller restart. The controller reacquired leadership and completed cleanup.
The final Deployment was available. These host API delays remain relevant when
interpreting provisioning and cleanup timings.

## Certificate-managed ingress validation: 2026-10-29

Tekton PipelineRun `lwe-cert-manager-build-r446z` tested and built runtime
source `73e809303f8b4bea479218af31deb66c4715cd36`. Its public image is pinned as
`quay.io/klape/llm-workload-environment-operator@sha256:664374ddb6b2aa080dc0d59b21e61fa6da875ada06de77294de7594a95b55756`.
Go race tests, vet, Helm lint and nine chart tests passed. Additional tests
reject stale certificate readiness, missing TLS Secrets, foreign resources,
changed issuer strategies, and certificates for the wrong hostname.

The fresh `lwe-cert-manager-test/lwe-cert-proof` request used Pirate's
`shared-ingress` profile, with 16 cores / 128Gi / 258Gi and A100 pool placement.
Observed UTC timestamps establish the dependency ordering:

| Resource checkpoint | Time |
| --- | --- |
| CA Certificate Ready | 18:53:29 |
| API serving Certificate Ready, TLS Secret populated | 18:53:34 |
| HostedCluster created | 18:53:39 |
| API Route admitted by host router `default` | 18:53:45 |

The Route uses TLS passthrough to the hosted API Service on port 6443.
Authenticated `/readyz` through host ingress succeeded with CA and hostname
verification. A forced `cmctl renew` advanced the serving Certificate from
revision 1 to 2 and changed its key. HyperShift propagated the Secret and
served the new certificate. The original CA bundle and existing test kubeconfig
continued to verify and authenticate successfully after renewal. No certificate
files or kubeconfigs were regenerated for that check.

The existing `klape-dev/ai-grid-hub` remained Ready on its original profile;
`KUEUE_ADMISSION_ENABLED=false` remained set on the deployed operator.

LWE became Ready at **19:02:06 UTC** and published its own kubeconfig with the
shared-ingress hostname on port 443 and the original cert-manager CA. That
exact published file passed authenticated node listing, `auth whoami`
(`system:admin`), and `/readyz` with TLS verification enabled. The Ready worker
ran on `a100-07` with 16 cores / 128Gi and a 258Gi local LVM root volume.

The test request overlapped controller rollout: request-to-Ready was 10m36s,
including about two minutes before the new controller acquired leadership.
HostedCluster creation to LWE Ready was 8m27s. The API and worker were usable
earlier; monitoring/Prometheus completed last. This run included forced
certificate renewal and did not clear image caches; it is a functional test,
not a provisioning benchmark. LWE deliberately gates credential publication on
full OpenShift installation availability as well as authenticated API access
and Ready workers. The current implementation publishes verified credentials
earlier, with `APIAccessible=True` independently of full readiness.

Deleting the test LWE completed normal provider cleanup. The HostedCluster,
NodePool, worker VM, both backing namespaces, API Route, cert-manager
Certificates/Issuers/Secrets, and the 8Gi etcd and 258Gi worker PVs were all
verified gone. The existing `ai-grid-hub` stayed Ready; no provider or namespace
finalizers were removed manually.

## Early API access validation: 2026-10-29

Tekton PipelineRun `lwe-early-api-build-s7gmj` tested and built source
`cf7ac84d90e7c26189a906722dac1868ba5edc63`. The public controller image is
`quay.io/klape/llm-workload-environment-operator@sha256:5df093dd5a216ed5ab6184a296b4e32836e7d88d836945f4dec2e1dad8f70e26`.
Go race tests, vet, Helm checks and chart CI passed. Tests verify early access
with zero nodes, API failure withdrawal and recovery, full readiness remaining
false until installation and workers are ready, and credential-owner mismatch.

The new controller acquired leadership before this test request was submitted.
Fresh request `lwe-early-api-test/lwe-early-proof` was created at 19:36:44 UTC.
At **19:38:23 UTC**, LWE published its verified shared-ingress kubeconfig and
set **APIAccessible=True while Ready=False**: **1 minute 39 seconds** from the
request, with zero worker nodes registered.

Using that exact published kubeconfig with TLS verification enabled, a client
successfully applied a Namespace and Deployment through the port-443 API Route.
A second node listing still showed no nodes. The Deployment had zero available
replicas and its Pod was Pending, demonstrating that resources can be submitted
before worker capacity becomes available. The existing `ai-grid-hub` retained
full readiness and also received the APIAccessible condition. These observations
are from one shared-host run with existing image caches, not a startup SLA.

Deleting the early-access test completed normal cleanup: its LWE,
HostedCluster, NodePool, both backing namespaces, Route, cert-manager resources
and allocated PVs were verified gone. No provider or namespace finalizers were
removed manually. The existing `ai-grid-hub` remained Ready and APIAccessible.
