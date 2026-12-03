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

// RealizationRunID identifies a stored run row. The communicated usage and the
// recognized revenue record kept in that row share it.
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

// RealizationRunRow is the scalar state of a stored run row. One row holds the
// state of a communicated usage and of the recognized revenue it reports.
type RealizationRunRow struct {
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

func (r RealizationRunRow) Normalized() RealizationRunRow {
	r.StoredAtLT = meta.NormalizeTimestamp(r.StoredAtLT)
	r.ServicePeriodTo = meta.NormalizeTimestamp(r.ServicePeriodTo)

	return r
}

func (r RealizationRunRow) Validate() error {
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

// StoredRealizationRun is a run as the storage layer holds it: one row plus its
// child rows. The domain splits it into a communicated usage and a recognized
// revenue record, see Records.
type StoredRealizationRun struct {
	RealizationRunRow

	// Realizations
	CreditsAllocated              creditrealization.Realizations `json:"creditsAllocated"`
	FiatOverageCreditRealizations creditrealization.Realizations `json:"fiatOverageCreditRealizations"`
	InvoiceUsage                  *invoicedusage.AccruedUsage    `json:"invoicedUsage"`
	Payment                       *payment.Invoiced              `json:"payment"`
	// DetailedLines excludes taxes. Credit-then-invoice runs include credit
	// allocations, while credits-only runs retain their gross rated details.
	DetailedLines mo.Option[DetailedLines] `json:"detailedLines,omitzero"`
}

func (r StoredRealizationRun) Validate() error {
	var errs []error

	if err := r.RealizationRunRow.Validate(); err != nil {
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

// RealizationRunRecords are the communicated usage and the recognized revenue
// record that one stored run maps to. Services pass them around together while
// they work on a run, because rating, credit allocation and invoicing each
// touch both.
type RealizationRunRecords struct {
	Run               RealizationRun
	RecognizedRevenue RecognizedRevenue
}

func (r RealizationRunRecords) Validate() error {
	var errs []error

	if err := r.Run.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("realization run: %w", err))
	}

	if err := r.RecognizedRevenue.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("recognized revenue: %w", err))
	}

	if r.Run.SettlementMode() != r.RecognizedRevenue.SettlementMode() {
		errs = append(errs, fmt.Errorf("realization run and recognized revenue settlement modes must match"))
	}

	if !slices.Contains(r.Run.GetBase().IncludesRecognizedRevenueFrom, r.RecognizedRevenue.GetBase().ID) {
		errs = append(errs, fmt.Errorf("realization run must include the recognized revenue"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// RunID returns the ID of the stored row both records live in. Storage inputs
// are keyed by it.
func (r RealizationRunRecords) RunID() RealizationRunID {
	return RealizationRunID(r.Run.GetBase().ID)
}

// AsCreditThenInvoice returns both records as their credit-then-invoice
// variants.
func (r RealizationRunRecords) AsCreditThenInvoice() (CreditThenInvoiceCommunicatedUsage, CreditThenInvoiceRecognizedRevenue, error) {
	usage, err := r.Run.AsCreditThenInvoice()
	if err != nil {
		return CreditThenInvoiceCommunicatedUsage{}, CreditThenInvoiceRecognizedRevenue{}, err
	}

	revenue, err := r.RecognizedRevenue.AsCreditThenInvoice()
	if err != nil {
		return CreditThenInvoiceCommunicatedUsage{}, CreditThenInvoiceRecognizedRevenue{}, err
	}

	return usage, revenue, nil
}

// WithRow returns the records with the scalar state of their stored row
// replaced. Child data the row does not hold (credits, payment, invoiced
// usage, detailed lines) is kept.
func (r RealizationRunRecords) WithRow(row RealizationRunRow) (RealizationRunRecords, error) {
	stored, err := NewStoredRealizationRun(r.Run, RecognizedRevenues{r.RecognizedRevenue})
	if err != nil {
		return RealizationRunRecords{}, err
	}

	stored.RealizationRunRow = row

	return stored.Records(r.Run.SettlementMode())
}

// Records splits the stored run into its communicated usage and recognized
// revenue record. Both records share the row's ID and lifecycle timestamps, so
// deleting the row voids both.
func (r StoredRealizationRun) Records(settlementMode productcatalog.SettlementMode) (RealizationRunRecords, error) {
	usageID := CommunicatedUsageID(r.ID)
	revenueID := RecognizedRevenueID(r.ID)

	usageBase := CommunicatedUsageBase{
		ID:                            usageID,
		ManagedModel:                  r.ManagedModel,
		FeatureID:                     r.FeatureID,
		Type:                          r.Type,
		InitialType:                   r.InitialType,
		ServicePeriodTo:               r.ServicePeriodTo,
		IncludesRecognizedRevenueFrom: []RecognizedRevenueID{revenueID},
		Totals:                        r.Totals,
		DetailedLines:                 r.DetailedLines,
	}

	revenueBase := RecognizedRevenueBase{
		ID:                  revenueID,
		ManagedModel:        r.ManagedModel,
		FeatureID:           r.FeatureID,
		CreditsAllocated:    r.CreditsAllocated,
		DetailedLines:       r.DetailedLines,
		Totals:              r.Totals,
		ServicePeriodTo:     r.ServicePeriodTo,
		CommunicatedUsageID: &usageID,
		StoredAtLT:          r.StoredAtLT,
		MeteredQuantity:     r.MeteredQuantity,
	}

	if r.PriorRunID != nil {
		usageBase.PriorCommunicatedUsageID = lo.ToPtr(CommunicatedUsageID(*r.PriorRunID))
		revenueBase.PriorRecognizedRevenueID = lo.ToPtr(RecognizedRevenueID(*r.PriorRunID))
	}

	switch settlementMode {
	case productcatalog.CreditThenInvoiceSettlementMode:
		return RealizationRunRecords{
			Run: NewRealizationRun(CreditThenInvoiceCommunicatedUsage{
				CommunicatedUsageBase:                 usageBase,
				LineID:                                r.LineID,
				InvoiceID:                             r.InvoiceID,
				Payment:                               r.Payment,
				NoFiatTransactionRequired:             r.NoFiatTransactionRequired,
				Immutable:                             r.Immutable,
				FiatOverageCreditAllocationCompleted:  r.FiatOverageCreditAllocationCompleted,
				DetailedLinesIncludeCreditAllocations: r.DetailedLinesIncludeCreditAllocations,
			}),
			RecognizedRevenue: NewRecognizedRevenue(CreditThenInvoiceRecognizedRevenue{
				RecognizedRevenueBase:         revenueBase,
				FiatOverageCreditRealizations: r.FiatOverageCreditRealizations,
				InvoiceUsage:                  r.InvoiceUsage,
			}),
		}, nil
	case productcatalog.CreditOnlySettlementMode:
		// A credit-only record has no place for invoice data, so a stored run
		// carrying any would lose it here.
		if r.LineID != nil || r.InvoiceID != nil || r.Payment != nil || r.InvoiceUsage != nil || len(r.FiatOverageCreditRealizations) > 0 {
			return RealizationRunRecords{}, fmt.Errorf("credit only realization run %s cannot hold invoice data", r.ID.ID)
		}

		return RealizationRunRecords{
			Run:               NewRealizationRun(CreditOnlyCommunicatedUsage{CommunicatedUsageBase: usageBase}),
			RecognizedRevenue: NewRecognizedRevenue(CreditOnlyRecognizedRevenue{RecognizedRevenueBase: revenueBase}),
		}, nil
	}

	return RealizationRunRecords{}, fmt.Errorf("invalid settlement mode for realization run %s: %s", r.ID.ID, settlementMode)
}

// NewStoredRealizationRun joins a communicated usage with the recognized
// revenue records it includes into the stored form of the run.
//
// Storage keeps one recognized revenue record per run today. When a run
// includes several, the latest one supplies the cumulative snapshot
// (StoredAtLT, MeteredQuantity, invoiced usage), and the credits of all of
// them are listed oldest first.
func NewStoredRealizationRun(run RealizationRun, revenues RecognizedRevenues) (StoredRealizationRun, error) {
	usageBase := run.GetBase()

	latestRevenue, ok := revenues.Latest()
	if !ok {
		return StoredRealizationRun{}, fmt.Errorf("realization run %s has no recognized revenue", usageBase.ID.ID)
	}

	latestRevenueBase := latestRevenue.GetBase()

	stored := StoredRealizationRun{
		RealizationRunRow: RealizationRunRow{
			ID:              RealizationRunID(usageBase.ID),
			ManagedModel:    usageBase.ManagedModel,
			FeatureID:       usageBase.FeatureID,
			Type:            usageBase.Type,
			InitialType:     usageBase.InitialType,
			StoredAtLT:      latestRevenueBase.StoredAtLT,
			ServicePeriodTo: usageBase.ServicePeriodTo,
			MeteredQuantity: latestRevenueBase.MeteredQuantity,
			Totals:          usageBase.Totals,
		},
		CreditsAllocated: revenues.CreditsAllocated(),
		DetailedLines:    usageBase.DetailedLines,
	}

	if usageBase.PriorCommunicatedUsageID != nil {
		stored.PriorRunID = lo.ToPtr(RealizationRunID(*usageBase.PriorCommunicatedUsageID))
	}

	switch run.SettlementMode() {
	case productcatalog.CreditThenInvoiceSettlementMode:
		usage, err := run.AsCreditThenInvoice()
		if err != nil {
			return StoredRealizationRun{}, err
		}

		stored.LineID = usage.LineID
		stored.InvoiceID = usage.InvoiceID
		stored.Payment = usage.Payment
		stored.NoFiatTransactionRequired = usage.NoFiatTransactionRequired
		stored.Immutable = usage.Immutable
		stored.FiatOverageCreditAllocationCompleted = usage.FiatOverageCreditAllocationCompleted
		stored.DetailedLinesIncludeCreditAllocations = usage.DetailedLinesIncludeCreditAllocations

		latestInvoiced, err := latestRevenue.AsCreditThenInvoice()
		if err != nil {
			return StoredRealizationRun{}, err
		}

		stored.InvoiceUsage = latestInvoiced.InvoiceUsage

		stored.FiatOverageCreditRealizations, err = revenues.FiatOverageCreditRealizations()
		if err != nil {
			return StoredRealizationRun{}, err
		}
	case productcatalog.CreditOnlySettlementMode:
		// Credits cover a credit-only run in full, so it never needs a fiat
		// transaction.
		stored.NoFiatTransactionRequired = true
	default:
		return StoredRealizationRun{}, fmt.Errorf("invalid settlement mode for realization run %s: %s", usageBase.ID.ID, run.SettlementMode())
	}

	return stored, nil
}

type CommunicatedUsageID models.NamespacedID

func (i CommunicatedUsageID) Validate() error {
	return models.NamespacedID(i).Validate()
}

type RecognizedRevenueID models.NamespacedID

func (i RecognizedRevenueID) Validate() error {
	return models.NamespacedID(i).Validate()
}

// RealizationRun is the communicated usage: what the charge reported to the
// customer up to a service period end. Its variant follows the charge's
// settlement mode, because only credit-then-invoice charges have an invoice
// line to report on.
type RealizationRun struct {
	t productcatalog.SettlementMode

	creditThenInvoice *CreditThenInvoiceCommunicatedUsage
	creditOnly        *CreditOnlyCommunicatedUsage
}

func NewRealizationRun[T CreditThenInvoiceCommunicatedUsage | CreditOnlyCommunicatedUsage](usage T) RealizationRun {
	switch v := any(usage).(type) {
	case CreditThenInvoiceCommunicatedUsage:
		return RealizationRun{
			t:                 productcatalog.CreditThenInvoiceSettlementMode,
			creditThenInvoice: &v,
		}
	case CreditOnlyCommunicatedUsage:
		return RealizationRun{
			t:          productcatalog.CreditOnlySettlementMode,
			creditOnly: &v,
		}
	}

	return RealizationRun{}
}

func (r RealizationRun) SettlementMode() productcatalog.SettlementMode {
	return r.t
}

func (r RealizationRun) Validate() error {
	switch r.t {
	case productcatalog.CreditThenInvoiceSettlementMode:
		if r.creditThenInvoice == nil {
			return models.NewGenericValidationError(fmt.Errorf("credit then invoice communicated usage is nil"))
		}

		return r.creditThenInvoice.Validate()
	case productcatalog.CreditOnlySettlementMode:
		if r.creditOnly == nil {
			return models.NewGenericValidationError(fmt.Errorf("credit only communicated usage is nil"))
		}

		return r.creditOnly.Validate()
	}

	return models.NewGenericValidationError(fmt.Errorf("invalid communicated usage settlement mode: %s", r.t))
}

func (r RealizationRun) AsCreditThenInvoice() (CreditThenInvoiceCommunicatedUsage, error) {
	if r.t != productcatalog.CreditThenInvoiceSettlementMode {
		return CreditThenInvoiceCommunicatedUsage{}, fmt.Errorf("communicated usage is not a credit then invoice communicated usage")
	}

	if r.creditThenInvoice == nil {
		return CreditThenInvoiceCommunicatedUsage{}, fmt.Errorf("credit then invoice communicated usage is nil")
	}

	return *r.creditThenInvoice, nil
}

func (r RealizationRun) AsCreditOnly() (CreditOnlyCommunicatedUsage, error) {
	if r.t != productcatalog.CreditOnlySettlementMode {
		return CreditOnlyCommunicatedUsage{}, fmt.Errorf("communicated usage is not a credit only communicated usage")
	}

	if r.creditOnly == nil {
		return CreditOnlyCommunicatedUsage{}, fmt.Errorf("credit only communicated usage is nil")
	}

	return *r.creditOnly, nil
}

// GetBase returns the fields every communicated usage has, so rating history
// and balance code can read a run without knowing its settlement mode. An
// uninitialized run yields the zero base; Validate reports that case.
func (r RealizationRun) GetBase() CommunicatedUsageBase {
	switch {
	case r.creditThenInvoice != nil:
		return r.creditThenInvoice.CommunicatedUsageBase
	case r.creditOnly != nil:
		return r.creditOnly.CommunicatedUsageBase
	}

	return CommunicatedUsageBase{}
}

// WithBase returns the run with its shared fields replaced, keeping the
// settlement-mode specific ones.
func (r RealizationRun) WithBase(base CommunicatedUsageBase) RealizationRun {
	switch {
	case r.creditThenInvoice != nil:
		usage := *r.creditThenInvoice
		usage.CommunicatedUsageBase = base

		return NewRealizationRun(usage)
	case r.creditOnly != nil:
		usage := *r.creditOnly
		usage.CommunicatedUsageBase = base

		return NewRealizationRun(usage)
	}

	return r
}

// IsVoidedBillingHistory reports whether this run must be ignored as billing
// history. Deleted runs were already cleaned up through billing; unsupported
// credit-note runs are retained for audit even though the invoice line should
// have been removed once prorating/credit-note support exists.
func (r RealizationRun) IsVoidedBillingHistory() bool {
	return r.GetBase().IsVoidedBillingHistory()
}

type CommunicatedUsageBase struct {
	ID CommunicatedUsageID
	models.ManagedModel
	FeatureID string `json:"featureId"`

	Type        RealizationRunType `json:"type"`
	InitialType RealizationRunType `json:"initialType"`

	// ServicePeriodTo is the end of the service period for the realization run.
	ServicePeriodTo time.Time `json:"servicePeriodTo"`
	// PriorCommunicatedUsageID identifies the preceding non-voided communicated
	// usage. It is nil for the first one.
	PriorCommunicatedUsageID *CommunicatedUsageID

	// IncludesRecognizedRevenueFrom lists the recognized revenue records this
	// communicated usage reports, oldest first.
	IncludesRecognizedRevenueFrom []RecognizedRevenueID

	// Totals includes credit allocations and excludes taxes.
	Totals totals.DeltaTotals `json:"totals"`

	// DetailedLines excludes taxes. Credit-then-invoice runs include credit
	// allocations, while credits-only runs retain their gross rated details.
	DetailedLines mo.Option[DetailedLines] `json:"detailedLines,omitzero"`
}

func (u CommunicatedUsageBase) Validate() error {
	var errs []error

	if err := u.ID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("namespaced id: %w", err))
	}

	if err := u.ManagedModel.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("managed model: %w", err))
	}

	if u.FeatureID == "" {
		errs = append(errs, fmt.Errorf("feature id must be set"))
	}

	if err := u.Type.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("type: %w", err))
	}

	if err := u.InitialType.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("initial type: %w", err))
	}

	if u.InitialType == RealizationRunTypeInvalidDueToUnsupportedCreditNote {
		errs = append(errs, fmt.Errorf("initial type cannot be %s", RealizationRunTypeInvalidDueToUnsupportedCreditNote))
	}

	if u.ServicePeriodTo.IsZero() {
		errs = append(errs, fmt.Errorf("service period to must be set"))
	}

	if u.PriorCommunicatedUsageID != nil {
		if err := u.PriorCommunicatedUsageID.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("prior run id: %w", err))
		}

		if u.PriorCommunicatedUsageID.Namespace != u.ID.Namespace {
			errs = append(errs, fmt.Errorf("prior run namespace must match run namespace"))
		}

		if *u.PriorCommunicatedUsageID == u.ID {
			errs = append(errs, fmt.Errorf("prior run id cannot reference the run itself"))
		}
	}

	for idx, recognizedRevenueID := range u.IncludesRecognizedRevenueFrom {
		if err := recognizedRevenueID.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("includes recognized revenue from[%d]: %w", idx, err))
		}

		if recognizedRevenueID.Namespace != u.ID.Namespace {
			errs = append(errs, fmt.Errorf("includes recognized revenue from[%d]: namespace must match communicated usage namespace", idx))
		}
	}

	if err := u.Totals.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("totals: %w", err))
	}

	if u.DetailedLines.IsPresent() {
		if err := u.DetailedLines.OrEmpty().Validate(); err != nil {
			errs = append(errs, fmt.Errorf("detailed lines: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// IsVoidedBillingHistory reports whether this communicated usage must be
// ignored as billing history.
func (u CommunicatedUsageBase) IsVoidedBillingHistory() bool {
	// Unsupported-credit-note runs are kept for audit because the invoice line
	// could not be deleted without prorating/credit-note support, but future
	// rating and balance calculations must not count them as billing history.
	if u.Type.IsVoidedBillingHistory() {
		return true
	}

	// Deleted realizations were already cleaned up through billing and no
	// longer represent invoice or ledger history.
	return u.DeletedAt != nil
}

// CreditThenInvoiceCommunicatedUsage is the communicated usage of a
// credit-then-invoice charge. It belongs to an invoice line.
type CreditThenInvoiceCommunicatedUsage struct {
	CommunicatedUsageBase

	// LineID and InvoiceID are set when the run is created. They stay pointers
	// because storage clears them if the invoice or line row is removed.
	LineID    *string `json:"lineId,omitempty"`
	InvoiceID *string `json:"invoiceId,omitempty"`

	Payment *payment.Invoiced `json:"payment"`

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

func (u CreditThenInvoiceCommunicatedUsage) Validate() error {
	var errs []error

	if err := u.CommunicatedUsageBase.Validate(); err != nil {
		errs = append(errs, err)
	}

	if u.LineID != nil && *u.LineID == "" {
		errs = append(errs, fmt.Errorf("line id must be non-empty"))
	}

	if u.InvoiceID != nil && *u.InvoiceID == "" {
		errs = append(errs, fmt.Errorf("invoice id must be non-empty"))
	}

	if u.Payment != nil {
		if err := u.Payment.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("payment: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// CreditOnlyCommunicatedUsage is the communicated usage of a credit-only
// charge. There is no invoice, so it carries no line, payment, or issuance
// state.
type CreditOnlyCommunicatedUsage struct {
	CommunicatedUsageBase
}

func (u CreditOnlyCommunicatedUsage) Validate() error {
	var errs []error

	if err := u.CommunicatedUsageBase.Validate(); err != nil {
		errs = append(errs, err)
	}

	if u.Type != RealizationRunTypeFinalRealization {
		errs = append(errs, fmt.Errorf("type must be %s for a credit only communicated usage", RealizationRunTypeFinalRealization))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type RealizationRuns []RealizationRun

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
		runBase, latestBase := run.GetBase(), latest.GetBase()

		if c := meta.NormalizeTimestamp(runBase.ServicePeriodTo).Compare(meta.NormalizeTimestamp(latestBase.ServicePeriodTo)); c != 0 {
			return c > 0
		}

		return runBase.CreatedAt.After(latestBase.CreatedAt)
	}), true
}

// PriorRunIDForNextRun returns the most recently created run that still
// represents effective billing history. A nil result identifies the first
// effective run.
func (r RealizationRuns) PriorRunIDForNextRun() *CommunicatedUsageID {
	nonVoidedRuns := r.WithoutVoidedBillingHistory()
	if len(nonVoidedRuns) == 0 {
		return nil
	}

	priorRun := lo.MaxBy(nonVoidedRuns, func(run RealizationRun, latest RealizationRun) bool {
		runBase, latestBase := run.GetBase(), latest.GetBase()

		if c := runBase.CreatedAt.Compare(latestBase.CreatedAt); c != 0 {
			return c > 0
		}

		return runBase.ID.ID > latestBase.ID.ID
	})

	return lo.ToPtr(priorRun.GetBase().ID)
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
		return run.GetBase().Totals.Totals
	})...)
}

func (r RealizationRuns) GetByID(id string) (RealizationRun, error) {
	for _, run := range r {
		if run.GetBase().ID.ID == id {
			return run, nil
		}
	}

	return RealizationRun{}, fmt.Errorf("realization run not found [id=%s]", id)
}

func (r RealizationRuns) GetByLineID(lineID string) (RealizationRun, error) {
	run, found := lo.Find(r, func(run RealizationRun) bool {
		usage, err := run.AsCreditThenInvoice()

		return err == nil && usage.LineID != nil && *usage.LineID == lineID
	})
	if found {
		return run, nil
	}

	return RealizationRun{}, fmt.Errorf("realization run not found [line_id=%s]", lineID)
}

func (r RealizationRuns) Without(id CommunicatedUsageID) RealizationRuns {
	return lo.Filter(r, func(run RealizationRun, _ int) bool {
		return run.GetBase().ID != id
	})
}

func (r *RealizationRuns) SetRealizationRun(updatedRun RealizationRun) error {
	updatedID := updatedRun.GetBase().ID.ID

	for idx, realizationRun := range *r {
		if realizationRun.GetBase().ID.ID == updatedID {
			(*r)[idx] = updatedRun
			return nil
		}
	}

	return fmt.Errorf("realization run not found [id=%s]", updatedID)
}

// RecognizedRevenue is what was rated and booked up to a service period end.
// Its variant follows the charge's settlement mode, because only
// credit-then-invoice charges accrue invoiced usage and fiat overage credits.
type RecognizedRevenue struct {
	t productcatalog.SettlementMode

	creditThenInvoice *CreditThenInvoiceRecognizedRevenue
	creditOnly        *CreditOnlyRecognizedRevenue
}

func NewRecognizedRevenue[T CreditThenInvoiceRecognizedRevenue | CreditOnlyRecognizedRevenue](revenue T) RecognizedRevenue {
	switch v := any(revenue).(type) {
	case CreditThenInvoiceRecognizedRevenue:
		return RecognizedRevenue{
			t:                 productcatalog.CreditThenInvoiceSettlementMode,
			creditThenInvoice: &v,
		}
	case CreditOnlyRecognizedRevenue:
		return RecognizedRevenue{
			t:          productcatalog.CreditOnlySettlementMode,
			creditOnly: &v,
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
		if r.creditOnly == nil {
			return models.NewGenericValidationError(fmt.Errorf("credit only recognized revenue is nil"))
		}

		return r.creditOnly.Validate()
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

func (r RecognizedRevenue) AsCreditOnly() (CreditOnlyRecognizedRevenue, error) {
	if r.t != productcatalog.CreditOnlySettlementMode {
		return CreditOnlyRecognizedRevenue{}, fmt.Errorf("recognized revenue is not a credit only recognized revenue")
	}

	if r.creditOnly == nil {
		return CreditOnlyRecognizedRevenue{}, fmt.Errorf("credit only recognized revenue is nil")
	}

	return *r.creditOnly, nil
}

// GetBase returns the fields every recognized revenue record has, so rating
// history and balance code can read a record without knowing its settlement
// mode. An uninitialized record yields the zero base; Validate reports that
// case.
func (r RecognizedRevenue) GetBase() RecognizedRevenueBase {
	switch {
	case r.creditThenInvoice != nil:
		return r.creditThenInvoice.RecognizedRevenueBase
	case r.creditOnly != nil:
		return r.creditOnly.RecognizedRevenueBase
	}

	return RecognizedRevenueBase{}
}

// WithBase returns the record with its shared fields replaced, keeping the
// settlement-mode specific ones.
func (r RecognizedRevenue) WithBase(base RecognizedRevenueBase) RecognizedRevenue {
	switch {
	case r.creditThenInvoice != nil:
		revenue := *r.creditThenInvoice
		revenue.RecognizedRevenueBase = base

		return NewRecognizedRevenue(revenue)
	case r.creditOnly != nil:
		revenue := *r.creditOnly
		revenue.RecognizedRevenueBase = base

		return NewRecognizedRevenue(revenue)
	}

	return r
}

type RecognizedRevenueBase struct {
	ID RecognizedRevenueID
	models.ManagedModel
	FeatureID string `json:"featureId"`

	CreditsAllocated creditrealization.Realizations `json:"creditsAllocated"`

	// DetailedLines excludes taxes. Credit-then-invoice runs include credit
	// allocations, while credits-only runs retain their gross rated details.
	DetailedLines mo.Option[DetailedLines] `json:"detailedLines,omitzero"`
	// Totals includes credit allocations and excludes taxes.
	Totals totals.DeltaTotals `json:"totals"`

	ServicePeriodTo          time.Time `json:"servicePeriodTo"`
	PriorRecognizedRevenueID *RecognizedRevenueID
	// CommunicatedUsageID is the communicated usage that includes this record.
	// It is nil while no communicated usage has reported the record yet.
	CommunicatedUsageID *CommunicatedUsageID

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

	if r.CommunicatedUsageID != nil {
		if err := r.CommunicatedUsageID.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("communicated usage id: %w", err))
		}

		if r.CommunicatedUsageID.Namespace != r.ID.Namespace {
			errs = append(errs, fmt.Errorf("communicated usage namespace must match recognized revenue namespace"))
		}
	}

	if r.StoredAtLT.IsZero() {
		errs = append(errs, fmt.Errorf("stored at lt must be set"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// CreditThenInvoiceRecognizedRevenue is the recognized revenue of a
// credit-then-invoice charge.
type CreditThenInvoiceRecognizedRevenue struct {
	RecognizedRevenueBase

	FiatOverageCreditRealizations creditrealization.Realizations `json:"fiatOverageCreditRealizations"`
	InvoiceUsage                  *invoicedusage.AccruedUsage    `json:"invoicedUsage"`
}

func (r CreditThenInvoiceRecognizedRevenue) Validate() error {
	var errs []error

	if err := r.RecognizedRevenueBase.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := r.FiatOverageCreditRealizations.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("fiat overage credit realizations: %w", err))
	}

	if r.InvoiceUsage != nil {
		if err := r.InvoiceUsage.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invoice usage: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// CreditOnlyRecognizedRevenue is the recognized revenue of a credit-only
// charge. Credits cover the whole rated amount, so nothing is accrued in fiat.
type CreditOnlyRecognizedRevenue struct {
	RecognizedRevenueBase
}

func (r CreditOnlyRecognizedRevenue) Validate() error {
	return r.RecognizedRevenueBase.Validate()
}

type RecognizedRevenues []RecognizedRevenue

func (r RecognizedRevenues) Validate() error {
	var errs []error
	for idx, revenue := range r {
		if err := revenue.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("recognized revenue[%d]: %w", idx, err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// Latest returns the record with the latest service-period end, which holds
// the newest cumulative snapshot. Ties are resolved by creation time.
func (r RecognizedRevenues) Latest() (RecognizedRevenue, bool) {
	if len(r) == 0 {
		return RecognizedRevenue{}, false
	}

	return lo.MaxBy(r, func(revenue RecognizedRevenue, latest RecognizedRevenue) bool {
		revenueBase, latestBase := revenue.GetBase(), latest.GetBase()

		if c := meta.NormalizeTimestamp(revenueBase.ServicePeriodTo).Compare(meta.NormalizeTimestamp(latestBase.ServicePeriodTo)); c != 0 {
			return c > 0
		}

		return revenueBase.CreatedAt.After(latestBase.CreatedAt)
	}), true
}

// CreditsAllocated returns the charge-currency credit realizations of every
// record, in record order.
func (r RecognizedRevenues) CreditsAllocated() creditrealization.Realizations {
	var out creditrealization.Realizations
	for _, revenue := range r {
		out = append(out, revenue.GetBase().CreditsAllocated...)
	}

	return out
}

// FiatOverageCreditRealizations returns the settlement-fiat credit
// realizations of every record, in record order. Only credit-then-invoice
// records have them.
func (r RecognizedRevenues) FiatOverageCreditRealizations() (creditrealization.Realizations, error) {
	var out creditrealization.Realizations
	for _, revenue := range r {
		invoiced, err := revenue.AsCreditThenInvoice()
		if err != nil {
			return nil, err
		}

		out = append(out, invoiced.FiatOverageCreditRealizations...)
	}

	return out, nil
}

func (r RecognizedRevenues) GetByID(id string) (RecognizedRevenue, error) {
	for _, revenue := range r {
		if revenue.GetBase().ID.ID == id {
			return revenue, nil
		}
	}

	return RecognizedRevenue{}, fmt.Errorf("recognized revenue not found [id=%s]", id)
}

func (r RecognizedRevenues) Without(id RecognizedRevenueID) RecognizedRevenues {
	return lo.Filter(r, func(revenue RecognizedRevenue, _ int) bool {
		return revenue.GetBase().ID != id
	})
}

func (r *RecognizedRevenues) SetRecognizedRevenue(updatedRevenue RecognizedRevenue) error {
	updatedID := updatedRevenue.GetBase().ID.ID

	for idx, revenue := range *r {
		if revenue.GetBase().ID.ID == updatedID {
			(*r)[idx] = updatedRevenue
			return nil
		}
	}

	return fmt.Errorf("recognized revenue not found [id=%s]", updatedID)
}
