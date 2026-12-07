# Streaming meter query cache

This package caches raw, ungrouped SUM/COUNT meter usage. Metered entitlements
can opt in for all supported credit phase queries; see
[entitlement configuration](../../entitlement/README.md#usage-cache).
Entitlement caching is disabled by default. Entries are stored in the
`streaming_cache` table.

Callers must explicitly select `CachePolicyEnabled` or `CachePolicyReadOnly`.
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

`CachePolicyReadOnly` runs the same prefix-and-tail calculation for compatible
entries, including old ones, but queries the source when an entry is missing.
It never creates, refreshes or enqueues entries, allowing entitlement shadow
reads to exercise caching without changing production cache state.

The service config requires `0 < VisibilityDelay < MinRefreshInterval <= MaxRefreshInterval`.
Entitlements default to a 24-hour minimum, a 72-hour maximum and a five-minute
visibility delay. Equal refresh bounds disable jitter. Freshness is measured
from `StoredAtCutoff`, so the visibility delay consumes part of the interval.
The former `refreshInterval` configuration key is removed; deployments must
use `minRefreshInterval` and `maxRefreshInterval` instead.
`RefreshWorkers`, `RefreshQueueSize` and `RefreshTimeout` must also be positive.
Entitlement defaults are 16 workers, 8192 waiting jobs and a 60-second timeout.
Worker and queue limits apply per service instance, not across replicas.

## Cached coverage

An entry belongs to a namespace, entity identifier, query fingerprint and fixed
event-time start F. The XXH3-128 fingerprint uses a versioned binary encoding of
the meter definition, customer attribution and query filters. Strings are
length-prefixed, map keys are sorted, and absent optional fields differ from
present empty values. A changing requested end T does not change the fingerprint.
Entitlements use `entitlements/<id>` as the identifier. A phase boundary or reset
that changes F selects a different entry; the old prefix can only serve queries
with the old start and a compatible end. No phase identifier or final-phase
restriction is needed for this separation.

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

Each identifier gets a deterministic interval:
`MinRefreshInterval + (MaxRefreshInterval - MinRefreshInterval) * CRC32(identifier) / MaxUint32`.
The CRC uses the IEEE polynomial and the offset is truncated to nanoseconds.
All segments with the same identifier share the interval, including existing
rows; no metadata backfill or cache-key changes are needed. Both request-time
checks and background rechecks use it. Entries become due when their cutoff
age is strictly greater than this interval. This spreads refreshes between
entitlements, not between segments belonging to the same entitlement. Longer
intervals increase live-tail work and delay repair of visibility omissions.
Refresh remains demand-driven, so the maximum is not a rebuild deadline. A request
with an old compatible entry enqueues a full prefix rebuild and immediately
queries live tails using that old entry. Age alone does not make an entry
unusable. A full queue or a failed rebuild leaves the old prefix available;
a subsequent request can retry. Rebuilds replace the whole prefix, never add a
delta to the old value. This repairs delayed visibility when refresh succeeds;
it does not guarantee that each read equals an uncached query.

Missing entries are built synchronously using the lookup that just missed,
avoiding a second database read before scanning. Concurrent misses build
independently, so a caller can scan unnecessarily if another writer inserts
after its lookup. Conditional writes protect replacement; a losing writer
reloads the winning entry. Background rebuilds still re-read the database and
skip the scan if another writer refreshed the entry while the job was queued.

Failed initial builds back off per key and service instance: 1, 2, 4, 8, 16,
then at most 30 minutes between retries. During backoff, missing entries query
the source directly. Failure history stays in memory and remembers at most 8192
keys, evicting the least recently used when full. A successful build or compatible cache hit clears
that history; a failed initial lookup preserves it without advancing the delay.
Persisted entries are checked first, so another writer's successful
build is usable immediately. Request cancellation and shutdown do not advance
backoff. Concurrent builds already running are not canceled or deduplicated;
each failed build advances the delay.
Backoff limits repeated failures, not concurrent cold scans or work on other
replicas. Eviction can allow an earlier retry. The first failing request still
pays for the build attempt before falling back to the full source query.

Background admission deduplicates queued and running keys within a service
instance so a hot key cannot fill the queue. Every caller queries its own live
tails.

Each query snapshots customer attribution before validation. Its key, prefix,
live tails and queued job use that same attribution. Jobs copy mutable query
inputs so they can outlive the request. Initial builds use the
request context and share its database transaction, avoiding a second connection
while the caller holds one. Background rebuilds use the application context,
independent of request transactions and cancellation. The timeout starts when
the rebuild executes, excluding queue wait, and covers both database operations
and the usage query. Service shutdown stops admission, cancels builds, abandons
waiting jobs and waits for active work before dependencies close.

Cache read failures and failed initial builds fall back to the original meter
query. Errors querying live tails are returned to the caller.

Entitlement balance and history reads use the cache for all supported phases,
including calculations that persist checkpoints. Reset calculations explicitly
bypass the cache: they perform no cache lookups, writes or queue submissions.
This prevents reset transactions from holding uncommitted cache rows that other
builders would wait on. Grant creation and voiding do not query usage; they
invalidate credit snapshots. Resets still start from existing credit snapshots.
If the visibility assumption fails, refreshing raw usage cannot repair an
already-persisted checkpoint or its effects on later resets. This package does
not change credit snapshot creation or invalidation.

## Persistence

Refreshes replace the value, coverage and timestamps atomically using the row
identity and expected version. Losing writers reload the winner or fall back
to the source. The service does not open a transaction around meter
queries. Adapter operations use `entutils.TransactingRepo` to join a caller's
transaction when one is present; otherwise they use the base client. Competing
inserts use `ON CONFLICT DO NOTHING` so losing a refresh does not abort the
caller's transaction. Cache operations execute directly without adding
`BEGIN`/`COMMIT` or savepoints, avoiding those database round trips.

A cache SQL error inside a caller transaction leaves that transaction aborted.
`QueryMeter` may still return usage through its source fallback, but that does
not repair the transaction: subsequent SQL and commit fail, and the caller
must roll back and retry the operation. This is an accepted tradeoff for
avoiding savepoint overhead. Without a caller transaction, a failed cache
statement does not prevent subsequent database operations.

Rows support soft deletion and have a unique active key. Cached prefixes and
addition use `alpacadecimal.Decimal`, with PostgreSQL `numeric` storage.
Results retain decimal precision in `ValueDecimal`; only the legacy `Value`
response field is converted to float64.

## Known limitations

- **Retention and deletion:** cleanup and source-data deletion invalidation are
  not implemented. New phase starts, resets and distinct historical query starts
  can leave unused rows, and deleting an entitlement does not remove its entries.
  A retention policy is needed before broad enablement; an old cutoff alone does
  not establish that an entry is unused. Deleting source events can leave cached
  totals incorrect until a rebuild.
- **Backdated phase boundaries:** if a new grant splits a phase before its cached
  end, the shorter query bypasses caching and does not enqueue a rebuild. A scalar
  total cannot be sliced safely. Repeated reads can therefore scan the full old
  range until the key/range or stored prefix changes. Shortening prefixes is not
  implemented because historical and current queries could repeatedly replace
  each other's entries.
- **Float64 SUM:** when the connector's decimal precision is disabled, converting
  partial aggregates to decimals does not undo float rounding. For example,
  separately aggregated values `9007199254740992`, `1`, and `-9007199254740992`
  combine to `1`, while float addition in that order yields `0`. SUM remains
  cacheable regardless of connector precision by design; exact equality with an
  uncached float SUM is not guaranteed. This also matters for persisted
  entitlement balances. COUNT does not have this SUM rounding issue.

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
Background rebuilds do not increment the query-bypass counter when their
record lookup finds incompatible bounds.

Refresh instruments use the `openmeter.streaming.cache.` prefix:

- `refresh_queue`: submission counts by `outcome` (`queued`, `duplicate`, `full`, `stopped`).
- `refresh_queue_depth`: waiting jobs, excluding active workers.
- `refreshes` and `refresh_duration`: completed rebuild attempts and duration in seconds,
  by `outcome` (`success`, `skipped`, `failed`). Timeouts count as failures.
  Each rebuild attempt records once. Duration
  includes the database lookup and replacement, but excludes queue wait.

Queue failures do not change the result of reads using an existing prefix.
