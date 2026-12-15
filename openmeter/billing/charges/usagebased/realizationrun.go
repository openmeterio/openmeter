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

type RealizationRunBase struct {
	ID RealizationRunID
	models.ManagedModel

	FeatureID string  `json:"featureId"`
	LineID    *string `json:"lineId,omitempty"`
	InvoiceID *string `json:"invoiceId,omitempty"`

	Type        RealizationRunType `json:"type"`
	InitialType RealizationRunType `json:"initialType"`
	StoredAtLT  time.Time          `json:"storedAtLT"`
	// ServicePeriodTo is the end of the service period for the realization run.
	ServicePeriodTo time.Time `json:"servicePeriodTo"`
	// PriorRunID identifies the preceding non-voided realization run. It is nil
	// for the first run.
	PriorRunID *RealizationRunID `json:"priorRunId,omitempty"`
	// MeteredQuantity is the metered quantity for time IN [intent.servicePeriod.from, servicePeriodTo) capped by stored_at < StoredAtLT.
	// Warning: this raw value can be negative. Rating clamps negative cumulative
	// quantities to zero before deriving billable usage.
	MeteredQuantity alpacadecimal.Decimal `json:"meteredQuantity"`
	// Totals includes credit allocations and excludes taxes.
	Totals                    totals.DeltaTotals `json:"totals"`
	NoFiatTransactionRequired bool               `json:"noFiatTransactionRequired"`
	// Immutable means the backing invoice crossed the external issuance boundary.
	Immutable bool `json:"immutable"`
	// FiatOverageCreditAllocationCompleted distinguishes a successful
	// zero-allocation result from pending allocation.
	FiatOverageCreditAllocationCompleted bool `json:"fiatOverageCreditAllocationCompleted"`
	// DetailedLinesIncludeCreditAllocations describes if credit allocation is applied to the detailed lines.
	// Credits-only: always false
	// Credit-then-invoice:
	// - true, for all runs (even when 0 credits were allocated)
	// - legacy runs have false, as previously we didn't store credit allocations on detailed lines
	DetailedLinesIncludeCreditAllocations bool `json:"detailedLinesIncludeCreditAllocations"`
}

