package service

import (
	"context"
	"errors"
	"testing"

	"github.com/alpacahq/alpacadecimal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/mock"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/creditrealization"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/ledgertransaction"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
)

type mockLineageService struct {
	legacylineage.Service
	mock.Mock
}

func (m *mockLineageService) CreateInitialLineages(ctx context.Context, input legacylineage.CreateInitialLineagesInput) error {
	return m.Called(ctx, input).Error(0)
}

func (m *mockLineageService) PersistCorrectionLineageSegments(ctx context.Context, input legacylineage.PersistCorrectionLineageSegmentsInput) error {
	return m.Called(ctx, input).Error(0)
}

func (m *mockLineageService) BackfillAdvanceLineageSegments(ctx context.Context, input legacylineage.BackfillAdvanceLineageSegmentsInput) error {
	return m.Called(ctx, input).Error(0)
}

var _ flatfee.Handler = (*flatFeeTestHandler)(nil)

type flatFeeTestHandler struct {
	onAllocateCredits                        func(ctx context.Context, input flatfee.OnAllocateCreditsInput) (creditrealization.CreateAllocationInputs, error)
	onInvoiceUsageAccrued                    func(ctx context.Context, input flatfee.OnInvoiceUsageAccruedInput) (ledgertransaction.GroupReference, error)
	onCustomCurrencyOverageAccrued           func(ctx context.Context, input flatfee.OnCustomCurrencyOverageAccruedInput) (flatfee.OnCustomCurrencyOverageAccruedResult, error)
	onCustomCurrencyOverageAccruedCorrection func(ctx context.Context, input flatfee.OnCustomCurrencyOverageAccruedCorrectionInput) error
	onCorrectCreditAllocations               func(ctx context.Context, input flatfee.CorrectCreditAllocationsInput) (creditrealization.CreateCorrectionInputs, error)
	onAllocateFiatOverageCredits             func(ctx context.Context, input flatfee.AllocateFiatOverageCreditsInput) (creditrealization.CreateAllocationInputs, error)
	onCorrectFiatOverageCreditAllocations    func(ctx context.Context, input flatfee.CorrectFiatOverageCreditAllocationsInput) (creditrealization.CreateCorrectionInputs, error)
	onPaymentAuthorized                      func(ctx context.Context, input flatfee.OnPaymentAuthorizedInput) (ledgertransaction.GroupReference, error)
	onPaymentSettled                         func(ctx context.Context, input flatfee.OnPaymentSettledInput) (ledgertransaction.GroupReference, error)
	onPaymentUncollectible                   func(ctx context.Context, charge flatfee.Charge) (ledgertransaction.GroupReference, error)
}

func newFlatFeeTestHandler() *flatFeeTestHandler {
	return &flatFeeTestHandler{}
}

func (h *flatFeeTestHandler) OnAllocateCredits(ctx context.Context, input flatfee.OnAllocateCreditsInput) (creditrealization.CreateAllocationInputs, error) {
	if h.onAllocateCredits == nil {
		return nil, errors.New("onAllocateCredits is not set")
	}

	return h.onAllocateCredits(ctx, input)
}

func (h *flatFeeTestHandler) OnInvoiceUsageAccrued(ctx context.Context, input flatfee.OnInvoiceUsageAccruedInput) (ledgertransaction.GroupReference, error) {
	if h.onInvoiceUsageAccrued == nil {
		return ledgertransaction.GroupReference{}, errors.New("onInvoiceUsageAccrued is not set")
	}

	return h.onInvoiceUsageAccrued(ctx, input)
}

func (h *flatFeeTestHandler) OnCustomCurrencyOverageAccrued(ctx context.Context, input flatfee.OnCustomCurrencyOverageAccruedInput) (flatfee.OnCustomCurrencyOverageAccruedResult, error) {
	if h.onCustomCurrencyOverageAccrued == nil {
		return flatfee.OnCustomCurrencyOverageAccruedResult{}, errors.New("onCustomCurrencyOverageAccrued is not set")
	}

	return h.onCustomCurrencyOverageAccrued(ctx, input)
}

func (h *flatFeeTestHandler) OnCustomCurrencyOverageAccruedCorrection(ctx context.Context, input flatfee.OnCustomCurrencyOverageAccruedCorrectionInput) error {
	if h.onCustomCurrencyOverageAccruedCorrection == nil {
		return nil
	}

	return h.onCustomCurrencyOverageAccruedCorrection(ctx, input)
}

