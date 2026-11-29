# LWE expiration

Automatic lifetime expiration is enabled by default. Administrators can set
`LWE_EXPIRATION_ENABLED=false` (Helm: `expiration.enabled: false`) for deployments
that reclaim idle workloads instead of imposing a maximum environment lifetime.
This disables the expiration monitor and ignores `spec.duration`. Reconciliation
clears deadlines on non-expired LWEs and reports `ExpirationReady=True` with
reason `Disabled`. Already-expired environments remain terminal and finish cleanup;
explicit deletion always cleans up normally. Users cannot change this installation
setting through an LWE. Disabling expiration does not install an idle controller.

Re-enabling expiration schedules a new deadline on environments whose deadline
was cleared. Before re-enabling, verify all non-expired LWEs have reconciled with
reason `Disabled`; otherwise any retained deadline is still applicable. Roll out
the setting consistently to all manager replicas to avoid mixed policy during
leader transitions.

The enable/disable switch requires a manager image built from source containing
this feature. The currently pinned published image is not rebuilt automatically
by changing Helm values; replace its digest with the tested build before rollout.

Set `spec.duration` to a Go `time.Duration` string such as `5h30m`. If omitted,
the operator uses its configured minimum duration. The default accepted range is
`15m` through `72h`; operator administrators can change the bounds with
`LWE_MIN_DURATION` and `LWE_MAX_DURATION` (or the Helm values
`expiration.minDuration` and `expiration.maxDuration`). Both bounds must be
positive Go duration strings, and the minimum cannot exceed the maximum.

The operator records the absolute deadline in
`status.expirationTimestamp`. The `EXPIRES` column in `kubectl get lwe` shows the
rounded-up remaining duration, refreshed every minute; the absolute deadline
remains available in status. Ordinary reconciliation does not move the deadline. When
`spec.duration` changes, a valid value schedules a new deadline from the time of
the update. An invalid initial duration prevents namespace creation. An invalid
duration update leaves the existing deadline unchanged and sets
`ExpirationReady=False`; correcting the duration schedules a new deadline.

An LWE can be exempted by setting this annotation on the LWE:

```yaml
metadata:
  annotations:
    llm.redhat.com/expiration-exempt: "true"
```

The operator does not authenticate who sets this annotation. The supplied
requester role permits creating and updating LWEs, including their annotations.
Install admission policy restricting exemptions to administrators before offering
self-service access. RBAC alone cannot restrict individual fields of an LWE.
Duration edits also reset the deadline, so the maximum accepted duration is not
a maximum total lifetime. Restrict renewals separately if a hard lifetime is
required. Protect the cleanup finalizer from requester removal as well.

The expiration timestamp remains visible while exempt. Removing the annotation
after that timestamp has passed makes the LWE immediately eligible for
expiration. An LWE already marked expired is terminal; changing its duration or
adding the exemption does not recreate its namespace.

The operator reviews expiration timestamps every minute. At expiration it sets
the `Expired=True` condition, marks `Ready=False`, clears `status.kubeconfig`, and
sets `APIAccessible=False` when that condition is present. Reconciliation then
uses the same ordered cleanup as explicit deletion: remove the Argo CD
registration and legacy credential Secret, finish provider cleanup, remove the
vCluster ClusterRoleBinding, and delete the owned backing namespace. Cleanup
retries across errors and restarts. The expired LWE remains as a terminal record.

Clearing status does not revoke kubeconfig copies already downloaded; access
revocation depends on backing-resource cleanup. Finalizers and API failures can
delay cleanup, so the one-minute review interval is not a guaranteed GPU-release
deadline. Alert on overdue environments whose resources remain.

The clock starts when the operator first accepts the duration, before environment
provisioning or GPU admission. This is an environment wall-clock lifetime, not
admitted GPU execution time or an idle timeout. Namespace deletion also removes
namespaced workloads and PVCs; persistent data retention depends on the storage
reclaim policy. Arrange checkpoint/output storage before enabling automatic expiry.
