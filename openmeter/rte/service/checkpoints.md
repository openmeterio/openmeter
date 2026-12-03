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

## Credit balance example

Suppose one source has 100 booked and a future debit of 40. Its drawdown is 40, so it
contributes 60 spendable. Funding of 20 effective now raises the source to 120 booked and
80 spendable. The journal can reuse the same drawdown until the next booking takes effect,
provided no future posting has been added for that source. A backdated entry can invalidate
the booked opening. See [customer credit balances](../../ledger/customerbalance/README.md#reusing-a-journal-opening).

When the journal changes, the ledger still reads booked movements and checks future posting
counts. Reusing a drawdown saves the ordered running-balance calculation for that source.

Metered entitlements use the grant engine’s existing balance snapshots. RTE stores only their latest calculated value.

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
`checkpoint_hit` means the domain reused a verified input. `checkpoint_advanced` identifies
credit calculations that applied new journal movements to a verified opening. `checkpoint_miss` includes the
cost of checking an unusable candidate or building the first checkpoint. Include misses when
assessing overall savings. A clean demand cache hit avoids calculation entirely and appears in
the [demand metrics](../metrics/README.md#instruments).

The [credit timing test](../../../test/rte/README.md#credit-checkpoint-timings) measures a
dirty `EnsureFresh` followed by `Get`. Each cell below is the median of 40 local samples.
The customers had one currency, distinct grant priorities and no usage-based charges.

| Grants | Journal change before each pull | Full | Incremental |
| ---: | --- | ---: | ---: |
| 1 | None | 13.7 ms | 12.9 ms |
| 1 | New funding | 24.4 ms | 26.0 ms |
| 32 | None | 213.6 ms | 22.4 ms |
| 32 | New funding | 537.9 ms | 38.6 ms |

The 32-grant funding case varied widely. Its middle half of samples ranged from 18 to
689 ms for full calculations and 20 to 274 ms with checkpoints. This benchmark measures
the whole refresh. It does not isolate the cost of future drawdown queries.
