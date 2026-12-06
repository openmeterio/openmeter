# Streaming meter query cache

This package caches raw, ungrouped SUM/COUNT meter usage. Metered entitlements
can opt in for all supported credit phase queries; see
[entitlement configuration](../../entitlement/README.md#usage-cache).
Entries are stored in the `streaming_cache` table.

Callers must explicitly select `EnabledCachePolicy` or `ReadOnlyCachePolicy`.
The default policy and unsupported query shapes pass through to the streaming connector. Queries with
windows, grouping, progress tracking, stored-at filters, missing bounds or
non-second-aligned bounds are not cached. Unit conversion remains the caller's
responsibility, after querying raw usage.

`MinimumCachePeriod` requires positive event-time coverage and defaults to `4h`
for entitlements. Eligibility uses `min(To, now - VisibilityDelay) - From`, with
the cutoff truncated to seconds. A shorter prefix passes through before cache
lookup or queue submission; equality qualifies. Future query ends cannot extend
this coverage. Existing prefixes shorter than the configured minimum also pass
through until their regular refresh grows them.

`ReadOnlyCachePolicy` runs the same prefix-and-tail calculation for compatible
entries, including old ones, but queries the source when an entry is missing.
It never creates, refreshes or enqueues entries, allowing entitlement shadow
reads to exercise caching without changing production cache state.

The service config requires positive `RefreshInterval` and `VisibilityDelay`
durations, with `VisibilityDelay < RefreshInterval`. Freshness is measured
from `StoredAtCutoff`, so the visibility delay consumes part of that interval.
`RefreshWorkers`, `RefreshQueueSize` and `RefreshTimeout` must also be positive.
Entitlement defaults are 16 workers, 8192 waiting jobs and a 60-second timeout.
Worker and queue limits apply per service instance, not across replicas.

## Cached coverage

An entry belongs to a namespace, entity identifier, query fingerprint and fixed
event-time start F. The XXH3-128 fingerprint uses a versioned binary encoding of
the meter definition, customer attribution and query filters. Strings are
length-prefixed, map keys are sorted, and absent optional fields differ from
present empty values. A changing requested end T does not change the fingerprint.

The entry contains usage C for event time `[F, B)` and `stored_at < W`.
`cached_event_time_to` is the exclusive event-time end B of that prefix. W is the
refresh start minus the configured `VisibilityDelay`, aligned to seconds. B is
the earlier of T and W. Both remain fixed until the
entry is replaced.

For T >= B, the result is the sum of three disjoint regions:

| Source | Event time | Stored at |
| --- | --- | --- |
| Cached C | `[F, B)` | `< W` |
| Live query | `[F, B)` | `>= W` |
| Live query | `[B, T)` | unrestricted |

The last region includes already-stored events that were outside an earlier
request's end. Requests ending before B bypass the cache. Zero usage is cached
as a scalar zero, rather than treated as a miss.

When both live regions are needed, their queries run concurrently. A failure
cancels the sibling query and returns the error without a partial result.

## Visibility and expiry

The sink assigns stored-at timestamps when dequeuing a flush batch, before
writing to ClickHouse. Ordinary late or replayed events therefore receive recent
stored-at timestamps and are included by the live tails. Enabling entitlement
caching assumes writes with `stored_at < W` are already visible to the prefix
query. The configured visibility delay must cover the interval from that
timestamp assignment to query visibility; it is not a committed-data watermark.

Entries become due for refresh at `StoredAtCutoff + RefreshInterval`. A request
with an old compatible entry enqueues a full prefix rebuild and immediately
queries live tails using that old entry. Age alone does not make an entry
unusable. A full queue or a failed rebuild leaves the old prefix available;
a subsequent request can retry. Rebuilds replace the whole prefix, never add a
delta to the old value. This repairs delayed visibility when refresh succeeds;
it does not guarantee that each read equals an uncached query.

Missing entries are built synchronously. Concurrent misses build independently;
each build re-reads the database record and skips the scan if another writer has
already refreshed it. Version checks protect replacement when scans overlap.
Background admission deduplicates queued and running keys within a service
instance so a hot key cannot fill the queue. Every caller queries its own live
tails.

Jobs copy query inputs and resolved customer attribution. Initial builds use the
request context and share its database transaction, avoiding a second connection
while the caller holds one. Background rebuilds use the application context,
independent of request transactions and cancellation. The timeout starts when
the rebuild executes, excluding queue wait, and covers both database operations
and the usage query. Service shutdown stops admission, cancels builds, abandons
waiting jobs and waits for active work before dependencies close.

Cache read failures and failed initial builds fall back to the original meter
query. Errors querying live tails are returned to the caller.

Entitlement integration uses the cache for all supported phases, including
calculations that persist credit checkpoints or reset balances. If an old
stored-at write becomes visible only after the prefix scan, the visibility
assumption is violated: a cache refresh repairs raw usage but cannot repair an
already-persisted balance. This package does not change credit snapshot creation
or invalidation.

## Persistence

Refreshes replace the value, coverage and timestamps atomically using the row
identity and expected version. Losing writers reload the winner or fall back
to the source. The service does not open a transaction around meter
queries. Adapter operations use `entutils.TransactingRepo` to join a caller's
transaction when one is present; otherwise they use the base client. Competing
inserts use `ON CONFLICT DO NOTHING` so losing a refresh does not abort the
caller's transaction. The service wraps each cache database operation in
`transaction.Run`, so a database error rolls back its savepoint before a
fallback query runs. ClickHouse queries remain outside those scopes.

Rows support soft deletion and have a unique active key. Cleanup and source
data deletion invalidation are not wired yet. Meter queries, cached prefixes
and addition use `alpacadecimal.Decimal`, with PostgreSQL `numeric` storage.
Results retain decimal precision in `ValueDecimal`; only the legacy `Value`
response field is converted to float64.

## Metrics

The service requires an OpenTelemetry meter. The `metrics` package records
`openmeter.streaming.cache.uncacheable_queries` with a single `reason` label:
`policy_disabled`, `unsupported_aggregation`, `missing_bounds`, `zero_from`,
`unaligned_bounds`, `group_by`, `windowed`, `stored_at_filter`, or
`progress_tracking`, `historical_range`, `future_stored_at_cutoff`, or
`minimum_cache_period`.

Each query that bypasses caching because of an eligibility check, an earlier
requested end, or a future stored-at cutoff increments only its first matching
reason. Input validation errors, cache misses and ordinary expiry do not
increment this counter. Customer, namespace and query identifiers
are not metric labels.

Refresh instruments use the `openmeter.streaming.cache.` prefix:

- `refresh_queue`: submission counts by `outcome` (`queued`, `duplicate`, `full`, `stopped`).
- `refresh_queue_depth`: waiting jobs, excluding active workers.
- `refreshes` and `refresh_duration`: completed rebuild attempts and duration in seconds,
  by `outcome` (`success`, `skipped`, `failed`). Timeouts count as failures.
  Each rebuild attempt records once. Duration
  includes the database lookup and replacement, but excludes queue wait.

Queue failures do not change the result of reads using an existing prefix.