func (h *flatFeeTestHandler) OnCorrectCreditAllocations(ctx context.Context, input flatfee.CorrectCreditAllocationsInput) (creditrealization.CreateCorrectionInputs, error) {
	if h.onCorrectCreditAllocations == nil {
		return nil, errors.New("onCorrectCreditAllocations is not set")
	}

	return h.onCorrectCreditAllocations(ctx, input)
}

func (h *flatFeeTestHandler) OnAllocateFiatOverageCredits(ctx context.Context, input flatfee.AllocateFiatOverageCreditsInput) (creditrealization.CreateAllocationInputs, error) {
	if h.onAllocateFiatOverageCredits == nil {
		return nil, nil
	}

	return h.onAllocateFiatOverageCredits(ctx, input)
}

func (h *flatFeeTestHandler) OnCorrectFiatOverageCreditAllocations(ctx context.Context, input flatfee.CorrectFiatOverageCreditAllocationsInput) (creditrealization.CreateCorrectionInputs, error) {
	if h.onCorrectFiatOverageCreditAllocations == nil {
		return nil, errors.New("onCorrectFiatOverageCreditAllocations is not set")
	}

	return h.onCorrectFiatOverageCreditAllocations(ctx, input)
}

func (h *flatFeeTestHandler) OnPaymentAuthorized(ctx context.Context, input flatfee.OnPaymentAuthorizedInput) (ledgertransaction.GroupReference, error) {
	if h.onPaymentAuthorized == nil {
		return ledgertransaction.GroupReference{}, errors.New("onPaymentAuthorized is not set")
	}

	return h.onPaymentAuthorized(ctx, input)
}

func (h *flatFeeTestHandler) OnPaymentSettled(ctx context.Context, input flatfee.OnPaymentSettledInput) (ledgertransaction.GroupReference, error) {
	if h.onPaymentSettled == nil {
		return ledgertransaction.GroupReference{}, errors.New("onPaymentSettled is not set")
	}

	return h.onPaymentSettled(ctx, input)
}

func (h *flatFeeTestHandler) OnPaymentUncollectible(ctx context.Context, charge flatfee.Charge) (ledgertransaction.GroupReference, error) {
	if h.onPaymentUncollectible == nil {
		return ledgertransaction.GroupReference{}, errors.New("onPaymentUncollectible is not set")
	}

	return h.onPaymentUncollectible(ctx, charge)
}

func (h *flatFeeTestHandler) Reset() {
	*h = flatFeeTestHandler{}
}

var _ creditpurchase.Handler = (*creditPurchaseTestHandler)(nil)

type creditPurchaseTestHandler struct {
	onPromotionalCreditPurchase       func(ctx context.Context, charge creditpurchase.Charge) (ledgertransaction.GroupReference, error)
	onCreditPurchaseInitiated         func(ctx context.Context, charge creditpurchase.Charge) (ledgertransaction.GroupReference, error)
	onCreditPurchasePaymentAuthorized func(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error)
	onCreditPurchasePaymentSettled    func(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error)
}

func newCreditPurchaseTestHandler() *creditPurchaseTestHandler {
	return &creditPurchaseTestHandler{}
}

func (h *creditPurchaseTestHandler) OnPromotionalCreditPurchase(ctx context.Context, input creditpurchase.CreditGrantInput) (creditpurchase.CreditGrantResult, error) {
	if h.onPromotionalCreditPurchase == nil {
		return creditpurchase.CreditGrantResult{}, errors.New("onPromotionalCreditPurchase is not set")
	}

	ref, err := h.onPromotionalCreditPurchase(ctx, input.Charge)

	return creditpurchase.CreditGrantResult{GroupReference: ref}, err
}

func (h *creditPurchaseTestHandler) OnCreditPurchaseInitiated(ctx context.Context, input creditpurchase.CreditGrantInput) (creditpurchase.CreditGrantResult, error) {
	if h.onCreditPurchaseInitiated == nil {
		return creditpurchase.CreditGrantResult{}, errors.New("onCreditPurchaseInitiated is not set")
	}

	ref, err := h.onCreditPurchaseInitiated(ctx, input.Charge)

	return creditpurchase.CreditGrantResult{GroupReference: ref}, err
}

func (h *creditPurchaseTestHandler) OnCreditPurchasePaymentAuthorized(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error) {
	if h.onCreditPurchasePaymentAuthorized == nil {
		return ledgertransaction.GroupReference{}, errors.New("onCreditPurchasePaymentAuthorized is not set")
	}

	return h.onCreditPurchasePaymentAuthorized(ctx, input)
}

func (h *creditPurchaseTestHandler) OnCreditPurchasePaymentSettled(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error) {
	if h.onCreditPurchasePaymentSettled == nil {
		return ledgertransaction.GroupReference{}, errors.New("onCreditPurchasePaymentSettled is not set")
	}

	return h.onCreditPurchasePaymentSettled(ctx, input)
}

