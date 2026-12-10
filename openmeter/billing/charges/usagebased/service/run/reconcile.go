package run

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditreconciliation"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagebasedrating "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/models"
)

type ReconcileRatedRunInput struct {
	Charge             usagebased.Charge
	Run                usagebased.RealizationRunBase
	RecognizedRevenue  usagebased.RecognizedRevenueBase
	Rating             usagebasedrating.GetDetailedRatingForUsageResult
	CurrencyCalculator currencyx.Currency
}

func (i ReconcileRatedRunInput) Validate() error {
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

	if !slices.Contains(i.Run.IncludesRecognizedRevenueFrom, i.RecognizedRevenue.ID) {
		errs = append(errs, errors.New("run does not include the recognized revenue"))
	}

	// Charge.Validate above already reports a charge that cannot be read.
	if chargeAccessor, err := i.Charge.AsChargeAccessor(); err == nil {
		currentRunID := chargeAccessor.GetBase().State.CurrentRealizationRunID
		if currentRunID == nil {
			errs = append(errs, errors.New("charge has no current realization run"))
		} else if *currentRunID != i.Run.ID.ID {
			errs = append(errs, fmt.Errorf(
				"run is not the charge's current realization run [current_run_id=%s run_id=%s]",
				*currentRunID,
				i.Run.ID.ID,
			))
		}

		if _, err := chargeAccessor.GetRealizationBases().GetByID(i.Run.ID.ID); err != nil {
			errs = append(errs, fmt.Errorf("charge: %w", err))
		}

		if !slices.ContainsFunc(chargeAccessor.GetRevenueRecognitionBases(), func(revenue usagebased.RecognizedRevenueBase) bool {
			return revenue.ID == i.RecognizedRevenue.ID
		}) {
			errs = append(errs, fmt.Errorf("charge: recognized revenue not found [id=%s]", i.RecognizedRevenue.ID.ID))
		}
	}

	if err := i.Rating.Totals.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("rating totals: %w", err))
	}

	if !i.Rating.Totals.CreditsTotal.IsZero() {
		errs = append(errs, errors.New("rating totals must not include credits"))
	}

	if err := i.Rating.DetailedLines.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("rating detailed lines: %w", err))
	}

	if i.CurrencyCalculator == nil {
		errs = append(errs, errors.New("currency calculator is required"))
	} else if err := i.CurrencyCalculator.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("currency calculator: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type ReconcileRatedRunResult struct {
	Charge            usagebased.Charge
	Run               usagebased.RealizationRunAccessor
	RecognizedRevenue usagebased.RecognizedRevenueAccessor
}

