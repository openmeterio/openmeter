# Periodic Revenue Recognition: charge restructure

Design notes and open questions. The [charges README](README.md) remains the
source for current behavior.

## Goal

Split what a usage-based realization run does today into two records:

- **Communicated usage** (`RealizationRunV2`): what was sent to the customer on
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

Move `Charge` to the `ChargeV2` shape without losing data or behavior. Nothing
else changes yet, so `RevenueRecognitions` can temporarily mean something
narrower than the rules above.

Every legacy run splits into one communicated usage and one recognized revenue
record with the same `ServicePeriodTo`. The points below must be settled for
that split to be lossless.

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
  realization quantity read them from the run today. The pair link makes them
  reachable, but nothing enforces yet that every communicated usage has a
  recognized revenue record ending at the same `ServicePeriodTo`.
- **`InvoiceUsage`** sits on recognized revenue, but it is booked once per
  invoice line at issuance and checked against the line total. Does it stay
  there in step one?
- **Fiat overage credits** sit on recognized revenue while
  `FiatOverageCreditAllocationCompleted` sits on the communicated usage. They
  are allocated once at invoice finalization against the gross fiat amount and
  are excluded from earnings recognition. Should both live on the communicated
  usage?
- **Mutable window.** A run is created at invoice creation and re-rated in
  place at collection completion. In step one, is the recognized revenue
  record updated in place together with its communicated usage?
- **Cancel paths.** Line deletion, shrink, extending a mutable final run, and
  credit-only override changes correct the credits and soft-delete the run. In
  step one, is the recognized revenue record soft-deleted with it?
- **Line and invoice IDs** are required on a credit-then-invoice communicated
  usage, but the run columns are nullable and set to null when the invoice or
  line row is deleted. Can a stored run have lost them? If so, they become
  nullable again.
- **`CorrectsRunID`** on detailed lines references a legacy run. It is expected
  to become the communicated usage ID.
- **Customer balance** sums `CreditsAllocated` over non-voided runs. It has to
  read recognized revenue records instead.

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
