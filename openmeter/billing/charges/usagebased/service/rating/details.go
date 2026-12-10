package rating

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating/delta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating/periodpreserving"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type GetDetailedRatingForUsageInput struct {
	// Charge general data

	// Charge contains the charge intent and prior runs.
	Charge usagebased.Charge

	// Current run's data

	// ServicePeriodTo defines the rated event-time upper bound for the current run.
	ServicePeriodTo time.Time
	// StoredAtLT defines the stored-at cutoff for current and prior snapshots.
	StoredAtLT time.Time

	// Metering values

	Customer     billing.CustomerBillingProfile
	FeatureMeter billingfeaturemeter.FeatureMeter
}

func (i GetDetailedRatingForUsageInput) Validate() error {
	if err := i.Charge.Validate(); err != nil {
		return fmt.Errorf("charge: %w", err)
	}

	if i.Customer.Customer == nil {
		return fmt.Errorf("customer is required")
	}

	if i.FeatureMeter.Meter == nil {
		return fmt.Errorf("feature meter is required")
	}

	genericCharge, err := i.Charge.AsChargeAccessor()
	if err != nil {
		return err
	}

	period := genericCharge.GetBase().Intent.GetEffectiveServicePeriod()
	if i.ServicePeriodTo.IsZero() {
		return fmt.Errorf("service period to is required")
	}

	if !i.ServicePeriodTo.After(period.From) {
		return fmt.Errorf("service period to must be after charge service period from")
	}

	if i.ServicePeriodTo.After(period.To) {
		return fmt.Errorf("service period to must not be after charge service period to")
	}

	if i.StoredAtLT.IsZero() {
		return fmt.Errorf("stored at lt is required")
	}

	return nil
}

type GetDetailedRatingForUsageResult struct {
	Totals        totals.DeltaTotals
	DetailedLines usagebased.DetailedLines
	// Quantity is the current run's meter value between [Charge.Intent.GetEffectiveServicePeriod().From, ServicePeriodTo)
	// capped at StoredAtLT.
	Quantity alpacadecimal.Decimal
}

func (s *service) GetDetailedRatingForUsage(ctx context.Context, in GetDetailedRatingForUsageInput) (GetDetailedRatingForUsageResult, error) {
	if err := in.Validate(); err != nil {
		return GetDetailedRatingForUsageResult{}, err
	}

	charge, err := s.ensureDetailedLinesLoadedForRating(ctx, in.Charge, in.ServicePeriodTo)
	if err != nil {
		return GetDetailedRatingForUsageResult{}, err
	}

	genericCharge, err := charge.AsChargeAccessor()
	if err != nil {
		return GetDetailedRatingForUsageResult{}, err
	}

	currentRunServicePeriod := timeutil.ClosedPeriod{
		From: genericCharge.GetBase().Intent.GetEffectiveServicePeriod().From,
		To:   in.ServicePeriodTo,
	}

	currentQuantity, err := s.snapshotQuantity(ctx, snapshotQuantityInput{
		Customer:      in.Customer.Customer,
		FeatureMeter:  in.FeatureMeter,
		ServicePeriod: currentRunServicePeriod,
		StoredAtLT:    in.StoredAtLT,
	})
	if err != nil {
		return GetDetailedRatingForUsageResult{}, fmt.Errorf("get current quantity: %w", err)
	}

	// Let's fetch invoice based realizations that are before the current run's service period to.
	eligibleRealizations := lo.Filter(genericCharge.GetRealizationBases(), func(run usagebased.RealizationRunBase, _ int) bool {
		// Voided realizations have had their billing effect undone, so rating must
		// not treat their periods as previously invoiced when calculating late usage.
		if run.IsVoidedBillingHistory() {
			return false
		}

		return run.ServicePeriodTo.Before(in.ServicePeriodTo)
	})

	switch genericCharge.GetBase().State.RatingEngine {
	case usagebased.RatingEngineDelta:
		alreadyBilledDetailedLines := make(usagebased.DetailedLines, 0, len(eligibleRealizations))
		for _, realization := range eligibleRealizations {
			alreadyBilledDetailedLines = append(alreadyBilledDetailedLines, realization.DetailedLines.OrEmpty()...)
		}

		out, err := s.deltaRater.Rate(ctx, delta.Input{
			Intent: genericCharge.GetBase().Intent.GetEffectiveIntent(),
			CurrentPeriod: delta.CurrentPeriod{
				MeteredQuantity: currentQuantity,
				ServicePeriod:   currentBillingPeriod(currentRunServicePeriod, eligibleRealizations),
			},
			AlreadyBilledDetailedLines: alreadyBilledDetailedLines,
		})
		recorder := billing.ValidationIssueRecorder{}
		if err := recorder.Record(err); err != nil {
			return GetDetailedRatingForUsageResult{}, err
		}

		return GetDetailedRatingForUsageResult{
			Totals: totals.DeltaTotals{
				Totals: out.DetailedLines.SumTotals(),
			},
			DetailedLines: out.DetailedLines,
			Quantity:      currentQuantity,
		}, recorder.ErrorsOrNil()
	case usagebased.RatingEnginePeriodPreserving:
		return s.ratePeriodPreservingDetails(ctx, ratePeriodPreservingDetailsInput{
			Input:                   in,
			Charge:                  charge,
			EligibleRealizations:    eligibleRealizations,
			CurrentQuantity:         currentQuantity,
			CurrentRunServicePeriod: currentRunServicePeriod,
		})
	default:
		return GetDetailedRatingForUsageResult{}, fmt.Errorf("unsupported rating engine: %s", genericCharge.GetBase().State.RatingEngine)
	}
}