// ReconcileRatedRun makes a realization run match an authoritative rating
// snapshot. Rating owns charge-currency reconciliation; settlement-fiat
// overage credits are reconciled later during invoice finalization.
func (s *Service) ReconcileRatedRun(ctx context.Context, in ReconcileRatedRunInput) (ReconcileRatedRunResult, error) {
	if err := in.Validate(); err != nil {
		return ReconcileRatedRunResult{}, err
	}

	mutableCharge, err := in.Charge.AsMutableCharge()
	if err != nil {
		return ReconcileRatedRunResult{}, err
	}

	chargeBase := mutableCharge.GetBase()
	run := in.Run
	recognizedRevenue := in.RecognizedRevenue
	runTotals := in.Rating.Totals.RoundToPrecision(in.CurrencyCalculator)
	settlementMode := mutableCharge.GetSettlementMode()
	isCreditsOnlySettlementMode := settlementMode == productcatalog.CreditOnlySettlementMode
	creditReconciliationHandlerInput := CreditReconciliationHandlerInput{
		Charge:            in.Charge,
		Run:               run,
		RecognizedRevenue: recognizedRevenue,
		AllocateAt:        run.ServicePeriodTo,
	}

	reconcileResult, err := creditreconciliation.Reconcile(ctx, creditreconciliation.ReconcileInput{
		TargetAmount:    runTotals.Total,
		ExactAllocation: isCreditsOnlySettlementMode,
		Handler:         s.NewChargeCurrencyCreditReconciliationHandler(creditReconciliationHandlerInput),
	})
	if err != nil {
		return ReconcileRatedRunResult{}, fmt.Errorf("reconcile charge currency credits: %w", err)
	}

	recognizedRevenue.CreditsAllocated = append(recognizedRevenue.CreditsAllocated, reconcileResult.Realizations...)
	allocated := in.CurrencyCalculator.RoundToPrecision(recognizedRevenue.CreditsAllocated.Sum())
	if allocated.GreaterThan(runTotals.Total) {
		return ReconcileRatedRunResult{}, fmt.Errorf(
			"credit allocations exceed rated total [charge_id=%s total=%s allocated=%s]",
			chargeBase.ID,
			runTotals.Total,
			allocated,
		)
	}

	runTotals.CreditsTotal = allocated
	runTotals.Total = in.CurrencyCalculator.RoundToPrecision(runTotals.Total.Sub(allocated))

	noFiatTransactionRequired := isCreditsOnlySettlementMode || runTotals.Total.IsZero()
	if settlementMode == productcatalog.CreditThenInvoiceSettlementMode && chargeBase.Intent.GetCurrency().IsCustom() {
		fiatOverage, err := chargeBase.ConvertCustomCurrencyOverageToFiat(runTotals)
		if err != nil {
			return ReconcileRatedRunResult{}, fmt.Errorf("convert custom currency overage to fiat: %w", err)
		}

		// Rating can decide that no invoice line is required for a zero gross
		// overage. For a positive overage the final value is set only after
		// settlement-fiat credit reconciliation during invoice finalization.
		noFiatTransactionRequired = fiatOverage.Amount.IsZero()
	}

	detailedLines := in.Rating.DetailedLines
	detailedLinesIncludeCreditAllocations := settlementMode == productcatalog.CreditThenInvoiceSettlementMode
	if detailedLinesIncludeCreditAllocations {
		creditsApplied, err := recognizedRevenue.CreditsAllocated.AsCreditsApplied()
		if err != nil {
			return ReconcileRatedRunResult{}, fmt.Errorf("map credit realizations to detailed line credits: %w", err)
		}

		detailedLines, err = detailedLines.WithCreditsApplied(creditsApplied, in.CurrencyCalculator)
		if err != nil {
			return ReconcileRatedRunResult{}, fmt.Errorf("apply credit allocations to run detailed lines: %w", err)
		}
	}

	if err := s.adapter.UpsertRunDetailedLines(ctx, usagebased.UpsertRunDetailedLinesInput{
		ChargeID:                              mutableCharge.GetChargeID(),
		RunID:                                 run.ID,
		DetailedLines:                         detailedLines,
		DetailedLinesIncludeCreditAllocations: detailedLinesIncludeCreditAllocations,
	}); err != nil {
		return ReconcileRatedRunResult{}, fmt.Errorf("upsert run detailed lines: %w", err)
	}

	runBase, err := s.adapter.UpdateRealizationRun(ctx, usagebased.UpdateRealizationRunInput{
		ID:                        run.ID,
		StoredAtLT:                mo.Some(recognizedRevenue.StoredAtLT),
		MeteredQuantity:           mo.Some(in.Rating.Quantity),
		Totals:                    mo.Some(totals.DeltaTotals{Totals: runTotals}),
		NoFiatTransactionRequired: mo.Some(noFiatTransactionRequired),
	})
	if err != nil {
		return ReconcileRatedRunResult{}, fmt.Errorf("update realization run: %w", err)
	}

	// The stored run row holds neither the detailed lines nor the link to the
	// recognized revenue, so the base read back from it must not drop them.
	runBase.IncludesRecognizedRevenueFrom = run.IncludesRecognizedRevenueFrom
	runBase.DetailedLines = mo.Some(detailedLines)

	recognizedRevenue.StoredAtLT = meta.NormalizeTimestamp(recognizedRevenue.StoredAtLT)
	recognizedRevenue.MeteredQuantity = in.Rating.Quantity

	mutableCharge, err = mutableCharge.MapRealizationRuns(func(mutableRun usagebased.MutableRealizationRun, _ int) (usagebased.MutableRealizationRun, error) {
		if mutableRun.GetRunID() != run.ID {
			return mutableRun, nil
		}

		if settlementMode == productcatalog.CreditThenInvoiceSettlementMode {
			creditThenInvoiceRun, ok := mutableRun.(usagebased.CreditThenInvoiceRealizationRunMutator)
			if !ok {
				return nil, fmt.Errorf("run is not a CreditThenInvoiceRealizationRunMutator [run_id=%s]", run.ID.ID)
			}

			creditThenInvoiceRun.SetNoFiatTransactionRequired(noFiatTransactionRequired)
			creditThenInvoiceRun.SetDetailedLinesIncludeCreditAllocations(detailedLinesIncludeCreditAllocations)
		}

		return mutableRun.WithBase(runBase), nil
	})
	if err != nil {
		return ReconcileRatedRunResult{}, fmt.Errorf("update realization run in charge: %w", err)
	}

	mutableCharge, err = mutableCharge.MapRevenueRecognitions(func(mutableRevenue usagebased.MutableRecognizedRevenue, _ int) (usagebased.MutableRecognizedRevenue, error) {
		if mutableRevenue.GetRecognizedRevenueID() != recognizedRevenue.ID {
			return mutableRevenue, nil
		}

		return mutableRevenue.WithBase(recognizedRevenue), nil
	})
	if err != nil {
		return ReconcileRatedRunResult{}, fmt.Errorf("update recognized revenue in charge: %w", err)
	}

	return ReconcileRatedRunResult{
		Charge:            mutableCharge.AsCharge(),
		Run:               runBase,
		RecognizedRevenue: recognizedRevenue,
	}, nil
}
