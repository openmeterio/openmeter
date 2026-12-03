package run

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditreconciliation"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/creditrealization"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/models"
)

func (s *Service) createCreditRealizationLineages(
	ctx context.Context,
	charge usagebased.Charge,
	currency currencies.Currency,
	realizations creditrealization.Realizations,
) error {
	realizations = realizations.LegacyLineageRealizations()
	if len(realizations) == 0 {
		return nil
	}

	if err := s.lineage.CreateInitialLineages(ctx, legacylineage.CreateInitialLineagesInput{
		Namespace:    charge.Namespace,
		ChargeID:     charge.ID,
		CustomerID:   charge.Intent.GetCustomerID(),
		Currency:     currency,
		Features:     featuresForLineage(charge.Intent.GetFeatureKey()),
		Realizations: realizations,
	}); err != nil {
		return fmt.Errorf("create initial credit realization lineages: %w", err)
	}

	if err := s.lineage.PersistCorrectionLineageSegments(ctx, legacylineage.PersistCorrectionLineageSegmentsInput{
		Namespace:    charge.Namespace,
		Realizations: realizations,
	}); err != nil {
		return fmt.Errorf("persist correction lineage segments: %w", err)
	}

	return nil
}

func featuresForLineage(featureKey string) []string {
	if featureKey == "" {
		return nil
	}

	return []string{featureKey}
}

type CreditReconciliationHandlerInput struct {
	Charge usagebased.Charge
	usagebased.RealizationRunRecords
	AllocateAt time.Time
}

func (i CreditReconciliationHandlerInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.RealizationRunRecords.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	if i.AllocateAt.IsZero() {
		errs = append(errs, errors.New("allocate at is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// chargeCurrencyCreditReconciliationHandler reconciles a usage-based run's
// allocations in the charge currency and preserves their realization legacylineage.
type chargeCurrencyCreditReconciliationHandler struct {
	service *Service
	CreditReconciliationHandlerInput
}

var _ creditreconciliation.Handler = (*chargeCurrencyCreditReconciliationHandler)(nil)

func (s *Service) NewChargeCurrencyCreditReconciliationHandler(
	input CreditReconciliationHandlerInput,
) creditreconciliation.Handler {
	return &chargeCurrencyCreditReconciliationHandler{
		service:                          s,
		CreditReconciliationHandlerInput: input,
	}
}

func (h *chargeCurrencyCreditReconciliationHandler) Validate() error {
	return h.CreditReconciliationHandlerInput.Validate()
}

func (h *chargeCurrencyCreditReconciliationHandler) CurrencyCalculator() currencyx.Currency {
	return h.Charge.Intent.GetCurrency()
}

func (h *chargeCurrencyCreditReconciliationHandler) Realizations() creditrealization.Realizations {
	return h.RecognizedRevenue.GetBase().CreditsAllocated
}

func (h *chargeCurrencyCreditReconciliationHandler) Allocate(
	ctx context.Context,
	amount alpacadecimal.Decimal,
) (creditrealization.CreateAllocationInputs, error) {
	creditAllocations, err := h.service.handler.OnCreditsOnlyUsageAccrued(ctx, usagebased.CreditsOnlyUsageAccruedInput{
		Charge:           h.Charge,
		Run:              h.Run,
		BookedAt:         h.AllocateAt,
		AmountToAllocate: amount,
	})
	if err != nil {
		return nil, fmt.Errorf("on credits only usage accrued: %w", err)
	}

	return creditAllocations, nil
}

func (h *chargeCurrencyCreditReconciliationHandler) Correct(
	ctx context.Context,
	request creditrealization.CorrectionRequest,
) (creditrealization.CreateCorrectionInputs, error) {
	lineageSegmentsByRealization, err := h.service.loadActiveCreditRealizationLineageSegments(
		ctx,
		h.Charge,
		h.Realizations(),
	)
	if err != nil {
		return nil, fmt.Errorf("load active lineage segments for run: %w", err)
	}

	return h.service.handler.OnCreditsOnlyUsageAccruedCorrection(ctx, usagebased.CreditsOnlyUsageAccruedCorrectionInput{
		Charge:                       h.Charge,
		Run:                          h.Run,
		BookedAt:                     h.AllocateAt,
		Corrections:                  request,
		LineageSegmentsByRealization: lineageSegmentsByRealization,
	})
}

func (h *chargeCurrencyCreditReconciliationHandler) Create(
	ctx context.Context,
	creditRealizations creditrealization.CreateInputs,
) (creditrealization.Realizations, error) {
	realizations, err := h.service.adapter.CreateChargeCurrencyCreditRealizations(ctx, usagebased.CreateCreditRealizationsInput{
		RunID:              h.RunID(),
		CreditRealizations: creditRealizations,
	})
	if err != nil {
		return nil, fmt.Errorf("create charge currency credit realizations: %w", err)
	}

	if err := h.service.createCreditRealizationLineages(ctx, h.Charge, h.Charge.Intent.GetCurrency(), realizations); err != nil {
		return nil, err
	}

	return realizations, nil
}

// fiatOverageCreditReconciliationHandler reconciles a custom-currency run's
// overage allocations in settlement fiat and preserves their separate legacylineage.
type fiatOverageCreditReconciliationHandler struct {
	service *Service
	CreditReconciliationHandlerInput
}

var _ creditreconciliation.Handler = (*fiatOverageCreditReconciliationHandler)(nil)

func (s *Service) NewFiatOverageCreditReconciliationHandler(
	input CreditReconciliationHandlerInput,
) creditreconciliation.Handler {
	return &fiatOverageCreditReconciliationHandler{
		service:                          s,
		CreditReconciliationHandlerInput: input,
	}
}

func (h *fiatOverageCreditReconciliationHandler) Validate() error {
	var errs []error

	if err := h.CreditReconciliationHandlerInput.Validate(); err != nil {
		errs = append(errs, err)
	}

	if !h.Charge.Intent.GetCurrency().IsCustom() {
		errs = append(errs, errors.New("charge currency must be custom"))
	}

	if h.Charge.Intent.GetSettlementMode() != productcatalog.CreditThenInvoiceSettlementMode {
		errs = append(errs, errors.New("settlement mode must be credit_then_invoice"))
	}

	costBasisIntent := h.Charge.Intent.GetCostBasisIntent()
	if costBasisIntent == nil {
		errs = append(errs, errors.New("cost basis intent is required"))
	} else if _, err := costBasisIntent.GetFiatCurrency(); err != nil {
		errs = append(errs, fmt.Errorf("get settlement fiat currency: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (h *fiatOverageCreditReconciliationHandler) CurrencyCalculator() currencyx.Currency {
	costBasisIntent := h.Charge.Intent.GetCostBasisIntent()
	if costBasisIntent == nil {
		return nil
	}

	fiatCurrency, err := costBasisIntent.GetFiatCurrency()
	if err != nil {
		return nil
	}

	return fiatCurrency
}

func (h *fiatOverageCreditReconciliationHandler) Realizations() creditrealization.Realizations {
	// Validate only admits credit-then-invoice charges, whose recognized
	// revenue always has this variant.
	revenue, err := h.RecognizedRevenue.AsCreditThenInvoice()
	if err != nil {
		return nil
	}

	return revenue.FiatOverageCreditRealizations
}

func (h *fiatOverageCreditReconciliationHandler) Allocate(
	ctx context.Context,
	amount alpacadecimal.Decimal,
) (creditrealization.CreateAllocationInputs, error) {
	creditAllocations, err := h.service.handler.OnAllocateFiatOverageCredits(ctx, usagebased.AllocateFiatOverageCreditsInput{
		Charge:           h.Charge,
		Run:              h.Run,
		BookedAt:         h.AllocateAt,
		AmountToAllocate: amount,
	})
	if err != nil {
		return nil, fmt.Errorf("allocate fiat overage credits: %w", err)
	}

	return creditAllocations, nil
}

func (h *fiatOverageCreditReconciliationHandler) Correct(
	ctx context.Context,
	request creditrealization.CorrectionRequest,
) (creditrealization.CreateCorrectionInputs, error) {
	lineageSegmentsByRealization, err := h.service.loadActiveCreditRealizationLineageSegments(
		ctx,
		h.Charge,
		h.Realizations(),
	)
	if err != nil {
		return nil, fmt.Errorf("load active fiat overage lineage segments for run: %w", err)
	}

	return h.service.handler.OnCorrectFiatOverageCreditAllocations(ctx, usagebased.CorrectFiatOverageCreditAllocationsInput{
		Charge:                       h.Charge,
		Run:                          h.Run,
		BookedAt:                     h.AllocateAt,
		Corrections:                  request,
		LineageSegmentsByRealization: lineageSegmentsByRealization,
	})
}

func (h *fiatOverageCreditReconciliationHandler) Create(
	ctx context.Context,
	creditRealizations creditrealization.CreateInputs,
) (creditrealization.Realizations, error) {
	fiatCurrency, err := h.Charge.Intent.GetCostBasisIntent().GetFiatCurrency()
	if err != nil {
		return nil, fmt.Errorf("get settlement fiat currency: %w", err)
	}

	realizations, err := h.service.adapter.CreateFiatOverageCreditRealizations(ctx, usagebased.CreateCreditRealizationsInput{
		RunID:              h.RunID(),
		CreditRealizations: creditRealizations,
	})
	if err != nil {
		return nil, fmt.Errorf("create fiat overage credit realizations: %w", err)
	}

	if err := h.service.createCreditRealizationLineages(ctx, h.Charge, currencies.Currency{Currency: fiatCurrency}, realizations); err != nil {
		return nil, err
	}

	return realizations, nil
}

type AllocateFiatOverageCreditsInput struct {
	Charge usagebased.Charge
	usagebased.RealizationRunRecords
	// AllowFiatCredits controls whether charge orchestration may invoke the
	// settlement-fiat allocation handler for this run.
	AllowFiatCredits bool
}

func (i AllocateFiatOverageCreditsInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.RealizationRunRecords.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	if !i.Charge.Intent.GetCurrency().IsCustom() {
		errs = append(errs, errors.New("charge currency must be custom"))
	}

	if i.Charge.Intent.GetSettlementMode() != productcatalog.CreditThenInvoiceSettlementMode {
		errs = append(errs, errors.New("settlement mode must be credit_then_invoice"))
	}

	if i.Charge.State.CurrentRealizationRunID == nil {
		errs = append(errs, errors.New("charge has no current realization run"))
	} else if *i.Charge.State.CurrentRealizationRunID != i.RunID().ID {
		errs = append(errs, fmt.Errorf(
			"run is not the charge's current realization run [current_run_id=%s run_id=%s]",
			*i.Charge.State.CurrentRealizationRunID,
			i.RunID().ID,
		))
	}

	if i.RunID().Namespace != i.Charge.Namespace {
		errs = append(errs, fmt.Errorf(
			"run namespace does not match charge namespace: %s != %s",
			i.RunID().Namespace,
			i.Charge.Namespace,
		))
	}

	usage, revenue, err := i.RealizationRunRecords.AsCreditThenInvoice()
	if err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	} else {
		if revenue.InvoiceUsage == nil {
			errs = append(errs, errors.New("run must have prepared invoice usage before fiat allocation"))
		}

		if usage.FiatOverageCreditAllocationCompleted {
			errs = append(errs, errors.New("fiat overage credit allocation already completed"))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type AllocateFiatOverageCreditsResult struct {
	Charge usagebased.Charge
	usagebased.RealizationRunRecords
}

// AllocateFiatOverageCredits performs the one settlement-fiat allocation for a
// custom-currency run during invoice finalization. Fiat balance eligibility is
// evaluated when invoice finalization invokes the operation, independently
// from charge-currency realization timing.
func (s *Service) AllocateFiatOverageCredits(
	ctx context.Context,
	in AllocateFiatOverageCreditsInput,
) (AllocateFiatOverageCreditsResult, error) {
	if err := in.Validate(); err != nil {
		return AllocateFiatOverageCreditsResult{}, err
	}

	fiatCurrency, err := in.Charge.GetInvoiceCurrency()
	if err != nil {
		return AllocateFiatOverageCreditsResult{}, fmt.Errorf("get invoice currency: %w", err)
	}

	records := in.RealizationRunRecords

	revenue, err := records.RecognizedRevenue.AsCreditThenInvoice()
	if err != nil {
		return AllocateFiatOverageCreditsResult{}, err
	}

	grossFiatAmount := revenue.InvoiceUsage.Totals.Total

	if in.AllowFiatCredits && len(revenue.FiatOverageCreditRealizations) == 0 {
		allocationResult, err := creditreconciliation.Allocate(ctx, creditreconciliation.AllocateInput{
			Amount: grossFiatAmount,
			Handler: s.NewFiatOverageCreditReconciliationHandler(CreditReconciliationHandlerInput{
				Charge:                in.Charge,
				RealizationRunRecords: records,
				// Fiat overage allocation is an invoice-finalization effect. Using the
				// current time makes any outstanding settlement-fiat balance, such as
				// USD credits, eligible for allocation when the invoice is finalized.
				AllocateAt: clock.Now(),
			}),
		})
		if err != nil {
			return AllocateFiatOverageCreditsResult{}, fmt.Errorf("allocate fiat overage credits: %w", err)
		}

		revenue.FiatOverageCreditRealizations = allocationResult.Realizations
		records.RecognizedRevenue = usagebased.NewRecognizedRevenue(revenue)
	}

	fiatCurrencyCalculator, err := currencyx.NewFiatCurrency(fiatCurrency)
	if err != nil {
		return AllocateFiatOverageCreditsResult{}, fmt.Errorf("create invoice currency calculator: %w", err)
	}

	allocated := fiatCurrencyCalculator.RoundToPrecision(revenue.FiatOverageCreditRealizations.Sum())
	if allocated.GreaterThan(grossFiatAmount) {
		return AllocateFiatOverageCreditsResult{}, fmt.Errorf("fiat overage credit allocations exceed prepared gross amount: %s > %s", allocated, grossFiatAmount)
	}

	remainingFiatOverage := fiatCurrencyCalculator.RoundToPrecision(grossFiatAmount.Sub(allocated))
	row, err := s.adapter.UpdateRealizationRun(ctx, usagebased.UpdateRealizationRunInput{
		ID:                                   records.RunID(),
		NoFiatTransactionRequired:            mo.Some(remainingFiatOverage.IsZero()),
		FiatOverageCreditAllocationCompleted: mo.Some(true),
	})
	if err != nil {
		return AllocateFiatOverageCreditsResult{}, fmt.Errorf("update realization run after fiat overage allocation: %w", err)
	}

	records, err = records.WithRow(row)
	if err != nil {
		return AllocateFiatOverageCreditsResult{}, fmt.Errorf("apply updated realization run: %w", err)
	}

	charge := in.Charge
	if err := charge.SetRealizationRunRecords(records); err != nil {
		return AllocateFiatOverageCreditsResult{}, fmt.Errorf("update realization run in charge: %w", err)
	}

	return AllocateFiatOverageCreditsResult{
		Charge:                charge,
		RealizationRunRecords: records,
	}, nil
}

// CorrectAllCreditRealizations reverses every active credit allocation for a
// usage-based run without changing its accrued invoice usage.
func (s *Service) CorrectAllCreditRealizations(
	ctx context.Context,
	input CreditReconciliationHandlerInput,
) error {
	if err := input.Validate(); err != nil {
		return err
	}

	if err := s.correctFiatOverageCreditRealizations(ctx, input); err != nil {
		return err
	}

	return s.correctChargeCurrencyCreditRealizations(ctx, input)
}

// CorrectPreparedCustomCurrencyInvoiceRealizations unwinds a prepared custom-
// currency invoice run in reverse accounting order while keeping accrued-usage
// correction separate from credit realization correction.
func (s *Service) CorrectPreparedCustomCurrencyInvoiceRealizations(
	ctx context.Context,
	input CreditReconciliationHandlerInput,
) (usagebased.RealizationRunRecords, error) {
	if err := input.Validate(); err != nil {
		return usagebased.RealizationRunRecords{}, err
	}

	accruedUsageInput := CorrectAccruedUsageInput{
		Charge:                input.Charge,
		RealizationRunRecords: input.RealizationRunRecords,
	}
	if err := accruedUsageInput.Validate(); err != nil {
		return usagebased.RealizationRunRecords{}, err
	}

	if err := s.correctFiatOverageCreditRealizations(ctx, input); err != nil {
		return usagebased.RealizationRunRecords{}, err
	}

	records, err := s.CorrectAccruedUsage(ctx, accruedUsageInput)
	if err != nil {
		return usagebased.RealizationRunRecords{}, err
	}

	input.RealizationRunRecords = records

	if err := s.correctChargeCurrencyCreditRealizations(ctx, input); err != nil {
		return usagebased.RealizationRunRecords{}, err
	}

	row, err := s.adapter.UpdateRealizationRun(ctx, usagebased.UpdateRealizationRunInput{
		ID:                                   records.RunID(),
		FiatOverageCreditAllocationCompleted: mo.Some(false),
	})
	if err != nil {
		return usagebased.RealizationRunRecords{}, fmt.Errorf("reset invoice preparation state: %w", err)
	}

	records, err = records.WithRow(row)
	if err != nil {
		return usagebased.RealizationRunRecords{}, fmt.Errorf("apply updated realization run: %w", err)
	}

	return records, nil
}

func (s *Service) correctFiatOverageCreditRealizations(ctx context.Context, input CreditReconciliationHandlerInput) error {
	if input.Charge.Intent.GetSettlementMode() != productcatalog.CreditThenInvoiceSettlementMode ||
		!input.Charge.Intent.GetCurrency().IsCustom() {
		return nil
	}

	if _, err := creditreconciliation.CorrectAll(ctx, creditreconciliation.CorrectAllInput{
		Handler: s.NewFiatOverageCreditReconciliationHandler(input),
	}); err != nil {
		return fmt.Errorf("correct all fiat overage credit realizations: %w", err)
	}

	return nil
}

func (s *Service) correctChargeCurrencyCreditRealizations(ctx context.Context, input CreditReconciliationHandlerInput) error {
	if _, err := creditreconciliation.CorrectAll(ctx, creditreconciliation.CorrectAllInput{
		Handler: s.NewChargeCurrencyCreditReconciliationHandler(input),
	}); err != nil {
		return fmt.Errorf("correct all charge currency credit realizations: %w", err)
	}

	return nil
}

func (s *Service) loadActiveCreditRealizationLineageSegments(
	ctx context.Context,
	charge usagebased.Charge,
	realizations creditrealization.Realizations,
) (legacylineage.ActiveSegmentsByRealizationID, error) {
	realizations = realizations.LegacyLineageRealizations()
	if len(realizations) == 0 {
		return legacylineage.ActiveSegmentsByRealizationID{}, nil
	}

	realizationIDs := lo.Map(realizations, func(realization creditrealization.Realization, _ int) string {
		return realization.ID
	})

	return s.lineage.LoadActiveSegmentsByRealizationID(ctx, charge.Namespace, realizationIDs)
}
