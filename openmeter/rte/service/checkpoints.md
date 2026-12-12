# Incremental balance calculations

A usage event can change a customer's live credit without changing a single ledger posting.
A new posting can in turn change the booked balance without rewriting the journal before it.
Both cases call for a fresh answer, but part of the previous calculation can provide the
starting point. Each calculator defines what to save and how to prove that it still applies.

## Which calls can reuse work

The worker enables checkpoints with `rte.incrementalCalculations`. The default is off.
When demand requires a calculation, the service offers the domain calculator the most recent
checkpoints for the same key, newest first, up to the calculation start time. The calculator
may use an older candidate, start from scratch, or compute some inputs again. It always returns
the complete current balance. A clean `EnsureFresh` and a plain `Get` still just reuse stored
state. An explicit `Calculate` always reads the sources. It leaves existing checkpoints
available to the next demand refresh, including when full calculations are replayed for comparison.

The client APIs and `rte.Calculator` contract stay the same. A calculator opts in by
implementing `rte.IncrementalCalculator`. RTE owns candidate selection, retention and the
atomic write. The domain owns the payload, its version and the decision to reuse it.

Invalidations keep their existing job of deciding which keys need work. They cannot establish
which historical inputs are unchanged. A late posting might already be in PostgreSQL while its
notification is still in Kafka, and temporary tracking can miss an event altogether. Verification
therefore uses the same domain sources the full calculation would use. It takes place during the
refresh. A caller reading a previously stored result gets the existing freshness guarantees.

## What a credit checkpoint saves

RTE saves the signed booked amount for each funding source on the requested FBO account
and route. To see whether it can start from an opening, it compares the number of postings
booked through that opening with the count it saved. A backdated write on that route changes
the count. A posting in another currency leaves it alone. When the count through the
current cutoff equals the total on that route, RTE skips the per-source query for
future bookings.

Suppose a source has 100 booked and a future debit of 40. It contributes 60 spendable.
Funding of 20 effective now raises the booked amount to 120. RTE can carry forward the
drawdown of 40 and return 80 spendable while the future posting count is unchanged and the
next booking is still ahead. When the schedule changes or the next booking takes effect,
RTE checks the source again. It can reuse another source's drawdown independently.

The booking counts, movements, future minima and current advance come from one PostgreSQL
read-only snapshot. If the demand worker cannot get a second connection promptly, it runs
the ordinary calculation on its existing connection. Demand inside a caller's transaction
also uses the ordinary calculation so it can see that caller's uncommitted postings. The
customer balance service applies current charges, live usage and pending grants to the
ledger amounts. See [customer credit balance semantics](../../ledger/customerbalance/README.md).

Metered entitlements continue to use the grant engine's snapshots.

## What is persisted

Each credit balance row has an optional JSONB timeline. A checkpoint contains a domain time boundary
and a versioned, calculator-specific payload. Existing rows start cold. RTE keeps up to four
distinct boundaries per key and skips payloads larger than 64 KiB. A newly calculated payload
replaces an earlier one for the same boundary. Ordinary reads skip this column.

An accepted balance write can update its timeline in the same transaction. Stable
hits leave the checkpoint column untouched. If two attempts finish out of order, the earlier
start cannot overwrite the later result or its history. The outbox and client carry the public
balance state. Apply the additive migration before starting checkpoint-capable workers.
Disabling the flag resumes ordinary calculations immediately. Keep the column while any
checkpoint-capable binaries are still deployed.

## How to evaluate it

Compare `rte.calculation.duration` by kind and method. `full` runs the ordinary calculator.
`checkpoint_hit` means RTE reused the booked amounts and drawdowns. `checkpoint_advanced`
means it started from a verified opening and updated booked amounts or a future schedule.
`checkpoint_miss` includes the cost of checking an unusable candidate or building the first checkpoint. Include misses when
assessing overall savings. A clean demand cache hit avoids calculation entirely and appears in
the [demand metrics](../metrics/README.md#instruments).

The [credit timing test](../../../test/rte/README.md#credit-checkpoint-timings) compares a
dirty `EnsureFresh` followed by `Get` for one and 32 funding sources. It reports separate
timings for an unchanged ledger and a new posting before each refresh.
