# Periodic Revenue Recognition: charge restructure

Design notes and open questions. The [charges README](README.md) remains the
source for current behavior.

## Goal

Split what a usage-based realization run does today into two records:

- **Communicated usage** (`RealizationRun`): what was sent to the customer on
  an invoice, with its line, payment, and invoice lifecycle state.
- **Recognized revenue** (`RecognizedRevenue`): what was rated and booked for a
  period, relative to the previous recognized revenue record.

Agreed rules for the full restructure:

- Every invoicing event creates a recognized revenue record.
- The invoice total equals the total of the recognized revenue records in its
  period. A mismatch is an error. Delta rating produces the records.
- The invoice stores references to every recognized revenue record of its
  service period.
- A recognized revenue record is relative to the previous one.

## Step one

Move `Charge` to the new shape without losing data or behavior. Nothing else
changes yet, so `RevenueRecognitions` can temporarily mean something narrower
than the rules above.

This step is done in code: the usage-based `Charge` holds `Realizations`
(communicated usages) and `RevenueRecognitions`, and every stored run maps to
one of each with the same `ServicePeriodTo`. Behavior is unchanged.

Both records are union types tagged by the charge's settlement mode. The
credit-then-invoice variants hold the invoice line, payment, issuance state,
invoiced usage, and fiat overage credits. The credit-only variants hold only
the shared fields, and a credit-only communicated usage is always a
`final_realization`.

### Decided for step one

- **Source of truth.** The communicated usage owns the totals and detailed
  lines. Its total must equal the sum of the totals of the recognized revenue
  records it includes. Recognized revenue records are snapshots inside a
  realization period, detailed enough to rebuild the communicated usage's
  total or detailed lines.
- **Pair link.** A communicated usage lists the recognized revenue records it
  includes. A recognized revenue record optionally stores the communicated
  usage it belongs to.
- **Current run.** The charge state tracks only the current communicated
  usage, which leads to its recognized revenue records.
- **Settlement mode.** Charge validation rejects a record whose variant differs
  from the charge's settlement mode.

### Open for step one

- **Voided history.** A legacy run is ignored by rating and by the customer
  balance when it is deleted or marked `invalid_due_to_unsupported_credit_note`.
  `RecognizedRevenue` has no such state, so a voided run's record would still
  count in the "already billed" set and the credit sums. This stays open until
  credit notes are supported. The planned fix is a state on recognized revenue.
- **`DetailedLinesIncludeCreditAllocations`** exists only on the communicated
  usage. Delta rating strips credits from already-booked lines, which will be
  the recognized revenue lines. Does the flag move, or exist on both?
- **`StoredAtLT` and `MeteredQuantity`** exist only on recognized revenue. The
  invoice line's collection-period end, its metered quantity, and the API
  realization quantity read them through the pair link. Reading fails when a
  communicated usage has no recognized revenue record, but nothing enforces yet
  that the record ends at the same `ServicePeriodTo`.
- **`InvoiceUsage`** sits on recognized revenue, but it is booked once per
  invoice line at issuance and checked against the line total. Does it stay
  there in step one?
- **Fiat overage credits** sit on recognized revenue while
  `FiatOverageCreditAllocationCompleted` sits on the communicated usage. They
  are allocated once at invoice finalization against the gross fiat amount and
  are excluded from earnings recognition. Should both live on the communicated
  usage?
- **Line and invoice IDs** are nullable on a credit-then-invoice communicated
  usage for now, because the run columns are nullable and set to null when the
  invoice or line row is deleted. Can a stored run have lost them? If not, they
  can become required.
- **`CorrectsRunID`** on detailed lines references a stored run. It is expected
  to become the communicated usage ID.

Answered by the code for step one:

- **Mutable window.** A run is re-rated in place at collection completion. Its
  recognized revenue record is updated together with it, because both live in
  one stored row.
- **Cancel paths.** Line deletion, shrink, extending a mutable final run, and
  credit-only override changes correct the credits and soft-delete the run.
  The recognized revenue record is soft-deleted with it.
- **Customer balance** sums the credits of the recognized revenue records of
  non-voided runs.

### To be double checked

The legacy usage-based charge was replaced by the new shape. These decisions
were made on the way and should be reviewed.

Storage:

- **The database is unchanged.** One run row still holds everything. The
  adapter maps each row to one communicated usage and one recognized revenue
  record. Both share the row's ID and timestamps, so `CommunicatedUsageID`,
  `RecognizedRevenueID`, and the stored `RealizationRunID` are equal today.
- **Legacy-shaped storage types remain.** `RealizationRunRow` (the old
  `RealizationRunBase`) and `StoredRealizationRun` (the old `RealizationRun`)
  describe a stored run. `Records` splits one into the two records and
  `NewStoredRealizationRun` joins them back. Production code uses them only at
  the adapter boundary; tests use them for fixtures and assertions.
