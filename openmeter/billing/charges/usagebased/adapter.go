package usagebased

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/costbasis"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/creditrealization"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/invoicedusage"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/payment"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/models"
)

type Adapter interface {
	RealizationRunAdapter
	RealizationRunCreditAllocationAdapter
	RealizationRunInvoiceUsageAdapter
	RealizationRunPaymentAdapter
	ChargeAdapter
	SubscriptionReferenceAdapter
	ChargeCostBasisAdapter

	entutils.TxCreator
}

type SubscriptionReferenceAdapter interface {
	UpdateSubscriptionReference(ctx context.Context, input meta.UpdateSubscriptionReferenceInput) error
}

type ChargeCostBasisAdapter interface {
	SetResolvedCostBasis(ctx context.Context, input costbasis.SetResolvedCostBasisInput) (costbasis.CostBasis, error)
}

type ChargeAdapter interface {
	CreateCharges(ctx context.Context, charges CreateChargesAdapterInput) ([]Charge, error)
	UpdateCharge(ctx context.Context, charge ChargeBase) (ChargeBase, error)
	UpdateChargeValidationIssues(ctx context.Context, input UpdateChargeValidationIssuesInput) error
	CreateChargeOverride(ctx context.Context, charge ChargeBase, override IntentMutableFields) (ChargeBase, error)
	DeleteChargeOverride(ctx context.Context, charge ChargeBase) (ChargeBase, error)
	DeleteCharge(ctx context.Context, charge ChargeAccessor) error
	GetByIDs(ctx context.Context, input GetByIDsInput) ([]Charge, error)
	GetByID(ctx context.Context, input GetByIDInput) (Charge, error)
}

type CreateIntentAdapterInput struct {
	Intent      OverridableIntent
	Annotations models.Annotations `json:"annotations"`

	FeatureID           string
	RatingEngine        RatingEngine
	ResolvedCostBasis   *costbasis.State
	ValidationIssues    billing.ValidationIssues
	InitialAdvanceAfter *time.Time
}

