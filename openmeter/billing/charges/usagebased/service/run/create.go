package run

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagebasedrating "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/models"
)

type CreateRatedRunInput struct {
	Charge                 usagebased.Charge
	CustomerBillingProfile billing.CustomerBillingProfile
	FeatureMeter           billingfeaturemeter.FeatureMeter
	Type                   usagebased.RealizationRunType
	StoredAtLT             time.Time
	ServicePeriodTo        time.Time
	LineID                 *string
	InvoiceID              *string
	CurrencyCalculator     currencyx.Currency
}

func (i CreateRatedRunInput) Validate() error {
	if err := i.Charge.Validate(); err != nil {
		return fmt.Errorf("charge: %w", err)
	}

	chargeAccessor, err := i.Charge.AsChargeAccessor()
	if err != nil {
		return err
	}
	chargeBase := chargeAccessor.GetBase()

	if chargeBase.State.CurrentRealizationRunID != nil {
		return fmt.Errorf("charge: current realization run already exists [charge_id=%s]", chargeAccessor.GetChargeID())
	}

	if i.CustomerBillingProfile.Customer == nil {
		return fmt.Errorf("expanded customer is required")
	}

	if i.FeatureMeter.Meter == nil {
		return fmt.Errorf("feature meter is required")
	}

	if err := i.Type.Validate(); err != nil {
		return fmt.Errorf("type: %w", err)
	}

	if i.StoredAtLT.IsZero() {
		return fmt.Errorf("stored at lt is required")
	}

	if i.ServicePeriodTo.IsZero() {
		return fmt.Errorf("service period to is required")
	}

	period := chargeBase.Intent.GetEffectiveServicePeriod()
	if !i.ServicePeriodTo.After(period.From) {
		return fmt.Errorf("service period to must be after charge service period from")
	}

	if i.ServicePeriodTo.After(period.To) {
		return fmt.Errorf("service period to must not be after charge service period to")
	}

	if i.LineID != nil && *i.LineID == "" {
		return fmt.Errorf("line id if set, must be non-empty")
	}

	if i.InvoiceID != nil && *i.InvoiceID == "" {
		return fmt.Errorf("invoice id if set, must be non-empty")
	}

	if i.CurrencyCalculator == nil {
		return fmt.Errorf("currency calculator is required")
	}

	if i.CurrencyCalculator != nil {
		if err := i.CurrencyCalculator.Validate(); err != nil {
			return fmt.Errorf("currency calculator: %w", err)
		}
	}

	return nil
}

type CreateRatedRunResult struct {
	Charge usagebased.Charge
	Run    usagebased.RealizationRunAccessor
	Rating usagebasedrating.GetDetailedRatingForUsageResult
}

func (s *Service) createNewRealizationRun(ctx context.Context, charge usagebased.Charge, in usagebased.CreateRealizationRunInput) (usagebased.Charge, error) {
	if err := in.Validate(); err != nil {
		return usagebased.Charge{}, err
	}

	mutableCharge, err := charge.AsMutableCharge()
	if err != nil {
		return usagebased.Charge{}, err
	}

	if mutableCharge.GetBase().State.CurrentRealizationRunID != nil {
		return usagebased.Charge{}, fmt.Errorf("current realization run already exists [charge_id=%s]", mutableCharge.GetChargeID())
	}

	record, err := s.adapter.CreateRealizationRun(ctx, mutableCharge.GetChargeID(), usagebased.CreateRealizationRunAdapterInput{
		CreateRealizationRunInput: in,
		SettlementMode:            mutableCharge.GetSettlementMode(),
		PriorRunID:                mutableCharge.GetRealizationBases().PriorRunIDForNextRun(),
	})
	if err != nil {
		return usagebased.Charge{}, fmt.Errorf("create realization run: %w", err)
	}

	mutableCharge, err = mutableCharge.AppendRealizationRevenueRecord(record)
	if err != nil {
		return usagebased.Charge{}, fmt.Errorf("append realization run: %w", err)
	}

	mutableCharge, err = mutableCharge.MapBase(func(base usagebased.ChargeBase) (usagebased.ChargeBase, error) {
		base.State.CurrentRealizationRunID = lo.ToPtr(record.GetRunID().ID)

		return s.adapter.UpdateCharge(ctx, base)
	})
	if err != nil {
		return usagebased.Charge{}, fmt.Errorf("update charge: %w", err)
	}

	return mutableCharge.AsCharge(), nil
}

