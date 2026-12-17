# Periodic Revenue Recognition: charge restructure

Design notes and open questions. The [charges README](README.md) remains the
source for current behavior.

## Goal

Split what a usage-based realization run does today into two records:

- **Realization run** (`RealizationRunBase`): what was sent to the customer on
  an invoice, with its line, payment, and invoice lifecycle state.
- **Recognized revenue** (`RecognizedRevenueBase`): what was rated and booked for a
  period, relative to the previous recognized revenue record.

Agreed rules for the full restructure:

- Every invoicing event creates a recognized revenue record.
- The invoice total equals the total of the recognized revenue records in its
  period. A mismatch is an error. Delta rating produces the records.
- The invoice stores references to every recognized revenue record of its
  service period.
- A recognized revenue record is relative to the previous one.

## Step one

Replace the legacy `Charge` with the split shape without losing data or behavior. Nothing
else changes yet, so `RevenueRecognitions` can temporarily mean something
narrower than the rules above.

Every legacy run splits into one realization run and one recognized revenue
record with the same `ServicePeriodTo`. The run keeps the legacy run's ID. The
points below must be settled for that split to be lossless.

`Charge` is a union tagged by the charge's settlement mode, which never
changes during a charge's life. `CreditThenInvoiceCharge` and
`CreditsOnlyCharge` hold records of their own mode only, so a charge cannot
mix modes. The credit-then-invoice records hold the invoice line, payment,
issuance state, fiat overage credits, and invoiced usage. The credits-only
records hold only the shared fields, and a credits-only realization run is
always a `final_realization`.

Code that does not depend on the mode calls `AsChargeAccessor()` on the union
and reads the `ChargeAccessor` interface. It is a copy of the typed charge, so
it cannot change the union. Code that updates the charge calls
`AsMutableCharge()` instead: `MutableCharge` is the union's own typed charge,
so changes made through it are visible on the union. `AsCharge()` turns either
back into a `Charge`. Its `GetRealizationBases` and
`GetRevenueRecognitionBases` return only the shared fields of the records.
There is no union on the record level. Code that needs the invoice line,
payment, or invoiced usage takes the typed charge, or converts a run it holds
as a `RealizationRunAccessor` with `AsCreditThenInvoice()` after checking the
settlement mode. A bare run base cannot be converted.

### Decided for step one

- **Source of truth.** The realization run owns the totals and detailed
  lines. Its total must equal the sum of the totals of the recognized revenue
  records it includes. Recognized revenue records are snapshots inside a
  realization period, detailed enough to rebuild the run's total or detailed
  lines.
- **Pair link.** A realization run lists the recognized revenue records it
  includes. A recognized revenue record optionally stores the realization run
  it belongs to.
- **Current run.** The charge state tracks only the current realization run,
  which leads to its recognized revenue records.
- **Run ID.** A realization run keeps the `RealizationRunID` type, so
  `CorrectsRunID` on detailed lines and `CurrentRealizationRunID` on the
  charge state stay valid as they are.
- **`StoredAtLT` and `MeteredQuantity`** exist on both the realization run and
  the recognized revenue record. The run's pair is the usage snapshot reported
  to the customer; the record's pair is the snapshot taken when the revenue
  was recognized. The difference to the previous run is the usage since the
  last run, and the difference to the previous record is the usage since the
  last recognition. The invoice line's collection-period end, its metered
  quantity, and the API realization quantity read the run's pair.
- **Pairing.** Charge validation requires every realization run to include
  exactly one recognized revenue record, present on the charge and included by
  no other run, so in step one the two pairs are equal. The run's service
  period must contain the record's period, bounds included. A period starts at
  the end of the record's predecessor, or at the charge's service period
  start. "Exactly one" loosens once a run includes several records.
- **Fiat overage credits** sit on the credit-then-invoice realization run,
  next to `FiatOverageCreditAllocationCompleted`. They are allocated once at
  invoice finalization against the gross fiat amount.
- **Invoice usage** follows the currency it is accrued in. A custom-currency
  charge accrues the fiat overage of its invoice line, which belongs to the
  realization run as `FiatOverageInvoiceUsage`. A fiat charge accrues in the
  charge currency, which belongs to recognized revenue as `InvoiceUsage`. A
  run has at most one of the two. This is reviewed again after the split:
  once recognized revenue is booked in custom currencies too, a
  custom-currency charge will need both.
- **Settlement mode.** The charge carries the mode, not its records. Charge
  validation rejects an intent whose settlement mode differs from the
  charge's variant.

### Open for step one

- **Voided history.** A legacy run is ignored by rating and by the customer
  balance when it is deleted or marked `invalid_due_to_unsupported_credit_note`.
  Recognized revenue has no such state, so a voided run's record would still
  count in the "already billed" set and the credit sums. This stays open until
  credit notes are supported. The planned fix is a state on recognized revenue.