- **Storage inputs are still keyed by the row ID**, including credit
  allocations, invoiced usage, and payments.
- **A credit-only stored run that carries a line, invoice, payment, invoiced
  usage, or fiat overage credits is an error** when split. No production path
  writes such a row. The `immutable` and fiat-allocation flags of a
  credit-only row are dropped on read.
- **`NoFiatTransactionRequired` is still written for credit-only rows**, and
  reads back as always true, because credits cover a credit-only run in full.

Records:

- **Line and invoice IDs are pointers** on the credit-then-invoice
  communicated usage, as on the stored row.
- **Totals and detailed lines are mirrored on both records.** The communicated
  usage is the source: rating history reads its lines.
- **A recognized revenue record is voided through its communicated usage.**
  Both are soft-deleted together. A run kept after an unsupported credit note
  is only marked on the communicated usage, so everything that sums credits or
  quantities goes through `RecognizedRevenuesWithoutVoidedBillingHistory`.
- **`GetBase()` returns no error.** An uninitialized record yields zero
  values; `Validate` reports that case.
- **Several recognized revenue records per communicated usage** are read as:
  the latest one holds the cumulative snapshot and receives new credits and
  accruals, and the credits of all of them are summed. Storage cannot hold
  more than one, and writing a row back keeps only that one.
- **Charge validation is light.** `Charge.Validate` checks the
  settlement mode of each record but not the record itself, as before.
- **The customer balance cannot report a broken pair lazily.** Building an
  `Impact` now fails when a run has no recognized revenue.
- **The custom-currency overage handler input carries the recognized
  revenue**, because the correction reverses its invoiced usage. The other
  ledger handler inputs still carry only the communicated usage, so a handler
  that needs credits or quantities has to look them up through the charge.

Paths that are stricter or looser than before, and that no test exercises:

- **Run service inputs validate both records.** A credit-only run that is not
  a `final_realization` is now rejected there. No production path creates one.
- **Applying a stored row adds the run when the charge does not hold it.** The
  old code returned an error in that case. It only differs if the adapter
  returns a row with an unexpected ID.
- **Cancelling a run removes its recognized revenue from the loaded charge**
  together with the run.
- **Resolving a run's records can fail** where reading a field off the legacy
  run could not, with new error messages.
- **An existing smell was kept.** After a failed `MarkInvoiceIssued`, the
  `InvoiceIssued` error still prints an empty run ID.

Tests:

- **Assertions read runs through a join helper**
  (`usagebasedtestutils.StoredRun`), so expected values did not move. The
  helper also checks that every run includes recognized revenue, that the
  records point at each other, and that the totals match.
- **One fixture changed its settlement mode.** The adapter's immutable-flag
  test used a credit-only charge. Only a credit-then-invoice run can be
  immutable now, so that test creates a credit-then-invoice charge.
- **Fixtures without a charge were given a settlement mode.** Bare runs in the
  domain tests, the API conversion test, and the run service tests are split
  as credit-then-invoice, the only mode that can hold their line, invoice, or
  payment data. The reconciler guard test builds its runs directly as
  credit-then-invoice communicated usages, without recognized revenue, because
  the guard never reads it.
- **Some fixtures now put the run on the charge.** The metered-quantity tests
  and the custom-currency line mapper tests used to pass a run the charge did
  not hold. Looking up recognized revenue needs the charge to hold it.
- **One fixture gained run IDs.** The customer balance test for voided history
  built runs without IDs. Each run now has its own ID, so it joins its own
  recognized revenue record. Amounts and the expected result are unchanged.
- **Handler-input assertions read the charge's records.** Tests that assert
  inside a ledger handler callback read the quantity and credits through
  `input.Charge.RecognizedRevenueFor(input.Run)`, because most handler inputs
  carry only the communicated usage.
- **Other adapter fixtures keep `partial_invoice` runs on credit-only
  charges.** They pass because nothing validates those records; the
  credit-only rule would reject them.

### Open for the full restructure

- **When is a record created, and can it change?** Options: a new delta record
  at each snapshot (append-only), one record that stays mutable until the
  invoice is issued, or one record created only at collection completion.
- **Cancelling a communicated usage.** Options for the records it included:
  book a reversal record, soft-delete them with it, or keep them for the next
  communicated usage to include. A shrink needs a reversal for usage past the
  new end in every case.
- **Negative deltas.** Late corrections and volume-tier repricing make a
  record negative. `totals.DeltaTotals` and `ErrChargeTotalIsNegative` reject a
  negative total today, and a credit correction can only point at an allocation
  in the same run.
- **Who allocates credits?** Earlier notes said a recognition run allocates
  nothing and only stores point-in-time data. `RecognizedRevenue` carries
  `CreditsAllocated`, fiat overage credits, and `InvoiceUsage`.
- **The equality rule.** The totals must match (see step one). Is the
  communicated usage total built from its recognized revenue records, or rated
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
