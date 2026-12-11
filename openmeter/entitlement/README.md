# Entitlements

Entitlements answer whether a customer may use a feature and, when relevant,
return the state behind that decision. They connect product configuration to a
customer's usage attribution, but they do not own raw usage or accounting
entries.

## Domain model

An entitlement belongs to a customer and a feature. At most one entitlement for
the same feature is active for a customer at a given time.

| Type | Meaning |
| --- | --- |
| `boolean` | grants access while active |
| `static` | grants access and carries an immutable JSON configuration |
| `metered` | derives access from metered usage and grant balance |

Entitlement values are time-bound. An entitlement is active from its configured
start, or creation time, until its configured end or deletion. The end is
exclusive. Outside that interval it provides no access.

## Ownership and lifecycle

Entitlements may be created directly or derived from subscriptions.
[Subscription](../subscription/README.md) owns the customer-specific schedule
that materializes and supersedes subscription-managed entitlements.
Entitlement owns their persisted lifecycle and value resolution.

Definitions are historical. Deletion ends an entitlement at a timestamp rather
than erasing it, and overriding supersedes the previous definition rather than
changing its meaning in the past.

An entitlement identifies the customer-feature relationship. Metered value
calculations resolve that customer's usage attribution when querying the
feature's meter.

## Metered entitlements

A metered entitlement connects a feature's meter to grants owned by the
entitlement. Metered usage consumes active grants in priority order. Uncovered
usage becomes overage.

Access is allowed while balance remains. A soft limit continues to allow access
after the balance is exhausted; it does not prevent usage or overage from being
calculated.

Measurement begins at the entitlement's measurement start. Usage before that
time is outside the entitlement calculation.

Metered values inherit [Credit](../credit/README.md)'s one-minute resolution.
They must not be used to express sub-minute access transitions.

## Usage periods and resets

Usage periods partition a metered entitlement's usage over time. The initial
period begins at measurement start and later periods follow the configured
recurrence.

An explicit reset ends the current period and starts a new one. The reset may
retain the original recurrence anchor or establish a new one. Grant rollover
and preserved-overage behavior are part of the credit reset, not separate
entitlement balances.

See [Credit](../credit/README.md) for grant consumption, reset, history, and
snapshot semantics.

## Usage cache

`entitlements.usageCache.enabled` opts metered balance reads into the
[streaming cache](../streaming/cache/README.md). It defaults to `false`;
`minimumCachePeriod` defaults to `4h`: shorter cached event-time prefixes pass
through, excluding the visibility delay from that duration.
`minRefreshInterval` defaults to `24h`, `maxRefreshInterval` to `72h`, and
`visibilityDelay` to `5m`. They must satisfy `0 < visibilityDelay < minRefreshInterval <= maxRefreshInterval`.
The CRC32 of the cache identifier picks a stable interval within those bounds,
shared by all segments of the entitlement. Equal bounds disable jitter.
Freshness is measured from the stored-at cutoff, so the visibility delay
consumes part of the interval. Missing entries build synchronously;
old entries remain usable while a background worker rebuilds them. The defaults
are `refreshWorkers: 16`, `refreshQueueSize: 8192` and `refreshTimeout: 60s`, all
positive. Queue capacity and worker count apply per process. The queue suppresses
duplicate keys, and workers re-read each record before deciding whether to rebuild.

Supported SUM/COUNT usage is cached across all phases of balance and history
reads, including checkpoint calculations. Resets bypass the usage cache entirely
and query source usage after the existing credit snapshot. Grant creation and
voiding invalidate snapshots without querying usage. Shadow reads reuse compatible cache
entries, including old ones, but never create, refresh or enqueue them; missing
entries query the source. Entries use `entitlements/<id>` as the entity
scope; resolved customer attribution is part of the query fingerprint, and the
phase start is part of the key. Unit conversion is applied after reading raw usage.
Enabling this cache assumes writes older than the stored-at cutoff are visible
to the prefix query. The sink timestamps flush batches, so ordinary late events
remain covered by live tails. Violating that assumption can affect access
decisions and persisted balances; see the
[visibility contract](../streaming/cache/README.md#visibility-and-expiry).

## Value events

Notification Rule validators for balance thresholds and usage-period resets
validate their Feature filters through product catalog after the Event Registry
checks the JSON schema. V3 filters contain Feature IDs; validation does not
rewrite configuration. Domain validation requires active Features; schema-only
validation of historical Rule snapshots does not consult current Feature state.
Live Rule validation also decodes the generated configuration type: threshold
numbers outside the `float64` range are rejected before Feature lookups, even
though the released JSON schema accepts them.

Entitlement value reads calculate the value at the requested time. Separately,
the balance worker recalculates values when usage or entitlement state changes
and publishes value events for notifications and downstream consumers.

The balance worker filters recalculations by enabled notification rules and
their feature scopes, matching both feature IDs and historical keys.
Balance-threshold rules select ordinary recalculations and resets. Reset rules
independently select reset operations; they do not require a balance-threshold
rule or select ordinary usage updates. Rule changes take effect after the
worker's rule cache refreshes.

Those event payloads are sometimes called snapshots, but they are not the
durable credit balance snapshots used to resume calculations. Event handlers
are retried, so consumers must process them idempotently.

Crossing a future entitlement or grant activation or expiry time does not by
itself produce a value event. Reads reflect the new state, while event consumers
observe it after another recalculation trigger or a scheduled recalculation.

## Boundaries

- Features and meters define what is measured; entitlement selects the feature,
  customer attribution, and access policy.
- Streaming owns raw usage and meter queries.
- [Credit](../credit/README.md) owns grants, balance calculation, resets,
  history, and balance snapshots for metered entitlements.
- [Subscriptions](../subscription/README.md) may materialize and supersede
  subscription-managed entitlements.
- Notifications consume entitlement value events; those events are not a
  transactional source of balance truth.
- Billing and [Ledger](../ledger/README.md) own monetary and accounting state.
