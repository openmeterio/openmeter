package usagebased

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/creditrealization"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/ledgertransaction"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type CreditsOnlyUsageAccruedInput struct {
	Charge           Charge                `json:"charge"`
	Run              RealizationRunBase    `json:"run"`
	BookedAt         time.Time             `json:"bookedAt"`
	AmountToAllocate alpacadecimal.Decimal `json:"amountToAllocate"`
}

func (i CreditsOnlyUsageAccruedInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.Run.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	if i.BookedAt.IsZero() {
		errs = append(errs, fmt.Errorf("booked at is required"))
	}

	if !i.AmountToAllocate.IsPositive() {
		errs = append(errs, fmt.Errorf("amount to allocate must be positive"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type CreditsOnlyUsageAccruedCorrectionInput struct {
	Charge   Charge             `json:"charge"`
	Run      RealizationRunBase `json:"run"`
	BookedAt time.Time          `json:"bookedAt"`

	Corrections                  creditrealization.CorrectionRequest         `json:"corrections"`
	LineageSegmentsByRealization legacylineage.ActiveSegmentsByRealizationID `json:"-"`
}

func (i CreditsOnlyUsageAccruedCorrectionInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.Run.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	if i.BookedAt.IsZero() {
		errs = append(errs, fmt.Errorf("booked at is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (i CreditsOnlyUsageAccruedCorrectionInput) ValidateWith(currency currencyx.Currency) error {
	var errs []error

	if err := i.Validate(); err != nil {
		return err
	}

	if currency == nil {
		errs = append(errs, fmt.Errorf("currency is required"))
	}

	if currency != nil {
		if err := i.Corrections.ValidateWith(currency); err != nil {
			errs = append(errs, fmt.Errorf("corrections: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type AllocateFiatOverageCreditsInput struct {
	Charge Charge                          `json:"charge"`
	Run    CreditThenInvoiceRealizationRun `json:"run"`

	BookedAt time.Time `json:"bookedAt"`

	// AmountToAllocate is denominated in the settlement fiat currency.
	AmountToAllocate alpacadecimal.Decimal `json:"amountToAllocate"`
}

func (i AllocateFiatOverageCreditsInput) GetFiatCurrency() (*currencyx.FiatCurrency, error) {
	chargeAccessor, err := i.Charge.AsChargeAccessor()
	if err != nil {
		return nil, err
	}

	costBasisIntent := chargeAccessor.GetBase().Intent.GetCostBasisIntent()
	if costBasisIntent == nil {
		return nil, errors.New("cost basis intent is required")
	}

	return costBasisIntent.GetFiatCurrency()
}

func (i AllocateFiatOverageCreditsInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.Run.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	chargeAccessor, err := i.Charge.AsChargeAccessor()
	if err != nil {
		return err
	}

	intent := chargeAccessor.GetBase().Intent.GetEffectiveIntent()
	if !intent.Currency.IsCustom() {
		errs = append(errs, errors.New("charge currency must be custom"))
	}

	if intent.SettlementMode != productcatalog.CreditThenInvoiceSettlementMode {
		errs = append(errs, errors.New("settlement mode must be credit_then_invoice"))
	}

	if _, err := i.GetFiatCurrency(); err != nil {
		errs = append(errs, fmt.Errorf("fiat currency: %w", err))
	}

	if i.BookedAt.IsZero() {
		errs = append(errs, errors.New("booked at is required"))
	}

	if !i.AmountToAllocate.IsPositive() {
		errs = append(errs, errors.New("amount to allocate must be positive"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type CorrectFiatOverageCreditAllocationsInput struct {
	Charge   Charge                          `json:"charge"`
	Run      CreditThenInvoiceRealizationRun `json:"run"`
	BookedAt time.Time                       `json:"bookedAt"`

	Corrections                  creditrealization.CorrectionRequest         `json:"corrections"`
	LineageSegmentsByRealization legacylineage.ActiveSegmentsByRealizationID `json:"-"`
}

func (i CorrectFiatOverageCreditAllocationsInput) GetFiatCurrency() (*currencyx.FiatCurrency, error) {
	chargeAccessor, err := i.Charge.AsChargeAccessor()
	if err != nil {
		return nil, err
	}

	costBasisIntent := chargeAccessor.GetBase().Intent.GetCostBasisIntent()
	if costBasisIntent == nil {
		return nil, errors.New("cost basis intent is required")
	}

	return costBasisIntent.GetFiatCurrency()
}

func (i CorrectFiatOverageCreditAllocationsInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.Run.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	chargeAccessor, err := i.Charge.AsChargeAccessor()
	if err != nil {
		return err
	}

	intent := chargeAccessor.GetBase().Intent.GetEffectiveIntent()
	if !intent.Currency.IsCustom() {
		errs = append(errs, errors.New("charge currency must be custom"))
	}

	if intent.SettlementMode != productcatalog.CreditThenInvoiceSettlementMode {
		errs = append(errs, errors.New("settlement mode must be credit_then_invoice"))
	}

	fiatCurrency, err := i.GetFiatCurrency()
	if err != nil {
		errs = append(errs, fmt.Errorf("fiat currency: %w", err))
	} else if err := i.Corrections.ValidateWith(fiatCurrency); err != nil {
		errs = append(errs, fmt.Errorf("corrections: %w", err))
	}

	if i.BookedAt.IsZero() {
		errs = append(errs, errors.New("booked at is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type OnInvoiceUsageAccruedInput struct {
	Charge        Charge                          `json:"charge"`
	Run           CreditThenInvoiceRealizationRun `json:"run"`
	ServicePeriod timeutil.ClosedPeriod           `json:"servicePeriod"`
	BookedAt      time.Time                       `json:"bookedAt"`
	Amount        alpacadecimal.Decimal           `json:"amount"`
}

func (i OnInvoiceUsageAccruedInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.Run.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	if err := i.ServicePeriod.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("service period: %w", err))
	}

	if i.BookedAt.IsZero() {
		errs = append(errs, fmt.Errorf("booked at is required"))
	}

	if i.Amount.IsNegative() {
		errs = append(errs, fmt.Errorf("amount cannot be negative"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type OnCustomCurrencyOverageAccruedInput struct {
	Charge Charge                          `json:"charge"`
	Run    CreditThenInvoiceRealizationRun `json:"run"`
}

func (i OnCustomCurrencyOverageAccruedInput) CustomCurrency() currencies.Currency {
	chargeAccessor, err := i.Charge.AsChargeAccessor()
	if err != nil {
		return currencies.Currency{}
	}
	return chargeAccessor.GetBase().Intent.GetEffectiveIntent().Currency
}

func (i OnCustomCurrencyOverageAccruedInput) GetFiatCurrency() (*currencyx.FiatCurrency, error) {
	chargeAccessor, err := i.Charge.AsChargeAccessor()
	if err != nil {
		return nil, err
	}
	return chargeAccessor.GetBase().Intent.GetEffectiveIntent().CostBasis.GetFiatCurrency()
}

func (i OnCustomCurrencyOverageAccruedInput) GetCostBasis() (alpacadecimal.Decimal, error) {
	chargeAccessor, err := i.Charge.AsChargeAccessor()
	if err != nil {
		return alpacadecimal.Zero, err
	}

	if chargeAccessor.GetBase().State.ResolvedCostBasis == nil {
		return alpacadecimal.Decimal{}, fmt.Errorf("cost basis is not resolved")
	}

	return chargeAccessor.GetBase().State.ResolvedCostBasis.CostBasis, nil
}

func (i OnCustomCurrencyOverageAccruedInput) GetCustomCurrencyAmountAccrued() alpacadecimal.Decimal {
	return i.Run.Totals.Total
}

func (i OnCustomCurrencyOverageAccruedInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.Run.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	chargeAccessor, err := i.Charge.AsChargeAccessor()
	if err != nil {
		return err
	}

	effectiveIntent := chargeAccessor.GetBase().Intent.GetEffectiveIntent()

	if err := effectiveIntent.Currency.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("custom currency: %w", err))
	}

	if !effectiveIntent.Currency.IsCustom() {
		errs = append(errs, fmt.Errorf("custom currency must be custom typed currency"))
	}

	if !i.GetCustomCurrencyAmountAccrued().IsPositive() {
		errs = append(errs, fmt.Errorf("amount must be positive"))
	}

	if _, err := i.GetCostBasis(); err != nil {
		errs = append(errs, fmt.Errorf("cost basis: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type OnCustomCurrencyOverageAccruedResult struct {
	TransactionGroup ledgertransaction.GroupReference `json:"transactionGroup"`
	// TotalFiatAmount is the authoritative rounded gross amount persisted for
	// invoice projection and later settlement-credit allocation.
	TotalFiatAmount alpacadecimal.Decimal `json:"totalFiatAmount"`
}

// OnCustomCurrencyOverageAccruedCorrectionInput identifies the prepared gross
// overage that must be corrected when invoice synchronization cannot complete.
type OnCustomCurrencyOverageAccruedCorrectionInput = OnCustomCurrencyOverageAccruedInput

func (r OnCustomCurrencyOverageAccruedResult) Validate() error {
	var errs []error

	if err := r.TransactionGroup.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("transaction group: %w", err))
	}

	if r.TotalFiatAmount.IsNegative() {
		errs = append(errs, fmt.Errorf("total fiat amount cannot be negative"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type PaymentEventInput struct {
	Charge     Charge                          `json:"charge"`
	Run        CreditThenInvoiceRealizationRun `json:"run"`
	EventAt    time.Time                       `json:"eventAt"`
	FiatAmount alpacadecimal.Decimal           `json:"fiatAmount"`
}

func (i PaymentEventInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.Run.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	if i.EventAt.IsZero() {
		errs = append(errs, fmt.Errorf("event at is required"))
	}

	if !i.FiatAmount.IsPositive() {
		errs = append(errs, fmt.Errorf("fiat amount must be positive"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type (
	OnPaymentAuthorizedInput = PaymentEventInput
	OnPaymentSettledInput    = PaymentEventInput
)

type Handler interface {
	// OnInvoiceUsageAccrued is called when invoice-settled usage-based usage is sent to the customer.
	OnInvoiceUsageAccrued(ctx context.Context, input OnInvoiceUsageAccruedInput) (ledgertransaction.GroupReference, error)

	// OnPaymentAuthorized is called when an invoice-backed usage-based run receives payment authorization.
	OnPaymentAuthorized(ctx context.Context, input OnPaymentAuthorizedInput) (ledgertransaction.GroupReference, error)

	// OnPaymentSettled is called when an invoice-backed usage-based run payment is settled.
	OnPaymentSettled(ctx context.Context, input OnPaymentSettledInput) (ledgertransaction.GroupReference, error)

	// OnCustomCurrencyOverageAccrued prepares the gross custom-currency overage
	// during invoice line finalization, before settlement-fiat credit allocation.
	OnCustomCurrencyOverageAccrued(ctx context.Context, input OnCustomCurrencyOverageAccruedInput) (OnCustomCurrencyOverageAccruedResult, error)

	// OnCustomCurrencyOverageAccruedCorrection reverses the prepared gross
	// overage before its realization run is deleted. The implementation must
	// participate in the caller's transaction; billing can invoke it again only
	// after that transaction rolls back.
	OnCustomCurrencyOverageAccruedCorrection(ctx context.Context, input OnCustomCurrencyOverageAccruedCorrectionInput) error

	// OnCreditsOnlyUsageAccrued is called when a credit-only usage-based charge needs to be allocated as credits fully.
	OnCreditsOnlyUsageAccrued(ctx context.Context, input CreditsOnlyUsageAccruedInput) (creditrealization.CreateAllocationInputs, error)

	// OnCreditsOnlyUsageAccruedCorrection is called when a credit-only usage-based charge needs to be corrected.
	OnCreditsOnlyUsageAccruedCorrection(ctx context.Context, input CreditsOnlyUsageAccruedCorrectionInput) (creditrealization.CreateCorrectionInputs, error)

	// OnAllocateFiatOverageCredits allocates settlement-fiat credits against an
	// already-prepared custom-currency overage.
	OnAllocateFiatOverageCredits(ctx context.Context, input AllocateFiatOverageCreditsInput) (creditrealization.CreateAllocationInputs, error)

	// OnCorrectFiatOverageCreditAllocations corrects settlement-fiat allocations for a custom-currency overage.
	OnCorrectFiatOverageCreditAllocations(ctx context.Context, input CorrectFiatOverageCreditAllocationsInput) (creditrealization.CreateCorrectionInputs, error)
}

type UnimplementedHandler struct{}

var _ Handler = (*UnimplementedHandler)(nil)

func (h UnimplementedHandler) OnInvoiceUsageAccrued(ctx context.Context, input OnInvoiceUsageAccruedInput) (ledgertransaction.GroupReference, error) {
	return ledgertransaction.GroupReference{}, errors.New("not implemented")
}

func (h UnimplementedHandler) OnCustomCurrencyOverageAccrued(ctx context.Context, input OnCustomCurrencyOverageAccruedInput) (OnCustomCurrencyOverageAccruedResult, error) {
	return OnCustomCurrencyOverageAccruedResult{}, errors.New("not implemented")
}

func (h UnimplementedHandler) OnCustomCurrencyOverageAccruedCorrection(ctx context.Context, input OnCustomCurrencyOverageAccruedCorrectionInput) error {
	return errors.New("not implemented")
}

func (h UnimplementedHandler) OnPaymentAuthorized(ctx context.Context, input OnPaymentAuthorizedInput) (ledgertransaction.GroupReference, error) {
	return ledgertransaction.GroupReference{}, errors.New("not implemented")
}

func (h UnimplementedHandler) OnPaymentSettled(ctx context.Context, input OnPaymentSettledInput) (ledgertransaction.GroupReference, error) {
	return ledgertransaction.GroupReference{}, errors.New("not implemented")
}

func (h UnimplementedHandler) OnCreditsOnlyUsageAccrued(ctx context.Context, input CreditsOnlyUsageAccruedInput) (creditrealization.CreateAllocationInputs, error) {
	return nil, errors.New("not implemented")
}

func (h UnimplementedHandler) OnCreditsOnlyUsageAccruedCorrection(ctx context.Context, input CreditsOnlyUsageAccruedCorrectionInput) (creditrealization.CreateCorrectionInputs, error) {
	return nil, errors.New("not implemented")
}

func (h UnimplementedHandler) OnAllocateFiatOverageCredits(ctx context.Context, input AllocateFiatOverageCreditsInput) (creditrealization.CreateAllocationInputs, error) {
	return nil, errors.New("not implemented")
}

func (h UnimplementedHandler) OnCorrectFiatOverageCreditAllocations(ctx context.Context, input CorrectFiatOverageCreditAllocationsInput) (creditrealization.CreateCorrectionInputs, error) {
	return nil, errors.New("not implemented")
}