func (s *service) ensureDetailedLinesLoadedForRating(ctx context.Context, charge usagebased.Charge, servicePeriodTo time.Time) (usagebased.Charge, error) {
	genericCharge, err := charge.AsChargeAccessor()
	if err != nil {
		return usagebased.Charge{}, err
	}

	realizations := genericCharge.GetRealizationBases()
	if len(realizations) == 0 {
		return charge, nil
	}

	if !lo.EveryBy(realizations, func(run usagebased.RealizationRunBase) bool {
		// Voided realizations are no longer part of the billable history, so rating
		// does not require detailed lines for them.
		if run.IsVoidedBillingHistory() {
			return true
		}

		return !run.ServicePeriodTo.Before(servicePeriodTo) || run.DetailedLines.IsPresent()
	}) {
		expandedCharge, err := s.detailedLinesFetcher.FetchDetailedLines(ctx, charge)
		if err != nil {
			return usagebased.Charge{}, fmt.Errorf("fetch detailed lines: %w", err)
		}

		charge = expandedCharge
		genericCharge, err = charge.AsChargeAccessor()
		if err != nil {
			return usagebased.Charge{}, err
		}
		realizations = genericCharge.GetRealizationBases()
	}

	for idx, run := range realizations {
		// Voided realizations are no longer part of the billable history, so rating
		// does not require detailed lines for them.
		if run.IsVoidedBillingHistory() {
			continue
		}

		// Extra safety: the fetcher contract should return all prior-run detailed
		// lines, but rating must not proceed with incomplete prior runs as we will overcharge
		// customers.
		if run.ServicePeriodTo.Before(servicePeriodTo) && !run.DetailedLines.IsPresent() {
			return usagebased.Charge{}, fmt.Errorf("prior runs[%d]: detailed lines must be expanded", idx)
		}
	}

	return charge, nil
}

func currentBillingPeriod(currentRunServicePeriod timeutil.ClosedPeriod, eligibleRealizations []usagebased.RealizationRunBase) timeutil.ClosedPeriod {
	currentBillingPeriod := currentRunServicePeriod
	for _, realization := range eligibleRealizations {
		if realization.ServicePeriodTo.After(currentBillingPeriod.From) {
			currentBillingPeriod.From = realization.ServicePeriodTo
		}
	}

	return currentBillingPeriod
}

type ratePeriodPreservingDetailsInput struct {
	Input                   GetDetailedRatingForUsageInput
	Charge                  usagebased.Charge
	EligibleRealizations    []usagebased.RealizationRunBase
	CurrentQuantity         alpacadecimal.Decimal
	CurrentRunServicePeriod timeutil.ClosedPeriod
}

