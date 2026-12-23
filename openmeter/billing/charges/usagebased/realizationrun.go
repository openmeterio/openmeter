package usagebased

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/creditrealization"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/invoicedusage"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/payment"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	billingrating "github.com/openmeterio/openmeter/openmeter/billing/rating"
	"github.com/openmeterio/openmeter/pkg/models"
)

type RealizationRunType string

const (
	RealizationRunTypeFinalRealization                  RealizationRunType = "final_realization"
	RealizationRunTypePartialInvoice                    RealizationRunType = "partial_invoice"
	RealizationRunTypeInvalidDueToUnsupportedCreditNote RealizationRunType = "invalid_due_to_unsupported_credit_note"
)

func (t RealizationRunType) Values() []string {
	return []string{
		string(RealizationRunTypeFinalRealization),
		string(RealizationRunTypePartialInvoice),
		string(RealizationRunTypeInvalidDueToUnsupportedCreditNote),
	}
}

func (t RealizationRunType) Validate() error {
	if !slices.Contains(t.Values(), string(t)) {
		return models.NewGenericValidationError(fmt.Errorf("invalid realization run type: %s", t))
	}

	return nil
}

// IsVoidedBillingHistory reports whether this run type is audit-only billing
// history that should not participate in future billing calculations.
func (t RealizationRunType) IsVoidedBillingHistory() bool {
	return t == RealizationRunTypeInvalidDueToUnsupportedCreditNote
}

type RealizationRunID models.NamespacedID

func (i RealizationRunID) Validate() error {
	return models.NamespacedID(i).Validate()
}

const (
	CurrentRealizationRunSchemaLevel = 2
)

// BillingMeteredQuantity preserves the signed meter difference between raw
// cumulative charge run snapshots for a standard invoice line. Warning: these
// values can be negative; rating clamps negative cumulative snapshots to zero
// before deriving billable usage.
type BillingMeteredQuantity struct {
	// PreLinePeriod is the prior run's raw cumulative meter snapshot.
	PreLinePeriod alpacadecimal.Decimal
	// LinePeriod is the raw difference between current and prior snapshots.
	LinePeriod alpacadecimal.Decimal

	// BillableUsage is the difference between clamped cumulative snapshots. Its
	// line-period quantity can be negative when earlier usage is corrected.
	BillableUsage billingrating.Usage
}

type CreateRealizationRunInput struct {
	FeatureID                 string                `json:"featureId"`
	Type                      RealizationRunType    `json:"type"`
	StoredAtLT                time.Time             `json:"storedAtLT"`
	ServicePeriodTo           time.Time             `json:"servicePeriodTo"`
	LineID                    *string               `json:"lineId,omitempty"`
	InvoiceID                 *string               `json:"invoiceId,omitempty"`
	MeteredQuantity           alpacadecimal.Decimal `json:"meteredQuantity"`
	Totals                    totals.DeltaTotals    `json:"totals"`
	NoFiatTransactionRequired bool                  `json:"noFiatTransactionRequired"`
}

func (r CreateRealizationRunInput) Normalized() CreateRealizationRunInput {
	r.StoredAtLT = meta.NormalizeTimestamp(r.StoredAtLT)
	r.ServicePeriodTo = meta.NormalizeTimestamp(r.ServicePeriodTo)

	return r
}