func (r RealizationRunBase) Normalized() RealizationRunBase {
	r.StoredAtLT = meta.NormalizeTimestamp(r.StoredAtLT)
	r.ServicePeriodTo = meta.NormalizeTimestamp(r.ServicePeriodTo)

	return r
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

	if r.LineID != nil && *r.LineID == "" {
		errs = append(errs, fmt.Errorf("line id must be non-empty"))
	}

	if r.InvoiceID != nil && *r.InvoiceID == "" {
		errs = append(errs, fmt.Errorf("invoice id must be non-empty"))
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

	if r.StoredAtLT.IsZero() {
		errs = append(errs, fmt.Errorf("stored at lt must be set"))
	}

	if err := r.Totals.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("totals: %w", err))
	}

	if r.ServicePeriodTo.IsZero() {
		errs = append(errs, fmt.Errorf("service period to must be set"))
	}

	if r.PriorRunID != nil {
		if err := r.PriorRunID.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("prior run id: %w", err))
		}

		if r.PriorRunID.Namespace != r.ID.Namespace {
			errs = append(errs, fmt.Errorf("prior run namespace must match run namespace"))
		}

		if *r.PriorRunID == r.ID {
			errs = append(errs, fmt.Errorf("prior run id cannot reference the run itself"))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type RealizationRun struct {
	RealizationRunBase

	// Realizations
	CreditsAllocated              creditrealization.Realizations `json:"creditsAllocated"`
	FiatOverageCreditRealizations creditrealization.Realizations `json:"fiatOverageCreditRealizations"`
	InvoiceUsage                  *invoicedusage.AccruedUsage    `json:"invoicedUsage"`
	Payment                       *payment.Invoiced              `json:"payment"`
	// DetailedLines excludes taxes. Credit-then-invoice runs include credit
	// allocations, while credits-only runs retain their gross rated details.
	DetailedLines mo.Option[DetailedLines] `json:"detailedLines,omitzero"`
}

// RealizationRunV2Base holds the fields every realization run has: what the
// charge reported to the customer up to a service period end.
type RealizationRunV2Base struct {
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

func (r RealizationRunV2Base) Validate() error {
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
func (r RealizationRunV2Base) IsVoidedBillingHistory() bool {
	return r.Type.IsVoidedBillingHistory() || r.DeletedAt != nil
}

// CreditThenInvoiceRealizationRun is the realization run of a credit-then-invoice
// charge. It always belongs to an invoice line.
type CreditThenInvoiceRealizationRun struct {
	RealizationRunV2Base

	LineID    string `json:"lineId"`
	InvoiceID string `json:"invoiceId"`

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

	if err := r.RealizationRunV2Base.Validate(); err != nil {
		errs = append(errs, err)
	}

	if r.LineID == "" {
		errs = append(errs, fmt.Errorf("line id must be set"))
	}

	if r.InvoiceID == "" {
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

// CreditsOnlyRealizationRun is the realization run of a credit-only
// charge. There is no invoice, so it carries no line, payment, or issuance
// state.
type CreditsOnlyRealizationRun struct {
	RealizationRunV2Base
}

func (r CreditsOnlyRealizationRun) Validate() error {
	var errs []error

	if err := r.RealizationRunV2Base.Validate(); err != nil {
		errs = append(errs, err)
	}

	if r.Type != RealizationRunTypeFinalRealization {
		errs = append(errs, fmt.Errorf("type must be %s for a credits only realization run", RealizationRunTypeFinalRealization))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// validateRecognizedRevenueLinks checks the pairing between realization runs
// and the charge's recognized revenue records: every run includes exactly one
// record, no record is included by two runs, and the run's service period
// contains the record's period.
//
// Neither record stores its period start. It is the end of the record's
// predecessor, or servicePeriodFrom for the first one, so a predecessor that
// is missing from the charge is an error.
func validateRecognizedRevenueLinks(servicePeriodFrom time.Time, runs []RealizationRunV2Base, revenues []RecognizedRevenueBase) error {
	var errs []error

	servicePeriodFrom = meta.NormalizeTimestamp(servicePeriodFrom)

	runsByID := lo.KeyBy(runs, func(run RealizationRunV2Base) RealizationRunID {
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

func (r RealizationRun) Validate() error {
	var errs []error

	if err := r.RealizationRunBase.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("realization run: %w", err))
	}

	if err := r.CreditsAllocated.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("credits allocated: %w", err))
	}

	if err := r.FiatOverageCreditRealizations.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("fiat overage credit realizations: %w", err))
	}

	if r.InvoiceUsage != nil {
		if err := r.InvoiceUsage.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invoice usage: %w", err))
		}
	}

	if r.Payment != nil {
		if err := r.Payment.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("payment: %w", err))
		}
	}

	if r.DetailedLines.IsPresent() {
		if err := r.DetailedLines.OrEmpty().Validate(); err != nil {
			errs = append(errs, fmt.Errorf("detailed lines: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// IsVoidedBillingHistory reports whether this run must be ignored as billing
// history. Deleted runs were already cleaned up through billing; unsupported
// credit-note runs are retained for audit even though the invoice line should
// have been removed once prorating/credit-note support exists.
func (r RealizationRun) IsVoidedBillingHistory() bool {
	// Unsupported-credit-note runs are kept for audit because the invoice line
	// could not be deleted without prorating/credit-note support, but future
	// rating and balance calculations must not count them as billing history.
	if r.Type.IsVoidedBillingHistory() {
		return true
	}

	// Deleted realizations were already cleaned up through billing and no
	// longer represent invoice or ledger history.
	return r.DeletedAt != nil
}

type RealizationRuns []RealizationRun

func (r RealizationRuns) MapToBillingMeteredQuantity(currentRun RealizationRun) (BillingMeteredQuantity, error) {
	preLinePeriod := alpacadecimal.Zero
	if currentRun.PriorRunID != nil {
		priorRun, err := r.GetByID(currentRun.PriorRunID.ID)
		if err != nil {
			return BillingMeteredQuantity{}, fmt.Errorf("resolve prior realization run %s for run %s: %w", currentRun.PriorRunID.ID, currentRun.ID.ID, err)
		}

		if priorRun.ID.Namespace != currentRun.ID.Namespace {
			return BillingMeteredQuantity{}, fmt.Errorf("prior realization run %s namespace does not match run %s namespace", priorRun.ID.ID, currentRun.ID.ID)
		}

		if priorRun.ID == currentRun.ID {
			return BillingMeteredQuantity{}, fmt.Errorf("prior realization run cannot reference run %s itself", currentRun.ID.ID)
		}

		// Standard invoice line quantities intentionally use the prior run's
		// persisted cumulative quantity. That value may have been captured with
		// an older StoredAtLT than the current run. Period-preserving rating may
		// still freshly snapshot prior event-time periods with the current
		// StoredAtLT for correction calculation, but the invoice line's raw
		// metered fields retain the persisted prior snapshot.
		preLinePeriod = priorRun.MeteredQuantity
	}

	clampedCurrent := alpacadecimal.Max(alpacadecimal.Zero, currentRun.MeteredQuantity)
	clampedPreLinePeriod := alpacadecimal.Max(alpacadecimal.Zero, preLinePeriod)

	return BillingMeteredQuantity{
		PreLinePeriod: preLinePeriod,
		LinePeriod:    currentRun.MeteredQuantity.Sub(preLinePeriod),
		// The invoice retains the signed meter interval, while its billable quantity
		// reflects the difference between clamped cumulative snapshots.
		//
		// Example:
		// - PreLinePeriod: -5
		// - MeteredQuantity: 8
		// - LinePeriod: 8 - (-5) = 13
		//
		// BillableUsage will be:
		// - Quantity: 8 - 0 = 8
		// - PreLinePeriodQuantity: 0
		BillableUsage: billingrating.Usage{
			Quantity:              clampedCurrent.Sub(clampedPreLinePeriod),
			PreLinePeriodQuantity: clampedPreLinePeriod,
		},
	}, nil
}

func (r RealizationRuns) PriorMeteredQuantity(priorRunID *RealizationRunID) (alpacadecimal.Decimal, error) {
	if priorRunID == nil {
		return alpacadecimal.Zero, nil
	}

	priorRun, err := r.GetByID(priorRunID.ID)
	if err != nil {
		return alpacadecimal.Decimal{}, fmt.Errorf("resolve prior realization run %s: %w", priorRunID.ID, err)
	}

	return priorRun.MeteredQuantity, nil
}

// WithoutVoidedBillingHistory returns runs that still represent effective
// invoice or ledger history.
func (r RealizationRuns) WithoutVoidedBillingHistory() RealizationRuns {
	return lo.Filter(r, func(run RealizationRun, _ int) bool {
		return !run.IsVoidedBillingHistory()
	})
}

// Latest returns the run with the latest service-period end. Ties are
// resolved by creation time so callers get the newest run for the same realized
// boundary. Filtering voided history is a caller decision.
func (r RealizationRuns) Latest() (RealizationRun, bool) {
	if len(r) == 0 {
		return RealizationRun{}, false
	}

	return lo.MaxBy(r, func(run RealizationRun, latest RealizationRun) bool {
		if c := meta.NormalizeTimestamp(run.ServicePeriodTo).Compare(meta.NormalizeTimestamp(latest.ServicePeriodTo)); c != 0 {
			return c > 0
		}

		return run.CreatedAt.After(latest.CreatedAt)
	}), true
}

// PriorRunIDForNextRun returns the most recently created run that still
// represents effective billing history. A nil result identifies the first
// effective run.
func (r RealizationRuns) PriorRunIDForNextRun() *RealizationRunID {
	nonVoidedRuns := r.WithoutVoidedBillingHistory()
	if len(nonVoidedRuns) == 0 {
		return nil
	}

	priorRun := lo.MaxBy(nonVoidedRuns, func(run RealizationRun, latest RealizationRun) bool {
		if c := run.CreatedAt.Compare(latest.CreatedAt); c != 0 {
			return c > 0
		}

		return run.ID.ID > latest.ID.ID
	})

	return lo.ToPtr(priorRun.ID)
}

func (r RealizationRuns) Validate() error {
	var errs []error
	for idx, realizationRun := range r {
		if err := realizationRun.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("realization run[%d]: %w", idx, err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// Sum returns the aggregate totals across non-voided billing history.
func (r RealizationRuns) Sum() totals.Totals {
	return totals.Sum(lo.Map(r.WithoutVoidedBillingHistory(), func(run RealizationRun, _ int) totals.Totals {
		return run.Totals.Totals
	})...)
}

func (r RealizationRuns) GetByID(id string) (RealizationRun, error) {
	for _, run := range r {
		if run.ID.ID == id {
			return run, nil
		}
	}

	return RealizationRun{}, fmt.Errorf("realization run not found [id=%s]", id)
}

func (r RealizationRuns) GetByLineID(lineID string) (RealizationRun, error) {
	run, found := lo.Find(r, func(run RealizationRun) bool {
		return run.LineID != nil && *run.LineID == lineID
	})
	if found {
		return run, nil
	}

	return RealizationRun{}, fmt.Errorf("realization run not found [line_id=%s]", lineID)
}

func (r RealizationRuns) Without(id RealizationRunID) RealizationRuns {
	return lo.Filter(r, func(run RealizationRun, _ int) bool {
		return run.ID != id
	})
}

func (r *RealizationRuns) SetRealizationRun(updatedRun RealizationRun) error {
	for idx, realizationRun := range *r {
		if realizationRun.ID.ID == updatedRun.ID.ID {
			(*r)[idx] = updatedRun
			return nil
		}
	}

	return fmt.Errorf("realization run not found [id=%s]", updatedRun.ID.ID)
}
