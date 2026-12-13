# Scheduled entitlement recalculations

The scheduler keeps disposable, in-memory work for owned Kafka partition claims.
It implements the Kafka adapter's `PartitionObserver`; callers enqueue a
`ScheduleRecalculationEvent` with the matching claim identity. Construct one
scheduler per balance-worker process and run it with the process context and
execution callback. Supplying the callback at Run lets the subscriber observe
claims without depending on construction of the balance worker.

## Seeds and due times

`events.NewScheduleRecalculationEvent` requires an explicit, nonzero
`RecalculateAt`. The publisher chooses when the calculation is due; the event
constructor preserves that instant in UTC, including past times and subsecond
precision. Daily slot selection belongs to the publisher. The constructor does
not hash the entitlement ID or advance overdue times to tomorrow.

The event uses the same subject/key and balance-worker topic as immediate
recalculation events, with a different event name.

Receiving a seed does not calculate a balance. Enqueue only updates the relevant
partition's priority queue. An overdue seed remains overdue and can execute as
soon as a worker is available; receiving it does not move it to tomorrow.

Pending seeds are coalesced by namespaced entitlement ID, keeping the earliest
due time. While an occurrence is executing, repeats at or before its due time
are ignored. A later seed is retained as the next occurrence and cannot execute
until the running callback returns. Successful execution removes the occurrence;
the scheduler does not automatically schedule tomorrow. A duplicate delivered
after completion may execute again: there is no completed-occurrence store.

Each partition has a configurable `MaxQueueSize` for pending recalculations.
Before inserting into a full queue, evict its latest-due pending entry and remove
it from deduplication. The incoming seed is always admitted, even if it is due
later than the evicted seed. Duplicate seeds only update their existing entry;
they do not trigger eviction. A follow-up retained during execution is subject
to the same limit when it returns to the pending queue. Running and dispatched
calculations are excluded from the limit and cannot be evicted.

The queue warns once per partition claim on its first eviction. A replacement
claim gets a fresh warning allowance. Evicted work relies on subsequent seed
runs for recovery. A single B-tree orders pending entries by due time, namespace and
entitlement ID. It selects the earliest execution and latest eviction without
scanning the queue. Rescheduling removes the old tree entry before changing its
due time; identity breaks ties so equal due times never overwrite other entitlements.

## Execution and ownership

One configurable pool of workers (default 4; must be positive) serves all partition
queues. The dispatcher
waits for worker capacity before removing the earliest available partition head.
Seeds waiting for capacity remain pending and coalescible; dispatched and running
occurrences together cannot exceed the worker count. Concurrent callbacks can
finish out of order. Enqueue never waits for a due time or an execution slot.

The execution callback calculates and publishes the balance once. The scheduler
applies its configured `Timeout` to the full callback, starting when a worker takes
the job; time waiting in the queue does not consume that budget. Timeout cancellation
is cooperative: the callback must return before the worker can take another job.
The scheduler records queue, lateness, duration and outcome metrics around the
callback. Errors and callback panics are logged and counted as failed executions;
panics are logged once at error level with their message and stack trace, without
dumping private error fields. They remain failures even if cancellation or the
calculation deadline occurs at the same time. The scheduler removes the occurrence and continues
with the next job, without retrying. A subsequent seed can try again. Kafka
acknowledgement, DLQ handling, and coordination with ordinary balance-worker
calculations belong to the caller. A callback returning `ErrRecalculationPreempted`
means periodic work yielded to a waiting live event, either before calculation or
by canceling an ongoing calculation. The scheduler records
`outcome=preempted`, removes the occurrence, and continues without a warning or retry.

Claim-context cancellation discards pending schedules and cancels in-flight
callbacks without waiting for Watermill to finish acknowledging its message and
report `ClaimStopped`. Claim IDs
prevent old stop notifications or execution completions from clearing a new
claim's state. The callback context is canceled by either claim loss or process
shutdown; callbacks must honor it. Run waits for callbacks on shutdown, while
claim notifications return without waiting for them. Cancellation cannot undo
side effects or guarantee that an old callback has finished before a replacement
claim begins executing.

Acknowledged seeds are not transferred to a new partition owner. Restarts and
rebalances rely on later seed runs to restore coverage. There is no persistence
or automatic recovery scan in this scheduler.