func (i CreateIntentAdapterInput) Validate() error {
	var errs []error

	if err := i.Intent.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := i.RatingEngine.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("rating engine: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type CreateChargesAdapterInput struct {
	Namespace string
	Intents   []CreateIntentAdapterInput
}

func (i CreateChargesAdapterInput) Validate() error {
	var errs []error

	if i.Namespace == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	for idx, intent := range i.Intents {
		if err := intent.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("intent [%d]: %w", idx, err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type UpdateChargeValidationIssuesInput struct {
	ChargeID         meta.ChargeID
	ValidationIssues billing.ValidationIssues
}

func (i UpdateChargeValidationIssuesInput) Validate() error {
	var errs []error

	if err := i.ChargeID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge ID: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type RealizationRunAdapter interface {
	CreateRealizationRun(ctx context.Context, chargeID meta.ChargeID, input CreateRealizationRunAdapterInput) (RealizationRevenueRecord, error)
	UpdateRealizationRun(ctx context.Context, input UpdateRealizationRunInput) (RealizationRunBase, error)
	UpsertRunDetailedLines(ctx context.Context, input UpsertRunDetailedLinesInput) error
	FetchDetailedLines(ctx context.Context, charge Charge) (Charge, error)
}

type CreateRealizationRunAdapterInput struct {
	CreateRealizationRunInput

	SettlementMode productcatalog.SettlementMode
	PriorRunID     *RealizationRunID
}

var _ models.Validator = (*CreateRealizationRunAdapterInput)(nil)

func (i CreateRealizationRunAdapterInput) Validate() error {
	var errs []error

	if err := i.CreateRealizationRunInput.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := i.SettlementMode.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("settlement mode: %w", err))
	}

	if i.PriorRunID != nil {
		if err := i.PriorRunID.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("prior run id: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type RealizationRunCreditAllocationAdapter interface {
	CreateChargeCurrencyCreditRealizations(ctx context.Context, input CreateCreditRealizationsInput) (creditrealization.Realizations, error)
	CreateFiatOverageCreditRealizations(ctx context.Context, input CreateCreditRealizationsInput) (creditrealization.Realizations, error)
}

type CreateCreditRealizationsInput struct {
	RunID              RealizationRunID
	CreditRealizations creditrealization.CreateInputs
}

func (i CreateCreditRealizationsInput) Validate() error {
	var errs []error

	if err := i.RunID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run ID: %w", err))
	}

	if err := i.CreditRealizations.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("credit realizations: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type RealizationRunInvoiceUsageAdapter interface {
	CreateRunInvoicedUsage(ctx context.Context, runID RealizationRunID, invoicedUsage invoicedusage.AccruedUsage) (invoicedusage.AccruedUsage, error)
	DeleteRunInvoicedUsage(ctx context.Context, id models.NamespacedID) error
}

type RealizationRunPaymentAdapter interface {
	CreateRunPayment(ctx context.Context, runID RealizationRunID, in payment.InvoicedCreate) (payment.Invoiced, error)
	UpdateRunPayment(ctx context.Context, in payment.Invoiced) (payment.Invoiced, error)
}

var (
	_ RealizationRevenueRecord = CreditThenInvoiceRealizationRevenueRecord{}
	_ RealizationRevenueRecord = CreditsOnlyRealizationRevenueRecord{}
)

// RealizationRevenueRecord is a realization run together with the recognized
// revenue record stored in the same row, of either settlement mode.
type RealizationRevenueRecord interface {
	GetRunID() RealizationRunID
}

type CreditThenInvoiceRealizationRevenueRecords []CreditThenInvoiceRealizationRevenueRecord

func (r CreditThenInvoiceRealizationRevenueRecords) RealizationRuns() []CreditThenInvoiceRealizationRun {
	return lo.Map(r, func(run CreditThenInvoiceRealizationRevenueRecord, _ int) CreditThenInvoiceRealizationRun {
		return run.RealizationRun
	})
}

func (r CreditThenInvoiceRealizationRevenueRecords) RecognizedRevenues() []CreditThenInvoiceRecognizedRevenue {
	return lo.Map(r, func(run CreditThenInvoiceRealizationRevenueRecord, _ int) CreditThenInvoiceRecognizedRevenue {
		return run.RecognizedRevenue
	})
}

type CreditThenInvoiceRealizationRevenueRecord struct {
	RealizationRun    CreditThenInvoiceRealizationRun
	RecognizedRevenue CreditThenInvoiceRecognizedRevenue
}

func (r CreditThenInvoiceRealizationRevenueRecord) GetRunID() RealizationRunID {
	return r.RealizationRun.ID
}

// Validate checks that the realization run includes the recognized revenue
// record, so the two cannot be paired by mistake.
func (r CreditThenInvoiceRealizationRevenueRecord) Validate() error {
	if !slices.Contains(r.RealizationRun.IncludesRecognizedRevenueFrom, r.RecognizedRevenue.ID) {
		return models.NewGenericValidationError(
			fmt.Errorf("realization run %s does not include recognized revenue %s", r.RealizationRun.ID.ID, r.RecognizedRevenue.ID.ID),
		)
	}

	return nil
}

type CreditsOnlyRealizationRevenueRecords []CreditsOnlyRealizationRevenueRecord

func (r CreditsOnlyRealizationRevenueRecords) RealizationRuns() []CreditsOnlyRealizationRun {
	return lo.Map(r, func(run CreditsOnlyRealizationRevenueRecord, _ int) CreditsOnlyRealizationRun {
		return run.RealizationRun
	})
}

func (r CreditsOnlyRealizationRevenueRecords) RecognizedRevenues() []CreditsOnlyRecognizedRevenue {
	return lo.Map(r, func(run CreditsOnlyRealizationRevenueRecord, _ int) CreditsOnlyRecognizedRevenue {
		return run.RecognizedRevenue
	})
}

type CreditsOnlyRealizationRevenueRecord struct {
	RealizationRun    CreditsOnlyRealizationRun
	RecognizedRevenue CreditsOnlyRecognizedRevenue
}

func (r CreditsOnlyRealizationRevenueRecord) GetRunID() RealizationRunID {
	return r.RealizationRun.ID
}
