package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

	chargeAccessor, err := charge.AsChargeAccessor()
	if err != nil {
		return err
	}

	chargeID := chargeAccessor.GetChargeID()
	intent := chargeAccessor.GetIntent()

	if err := s.lineage.CreateInitialLineages(ctx, legacylineage.CreateInitialLineagesInput{
		Namespace:    chargeID.Namespace,
		ChargeID:     chargeID.ID,
		CustomerID:   intent.GetCustomerID(),
		Currency:     currency,
		Features:     featuresForLineage(intent.GetFeatureKey()),
		Realizations: realizations,
	}); err != nil {
		return fmt.Errorf("create initial credit realization lineages: %w", err)
	}

	if err := s.lineage.PersistCorrectionLineageSegments(ctx, legacylineage.PersistCorrectionLineageSegmentsInput{
		Namespace:    chargeID.Namespace,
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
	Charge            usagebased.Charge
	Run               usagebased.RealizationRunBase
	RecognizedRevenue usagebased.RecognizedRevenueBase
	AllocateAt        time.Time
}

func (i CreditReconciliationHandlerInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.Run.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	if err := i.RecognizedRevenue.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("recognized revenue: %w", err))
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
	chargeAccessor, err := h.Charge.AsChargeAccessor()
	if err != nil {
		return nil
	}

	return chargeAccessor.GetCurrency()
}

func (h *chargeCurrencyCreditReconciliationHandler) Realizations() creditrealization.Realizations {
	return h.RecognizedRevenue.CreditsAllocated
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
	chargeAccessor, err := h.Charge.AsChargeAccessor()
	if err != nil {
		return nil, err
	}

	realizations, err := h.service.adapter.CreateChargeCurrencyCreditRealizations(ctx, usagebased.CreateCreditRealizationsInput{
		RunID:              h.Run.ID,
		CreditRealizations: creditRealizations,
	})
	if err != nil {
		return nil, fmt.Errorf("create charge currency credit realizations: %w", err)
	}

	if err := h.service.createCreditRealizationLineages(ctx, h.Charge, chargeAccessor.GetCurrency(), realizations); err != nil {
		return nil, err
	}

	return realizations, nil
}

type FiatOverageCreditReconciliationHandlerInput struct {
	Charge     usagebased.CreditThenInvoiceCharge
	Run        usagebased.CreditThenInvoiceRealizationRun
	AllocateAt time.Time
}