func (h *creditPurchaseTestHandler) Reset() {
	*h = creditPurchaseTestHandler{}
}

var _ usagebased.Handler = (*usageBasedTestHandler)(nil)

type usageBasedTestHandler struct {
	onInvoiceUsageAccrued                    func(ctx context.Context, input usagebased.OnInvoiceUsageAccruedInput) (ledgertransaction.GroupReference, error)
	onCustomCurrencyOverageAccrued           func(ctx context.Context, input usagebased.OnCustomCurrencyOverageAccruedInput) (usagebased.OnCustomCurrencyOverageAccruedResult, error)
	onCustomCurrencyOverageAccruedCorrection func(ctx context.Context, input usagebased.OnCustomCurrencyOverageAccruedCorrectionInput) error
	onPaymentAuthorized                      func(ctx context.Context, input usagebased.OnPaymentAuthorizedInput) (ledgertransaction.GroupReference, error)
	onPaymentSettled                         func(ctx context.Context, input usagebased.OnPaymentSettledInput) (ledgertransaction.GroupReference, error)
	onCreditsOnlyUsageAccrued                func(ctx context.Context, input usagebased.CreditsOnlyUsageAccruedInput) (creditrealization.CreateAllocationInputs, error)
	onCreditsOnlyUsageAccruedCorrection      func(ctx context.Context, input usagebased.CreditsOnlyUsageAccruedCorrectionInput) (creditrealization.CreateCorrectionInputs, error)
	onAllocateFiatOverageCredits             func(ctx context.Context, input usagebased.AllocateFiatOverageCreditsInput) (creditrealization.CreateAllocationInputs, error)
	onCorrectFiatOverageCreditAllocations    func(ctx context.Context, input usagebased.CorrectFiatOverageCreditAllocationsInput) (creditrealization.CreateCorrectionInputs, error)
}

func newUsageBasedTestHandler() *usageBasedTestHandler {
	return &usageBasedTestHandler{}
}

func (h *usageBasedTestHandler) OnInvoiceUsageAccrued(ctx context.Context, input usagebased.OnInvoiceUsageAccruedInput) (ledgertransaction.GroupReference, error) {
	if h.onInvoiceUsageAccrued == nil {
		return ledgertransaction.GroupReference{}, errors.New("onInvoiceUsageAccrued is not set")
	}

	return h.onInvoiceUsageAccrued(ctx, input)
}

func (h *usageBasedTestHandler) OnCustomCurrencyOverageAccrued(ctx context.Context, input usagebased.OnCustomCurrencyOverageAccruedInput) (usagebased.OnCustomCurrencyOverageAccruedResult, error) {
	if h.onCustomCurrencyOverageAccrued == nil {
		return usagebased.OnCustomCurrencyOverageAccruedResult{}, errors.New("onCustomCurrencyOverageAccrued is not set")
	}

	return h.onCustomCurrencyOverageAccrued(ctx, input)
}

func (h *usageBasedTestHandler) OnCustomCurrencyOverageAccruedCorrection(ctx context.Context, input usagebased.OnCustomCurrencyOverageAccruedCorrectionInput) error {
	if h.onCustomCurrencyOverageAccruedCorrection == nil {
		return nil
	}

	return h.onCustomCurrencyOverageAccruedCorrection(ctx, input)
}

func (h *usageBasedTestHandler) OnPaymentAuthorized(ctx context.Context, input usagebased.OnPaymentAuthorizedInput) (ledgertransaction.GroupReference, error) {
	if h.onPaymentAuthorized == nil {
		return ledgertransaction.GroupReference{}, errors.New("onPaymentAuthorized is not set")
	}

	return h.onPaymentAuthorized(ctx, input)
}

func (h *usageBasedTestHandler) OnPaymentSettled(ctx context.Context, input usagebased.OnPaymentSettledInput) (ledgertransaction.GroupReference, error) {
	if h.onPaymentSettled == nil {
		return ledgertransaction.GroupReference{}, errors.New("onPaymentSettled is not set")
	}

	return h.onPaymentSettled(ctx, input)
}

func (h *usageBasedTestHandler) OnCreditsOnlyUsageAccrued(ctx context.Context, input usagebased.CreditsOnlyUsageAccruedInput) (creditrealization.CreateAllocationInputs, error) {
	if h.onCreditsOnlyUsageAccrued == nil {
		return nil, errors.New("onCreditsOnlyUsageAccrued is not set")
	}

	return h.onCreditsOnlyUsageAccrued(ctx, input)
}

