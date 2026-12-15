# LWE expiration

Set `spec.duration` to a Go `time.Duration` string such as `5h30m`. If omitted,
the operator uses its configured minimum duration. The default accepted range is
`15m` through `72h`; operator administrators can change the bounds with
`LWE_MIN_DURATION` and `LWE_MAX_DURATION` (or the Helm values
`expiration.minDuration` and `expiration.maxDuration`). Both bounds must be
positive Go duration strings, and the minimum cannot exceed the maximum.

The operator records the absolute deadline in
`status.expirationTimestamp`. The `EXPIRES` column in `kubectl get lwe` shows the
rounded-up remaining duration, refreshed every minute; the absolute deadline
remains available in status. Ordinary reconciliation does not move the deadline.
The deadline is always measured from the LWE's creation time: when
`spec.duration` changes, a valid value reschedules the deadline to creation
plus the new duration, so an update never extends the environment from the
moment of the change. An update shorter than the environment's age produces a
deadline in the past, and the LWE expires on the next review. An invalid
initial duration prevents namespace creation. An invalid duration update
leaves the existing deadline unchanged and sets `ExpirationReady=False`;
correcting the duration reschedules the deadline.

An administrator can exempt an LWE by setting this annotation on the LWE:

```yaml
metadata:
  annotations:
    llm.redhat.com/expiration-exempt: "true"
```

The expiration timestamp remains visible while exempt. Removing the annotation
after that timestamp has passed makes the LWE immediately eligible for
expiration. An LWE already marked expired is terminal; changing its duration or
adding the exemption does not recreate its namespace.

The operator reviews expiration timestamps every minute. At expiration it sets
the `Expired=True` condition, marks `Ready=False`, and deletes the owned backing
namespace.
