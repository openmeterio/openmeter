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
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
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

type RecognizedRevenueID models.NamespacedID

func (i RecognizedRevenueID) Validate() error {
	return models.NamespacedID(i).Validate()
}

type RealizationRunV2s []RealizationRunV2

func (r RealizationRunV2s) Validate() error {
	var errs []error
	for idx, run := range r {
		if err := run.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("realization run[%d]: %w", idx, err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// RealizationRunV2 is what the charge reported to the customer up to a service
// period end. Its variant follows the charge's settlement mode, because only
// credit-then-invoice charges have an invoice line to report on.
type RealizationRunV2 struct {
	t productcatalog.SettlementMode

	creditThenInvoice *CreditThenInvoiceRealizationRun
	creditsOnly       *CreditsOnlyRealizationRun
}

func NewRealizationRunV2[T CreditThenInvoiceRealizationRun | CreditsOnlyRealizationRun](run T) RealizationRunV2 {
	switch v := any(run).(type) {
	case CreditThenInvoiceRealizationRun:
		return RealizationRunV2{
			t:                 productcatalog.CreditThenInvoiceSettlementMode,
			creditThenInvoice: &v,
		}
	case CreditsOnlyRealizationRun:
		return RealizationRunV2{
			t:           productcatalog.CreditOnlySettlementMode,
			creditsOnly: &v,
		}
	}

	return RealizationRunV2{}
}

func (r RealizationRunV2) SettlementMode() productcatalog.SettlementMode {
	return r.t
}

func (r RealizationRunV2) Validate() error {
	switch r.t {
	case productcatalog.CreditThenInvoiceSettlementMode:
		if r.creditThenInvoice == nil {
			return models.NewGenericValidationError(fmt.Errorf("credit then invoice realization run is nil"))
		}

		return r.creditThenInvoice.Validate()
	case productcatalog.CreditOnlySettlementMode:
		if r.creditsOnly == nil {
			return models.NewGenericValidationError(fmt.Errorf("credits only realization run is nil"))
		}

		return r.creditsOnly.Validate()
	}

	return models.NewGenericValidationError(fmt.Errorf("invalid realization run settlement mode: %s", r.t))
}

func (r RealizationRunV2) AsCreditThenInvoice() (CreditThenInvoiceRealizationRun, error) {
	if r.t != productcatalog.CreditThenInvoiceSettlementMode {
		return CreditThenInvoiceRealizationRun{}, fmt.Errorf("realization run is not a credit then invoice run")
	}

	if r.creditThenInvoice == nil {
		return CreditThenInvoiceRealizationRun{}, fmt.Errorf("credit then invoice realization run is nil")
	}

	return *r.creditThenInvoice, nil
}

func (r RealizationRunV2) AsCreditsOnly() (CreditsOnlyRealizationRun, error) {
	if r.t != productcatalog.CreditOnlySettlementMode {
		return CreditsOnlyRealizationRun{}, fmt.Errorf("realization run is not a credits only run")
	}

	if r.creditsOnly == nil {
		return CreditsOnlyRealizationRun{}, fmt.Errorf("credits only realization run is nil")
	}

	return *r.creditsOnly, nil
}

// GetBase returns the fields every realization run has, so rating history
// and balance code can read a run without knowing its settlement mode.
func (r RealizationRunV2) GetBase() (RealizationRunV2Base, error) {
	switch r.t {
	case productcatalog.CreditThenInvoiceSettlementMode:
		run, err := r.AsCreditThenInvoice()

		return run.RealizationRunV2Base, err
	case productcatalog.CreditOnlySettlementMode:
		run, err := r.AsCreditsOnly()

		return run.RealizationRunV2Base, err
	}

	return RealizationRunV2Base{}, fmt.Errorf("invalid realization run settlement mode: %s", r.t)
}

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

type RecognizedRevenues []RecognizedRevenue

func (rrs RecognizedRevenues) Validate() error {
	var errs []error
	for idx, revenue := range rrs {
		if err := revenue.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("recognized revenue[%d]: %w", idx, err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// RecognizedRevenue is what was rated and booked up to a service period end.
// Its variant follows the charge's settlement mode, because only
// credit-then-invoice charges accrue invoiced usage.
type RecognizedRevenue struct {
	t productcatalog.SettlementMode

	creditThenInvoice *CreditThenInvoiceRecognizedRevenue
	creditsOnly       *CreditsOnlyRecognizedRevenue
}

func NewRecognizedRevenue[T CreditThenInvoiceRecognizedRevenue | CreditsOnlyRecognizedRevenue](revenue T) RecognizedRevenue {
	switch v := any(revenue).(type) {
	case CreditThenInvoiceRecognizedRevenue:
		return RecognizedRevenue{
			t:                 productcatalog.CreditThenInvoiceSettlementMode,
			creditThenInvoice: &v,
		}
	case CreditsOnlyRecognizedRevenue:
		return RecognizedRevenue{
			t:           productcatalog.CreditOnlySettlementMode,
			creditsOnly: &v,
		}
	}

	return RecognizedRevenue{}
}

func (r RecognizedRevenue) SettlementMode() productcatalog.SettlementMode {
	return r.t
}

func (r RecognizedRevenue) Validate() error {
	switch r.t {
	case productcatalog.CreditThenInvoiceSettlementMode:
		if r.creditThenInvoice == nil {
			return models.NewGenericValidationError(fmt.Errorf("credit then invoice recognized revenue is nil"))
		}

		return r.creditThenInvoice.Validate()
	case productcatalog.CreditOnlySettlementMode:
		if r.creditsOnly == nil {
			return models.NewGenericValidationError(fmt.Errorf("credits only recognized revenue is nil"))
		}

		return r.creditsOnly.Validate()
	}

	return models.NewGenericValidationError(fmt.Errorf("invalid recognized revenue settlement mode: %s", r.t))
}

func (r RecognizedRevenue) AsCreditThenInvoice() (CreditThenInvoiceRecognizedRevenue, error) {
	if r.t != productcatalog.CreditThenInvoiceSettlementMode {
		return CreditThenInvoiceRecognizedRevenue{}, fmt.Errorf("recognized revenue is not a credit then invoice recognized revenue")
	}

	if r.creditThenInvoice == nil {
		return CreditThenInvoiceRecognizedRevenue{}, fmt.Errorf("credit then invoice recognized revenue is nil")
	}

	return *r.creditThenInvoice, nil
}

func (r RecognizedRevenue) AsCreditsOnly() (CreditsOnlyRecognizedRevenue, error) {
	if r.t != productcatalog.CreditOnlySettlementMode {
		return CreditsOnlyRecognizedRevenue{}, fmt.Errorf("recognized revenue is not a credits only recognized revenue")
	}

	if r.creditsOnly == nil {
		return CreditsOnlyRecognizedRevenue{}, fmt.Errorf("credits only recognized revenue is nil")
	}

	return *r.creditsOnly, nil
}

// GetBase returns the fields every recognized revenue record has, so rating
// history and balance code can read a record without knowing its settlement
// mode.
func (r RecognizedRevenue) GetBase() (RecognizedRevenueBase, error) {
	switch r.t {
	case productcatalog.CreditThenInvoiceSettlementMode:
		revenue, err := r.AsCreditThenInvoice()

		return revenue.RecognizedRevenueBase, err
	case productcatalog.CreditOnlySettlementMode:
		revenue, err := r.AsCreditsOnly()

		return revenue.RecognizedRevenueBase, err
	}

	return RecognizedRevenueBase{}, fmt.Errorf("invalid recognized revenue settlement mode: %s", r.t)
}

type RecognizedRevenueBase struct {
	ID RecognizedRevenueID
	models.ManagedModel
	FeatureID string `json:"featureId"`

	CreditsAllocated creditrealization.Realizations `json:"creditsAllocated"`

	// DetailedLines excludes taxes. Credit-then-invoice runs include credit
	// allocations, while credits-only runs retain their gross rated details.
	DetailedLines mo.Option[DetailedLines] `json:"detailedLines,omitzero"`
	Totals        totals.DeltaTotals       `json:"totals"` // maybe ommit (as delta rating needs the detailed liens)

	ServicePeriodTo          time.Time `json:"servicePeriodTo"`
	PriorRecognizedRevenueID *RecognizedRevenueID
	// RealizationRunID is the realization run that includes this record.
	// It is nil while no realization run has reported the record yet.
	RealizationRunID *RealizationRunID

	StoredAtLT time.Time `json:"storedAtLT"`
	// MeteredQuantity is the metered quantity for time IN [intent.servicePeriod.from, servicePeriodTo) capped by stored_at < StoredAtLT.
	// Warning: this raw value can be negative. Rating clamps negative cumulative
	// quantities to zero before deriving billable usage.
	MeteredQuantity alpacadecimal.Decimal `json:"meteredQuantity"`
}

func (r RecognizedRevenueBase) Validate() error {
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

	if err := r.CreditsAllocated.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("credits allocated: %w", err))
	}

	if r.DetailedLines.IsPresent() {
		if err := r.DetailedLines.OrEmpty().Validate(); err != nil {
			errs = append(errs, fmt.Errorf("detailed lines: %w", err))
		}
	}

	if err := r.Totals.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("totals: %w", err))
	}

	if r.ServicePeriodTo.IsZero() {
		errs = append(errs, fmt.Errorf("service period to must be set"))
	}

	if r.PriorRecognizedRevenueID != nil {
		if err := r.PriorRecognizedRevenueID.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("prior recognized revenue id: %w", err))
		}

		if r.PriorRecognizedRevenueID.Namespace != r.ID.Namespace {
			errs = append(errs, fmt.Errorf("prior recognized revenue namespace must match recognized revenue namespace"))
		}

		if *r.PriorRecognizedRevenueID == r.ID {
			errs = append(errs, fmt.Errorf("prior recognized revenue id cannot reference the recognized revenue itself"))
		}
	}

	if r.RealizationRunID != nil {
		if err := r.RealizationRunID.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("realization run id: %w", err))
		}

		if r.RealizationRunID.Namespace != r.ID.Namespace {
			errs = append(errs, fmt.Errorf("realization run namespace must match recognized revenue namespace"))
		}
	}

	if r.StoredAtLT.IsZero() {
		errs = append(errs, fmt.Errorf("stored at lt must be set"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// CreditThenInvoiceRecognizedRevenue is the recognized revenue of a credit-then-invoice
// charge.
type CreditThenInvoiceRecognizedRevenue struct {
	RecognizedRevenueBase

	InvoiceUsage *invoicedusage.AccruedUsage `json:"invoicedUsage"`
}

func (r CreditThenInvoiceRecognizedRevenue) Validate() error {
	var errs []error

	if err := r.RecognizedRevenueBase.Validate(); err != nil {
		errs = append(errs, err)
	}

	if r.InvoiceUsage != nil {
		if err := r.InvoiceUsage.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invoice usage: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// CreditsOnlyRecognizedRevenue is the recognized revenue of a credit-only
// charge. Credits cover the whole rated amount, so nothing is accrued in fiat.
type CreditsOnlyRecognizedRevenue struct {
	RecognizedRevenueBase
}

func (r CreditsOnlyRecognizedRevenue) Validate() error {
	return r.RecognizedRevenueBase.Validate()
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