func (h *usageBasedTestHandler) OnCreditsOnlyUsageAccruedCorrection(ctx context.Context, input usagebased.CreditsOnlyUsageAccruedCorrectionInput) (creditrealization.CreateCorrectionInputs, error) {
	if h.onCreditsOnlyUsageAccruedCorrection == nil {
		return nil, errors.New("onCreditsOnlyUsageAccruedCorrection is not set")
	}

	return h.onCreditsOnlyUsageAccruedCorrection(ctx, input)
}

func (h *usageBasedTestHandler) OnAllocateFiatOverageCredits(ctx context.Context, input usagebased.AllocateFiatOverageCreditsInput) (creditrealization.CreateAllocationInputs, error) {
	if h.onAllocateFiatOverageCredits == nil {
		return nil, errors.New("onAllocateFiatOverageCredits is not set")
	}

	return h.onAllocateFiatOverageCredits(ctx, input)
}

func (h *usageBasedTestHandler) OnCorrectFiatOverageCreditAllocations(ctx context.Context, input usagebased.CorrectFiatOverageCreditAllocationsInput) (creditrealization.CreateCorrectionInputs, error) {
	if h.onCorrectFiatOverageCreditAllocations == nil {
		return nil, errors.New("onCorrectFiatOverageCreditAllocations is not set")
	}

	return h.onCorrectFiatOverageCreditAllocations(ctx, input)
}

func (h *usageBasedTestHandler) Reset() {
	*h = usageBasedTestHandler{}
}

// helpers

type countedLedgerTransactionCallback[T any] struct {
	nrInvocations int
	id            string
}

type assertFunc[T any] func(*testing.T, T)

func newCountedLedgerTransactionCallback[T any]() *countedLedgerTransactionCallback[T] {
	return &countedLedgerTransactionCallback[T]{
		nrInvocations: 0,
		id:            ulid.Make().String(),
	}
}

type countedCreditAllocationCallback[T any] struct {
	nrInvocations int
	id            string
}

func newCountedCreditAllocationCallback[T any]() *countedCreditAllocationCallback[T] {
	return &countedCreditAllocationCallback[T]{
		nrInvocations: 0,
		id:            ulid.Make().String(),
	}
}

func newCappedCreditAllocator(availableCredits float64) (func(ctx context.Context, input usagebased.CreditsOnlyUsageAccruedInput) (creditrealization.CreateAllocationInputs, error), *alpacadecimal.Decimal) {
	remainingCredits := alpacadecimal.NewFromFloat(availableCredits)

	return func(ctx context.Context, input usagebased.CreditsOnlyUsageAccruedInput) (creditrealization.CreateAllocationInputs, error) {
		amount := input.AmountToAllocate
		if amount.GreaterThan(remainingCredits) {
			amount = remainingCredits
		}

		if amount.IsZero() {
			return nil, nil
		}

		remainingCredits = remainingCredits.Sub(amount)

		return creditrealization.CreateAllocationInputs{
			{
				ServicePeriod: input.Charge.GetIntent().GetEffectiveServicePeriod(),
				Amount:        amount,
				LedgerTransaction: ledgertransaction.GroupReference{
					TransactionGroupID: ulid.Make().String(),
				},
			},
		}, nil
	}, &remainingCredits
}

func (c *countedLedgerTransactionCallback[T]) Handler(t *testing.T, asserts ...assertFunc[T]) func(ctx context.Context, t T) (ledgertransaction.GroupReference, error) {
	return func(ctx context.Context, arg T) (ledgertransaction.GroupReference, error) {
		c.nrInvocations++
		for _, assert := range asserts {
			assert(t, arg)
		}

		return ledgertransaction.GroupReference{
			TransactionGroupID: c.id,
		}, nil
	}
}

func (c *countedCreditAllocationCallback[T]) Handler(t *testing.T, allocations func(T, ledgertransaction.GroupReference) creditrealization.CreateAllocationInputs, asserts ...assertFunc[T]) func(ctx context.Context, t T) (creditrealization.CreateAllocationInputs, error) {
	return func(ctx context.Context, arg T) (creditrealization.CreateAllocationInputs, error) {
		c.nrInvocations++
		for _, assert := range asserts {
			assert(t, arg)
		}

		return allocations(arg, ledgertransaction.GroupReference{
			TransactionGroupID: c.id,
		}), nil
	}
}

func (*mockLineageService) LoadLineagesByCustomer(context.Context, legacylineage.LoadLineagesByCustomerInput) ([]legacylineage.Lineage, error) {
	return nil, nil
}