func (s *service) ratePeriodPreservingDetails(ctx context.Context, in ratePeriodPreservingDetailsInput) (GetDetailedRatingForUsageResult, error) {
	// Let's sort the eligible realizations by service period to
	slices.SortStableFunc(in.EligibleRealizations, func(a, b usagebased.RealizationRunBase) int {
		return cmp.Compare(a.ServicePeriodTo.UnixNano(), b.ServicePeriodTo.UnixNano())
	})

	genericCharge, err := in.Charge.AsChargeAccessor()
	if err != nil {
		return GetDetailedRatingForUsageResult{}, err
	}

	servicePeriodFrom := genericCharge.GetBase().Intent.GetEffectiveServicePeriod().From
	priorPeriods := make([]periodpreserving.PriorPeriod, 0, len(in.EligibleRealizations))

	for _, realization := range in.EligibleRealizations {
		// TODO: when override-layer edits can move the effective service period
		// forward, filter or remap prior realizations that predate the effective
		// window so period-preserving rating cannot build invalid prior ranges.
		servicePeriod := timeutil.ClosedPeriod{
			From: servicePeriodFrom,
			To:   realization.ServicePeriodTo,
		}

		// TODO: Later persist prior-period value snapshots for previous runs to avoid re-querying them. This only
		// helps if we have customers with a lot of interim invoices.
		//
		// The future optimization should snapshot prior runs as follows:
		//
		// - Determine the previous run as the latest non-current run with `ServicePeriodTo < current ServicePeriodTo`.
		// - For monotonic-compatible meters (monotonic + SUM), load that previous run's stored prior-period values.
		// - Re-query prior run quantities using the current run's `StoredAtLT`.
		// - Iterate prior runs from newest to oldest.
		// - Once a freshly queried prior quantity matches the value stored by the previous run, stop querying older periods.
		// - Copy the remaining older prior-period values from the previous run instead.
		// - This avoids expensive meter queries for older periods when the previous snapshot already proves they have not changed.
		//
		// An alternative approach is to do two queries and aggregate from there (for SUM, COUNT, MIN, MAX, etc.).
		//
		// - Query the meter between [intent.ServicePeriodFrom ... servicePeriod.To) capped by [previousStoredAtLT ... currentStoredAtLT)
		// - Query the meter between [servicePeriod.To ... currentServicePeriod.To) capped by currentStoredAtLT
		// - Aggregate the two results

		priorPeriodQty, err := s.snapshotQuantity(ctx, snapshotQuantityInput{
			Customer:     in.Input.Customer.Customer,
			FeatureMeter: in.Input.FeatureMeter,
			// The invariant for *meter queries* is that it contains the aggregate quantity between [intent.ServicePeriodFrom ... servicePeriod.To) capped by StoredAtLT.
			// The service period captured inside the PriorPeriod only contains the prior period's service period from billing perspective, but rating engines need the
			// cumulative quantity for proper operation.
			ServicePeriod: timeutil.ClosedPeriod{
				From: genericCharge.GetBase().Intent.GetEffectiveServicePeriod().From,
				To:   realization.ServicePeriodTo,
			},
			StoredAtLT: in.Input.StoredAtLT,
		})
		if err != nil {
			return GetDetailedRatingForUsageResult{}, fmt.Errorf("get prior period quantity: %w", err)
		}

		priorPeriods = append(priorPeriods, periodpreserving.PriorPeriod{
			RunID:           realization.ID,
			MeteredQuantity: priorPeriodQty,
			ServicePeriod:   servicePeriod,
			DetailedLines:   realization.DetailedLines.OrEmpty(),
		})

		servicePeriodFrom = servicePeriod.To
	}

	billingPeriod := currentBillingPeriod(in.CurrentRunServicePeriod, in.EligibleRealizations)
	out, err := s.periodPreservingRater.Rate(ctx, periodpreserving.Input{
		Intent: genericCharge.GetBase().Intent.GetEffectiveIntent(),
		CurrentPeriod: periodpreserving.CurrentPeriod{
			MeteredQuantity: in.CurrentQuantity,
			ServicePeriod:   billingPeriod,
		},
		PriorPeriods: priorPeriods,
	})
	recorder := billing.ValidationIssueRecorder{}
	if err := recorder.Record(err); err != nil {
		return GetDetailedRatingForUsageResult{}, err
	}

	return GetDetailedRatingForUsageResult{
		Totals: totals.DeltaTotals{
			Totals: out.DetailedLines.SumTotals(),
		},
		DetailedLines: out.DetailedLines,
		Quantity:      in.CurrentQuantity,
	}, recorder.ErrorsOrNil()
}