func (i FiatOverageCreditReconciliationHandlerInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.Run.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	if i.AllocateAt.IsZero() {
		errs = append(errs, errors.New("allocate at is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// fiatOverageCreditReconciliationHandler reconciles a custom-currency run's
// overage allocations in settlement fiat and preserves their separate legacylineage.
type fiatOverageCreditReconciliationHandler struct {
	service *Service
	FiatOverageCreditReconciliationHandlerInput
}

var _ creditreconciliation.Handler = (*fiatOverageCreditReconciliationHandler)(nil)

func (s *Service) NewFiatOverageCreditReconciliationHandler(
	input FiatOverageCreditReconciliationHandlerInput,
) creditreconciliation.Handler {
	return &fiatOverageCreditReconciliationHandler{
		service: s,
		FiatOverageCreditReconciliationHandlerInput: input,
	}
}

func (h *fiatOverageCreditReconciliationHandler) Validate() error {
	var errs []error

	if err := h.FiatOverageCreditReconciliationHandlerInput.Validate(); err != nil {
		errs = append(errs, err)
	}

	if !h.Charge.Intent.GetCurrency().IsCustom() {
		errs = append(errs, errors.New("charge currency must be custom"))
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
	return h.Run.FiatOverageCreditRealizations
}

func (h *fiatOverageCreditReconciliationHandler) Allocate(
	ctx context.Context,
	amount alpacadecimal.Decimal,
) (creditrealization.CreateAllocationInputs, error) {
	creditAllocations, err := h.service.handler.OnAllocateFiatOverageCredits(ctx, usagebased.AllocateFiatOverageCreditsInput{
		Charge:           h.Charge.AsCharge(),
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
		h.Charge.AsCharge(),
		h.Realizations(),
	)
	if err != nil {
		return nil, fmt.Errorf("load active fiat overage lineage segments for run: %w", err)
	}

	return h.service.handler.OnCorrectFiatOverageCreditAllocations(ctx, usagebased.CorrectFiatOverageCreditAllocationsInput{
		Charge:                       h.Charge.AsCharge(),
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
		RunID:              h.Run.ID,
		CreditRealizations: creditRealizations,
	})
	if err != nil {
		return nil, fmt.Errorf("create fiat overage credit realizations: %w", err)
	}

	if err := h.service.createCreditRealizationLineages(ctx, h.Charge.AsCharge(), currencies.Currency{Currency: fiatCurrency}, realizations); err != nil {
		return nil, err
	}

	return realizations, nil
}

type AllocateFiatOverageCreditsInput struct {
	Charge            usagebased.CreditThenInvoiceCharge
	Run               usagebased.CreditThenInvoiceRealizationRun
	RecognizedRevenue usagebased.CreditThenInvoiceRecognizedRevenue
	// AllowFiatCredits controls whether charge orchestration may invoke the
	// settlement-fiat allocation handler for this run.
	AllowFiatCredits bool
}

func (i AllocateFiatOverageCreditsInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.Run.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	if !i.Charge.Intent.GetCurrency().IsCustom() {
		errs = append(errs, errors.New("charge currency must be custom"))
	}

	if i.Charge.State.CurrentRealizationRunID == nil {
		errs = append(errs, errors.New("charge has no current realization run"))
	} else if *i.Charge.State.CurrentRealizationRunID != i.Run.ID.ID {
		errs = append(errs, fmt.Errorf(
			"run is not the charge's current realization run [current_run_id=%s run_id=%s]",
			*i.Charge.State.CurrentRealizationRunID,
			i.Run.ID.ID,
		))
	}

	if i.Run.ID.Namespace != i.Charge.Namespace {
		errs = append(errs, fmt.Errorf(
			"run namespace does not match charge namespace: %s != %s",
			i.Run.ID.Namespace,
			i.Charge.Namespace,
		))
	}

	if err := i.RecognizedRevenue.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("recognized revenue: %w", err))
	}

	if !slices.Contains(i.Run.IncludesRecognizedRevenueFrom, i.RecognizedRevenue.ID) {
		errs = append(errs, errors.New("run does not include the recognized revenue"))
	}

	if i.RecognizedRevenue.InvoiceUsage == nil {
		errs = append(errs, errors.New("run must have prepared invoice usage before fiat allocation"))
	}

	if i.Run.FiatOverageCreditAllocationCompleted {
		errs = append(errs, errors.New("fiat overage credit allocation already completed"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type AllocateFiatOverageCreditsResult struct {
	Charge usagebased.CreditThenInvoiceCharge
	Run    usagebased.CreditThenInvoiceRealizationRun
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

	runIdx := slices.IndexFunc(in.Charge.Realizations, func(run usagebased.CreditThenInvoiceRealizationRun) bool {
		return run.ID == in.Run.ID
	})
	if runIdx < 0 {
		return AllocateFiatOverageCreditsResult{}, fmt.Errorf("realization run not found [id=%s]", in.Run.ID.ID)
	}

	fiatCurrency, err := in.Charge.GetInvoiceCurrency()
	if err != nil {
		return AllocateFiatOverageCreditsResult{}, fmt.Errorf("get invoice currency: %w", err)
	}

	grossFiatAmount := in.RecognizedRevenue.InvoiceUsage.Totals.Total

	run := in.Run
	if in.AllowFiatCredits && len(run.FiatOverageCreditRealizations) == 0 {
		allocationResult, err := creditreconciliation.Allocate(ctx, creditreconciliation.AllocateInput{
			Amount: grossFiatAmount,
			Handler: s.NewFiatOverageCreditReconciliationHandler(FiatOverageCreditReconciliationHandlerInput{
				Charge: in.Charge,
				Run:    run,
				// Fiat overage allocation is an invoice-finalization effect. Using the
				// current time makes any outstanding settlement-fiat balance, such as
				// USD credits, eligible for allocation when the invoice is finalized.
				AllocateAt: clock.Now(),
			}),
		})
		if err != nil {
			return AllocateFiatOverageCreditsResult{}, fmt.Errorf("allocate fiat overage credits: %w", err)
		}

		run.FiatOverageCreditRealizations = allocationResult.Realizations
	}

	fiatCurrencyCalculator, err := currencyx.NewFiatCurrency(fiatCurrency)
	if err != nil {
		return AllocateFiatOverageCreditsResult{}, fmt.Errorf("create invoice currency calculator: %w", err)
	}

	allocated := fiatCurrencyCalculator.RoundToPrecision(run.FiatOverageCreditRealizations.Sum())
	if allocated.GreaterThan(grossFiatAmount) {
		return AllocateFiatOverageCreditsResult{}, fmt.Errorf("fiat overage credit allocations exceed prepared gross amount: %s > %s", allocated, grossFiatAmount)
	}

	remainingFiatOverage := fiatCurrencyCalculator.RoundToPrecision(grossFiatAmount.Sub(allocated))
	runBase, err := s.adapter.UpdateRealizationRun(ctx, usagebased.UpdateRealizationRunInput{
		ID:                                   run.ID,
		NoFiatTransactionRequired:            mo.Some(remainingFiatOverage.IsZero()),
		FiatOverageCreditAllocationCompleted: mo.Some(true),
	})
	if err != nil {
		return AllocateFiatOverageCreditsResult{}, fmt.Errorf("update realization run after fiat overage allocation: %w", err)
	}

	// The stored run row holds neither the detailed lines nor the link to the
	// recognized revenue, so the base read back from it must not drop them.
	runBase.IncludesRecognizedRevenueFrom = run.IncludesRecognizedRevenueFrom
	runBase.DetailedLines = run.DetailedLines

	run.RealizationRunBase = runBase
	run.NoFiatTransactionRequired = remainingFiatOverage.IsZero()
	run.FiatOverageCreditAllocationCompleted = true

	in.Charge.Realizations[runIdx] = run

	return AllocateFiatOverageCreditsResult{
		Charge: in.Charge,
		Run:    run,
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
) (usagebased.CreditThenInvoiceRealizationRevenueRecord, error) {
	if err := input.Validate(); err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), err
	}

	charge, err := input.Charge.AsCreditThenInvoice()
	if err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), err
	}

	run, found := lo.Find(charge.Realizations, func(run usagebased.CreditThenInvoiceRealizationRun) bool {
		return run.ID == input.Run.ID
	})
	if !found {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), fmt.Errorf("realization run not found [id=%s]", input.Run.ID.ID)
	}

	recognizedRevenue, found := lo.Find(charge.RevenueRecognitions, func(revenue usagebased.CreditThenInvoiceRecognizedRevenue) bool {
		return revenue.ID == input.RecognizedRevenue.ID
	})
	if !found {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), fmt.Errorf("recognized revenue not found [id=%s]", input.RecognizedRevenue.ID.ID)
	}

	accruedUsageInput := CorrectAccruedUsageInput{
		Charge:            charge,
		Run:               run,
		RecognizedRevenue: recognizedRevenue,
	}
	if err := accruedUsageInput.Validate(); err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), err
	}

	if err := s.correctFiatOverageCreditRealizations(ctx, input); err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), err
	}

	recognizedRevenue, err = s.CorrectAccruedUsage(ctx, accruedUsageInput)
	if err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), err
	}

	if err := s.correctChargeCurrencyCreditRealizations(ctx, input); err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), err
	}

	runBase, err := s.adapter.UpdateRealizationRun(ctx, usagebased.UpdateRealizationRunInput{
		ID:                                   run.ID,
		FiatOverageCreditAllocationCompleted: mo.Some(false),
	})
	if err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), fmt.Errorf("reset invoice preparation state: %w", err)
	}

	// The stored run row holds neither the detailed lines nor the link to the
	// recognized revenue, so the base read back from it must not drop them.
	runBase.IncludesRecognizedRevenueFrom = run.IncludesRecognizedRevenueFrom
	runBase.DetailedLines = run.DetailedLines

	run.RealizationRunBase = runBase
	run.FiatOverageCreditAllocationCompleted = false

	return usagebased.CreditThenInvoiceRealizationRevenueRecord{
		RealizationRun:    run,
		RecognizedRevenue: recognizedRevenue,
	}, nil
}

