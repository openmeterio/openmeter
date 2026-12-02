# Charges

A charge is a durable billing intent plus the lifecycle state and realizations
created while fulfilling it. Charges connect subscription-derived or manually
created commercial intent to credit allocation, invoicing, payment, and ledger
effects.

## Domain model

The three charge types have distinct product behavior:

| type | intent |
| --- | --- |
| flat fee | realize a fixed, possibly prorated amount |
| usage based | meter and rate a service period, possibly through multiple realization runs |
| credit purchase | grant customer credit and track promotional, external, or invoice settlement |

The root `charges.Charge` is a tagged wrapper over concrete charge aggregates.
Each aggregate separates:

- intent: what should happen
- base state: current durable lifecycle and scheduling state
- realizations: persisted child facts such as runs, credit allocations,
  corrections, payments, detailed lines, and ledger transaction references

The shared meta status (`created`, `active`, `final`, `deleted`) is a query
projection. The type-specific detailed status is the lifecycle state.

## Ownership and boundaries

- The root charges service owns cross-type creation, lookup, listing, patch
  dispatch, and customer-scoped advancement.
- Flat-fee, usage-based, and credit-purchase packages own their lifecycle,
  detailed status, persistence, and settlement-specific behavior.
- State machines decide transitions and externally visible lifecycle effects.
  Realization subservices perform rating, allocation, correction, payment, or
  persistence mechanics without inventing transitions.
- Billing owns invoice aggregates, invoice creation, collection, and invoice
  lifecycle. Charge line engines translate charge state into billing lines and
  feed billing events back into the owning charge state machine.
- The v3 charge lookup returns the same flat-fee and usage-based charge view
  as the list. Deleted charges remain readable by ID with their realization
  history so invoice references can still be followed.
- Customer charge feature expansion is best-effort. Missing feature references
  retain their ID or key fallback, and a feature remains expandable when only
  its required meter is unavailable; catalog service failures still abort the
  request.
- [Ledger charge adapters](../../ledger/README.md) translate requested economic
  effects into ledger transactions. They do not decide when a charge advances.
- [Legacy lineage](legacylineage/README.md) is deprecated compatibility for
  legacy lineage credit histories. Lineage reads and writes must stay confined
  to legacy histories.
- [Subscription sync](../worker/subscriptionsync/README.md) reconciles
  subscription-derived source intent, including item currency and subscription
  cost-basis selection. It does not treat API overrides as new subscription
  source state.

`AdvanceCharges` coordinates concrete services; it is not a second
implementation of their state machines.