func (r CreateRealizationRunInput) Validate() error {
	var errs []error

	if err := r.Type.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("type: %w", err))
	}

	if r.Type == RealizationRunTypeInvalidDueToUnsupportedCreditNote {
		errs = append(errs, fmt.Errorf("type cannot be %s when creating a realization run", RealizationRunTypeInvalidDueToUnsupportedCreditNote))
	}

	if r.FeatureID == "" {
		errs = append(errs, fmt.Errorf("feature id must be set"))
	}

	if r.StoredAtLT.IsZero() {
		errs = append(errs, fmt.Errorf("stored at lt must be set"))
	}

	if err := r.Totals.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("totals: %w", err))
	}

	if r.ServicePeriodTo.IsZero() {
		errs = append(errs, fmt.Errorf("service period to must be set"))
	}

	if r.LineID != nil && *r.LineID == "" {
		errs = append(errs, fmt.Errorf("line id must be non-empty"))
	}

	if r.InvoiceID != nil && *r.InvoiceID == "" {
		errs = append(errs, fmt.Errorf("invoice id must be non-empty"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type UpdateRealizationRunInput struct {
	ID RealizationRunID

	Type                                 mo.Option[RealizationRunType]    `json:"type"`
	StoredAtLT                           mo.Option[time.Time]             `json:"storedAtLT"`
	DeletedAt                            mo.Option[*time.Time]            `json:"deletedAt,omitempty"`
	LineID                               mo.Option[*string]               `json:"lineId,omitempty"`
	MeteredQuantity                      mo.Option[alpacadecimal.Decimal] `json:"meteredQuantity"`
	Totals                               mo.Option[totals.DeltaTotals]    `json:"totals"`
	NoFiatTransactionRequired            mo.Option[bool]                  `json:"noFiatTransactionRequired"`
	Immutable                            mo.Option[bool]                  `json:"immutable"`
	FiatOverageCreditAllocationCompleted mo.Option[bool]                  `json:"fiatOverageCreditAllocationCompleted"`
}

func (r UpdateRealizationRunInput) Normalized() UpdateRealizationRunInput {
	if r.StoredAtLT.IsPresent() {
		storedAtLT := r.StoredAtLT.OrEmpty()
		r.StoredAtLT = mo.Some(meta.NormalizeTimestamp(storedAtLT))
	}

	return r
}

func (r UpdateRealizationRunInput) Validate() error {
	var errs []error

	if err := r.ID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("namespaced id: %w", err))
	}

	if r.Type.IsPresent() {
		if err := r.Type.OrEmpty().Validate(); err != nil {
			errs = append(errs, fmt.Errorf("type: %w", err))
		}
	}

	if r.StoredAtLT.IsPresent() && r.StoredAtLT.OrEmpty().IsZero() {
		errs = append(errs, fmt.Errorf("stored at lt must be non-zero when set"))
	}

	if r.DeletedAt.IsPresent() {
		deletedAt := r.DeletedAt.OrEmpty()
		if deletedAt != nil && deletedAt.IsZero() {
			errs = append(errs, fmt.Errorf("deleted at must be non-zero when set"))
		}
	}

	if r.LineID.IsPresent() {
		lineID := r.LineID.OrEmpty()
		if lineID != nil && *lineID == "" {
			errs = append(errs, fmt.Errorf("line id must be non-empty"))
		}
	}

	if r.Totals.IsPresent() {
		if err := r.Totals.OrEmpty().Validate(); err != nil {
			errs = append(errs, fmt.Errorf("totals: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// RealizationRunBase holds the fields every realization run has: what the
// charge reported to the customer up to a service period end.
type RealizationRunBase struct {
	ID RealizationRunID
	models.ManagedModel
	FeatureID string `json:"featureId"`

	Type        RealizationRunType `json:"type"`
	InitialType RealizationRunType `json:"initialType"`

	// ServicePeriodTo is the end of the service period for the realization run.
	ServicePeriodTo time.Time `json:"servicePeriodTo"`
	// PriorRunID identifies the preceding non-voided realization run. It is nil
	// for the first effective run.
	PriorRunID *RealizationRunID `json:"priorRunId,omitempty"`

	// StoredAtLT and MeteredQuantity are the usage snapshot behind this run:
	// what was reported to the customer. A recognized revenue record keeps its
	// own pair, taken when the revenue was recognized. The difference to the
	// previous run's quantity is the usage since the last run; on a recognized
	// revenue record it is the usage since the last recognition.
	//
	// StoredAtLT is the snapshot's cutoff: only events stored before it count.
	StoredAtLT time.Time `json:"storedAtLT"`
	// MeteredQuantity is the metered quantity for time IN [intent.servicePeriod.from, servicePeriodTo) capped by stored_at < StoredAtLT.
	// Warning: this raw value can be negative. Rating clamps negative cumulative
	// quantities to zero before deriving billable usage.
	MeteredQuantity alpacadecimal.Decimal `json:"meteredQuantity"`

	IncludesRecognizedRevenueFrom []RecognizedRevenueID

	// Totals includes credit allocations and excludes taxes.
	Totals totals.DeltaTotals `json:"totals"`

	// DetailedLines excludes taxes. Credit-then-invoice runs include credit
	// allocations, while credits-only runs retain their gross rated details.
	DetailedLines mo.Option[DetailedLines] `json:"detailedLines,omitzero"`
}

func (r RealizationRunBase) Validate() error {
	var errs []error

	if err := r.ID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("namespaced id: %w", err))
	}

	if err := r.ManagedModel.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("managed model: %w", err))
	}

	if r.FeatureID == "" {
		errs = append(errs, fmt.Errorf("feature id must be set"))
	}

	if err := r.Type.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("type: %w", err))
	}

	if err := r.InitialType.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("initial type: %w", err))
	}

	if r.InitialType == RealizationRunTypeInvalidDueToUnsupportedCreditNote {
		errs = append(errs, fmt.Errorf("initial type cannot be %s", RealizationRunTypeInvalidDueToUnsupportedCreditNote))
	}

	if r.ServicePeriodTo.IsZero() {
		errs = append(errs, fmt.Errorf("service period to must be set"))
	}

	if r.PriorRunID != nil {
		if err := r.PriorRunID.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("prior realization run id: %w", err))
		}

		if r.PriorRunID.Namespace != r.ID.Namespace {
			errs = append(errs, fmt.Errorf("prior realization run namespace must match realization run namespace"))
		}

		if *r.PriorRunID == r.ID {
			errs = append(errs, fmt.Errorf("prior realization run id cannot reference the realization run itself"))
		}
	}

	if r.StoredAtLT.IsZero() {
		errs = append(errs, fmt.Errorf("stored at lt must be set"))
	}

	for idx, recognizedRevenueID := range r.IncludesRecognizedRevenueFrom {
		if err := recognizedRevenueID.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("includes recognized revenue from[%d]: %w", idx, err))
		}

		if recognizedRevenueID.Namespace != r.ID.Namespace {
			errs = append(errs, fmt.Errorf("includes recognized revenue from[%d]: namespace must match realization run namespace", idx))
		}
	}

	if err := r.Totals.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("totals: %w", err))
	}

	if r.DetailedLines.IsPresent() {
		if err := r.DetailedLines.OrEmpty().Validate(); err != nil {
			errs = append(errs, fmt.Errorf("detailed lines: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// IsVoidedBillingHistory reports whether this realization run must be
// ignored as billing history: it was either deleted, or kept for audit after
// an unsupported credit note.
func (r RealizationRunBase) IsVoidedBillingHistory() bool {
	return r.Type.IsVoidedBillingHistory() || r.DeletedAt != nil
}

// WithPersisted returns the base read back from the stored run row, keeping
// the detailed lines and the recognized revenue link of r. The row holds
// neither, so the base mapped from it would drop them.
func (r RealizationRunBase) WithPersisted(persisted RealizationRunBase) RealizationRunBase {
	persisted.DetailedLines = r.DetailedLines
	persisted.IncludesRecognizedRevenueFrom = r.IncludesRecognizedRevenueFrom

	return persisted
}

func (r RealizationRunBase) GetID() string {
	return r.ID.ID
}

func (r RealizationRunBase) GetRunID() RealizationRunID {
	return r.ID
}

func (r RealizationRunBase) GetType() RealizationRunType {
	return r.Type
}

func (r RealizationRunBase) GetTotals() totals.DeltaTotals {
	return r.Totals
}

func (r RealizationRunBase) GetDetailedLines() mo.Option[DetailedLines] {
	return r.DetailedLines
}

// AsCreditThenInvoice fails on a run base: it holds only the shared fields. A
// credit-then-invoice run overrides it.
func (r RealizationRunBase) AsCreditThenInvoice() (CreditThenInvoiceRealizationRun, error) {
	return CreditThenInvoiceRealizationRun{}, fmt.Errorf("realization run %s is not a credit then invoice run", r.ID.ID)
}

// AsCreditsOnly fails on a run base: it holds only the shared fields. A
// credits-only run overrides it.
func (r RealizationRunBase) AsCreditsOnly() (CreditsOnlyRealizationRun, error) {
	return CreditsOnlyRealizationRun{}, fmt.Errorf("realization run %s is not a credits only run", r.ID.ID)
}

func (r RealizationRunBase) GetStoredAtLT() time.Time {
	return r.StoredAtLT
}

func (r RealizationRunBase) GetMeteredQuantity() alpacadecimal.Decimal {
	return r.MeteredQuantity
}

func (r RealizationRunBase) GetIncludesRecognizedRevenueFrom() []RecognizedRevenueID {
	return r.IncludesRecognizedRevenueFrom
}

type RealizationRunBases []RealizationRunBase

func (r RealizationRunBases) GetByID(id string) (RealizationRunBase, error) {
	for _, run := range r {
		if run.ID.ID == id {
			return run, nil
		}
	}

	return RealizationRunBase{}, fmt.Errorf("realization run not found [id=%s]", id)
}

// Sum returns the aggregate totals across non-voided billing history.
func (r RealizationRunBases) Sum() totals.Totals {
	return totals.Sum(lo.Map(r.WithoutVoidedBillingHistory(), func(run RealizationRunBase, _ int) totals.Totals {
		return run.Totals.Totals
	})...)
}

// PriorMeteredQuantity returns the cumulative metered quantity of the given
// prior run, or zero when there is none.
func (r RealizationRunBases) PriorMeteredQuantity(priorRunID *RealizationRunID) (alpacadecimal.Decimal, error) {
	if priorRunID == nil {
		return alpacadecimal.Zero, nil
	}

	priorRun, err := r.GetByID(priorRunID.ID)
	if err != nil {
		return alpacadecimal.Decimal{}, fmt.Errorf("resolve prior realization run %s: %w", priorRunID.ID, err)
	}

	return priorRun.GetMeteredQuantity(), nil
}

// WithoutVoidedBillingHistory returns runs that still represent effective
// invoice or ledger history.
func (r RealizationRunBases) WithoutVoidedBillingHistory() RealizationRunBases {
	return lo.Filter(r, func(run RealizationRunBase, _ int) bool {
		return !run.IsVoidedBillingHistory()
	})
}

// PriorRunIDForNextRun returns the most recently created run that still
// represents effective billing history. A nil result identifies the first
// effective run.
func (r RealizationRunBases) PriorRunIDForNextRun() *RealizationRunID {
	nonVoidedRuns := r.WithoutVoidedBillingHistory()
	if len(nonVoidedRuns) == 0 {
		return nil
	}

	priorRun := lo.MaxBy(nonVoidedRuns, func(run RealizationRunBase, latest RealizationRunBase) bool {
		if c := run.CreatedAt.Compare(latest.CreatedAt); c != 0 {
			return c > 0
		}

		return run.ID.ID > latest.ID.ID
	})

	return lo.ToPtr(priorRun.ID)
}

// CreditThenInvoiceRealizationRun is the realization run of a credit-then-invoice
// charge. It always belongs to an invoice line.
type CreditThenInvoiceRealizationRun struct {
	RealizationRunBase

	LineID    *string `json:"lineId"`
	InvoiceID *string `json:"invoiceId"`

	Payment                       *payment.Invoiced              `json:"payment"`
	FiatOverageCreditRealizations creditrealization.Realizations `json:"fiatOverageCreditRealizations"`

	// FiatOverageInvoiceUsage is the fiat overage accrued for the invoice line
	// of a custom-currency charge. A fiat charge accrues its invoice usage in
	// the charge currency instead, so that one sits on recognized revenue as
	// InvoiceUsage. A run has at most one of the two.
	FiatOverageInvoiceUsage *invoicedusage.AccruedUsage `json:"fiatOverageInvoiceUsage"`

	NoFiatTransactionRequired bool `json:"noFiatTransactionRequired"`
	// Immutable means the backing invoice crossed the external issuance boundary.
	Immutable bool `json:"immutable"`
	// FiatOverageCreditAllocationCompleted distinguishes a successful
	// zero-allocation result from pending allocation.
	FiatOverageCreditAllocationCompleted bool `json:"fiatOverageCreditAllocationCompleted"`
	// DetailedLinesIncludeCreditAllocations describes if credit allocation is applied to the detailed lines.
	// It is true for all runs (even when 0 credits were allocated), except
	// legacy runs, as previously we didn't store credit allocations on detailed lines.
	DetailedLinesIncludeCreditAllocations bool `json:"detailedLinesIncludeCreditAllocations"`
}

func (r CreditThenInvoiceRealizationRun) Validate() error {
	var errs []error

	if err := r.RealizationRunBase.Validate(); err != nil {
		errs = append(errs, err)
	}

	if r.LineID != nil && *r.LineID == "" {
		errs = append(errs, fmt.Errorf("line id must be set"))
	}

	if r.InvoiceID != nil && *r.InvoiceID == "" {
		errs = append(errs, fmt.Errorf("invoice id must be set"))
	}

	if r.Payment != nil {
		if err := r.Payment.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("payment: %w", err))
		}
	}

	if err := r.FiatOverageCreditRealizations.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("fiat overage credit realizations: %w", err))
	}

	if r.FiatOverageInvoiceUsage != nil {
		if err := r.FiatOverageInvoiceUsage.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("fiat overage invoice usage: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (r *CreditThenInvoiceRealizationRun) SetDetailedLinesIncludeCreditAllocations(include bool) {
	r.DetailedLinesIncludeCreditAllocations = include
}

func (r *CreditThenInvoiceRealizationRun) SetNoFiatTransactionRequired(noFiatTransactionRequired bool) {
	r.NoFiatTransactionRequired = noFiatTransactionRequired
}

func (r *CreditThenInvoiceRealizationRun) WithBase(base RealizationRunBase) MutableRealizationRun {
	r.RealizationRunBase = base

	return r
}

func (r *CreditThenInvoiceRealizationRun) WithDetailedLines(detailedLines mo.Option[DetailedLines]) MutableRealizationRun {
	r.DetailedLines = detailedLines

	return r
}

func (r *CreditThenInvoiceRealizationRun) SetStoredAtLT(storedAtLT time.Time) {
	r.StoredAtLT = storedAtLT
}

func (r *CreditThenInvoiceRealizationRun) SetMeteredQuantity(meteredQuantity alpacadecimal.Decimal) {
	r.MeteredQuantity = meteredQuantity
}

func (r CreditThenInvoiceRealizationRun) GetDetailedLinesIncludeCreditAllocations() bool {
	return r.DetailedLinesIncludeCreditAllocations
}

func (r CreditThenInvoiceRealizationRun) AsCreditThenInvoice() (CreditThenInvoiceRealizationRun, error) {
	return r, nil
}

type CreditThenInvoiceRealizationRuns []CreditThenInvoiceRealizationRun

func (r CreditThenInvoiceRealizationRuns) GetByID(id string) (CreditThenInvoiceRealizationRun, error) {
	for _, run := range r {
		if run.ID.ID == id {
			return run, nil
		}
	}

	return CreditThenInvoiceRealizationRun{}, fmt.Errorf("realization run not found [id=%s]", id)
}

func (r CreditThenInvoiceRealizationRuns) GetByLineID(lineID string) (CreditThenInvoiceRealizationRun, error) {
	run, found := lo.Find(r, func(run CreditThenInvoiceRealizationRun) bool {
		return run.LineID != nil && *run.LineID == lineID
	})
	if found {
		return run, nil
	}

	return CreditThenInvoiceRealizationRun{}, fmt.Errorf("realization run not found [line_id=%s]", lineID)
}

func (r *CreditThenInvoiceRealizationRuns) SetRealizationRun(updatedRun CreditThenInvoiceRealizationRun) error {
	for idx, realizationRun := range *r {
		if realizationRun.ID.ID == updatedRun.ID.ID {
			(*r)[idx] = updatedRun
			return nil
		}
	}

	return fmt.Errorf("realization run not found [id=%s]", updatedRun.ID.ID)
}

// WithoutVoidedBillingHistory returns runs that still represent effective
// invoice or ledger history.
func (r CreditThenInvoiceRealizationRuns) WithoutVoidedBillingHistory() CreditThenInvoiceRealizationRuns {
	return lo.Filter(r, func(run CreditThenInvoiceRealizationRun, _ int) bool {
		return !run.IsVoidedBillingHistory()
	})
}

// Latest returns the run with the latest service-period end. Ties are
// resolved by creation time so callers get the newest run for the same realized
// boundary. Filtering voided history is a caller decision.
func (r CreditThenInvoiceRealizationRuns) Latest() (CreditThenInvoiceRealizationRun, bool) {
	if len(r) == 0 {
		return CreditThenInvoiceRealizationRun{}, false
	}

	return lo.MaxBy(r, func(run CreditThenInvoiceRealizationRun, latest CreditThenInvoiceRealizationRun) bool {
		if c := meta.NormalizeTimestamp(run.ServicePeriodTo).Compare(meta.NormalizeTimestamp(latest.ServicePeriodTo)); c != 0 {
			return c > 0
		}

		return run.CreatedAt.After(latest.CreatedAt)
	}), true
}

func (r CreditThenInvoiceRealizationRuns) Without(id RealizationRunID) CreditThenInvoiceRealizationRuns {
	return lo.Filter(r, func(run CreditThenInvoiceRealizationRun, _ int) bool {
		return run.ID != id
	})
}

// CreditsOnlyRealizationRun is the realization run of a credit-only
// charge. There is no invoice, so it carries no line, payment, or issuance
// state.
type CreditsOnlyRealizationRun struct {
	RealizationRunBase
}

func (r CreditsOnlyRealizationRun) Validate() error {
	var errs []error

	if err := r.RealizationRunBase.Validate(); err != nil {
		errs = append(errs, err)
	}

	if r.Type != RealizationRunTypeFinalRealization {
		errs = append(errs, fmt.Errorf("type must be %s for a credits only realization run", RealizationRunTypeFinalRealization))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (r CreditsOnlyRealizationRun) AsCreditsOnly() (CreditsOnlyRealizationRun, error) {
	return r, nil
}

func (r *CreditsOnlyRealizationRun) WithBase(base RealizationRunBase) MutableRealizationRun {
	r.RealizationRunBase = base

	return r
}

func (r *CreditsOnlyRealizationRun) WithDetailedLines(detailedLines mo.Option[DetailedLines]) MutableRealizationRun {
	r.DetailedLines = detailedLines

	return r
}

func (r *CreditsOnlyRealizationRun) SetStoredAtLT(storedAtLT time.Time) {
	r.StoredAtLT = storedAtLT
}

func (r *CreditsOnlyRealizationRun) SetMeteredQuantity(meteredQuantity alpacadecimal.Decimal) {
	r.MeteredQuantity = meteredQuantity
}

type CreditsOnlyRealizationRuns []CreditsOnlyRealizationRun

func (r CreditsOnlyRealizationRuns) GetByID(id string) (CreditsOnlyRealizationRun, error) {
	for _, run := range r {
		if run.ID.ID == id {
			return run, nil
		}
	}

	return CreditsOnlyRealizationRun{}, fmt.Errorf("realization run not found [id=%s]", id)
}

func (r *CreditsOnlyRealizationRuns) SetRealizationRun(updatedRun CreditsOnlyRealizationRun) error {
	for idx, realizationRun := range *r {
		if realizationRun.ID.ID == updatedRun.ID.ID {
			(*r)[idx] = updatedRun
			return nil
		}
	}

	return fmt.Errorf("realization run not found [id=%s]", updatedRun.ID.ID)
}

// validateRecognizedRevenueLinks checks the pairing between realization runs
// and the charge's recognized revenue records: every run includes exactly one
// record, no record is included by two runs, and the run's service period
// contains the record's period.
//
// Neither record stores its period start. It is the end of the record's
// predecessor, or servicePeriodFrom for the first one, so a predecessor that
// is missing from the charge is an error.
func validateRecognizedRevenueLinks(servicePeriodFrom time.Time, runs []RealizationRunBase, revenues []RecognizedRevenueBase) error {
	var errs []error

	servicePeriodFrom = meta.NormalizeTimestamp(servicePeriodFrom)

	runsByID := lo.KeyBy(runs, func(run RealizationRunBase) RealizationRunID {
		return run.ID
	})

	revenuesByID := lo.KeyBy(revenues, func(revenue RecognizedRevenueBase) RecognizedRevenueID {
		return revenue.ID
	})

	includingRunIdxByRevenueID := make(map[RecognizedRevenueID]int, len(runs))

	for idx, run := range runs {
		// TODO temporary check for the first version should be removed
		// if the run's period can have multiple revenue recognition records
		if len(run.IncludesRecognizedRevenueFrom) != 1 {
			errs = append(errs, fmt.Errorf("realizations[%d]: must include exactly one recognized revenue record, got %d", idx, len(run.IncludesRecognizedRevenueFrom)))

			continue
		}

		revenueID := run.IncludesRecognizedRevenueFrom[0]

		if includingRunIdx, found := includingRunIdxByRevenueID[revenueID]; found {
			errs = append(errs, fmt.Errorf("realizations[%d]: recognized revenue %s is already included by realizations[%d]", idx, revenueID.ID, includingRunIdx))

			continue
		}

		includingRunIdxByRevenueID[revenueID] = idx

		revenue, found := revenuesByID[revenueID]
		if !found {
			errs = append(errs, fmt.Errorf("realizations[%d]: recognized revenue %s is missing from the charge's revenue recognitions", idx, revenueID.ID))

			continue
		}

		runFrom := servicePeriodFrom
		if run.PriorRunID != nil {
			priorRun, found := runsByID[*run.PriorRunID]
			if !found {
				errs = append(errs, fmt.Errorf("realizations[%d]: prior realization run %s is missing from the charge's realizations", idx, run.PriorRunID.ID))

				continue
			}

			runFrom = meta.NormalizeTimestamp(priorRun.ServicePeriodTo)
		}

		revenueFrom := servicePeriodFrom
		if revenue.PriorRecognizedRevenueID != nil {
			priorRevenue, found := revenuesByID[*revenue.PriorRecognizedRevenueID]
			if !found {
				errs = append(errs, fmt.Errorf("realizations[%d]: prior recognized revenue %s of recognized revenue %s is missing from the charge's revenue recognitions", idx, revenue.PriorRecognizedRevenueID.ID, revenueID.ID))

				continue
			}

			revenueFrom = meta.NormalizeTimestamp(priorRevenue.ServicePeriodTo)
		}

		runTo := meta.NormalizeTimestamp(run.ServicePeriodTo)
		revenueTo := meta.NormalizeTimestamp(revenue.ServicePeriodTo)

		if revenueFrom.Before(runFrom) || revenueTo.After(runTo) {
			errs = append(errs, fmt.Errorf(
				"realizations[%d]: service period [%s, %s] does not contain the period [%s, %s] of recognized revenue %s",
				idx,
				runFrom.Format(time.RFC3339), runTo.Format(time.RFC3339),
				revenueFrom.Format(time.RFC3339), revenueTo.Format(time.RFC3339),
				revenueID.ID,
			))
		}
	}

	return errors.Join(errs...)
}