func (s *Service) CreateRatedRun(ctx context.Context, in CreateRatedRunInput) (CreateRatedRunResult, error) {
	if err := in.Validate(); err != nil {
		return CreateRatedRunResult{}, err
	}

	chargeAccessor, err := in.Charge.AsChargeAccessor()
	if err != nil {
		return CreateRatedRunResult{}, err
	}

	recorder := billing.ValidationIssueRecorder{}
	ratingResult, err := s.rater.GetDetailedRatingForUsage(ctx, usagebasedrating.GetDetailedRatingForUsageInput{
		Charge:          in.Charge,
		StoredAtLT:      in.StoredAtLT,
		ServicePeriodTo: in.ServicePeriodTo,
		Customer:        in.CustomerBillingProfile,
		FeatureMeter:    in.FeatureMeter,
	})
	if err := recorder.RecordWarnings(err); err != nil {
		return CreateRatedRunResult{}, fmt.Errorf("get detailed rating for usage: %w", err)
	}

	runTotals := ratingResult.Totals.RoundToPrecision(in.CurrencyCalculator)
	if runTotals.Total.IsNegative() {
		return CreateRatedRunResult{}, usagebased.ErrChargeTotalIsNegative.
			WithAttrs(models.Attributes{
				"total":     runTotals.Total.String(),
				"charge_id": chargeAccessor.GetChargeID().ID,
			})
	}

	isCreditsOnlySettlementMode := in.Charge.SettlementMode() == productcatalog.CreditOnlySettlementMode

	updatedCharge, err := s.createNewRealizationRun(ctx, in.Charge, usagebased.CreateRealizationRunInput{
		FeatureID:                 chargeAccessor.GetBase().State.FeatureID,
		Type:                      in.Type,
		StoredAtLT:                in.StoredAtLT,
		ServicePeriodTo:           in.ServicePeriodTo,
		LineID:                    in.LineID,
		InvoiceID:                 in.InvoiceID,
		MeteredQuantity:           ratingResult.Quantity,
		Totals:                    totals.DeltaTotals{Totals: runTotals},
		NoFiatTransactionRequired: isCreditsOnlySettlementMode,
	})
	if err != nil {
		return CreateRatedRunResult{}, fmt.Errorf("create new realization run: %w", err)
	}

	updatedChargeAccessor, err := updatedCharge.AsChargeAccessor()
	if err != nil {
		return CreateRatedRunResult{}, err
	}

	currentRun, err := updatedChargeAccessor.GetCurrentRealizationRunBase()
	if err != nil {
		return CreateRatedRunResult{}, err
	}

	recognizedRevenue, found := lo.Find(updatedChargeAccessor.GetRevenueRecognitionBases(), func(revenue usagebased.RecognizedRevenueBase) bool {
		return slices.Contains(currentRun.IncludesRecognizedRevenueFrom, revenue.ID)
	})
	if !found {
		return CreateRatedRunResult{}, fmt.Errorf("current realization run includes no recognized revenue [run_id=%s]", currentRun.ID.ID)
	}

	reconciled, err := s.ReconcileRatedRun(ctx, ReconcileRatedRunInput{
		Charge:             updatedCharge,
		Run:                currentRun,
		RecognizedRevenue:  recognizedRevenue,
		Rating:             ratingResult,
		CurrencyCalculator: in.CurrencyCalculator,
	})
	if err != nil {
		return CreateRatedRunResult{}, fmt.Errorf("reconcile rated run: %w", err)
	}

	return CreateRatedRunResult{
		Charge: reconciled.Charge,
		Run:    reconciled.Run,
		Rating: ratingResult,
	}, recorder.ErrorsOrNil()
}