With `rte.enabled`, root `Create` and `ApplyPatches` report
`CustomerChargesChangedEvent` per affected customer after the outer transaction
commits. Several charges in one batch can affect the same customer's balances.
The event identifies the customer so RTE can refresh every tracked currency and feature
scope, including pending purchases before any ledger posting. The RTE publisher records sends, failures and drops through the replay recorder.
It bypasses the business outbox, so a full queue or a failed send can lose the notification. Direct writes
through concrete charge services or adapters and later payment/invoice lifecycle
transitions do not emit this fact. A later ledger posting may invalidate the balance. For changes with
no source event, callers can bound reuse with a maximum age on freshness requests.
[RTE freshness](../../rte/README.md#how-a-tracked-balance-stays-current)

Subscription-managed charges snapshot the current subscription plan key and
version when created. A scheduled migration advances that reference immediately,
so new charges can use the target version before its pricing takes effect,
including charges created later for earlier service. Existing charges retain
their snapshot across overrides, corrections, and later migrations. Charges
without recorded attribution remain unattributed.

Flat-fee and usage-based creation snapshots tax-code identity in this order:
an explicitly supplied charge tax-code ID, the effective customer billing profile's
default tax code, then the organization invoicing default. Profile lookup failures,
including a missing default profile, abort creation.
Existing charges retain the selected identity when profile or organization defaults
change. Explicit tax behavior remains preserved independently of code selection.
Credit purchases use the organization credit-grant default when no code is supplied.
The charges service only accepts Tax Code IDs. API handlers turn a deprecated
`stripe.code` into a Tax Code ID first, in its own short transaction before the
create, so the create keeps its own transaction boundaries. A create that fails
after the resolution may leave the Tax Code behind; that is harmless, the next
request with the same code reuses it. The API `tax_code.id` reference takes
precedence over deprecated `tax_code_id` and `stripe.code`.

## Intent layers

Flat-fee and usage-based charges have an immutable intent, a mutable base layer,
and an optional mutable override layer.

- The base layer is the source intent. For subscription-managed charges it
  reflects subscription state.
- When present, the override is the effective customer-facing mutable intent.
- Customer-facing lifecycle, rating, invoice, and API behavior reads the
  effective layer.
- A usage-based charge's price, including its spend commitments, and optional
  unit conversion configuration form one mutable rating snapshot. Subscription
  sync persists them together, and a complete override replaces both; a nil
  override unit config explicitly clears conversion rather than inheriting it
  from the base layer.
- Subscription sync, repair, and adapter base persistence read the base layer.
- Routine charge persistence treats subscription references as immutable.
  Flat-fee and usage-based subscription-reference repair use a dedicated
  base-intent update that may replace physical phase and item references while
  preserving the subscription ID. The subscription domain validates the
  resulting namespace-scoped subscription-to-phase-to-item chain. The repair
  also sets the resulting reference on charge-linked gathering and standard
  lines in the same transaction. Repair runs under the charge lock at the
  service boundary and bypasses lifecycle state machines because it changes
  attribution rather than lifecycle state.
- Immutable attribution such as customer, currency, subscription identity,
  feature identity, settlement mode, cost-basis intent, and tax configuration
  cannot silently move into an override.
- Override presence is represented by its dedicated row. Deprecated embedded
  override columns are not active behavior.
- Credit-purchase charges do not use this override model.

Patch source determines the target layer. System reconciliation targets source
state; API edits target an existing override, a manually managed base, or a new
override as appropriate. A state machine rejects a hidden base target while an
override is active. Service-level sync may update that hidden source state, but
does not emit invoice patches, rerate, or mutate customer-facing realizations
for it.

API edits to charge-backed flat-fee invoice lines treat the line price as an
absolute gross amount and disable proration on the selected mutable layer.
Discount-, name-, and period-only edits capture the current gross; later period
edits do not scale it. The subscription-owned base retains its proration
configuration, and clearing the override restores that source behavior. Direct
customer charge overrides retain their explicitly supplied proration settings
until an invoice-line edit captures the displayed gross and disables proration.

Effective deletion and base-intent deletion are therefore different query
concepts. Subscription reconciliation must be able to find a base intent even
when an active override hides it.

### Customer charge override updates

Setting a customer charge override replaces the complete mutable override
snapshot while preserving the immutable base intent. Repeated sets update the
same layer; overrides never stack. Deletion state is not part of this operation
and remains owned by customer charge deletion.

Clearing a customer charge override removes that manual layer and restores the
latest reconciled base intent as effective. The operation is distinct from
charge deletion: it does not create or change an intent deletion marker. If the
restored base is live, lifecycle reconciliation can pass through the transient
`active.clear_override` detailed state, which owns any required reset before
dynamically selecting the restored `created`, `active`, or `final` lifecycle
state. Invoice-backed flat fees use this reset state for every live-base clear.
If the base was already deleted while hidden by a live override, clearing
instead passes through the transient `deleted.clear_override` state. That state
owns the same settlement-specific cleanup as system deletion and then
immediately advances to the usual `deleted` state. Both transient states
complete after their invoice effects are applied and lifecycle advancement
resumes. The base deletion timestamp is preserved, and the system
reconciliation deletion policy applies; clearing does not introduce a new
customer payment adjustment choice.

For invoice-backed flat fees, clearing an override that restores a live base
cancels the current realization line, including when it belongs to an immutable
issued or settled invoice, then detaches that run into audit history and starts
fresh billing work for the restored base. Existing prior runs remain untouched.
Billing may create a credit note for the deleted line; when it cannot, it records
unsupported correction history rather than blocking restoration.

Flat-fee override updates reuse normal rerating and invoice reconciliation.
Credit-only usage-based updates void and rebuild mutable realization history.
Invoice-backed usage-based updates are supported before realization starts;
after that point they are rejected until historical usage rerating and invoice
correction semantics are defined.

### Customer charge deletion payment adjustment

The customer charge API facade requires a payment adjustment when deleting a
flat-fee or usage-based charge. The facade owns this customer-facing choice and
maps it to the more detailed internal deletion policies used by charge state
machines.

`none` requests no compensating adjustment for economic effects already
realized by the charge. It maps to ignoring both credit and invoice refunds:
credit-only realizations are not corrected, and payment authorization,
settlement, payment intents, and external collection state are not refunded or
otherwise adjusted.

Payment adjustment is separate from invoice lifecycle reconciliation. Deleting
a charge still removes its gathering or mutable invoice lines. Immutable
invoice and payment history is preserved; unsupported drift is recorded as an
invoice validation issue.

## Lifecycle and persistence invariants

- Each concrete state machine is the authority for reachable detailed states.
  Every reachable status validates, and every detailed status maps to its short
  meta status.
- A new lifecycle status must represent distinct lifecycle or retry behavior;
  moving data between callbacks is not sufficient justification. Explain what
  must survive reconstructing the state machine and why existing state cannot
  represent it.
- Domain results that belong to persisted charge state must not be transported
  through additional transient state-machine fields, getters, setters, or drain
  operations. Keep intermediate calculations local and publish durable outcomes
  through their owning aggregate. Explicit transition effects, including invoice
  patches, retain their separate ownership contract below.
- Invoice-backed charges remain in an `active.*` state while authorization or
  settlement is pending. `final` means the required payment lifecycle is
  complete, not merely that rating or line creation finished.
- Lifecycle entry points run in database transactions. Flat-fee and usage-based
  advancement and patching also take charge-scoped locks.
- Each concrete charge type resolves its supplied feature references before
  persistence. Usage-based features require a meter; flat-fee features are
  optional and may be meterless. Trusted subscription reconciliation may persist
  a credit-then-invoice usage charge whose dependency is unavailable; the charge
  records a product-catalog validation issue and its gathering line remains gated
  until collection resolves the dependency. Automatic advancement treats that
  persisted issue as a successful blocked state rather than an operation failure;
  the charge remains unchanged and later attempts can resume after repair. A
  usage-based charge created by key persists only the canonical key and snapshots
  its feature ID when it activates. An explicitly supplied feature ID is pinned at
  creation and activation preserves it; when both are supplied, the key must match
  the feature resolved by ID.
- Customer-charge reads resolve the current feature by key when a preactivation
  usage charge has no pinned ID. That ID is an API projection rather than
  persisted state and may change until activation snapshots it.
- Charge state machines do not expose invoice patches through a separate peek
  or drain operation. A caller must choose an invoice-aware
  `*UntilInvoicePatchesOrStable` operation, which stops at the first invoice
  effect boundary and transfers ownership of the returned patches, or a
  no-invoice-patches `*UntilStable` operation.
- The no-invoice-patches operations fail if a transition produces invoice
  patches. This makes forgetting to retrieve and apply invoice effects an
  explicit error instead of silently losing them while advancing lifecycle
  state.
- `UpdateCharge` persists the concrete base row. Expanded realizations are read
  model state and are written through dedicated adapter operations.
- Persisted charge discounts have stable correlation IDs allocated at their
  write boundary. Rerating, invoice projection, and correction reuse those IDs
  so discount child references preserve lineage across realization runs.
- Ledger effects and the realization or payment facts that reference them are
  written under the lifecycle transaction. Retry safety comes from persisted
  lifecycle facts checked before handlers run, not from the
  [ledger](../../ledger/README.md#transaction-invariants).
- Billing dispatches standard-invoice lifecycle callbacks only for live lines.
  Deleted lines remain on the invoice for audit but have no lifecycle effect.
- Invoice issuance retries acknowledge an immutable flat-fee or usage-based
  realization for the same invoice and line without booking another ledger
  transaction. The immutable realization is the durable fact that issuance
  already completed. Credit purchases have no invoice-issuance effect.
- Invoice authorization retries for flat-fee, usage-based, and credit-purchase
  charges acknowledge an existing valid, non-deleted payment only when its
  namespace, invoice, line, and amount match. Authorized and settled payments
  retain their original authorization references without another booking.
  Conflicting or invalid payment facts remain errors.
- Due `credit_only` flat-fee and usage-based charges are persisted before
  post-create auto-advance, so worker retries do not lose the intent. Credit
  purchases follow their own creation and invoice-event lifecycle.

### No ephemeral state on state machines

Ephemeral state on a charge state machine is forbidden. A state machine holds
only the charge and its configured dependencies, so it can be rebuilt from the
persisted charge between any two transitions without losing anything.

A trigger's input is consumed by the transition that receives it. When several
actions need the same input, run them in sequence in that transition's entry
action (`statelessx.WithParameters`) instead of storing the input on the machine
for a later transition; a later `next` trigger after a reload would find it
missing. Invoice patches are the only exception and follow the ownership
contract above.

### Validation issues alongside successful results

Use billing's [validation issue boundary contracts](../README.md#validation-issues-alongside-successful-results)
to distinguish warning transport from operation failure.

Rating issues produced by a successful charge mutation belong to
`Charge.ValidationIssues` for both credit-only and invoice-backed charges.
Extract warning-only issues at the lifecycle action boundary, complete the run
creation or reconciliation, then replace the charge's `billing.rating` component
within the same transaction. An empty replacement clears stale rating issues;
other components remain unchanged. A failed operation must not publish new
issues. Return nil from the successful action: any action error aborts the
transition and rolls back its transaction.

Invoice callbacks forward only the charge's rating issues with the updated
lines. They do not reconstruct warnings from quantities or forward unrelated
charge issues. Billing records its invoice copy through the existing line-engine
validation contract. Later clean charge rating does not remove warnings from an
earlier invoice.

For delta rating at $1/unit without discounts or commitments:

| Operation | Result and issue lifetime |
| --- | --- |
| First cumulative snapshot is `-5` | Rate as zero; persist the charge warning and copy it to the invoice. |
| Later cumulative snapshot is `3` | Reconcile to $3; clear the charge's old rating warning. The earlier invoice keeps its warning; the new invoice has none. |
| A subsequent realization fails | Roll back its changes; do not publish new rating issues. |

The [negative-usage lifecycle tests](../../../test/credits/negative_usage_test.go)
cover successful persistence, recovery, and earlier invoice history. A negative
prior quantity displayed for audit does not itself require a new warning:
warnings describe the inputs actually clamped by the calculation. Legacy billing
directly rates line-period and pre-line-period quantities; reuse its validation
transport pattern without assuming its progressive arithmetic matches charge
delta rating.

Read-only current totals return live warnings in the result with a nil Go error.
Realtime usage expansion replaces the returned charge's `billing.rating` issues
with the live calculation's issues, including an empty result. Other components
remain unchanged. This replacement is not persisted; unexpanded reads show stored
issues. Critical issues and system errors fail the read. Consumers such as live
balance projection need no warning-specific error suppression.

## Settlement semantics

Flat-fee and usage-based charges support two modes:

- `credit_only` realizes against customer credit; live-balance projection treats
  its impact as unbounded and may therefore go negative
- `credit_then_invoice` consumes eligible positive credit and sends the
  remaining overage through billing

Their balance bounds, realizations, invoice behavior, and terminal conditions
are different; they are not interchangeable forms of one amount flow.

Credit purchases use a separate settlement union:

- promotional grants credit without payment
- external grants credit and tracks external authorization and settlement
- invoice settlement is driven by the charge-owned line engine, which feeds
  invoice-created, payment-authorized, and payment-settled billing events into
  the credit-purchase state machine

Payment-backed credit purchases grant credits before entering payment pending,
then record authorization and settlement as separate state-machine transitions.
Invoice settlement requires billing's authorization callback before settlement;
external settlement additionally supports a direct-paid path that records both
facts in order. An invoice-settled credit purchase has one standard invoice
line; duplicate lines for the same charge are rejected before lifecycle events
because the transition and its payment realization are bound to that line.

Billing owns the transaction boundary for invoice-issued, payment-authorized,
and payment-settled line-engine attempts. Charge engines can keep replay
handling for historical partial state, but a newly failed attempt does not
leave a subset of charge or ledger writes committed. A direct-paid attempt
commits authorization and settlement together.

Payment-backed credit purchases also carry a charge-level cost basis. Fiat
credit uses a fixed scalar intent in the charge currency and materializes its
deterministic resolved state at charge creation. Custom-currency credit reuses
the shared manual, pinned, or dynamic cost-basis intent and its durable resolved
state; the shared model remains custom-currency-only. Dynamic intent is
persisted unresolved, then pinned to the rate effective at the purchase's
service-period start by the credit-purchase state machine. Externally settled
purchases resolve immediately before their credit grant. Invoice-settled
purchases enter billing with a provisional zero-value line; when billing creates
the standard invoice, the state machine resolves the cost basis before booking
the credit grant. The line engine then requires that resolution and replaces
the provisional amount with the resolved fiat value.

Fiat credit remains denominated in nominal credit units throughout ledger
authorization and settlement; its cost basis carries the amount paid per unit.
Custom-currency credit instead materializes a fiat-to-custom receivable exchange
before the fiat payment is authorized.

Paid purchases must round to a positive amount in the settlement currency.
Dynamic purchases enforce this after resolving their price, before granting
credits; promotional grants do not enter the payment lifecycle.

Persisted credit purchases read settlement and cost basis only from their
dedicated fields. Fiat purchases persist their scalar rate on the charge row;
custom-currency purchases reference durable shared cost-basis state. Resolution
time and charge creation time are not a validation invariant. The legacy
settlement JSON column is deprecated and ignored.

For legacy collections, purchases load only advance roots with active uncovered
segments eligible for that purchase's feature filters; settled history is excluded in the database.
Finalized charges remain eligible while they have uncovered advances.
The ledger [advance service](../../ledger/advance/README.md#backfill) backfills
eligible advances in original collection order. Each
collection occurrence keeps its place after partial backfill or correction;
charge IDs and replacement segment creation times do not define that order.
For origin-tracked collections, the ledger selects origin buckets directly,
without lineage state. For legacy collections, it returns the amounts actually
booked for each uncovered segment, and lineage persists that same allocation.
The purchase's lifecycle transaction rolls back if a selected segment changed
before persistence. Ledger account locks precede lineage locks.

Credit grant feature filters select spendability: a requested feature includes
grants without feature restrictions. Feature `oeq` matches any requested key
without duplicating shared grants. Matching precedes pagination. These filters do not require an
active or funded grant; lifecycle status remains a separate filter.

Credit grant lists default to newest first (`created_at desc`). Sorting happens
before pagination, with `id` in the same direction breaking ties.

A credit grant, payment authorization, and payment settlement are separate
durable facts. A later state cannot be inferred from the presence of an earlier
one.

## Realization and time semantics

- Usage-based charges with a configured percentage discount or maximum spend
  are invoiced only at period end, even when progressive billing is enabled.
  Discount reconciliation between progressively billed runs is currently
  unsupported.
  Usage discounts and minimum spend do not impose this restriction.
- Shrink and extend patches describe the direction of service coverage through
  `ServicePeriod.To`. Full-service, billing-period, and invoice timing reconcile
  to their target values independently; charge-type lifecycles use the service
  direction when deciding how to preserve or replace realizations.
- A usage-based realization run is a persisted checkpoint. Its nominal service
  period starts at the preceding non-voided run's persisted `ServicePeriodTo`,
  or at the effective intent's service-period start for the first run. The
  persisted `PriorRunID` records which case applies: a null prior identifies the
  first run, while an ID names its predecessor. The run's own `ServicePeriodTo`
  is the exclusive event-time bound; `StoredAtLT` is the exclusive ingestion
  bound. Waiting and correction logic uses persisted run boundaries and
  lineage; only the first run takes its start from the effective intent.
- A run can include late-arriving events whose event time belongs to an earlier
  nominal period. Its service period therefore describes the nominal checkpoint
  covered by the run, not strict provenance for every event included in its
  metered quantity.
- The `real_time_usage` expand queries the meter for active usage-based charges
  and created usage-based charges whose effective service period contains the
  read time (inclusive start, exclusive end). Charges with an effective intent
  deletion marker are skipped. An outstanding realization exposes `usage` only
  when a live read is available. A value of `"0"` means the read has no unbooked
  usage.
- A usage-based run's metered quantity is cumulative from charge start to the run
  boundary and preserves the raw meter snapshot, even when negative. A billing
  standard line retains the signed line-period difference and preceding snapshot
  as metered values. Its billable quantity instead uses the difference between
  nonnegative cumulative snapshots, matching rating's reconciliation: a first
  snapshot of `-5` rates to zero and a later snapshot of `3` rates to `3`.
  The later line exposes raw interval `8` and raw prior `-5`, with billable
  quantity `3` and billable prior `0` before unit conversion and discounts.
  Translation reads the referenced run's persisted quantity, or zero for the
  first run. Monetary totals come from rated detailed lines; a projection
  mismatch alone does not demonstrate an incorrect charge amount. Clamping
  cumulative snapshots does not clamp their signed difference: `8` followed by
  `5` produces `-3` at this mapping boundary. Whether a negative-total run can
  proceed is a separate realization constraint.
- An invoice-backed usage-based charge with a current realization run excludes
  its gathering lines from assignment to another invoice. The charge records a
  critical validation issue identifying the current invoice and line; repeated
  collection attempts remain idempotent. The issue is removed when lifecycle
  progress releases the current run, and a later collection retry can create
  the next realization normally.
- Before an invoice-backed usage charge is assigned to a new invoice, its line
  engine verifies the charge's pinned feature or unresolved feature key and
  required meter. Missing dependencies keep its lines in gathering and are
  recorded as charge validation issues. A later collection attempt clears only
  those dependency issues after repair and proceeds through the normal rated-run
  lifecycle.
- Corrections reconcile against persisted allocations in the same realization
  run and monetary domain, preserving lineage to the facts previously billed
  or posted.
- Settlement-fiat overage allocation is a one-shot invoice-finalization effect
  for custom-currency `credit_then_invoice` usage-based and flat-fee runs.
  Native-fiat `credit_then_invoice` performs only its normal charge-currency
  credit pass; it does not consume credits again against invoice overage. A
  persisted completion marker distinguishes pending allocation from a
  successful zero-allocation result, so retries do not repeat allocation.
- Invoice line finalization makes flat-fee and usage-based lines authoritative
  before billing synchronizes the external invoice. Custom-currency runs also
  prepare their reversible gross overage and allocate settlement-fiat credits
  at this boundary because those effects determine the final line. Any line
  change is emitted as an explicit invoice update patch; no patch means the
  existing line remains authoritative. Regular-fiat invoice usage is accrued
  only after external issuance succeeds. The invoice-issued callback books that
  non-reversible effect and marks the run immutable; custom-currency runs use it
  to validate and seal their already-prepared accounting history.
- Amount discounts on persisted detailed lines are signed realization facts.
  Their rounded amounts and rounding adjustments reconcile to the line's
  `DiscountsTotal`; correction lines can therefore carry negative discount
  values that reverse an earlier realization. Historical lines may not have a
  detailed discount breakdown; `DiscountsTotal` remains authoritative.
- Charge and billing detailed lines intentionally share only the standard line
  base. Charge discounts are immutable realization snapshots, while billing
  discounts are managed resources with their own identity and lifecycle, so
  the complete detailed-line model cannot be shared.
- Charge lifecycle timestamps are normalized to streaming aggregation
  precision before duration-sensitive calculations and persistence. Deletion
  timestamps retain their supplied instant.
- Charge-owned monetary inputs and totals are normalized with the charge
  currency. A positive source amount can round to zero after fiat conversion;
  that result requires explicit lifecycle handling.

The usage-based rating algorithms have narrower contracts in
[`delta`](usagebased/service/rating/delta/README.md),
[`periodpreserving`](usagebased/service/rating/periodpreserving/README.md), and
[`subtract`](usagebased/service/rating/subtract/README.md).

The planned split of realization runs into communicated usage and recognized
revenue, with its open questions, is tracked in
[Periodic Revenue Recognition](periodic-revenue-recognition.md).

## Currency identity

`currencies.Currency` identity is the fiat code for fiat currencies and the
namespace plus managed currency ID for custom currencies. A display code is not
globally sufficient identity: distinct managed currencies may reuse one.
Credit-grant reads expose that managed ID.

Creating a flat fee, usage-based charge, or credit purchase with a dynamic cost
basis requires a rate for its custom currency and settlement fiat at the
normalized service-period start. Creation checks coverage. The charge selects
and persists its rate when its state machine first needs it.

Within the charges domain, custom-currency `credit_then_invoice`:

- allocates and realizes in the custom currency first
- resolves and persists the applicable cost basis
- converts only the post-allocation overage to fiat
- records the converted overage as the gross invoice-line amount, applies
  eligible settlement-fiat credits, and leaves only the net total collectible
- rounds each realization's conversion independently with the fiat currency
- retains the managed currency as charge identity rather than replacing it
  with the settlement fiat currency or display code

Gathering-invoice live previews omit custom-currency flat-fee and usage-based
lines. Their gathering lines are scheduling placeholders, and neither a
cost-basis rate nor gross usage determines the invoiceable fiat overage before
credit allocation. Credit-purchase previews use the persisted cost-basis
snapshot when it exists and may resolve an unresolved dynamic rate effective at
the purchase's service-period start only in the preview projection. Listing
does not persist that resolution, advance the charge, or create realizations.

Charge-currency and settlement-fiat allocations are separate realization and
lineage domains. Rating and mutable rerating reconcile charge-currency facts;
invoice finalization first persists the gross converted overage, then allocates
settlement-fiat credits once against it. This preparation remains reversible
until the invoice-issued callback marks its run immutable after successful
external synchronization. Deleting a charge corrects settlement-fiat
allocations, the gross overage, and charge-currency allocations while the run
is still reversible. Successful correction deletes the transient accrued-usage
preparation and resets its allocation-completion marker, leaving the realization
run clean for rerating or preparation retry. The immutable ledger retains the
original transaction and its correction; an immutable issued run remains durable
billing history.

A line-finalization failure remains retry-only. If synchronization with the
invoicing app fails after preparation, invoice deletion enters the same charge
deletion path. Cleanup and its ledger effects share the billing transaction.
Failed cleanup rolls back and leaves preparation attached for retry from
`delete.failed`. Committed cleanup removes the preparation and sets run
`DeletedAt`, so later invoice-delete sync retries do not dispatch it again.

The converted post-allocation overage and the required fiat transaction are
separate settlement facts. A zero converted overage controls line omission and
invoice bypass. A zero required transaction controls payment handling and does
not by itself remove an otherwise billable line from the invoice.

Credit allocation and correction stay in the custom currency end to end;
[`credit_only`](#settlement-semantics) never leaves it. For an uncovered
`credit_then_invoice` overage, the ledger uses credit-purchase-equivalent legs:
it issues the uncovered custom amount, immediately consumes it through the same
charge, and converts the resulting custom receivable into the authoritative
rounded fiat receivable in one atomic transaction group. The booking reuses the
persisted cost basis and keeps the native amount and fiat provenance on the
accrued route. It leaves neither spendable custom balance nor an open custom
receivable. Its temporary issuance and consumption are internal accounting
movements and are excluded from the customer-facing
[credit transaction view](../../ledger/customerbalance/README.md#transaction-listing).

Settlement-fiat credits then cover part of that gross fiat receivable using the
[collector's custom-currency CTI coverage rules](../../ledger/collector/README.md#custom-currency-cti-receivable-coverage).
The invoice records the gross converted amount, credit coverage, and net amount
due. Receivable-coverage origins preserve the selected credit sources for
correction but are excluded from earnings recognition because they represent no
accrued value. Authorization and settlement move only the remaining receivable,
using the invoice currency and the charge's persisted cost-basis route.

Conversion and fiat rounding happen independently for each realization run.
Charges persist no cross-run FX remainder, so later runs cannot carry or absorb
an earlier run's rounding difference. Correction reverses the complete original
conversion rather than partially recomputing it.

Origin-tracked and legacy lineage credit realizations identify managed currencies
by namespace-scoped currency ID in addition to code. Advance, backfill, and
recognition therefore remain isolated when managed currencies reuse a code.
`AdvanceCharges` recognizes credit-backed value in the charge's native currency
only when accrued entries have distinct source-credit and spend-charge
provenance. Accrued value without that provenance - including the same-charge
custom overage and an unbackfilled advance - remains deferred.

If converting an uncovered custom-currency overage rounds to zero fiat, the
charge layer omits the empty line during preview and collection. The ledger and
payment lifecycle are bypassed because there is no fiat receivable to settle.
