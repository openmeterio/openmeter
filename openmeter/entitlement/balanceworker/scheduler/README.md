# Scheduled entitlement recalculations

The scheduler keeps disposable, in-memory work for owned Kafka partition claims.
It implements the Kafka adapter's `PartitionObserver`; callers enqueue a
`ScheduleRecalculationEvent` with the matching claim identity. Construct one
scheduler per balance-worker process and run it with the process context.

## Seeds and due times

`events.NewScheduleRecalculationEvent` assigns an entitlement a fixed second of
the UTC day using `CRC32/IEEE(entitlement ID) % 86400`. A slot earlier than the
seed time advances to the following day; an exact match is due immediately.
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

## Execution and ownership

One configurable pool of 1–4 workers serves all partition queues. The dispatcher
selects the earliest available partition head; concurrent callbacks can finish
out of order. Enqueue never waits for a due time or an execution slot.

The execution callback owns balance calculation, publication, timeouts and
bounded retries. If it returns an error, the scheduler logs the failure and
removes that occurrence so it cannot block other work or create a retry loop.
A subsequent seed can try again. Kafka acknowledgement, DLQ handling, and
coordination with ordinary balance-worker calculations belong to the caller.

Claim loss discards pending schedules and cancels in-flight callbacks. Claim IDs
prevent old stop notifications or execution completions from clearing a new
claim's state. The callback context is canceled by either claim loss or process
shutdown; callbacks must honor it. Run waits for callbacks on shutdown, while
claim notifications return without waiting for them. Cancellation cannot undo
side effects or guarantee that an old callback has finished before a replacement
claim begins executing.

Acknowledged seeds are not transferred to a new partition owner. Restarts and
rebalances rely on later seed runs to restore coverage. There is no persistence
or automatic recovery scan in this scheduler.