func (s *Service) correctFiatOverageCreditRealizations(ctx context.Context, input CreditReconciliationHandlerInput) error {
	if input.Charge.SettlementMode() != productcatalog.CreditThenInvoiceSettlementMode {
		return nil
	}

	charge, err := input.Charge.AsCreditThenInvoice()
	if err != nil {
		return err
	}

	if !charge.GetCurrency().IsCustom() {
		return nil
	}

	run, found := lo.Find(charge.Realizations, func(run usagebased.CreditThenInvoiceRealizationRun) bool {
		return run.ID == input.Run.ID
	})
	if !found {
		return fmt.Errorf("realization run not found [id=%s]", input.Run.ID.ID)
	}

	if _, err := creditreconciliation.CorrectAll(ctx, creditreconciliation.CorrectAllInput{
		Handler: s.NewFiatOverageCreditReconciliationHandler(FiatOverageCreditReconciliationHandlerInput{
			Charge:     charge,
			Run:        run,
			AllocateAt: input.AllocateAt,
		}),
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

	chargeAccessor, err := charge.AsChargeAccessor()
	if err != nil {
		return legacylineage.ActiveSegmentsByRealizationID{}, err
	}

	realizationIDs := lo.Map(realizations, func(realization creditrealization.Realization, _ int) string {
		return realization.ID
	})

	return s.lineage.LoadActiveSegmentsByRealizationID(ctx, chargeAccessor.GetChargeID().Namespace, realizationIDs)
}
