# Balance worker

Live events and scheduled recalculations use the same notification-rule and
high-watermark filters, value calculation, and snapshot publication. Scheduling
seeds only add disposable work to the owning Kafka partition's queue; they do
not wait for the calculation. See the [scheduler contract](scheduler/README.md)
for explicit due times, coalescing, and partition-loss behavior.

## Scheduled execution

`balanceWorker.scheduledRecalculation.workers` selects a process-wide pool of
workers (default 4; must be positive), independent of the number of Kafka partitions.
`balanceWorker.scheduledRecalculation.maxQueueSize` limits pending work per
partition (default 2,000,000; must be positive). Full queues evict the latest-due
pending entry before insertion and warn once per claim; see the
[scheduler contract](scheduler/README.md) for eviction and deduplication behavior.
`balanceWorker.scheduledRecalculation.timeout` sets the cancellation deadline for
each calculation, including lock waits (default 120s; must be positive). Claim loss,
process shutdown and live preemption can cancel it sooner. In-flight queries and
publication must return before the calculation releases its lease; the deadline
does not force them to stop. Scheduled calculations run once, without Watermill middleware
or the Kafka consumer's timeout and retry settings. Errors and recovered callback
panics are logged and counted as failures; the occurrence is removed without a
retry or Kafka DLQ delivery. A later seed can try again. A callback panic does not
stop the scheduler worker from processing other entitlements.

A scheduled run captures execution time after acquiring its calculation lease.
It uses that same instant for the high-watermark check, balance query and
published snapshot. `RecalculateAt` controls queue ordering and lateness; it is
not the watermark cutoff or a request for a historical balance. For example, a
run due at 10:00 that executes at 10:30 is not suppressed by a 10:05 watermark,
including after an intervening reset. Ordinary past watermarks therefore do
not suppress scheduled runs. The shared filter still skips work for deleted
entries or sufficiently future watermarks. Grant creation/voiding and entitlement
deletion use the time the worker receives the committed system event as their
watermark cutoff. Their resource timestamps can predate commit, so an earlier
balance read may have missed the mutation despite having a newer watermark.
The transactional system-event outbox guarantees delivery after commit. Other
live triggers retain their event time. Reset events still bypass the ordinary
high-watermark check and calculate at the current usage period's start.

Receipt timestamps retain the high-watermark filter's existing cross-worker
clock-skew assumption. Redelivery of an already translated recalculation keeps
its cutoff and can be filtered; redelivery of the original lifecycle event gets
a new cutoff and may calculate again. Recalculation events queued before this
translation change retain their original timestamps.

Within one process, calculations for the same namespaced entitlement are
serialized from filtering through snapshot publication and watermark recording.
The calculation timestamp is captured after acquiring that lock. A periodic seed
skips immediately when the same entitlement already has a current-state calculation
running after passing the notification, high-watermark, and activation checks. If that
calculation has already been canceled, the seed waits for cleanup and may
calculate instead. It still waits for an ongoing reset, because a period-start
snapshot cannot replace a current balance. Live events and resets cancel an ongoing periodic
calculation, then wait for its query or publication to return and release the lock.
Waiting live events take priority over new periodic seeds. Live work never cancels
other live work, including resets. Cancellation happens before notification and
watermark filtering, so even a live event that is later filtered out can interrupt
periodic work. Cancellation is cooperative; a connector that ignores it can still
consume the live event's timeout budget. An already-started publication cannot be
retracted.

Snapshot publication stores the event in the PostgreSQL system-event outbox using
the calculation context. Kafka delivery happens asynchronously after commit and
does not hold the entitlement lease. Live preemption cancels a blocked outbox
insert; it cannot retract an enqueue that already committed.

Periodic recalculation is best effort: an ongoing calculation can replace a
periodic seed even when its calculation timestamp precedes the seed's due time.
For example, a seed due at 10:00 can skip behind a calculation started at 09:59;
that snapshot will not reflect a grant expiring at 10:00. A later live event or
seed must refresh it. The due time does not guarantee a snapshot calculated at
or after that instant.

A skipped periodic seed stays discarded even if the running calculation fails;
recovery relies on later seed runs. Failed publication leaves the high-watermark
unchanged so live retries remain eligible. Active calculations are stored in a small slice
protected by a single mutex and found by a sequential scan. This is fast because
only a few balance-worker calculations run concurrently. Entries are removed
when calculations and their waiting callers finish; unrelated entitlements
proceed independently.

This coordination is local, not a distributed lock or fencing protocol. A
rebalance cancels old scheduled work but cannot retract an already-published
snapshot or prevent a connector that ignores cancellation from finishing a
remote operation. Queue contents are not transferred between owners. Deployment
must tolerate lost seeds until the next periodic seed run; successful occurrences
do not automatically reschedule themselves.

## Metrics

Worker observations of `balance_worker.entitlement_recalculation_time_ms` have
`source=live` or `source=periodic_recalculation`, alongside `entitlement_type`.
Use the histogram count grouped by source to compare successful value calculations,
and its buckets to compare calculation latency. Filtered work and failed value
calculations do not add observations; publication can still fail after recording.
Direct CLI/analyzer recalculations retain their existing series without `source`.

The scheduler owns the `balance_worker.scheduled` instruments and their collection
lifecycle. The worker reports busy skips. These instruments report accepted
`seeds` (including coalesced duplicates) and completed `executions` by
`outcome` (`success`, `error`, `timeout`, `canceled`, `preempted`). Success includes
work skipped by the existing filters or because the entitlement is already being
calculated.
`busy_skips` counts the latter. `preempted` counts periodic calculations canceled
for live work and periodic seeds discarded to give waiting live events priority;
these do not log a warning or retry. Genuine query/publication errors and panics
remain failures even if live work requests cancellation at the same time.
`duration` includes lock waits;
`lateness` measures execution start minus due time. Both histograms use seconds.

`pending` and `executing` gauges are broken down by topic and partition.
Dispatched and running work together cannot exceed the worker count. Revoked
partitions disappear from the gauges. Entitlement IDs are not metric labels.