- **`DetailedLinesIncludeCreditAllocations`** exists only on the realization
  run. Delta rating strips credits from already-booked lines, which will be
  the recognized revenue lines. Does the flag move, or exist on both?
- **Mutable window.** A run is created at invoice creation and re-rated in
  place at collection completion. In step one, is the recognized revenue
  record updated in place together with its realization run?
- **Cancel paths.** Line deletion, shrink, extending a mutable final run, and
  credit-only override changes correct the credits and soft-delete the run. In
  step one, is the recognized revenue record soft-deleted with it?
- **Line and invoice IDs** are required on a credit-then-invoice realization
  run, but the run columns are nullable and set to null when the invoice or
  line row is deleted. Can a stored run have lost them? If so, they become
  nullable again.
- **Customer balance** sums `CreditsAllocated` over non-voided runs. It has to
  read recognized revenue records instead.

### Acceptance criteria for step one

- **No data race in the realtime usage expansion.** `expandChargesUsage` in
  `usagebased/service/get.go` rates the charges in parallel and writes the
  realtime usage into the loaded charges in place, through `MutableCharge`.
  It no longer works on a copy per goroutine, so a race is possible if two
  goroutines ever reach the same charge. This must be checked with the race
  detector (`go test -race`), including a request that repeats a charge ID,
  before step one is done.

### Test assertions removed in step one

The tests were moved to the restructured types with mechanical changes only:
no expected value changed. Four assertions were deleted because the field
they read no longer exists on the type under test and nothing else records
the same fact. Each needs a decision before step one is done.

- `test/credits/sanity_test.go`, `createFinalizedUsageBasedCreditOnlyCharge`:
  `s.True(usageBasedCharge.Realizations[0].NoFiatTransactionRequired)`.
  The charge is credit-only, and `NoFiatTransactionRequired` exists only on
  the credit-then-invoice realization run.
- `usagebased/adapter/detailedline_test.go`, `TestRealizationRunImmutableFlag`:
  - `s.False(createdRun.Immutable)`: the fixture charge is credit-only, so the
    created run is a `CreditsOnlyRealizationRun`, which has no `Immutable`.
  - `s.True(updatedRun.Immutable)`: `UpdateRealizationRun` returns a
    `RealizationRunBase`, which has no `Immutable`.
  - `s.True(fetchedRun.Immutable)`: the fetched charge is a
    `CreditsOnlyCharge`, whose runs have no `Immutable`.

  The test still creates, updates and fetches the run, but it no longer checks
  the flag. To check it again the fixture has to be a credit-then-invoice
  charge.

One comparison was kept as written but now covers less:

- `test/credits/credit_then_invoice_refund_test.go`,
  `TestCreditThenInvoiceRefundAfterThreePaidPartials`:
  `s.Equal(collectingCharge.Realizations, reloadedCharge.Realizations)`.
  The runs no longer carry the allocated credits, so the two loads are no
  longer compared on them. Comparing `RevenueRecognitions` as well would
  restore it.

### Open for the full restructure

- **When is a record created, and can it change?** Options: a new delta record
  at each snapshot (append-only), one record that stays mutable until the
  invoice is issued, or one record created only at collection completion.
- **Cancelling a realization run.** Options for the records it included:
  book a reversal record, soft-delete them with it, or keep them for the next
  realization run to include. A shrink needs a reversal for usage past the
  new end in every case.
- **Negative deltas.** Late corrections and volume-tier repricing make a
  record negative. `totals.DeltaTotals` and `ErrChargeTotalIsNegative` reject a
  negative total today, and a credit correction can only point at an allocation
  in the same run.
- **Who allocates credits?** Earlier notes said a recognition run allocates
  nothing and only stores point-in-time data. Recognized revenue carries
  `CreditsAllocated` and `InvoiceUsage`.
- **The equality rule.** The totals must match (see step one). Is the
  realization run total built from its recognized revenue records, or rated
  on its own and compared? Rating on its own fails whenever a late event lands
  between the two snapshots.
- **Currency of the equality rule.** A custom-currency invoice line is in fiat
  while recognized revenue is in the charge currency. Fiat conversion rounds
  per run and keeps no cross-run remainder, so converting per record drifts
  from one invoice-level conversion.
- **Ledger overlap.** If a recognized revenue record accrues usage in the
  ledger, invoice issuance must not accrue the same amount again.
- **Merged detailed lines.** Delta rating keeps `ChildUniqueReferenceID`
  unique within one rating only. An invoice line built from several records
  needs them collapsed or suffixed.
- **Period-preserving rating** reads prior runs' detailed lines and re-queries
  their periods. Its behavior on the new chain is undefined.
- **Discounts and maximum spend** force period-end invoicing today because
  discount reconciliation between runs is unsupported. The same limit applies
  between recognized revenue records.
- **Trigger for credit-only charges.** With no invoicing event, something else
  has to create their records.
