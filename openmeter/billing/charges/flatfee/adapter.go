package flatfee

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/costbasis"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/creditrealization"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/invoicedusage"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/payment"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type Adapter interface {
	ChargeAdapter
	SubscriptionReferenceAdapter
	ChargeDetailedLineAdapter
	ChargeCreditAllocationAdapter
	ChargeRunAdapter
	ChargeInvoicedUsageAdapter
	ChargePaymentAdapter
	ChargeCostBasisAdapter

	entutils.TxCreator
}

type ChargeCostBasisAdapter interface {
	SetResolvedCostBasis(ctx context.Context, input costbasis.SetResolvedCostBasisInput) (costbasis.CostBasis, error)
}

type ChargeAdapter interface {
	CreateCharges(ctx context.Context, charges CreateChargesInput) ([]Charge, error)

	UpdateCharge(ctx context.Context, charge ChargeBase) (ChargeBase, error)
	CreateChargeOverride(ctx context.Context, charge ChargeBase, override IntentMutableFields) (ChargeBase, error)
	DeleteChargeOverride(ctx context.Context, charge ChargeBase) (ChargeBase, error)
	DeleteCharge(ctx context.Context, charge Charge) error
	GetByIDs(ctx context.Context, ids GetByIDsInput) ([]Charge, error)
	GetByID(ctx context.Context, id GetByIDInput) (Charge, error)
	ListByCustomer(ctx context.Context, input ListByCustomerInput) ([]Charge, error)
}

type SubscriptionReferenceAdapter interface {
	UpdateSubscriptionReference(ctx context.Context, input meta.UpdateSubscriptionReferenceInput) error
}

type ChargeDetailedLineAdapter interface {
	UpsertDetailedLines(ctx context.Context, runID RealizationRunID, lines DetailedLines) error
	FetchDetailedLines(ctx context.Context, charge Charge) (Charge, error)
}

type ChargeInvoicedUsageAdapter interface {
	CreateInvoicedUsage(ctx context.Context, input CreateInvoicedUsageInput) (invoicedusage.AccruedUsage, error)
	DeleteInvoicedUsage(ctx context.Context, id models.NamespacedID) error
}

type ChargeRunAdapter interface {
	CreateCurrentRun(ctx context.Context, input CreateCurrentRunInput) (RealizationRunBase, error)
	UpdateRealizationRun(ctx context.Context, input UpdateRealizationRunInput) (RealizationRunBase, error)
	DetachCurrentRun(ctx context.Context, chargeID meta.ChargeID) error
}

type ChargeCreditAllocationAdapter interface {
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

type ChargePaymentAdapter interface {
	CreatePayment(ctx context.Context, runID RealizationRunID, paymentSettlement payment.InvoicedCreate) (payment.Invoiced, error)
	UpdatePayment(ctx context.Context, paymentSettlement payment.Invoiced) (payment.Invoiced, error)
}

type CreateCurrentRunInput struct {
	Charge                    ChargeBase
	ServicePeriod             timeutil.ClosedPeriod
	AmountAfterProration      alpacadecimal.Decimal
	NoFiatTransactionRequired bool
	Immutable                 bool
	LineID                    *string
	InvoiceID                 *string
}

func (i CreateCurrentRunInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.ServicePeriod.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("service period: %w", err))
	}

	if i.AmountAfterProration.IsNegative() {
		errs = append(errs, fmt.Errorf("amount after proration cannot be negative"))
	}

	if i.LineID != nil && *i.LineID == "" {
		errs = append(errs, fmt.Errorf("line id must be non-empty"))
	}

	if i.InvoiceID != nil && *i.InvoiceID == "" {
		errs = append(errs, fmt.Errorf("invoice id must be non-empty"))
	}

	if (i.LineID == nil) != (i.InvoiceID == nil) {
		errs = append(errs, fmt.Errorf("line id and invoice id must be provided together"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type CreateInvoicedUsageInput struct {
	RunID         RealizationRunID
	LineID        string
	InvoiceID     string
	InvoicedUsage invoicedusage.AccruedUsage
}

func (i CreateInvoicedUsageInput) Validate() error {
	var errs []error

	if err := i.RunID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run ID: %w", err))
	}

	if i.InvoiceID == "" {
		errs = append(errs, fmt.Errorf("invoice ID is required"))
	}

	if i.LineID == "" {
		errs = append(errs, fmt.Errorf("line ID is required"))
	}

	if err := i.InvoicedUsage.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invoiced usage: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type IntentWithInitialStatus struct {
	Intent Intent

	FeatureID                 *string
	InitialStatus             Status
	InitialAdvanceAfter       *time.Time
	AmountAfterProration      alpacadecimal.Decimal
	NoFiatTransactionRequired bool
	ResolvedCostBasis         *costbasis.State
}

func (i IntentWithInitialStatus) Validate() error {
	var errs []error
	if err := i.Intent.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("intent: %w", err))
	}

	if i.AmountAfterProration.IsNegative() {
		errs = append(errs, fmt.Errorf("amount after proration cannot be negative"))
	}

	if err := i.InitialStatus.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("initial status: %w", err))
	}

	if i.InitialAdvanceAfter != nil && i.InitialAdvanceAfter.IsZero() {
		errs = append(errs, fmt.Errorf("initial advance after cannot be zero"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type GetByIDsInput struct {
	Namespace string
	IDs       []string

	Expands meta.Expands
}

func (i GetByIDsInput) Validate() error {
	var errs []error

	if i.Namespace == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	for _, id := range i.IDs {
		if id == "" {
			errs = append(errs, errors.New("id is required"))
		}
	}

	if err := validateExpands(i.Expands); err != nil {
		errs = append(errs, fmt.Errorf("expands: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type ListByCustomerInput struct {
	Namespace   string
	CustomerID  string
	StatusNotIn []meta.ChargeStatus

	Expands meta.Expands
}

func (i ListByCustomerInput) Validate() error {
	var errs []error

	if i.Namespace == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if i.CustomerID == "" {
		errs = append(errs, errors.New("customer ID is required"))
	}

	if err := validateExpands(i.Expands); err != nil {
		errs = append(errs, fmt.Errorf("expands: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type GetByIDInput struct {
	ChargeID meta.ChargeID
	Expands  meta.Expands
}

func (i GetByIDInput) Validate() error {
	var errs []error
	if err := i.ChargeID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge ID: %w", err))
	}

	if err := validateExpands(i.Expands); err != nil {
		errs = append(errs, fmt.Errorf("expands: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type CreateChargesInput struct {
	Namespace string
	Intents   []IntentWithInitialStatus
}

func (i CreateChargesInput) Validate() error {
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

func validateExpands(expands meta.Expands) error {
	if err := expands.Validate(); err != nil {
		return err
	}

	if expands.Has(meta.ExpandDetailedLines) && !expands.Has(meta.ExpandRealizations) {
		return fmt.Errorf("%q requires %q", meta.ExpandDetailedLines, meta.ExpandRealizations)
	}

	if expands.Has(meta.ExpandDeletedRealizations) && !expands.Has(meta.ExpandRealizations) {
		return fmt.Errorf("%q requires %q", meta.ExpandDeletedRealizations, meta.ExpandRealizations)
	}

	return nil
}
