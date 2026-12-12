package rating

import (
	"context"
	"fmt"
	"time"

	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	billingrating "github.com/openmeterio/openmeter/openmeter/billing/rating"
)

type GetTotalsForUsageInput struct {
	Charge                  usagebased.Charge
	Customer                billing.CustomerBillingProfile
	FeatureMeter            billingfeaturemeter.FeatureMeter
	StoredAtLT              time.Time
	IgnoreMinimumCommitment bool
}

func (i GetTotalsForUsageInput) Validate() error {
	if err := i.Charge.Validate(); err != nil {
		return fmt.Errorf("charge: %w", err)
	}

	if i.Customer.Customer == nil {
		return fmt.Errorf("customer is required")
	}

	if i.FeatureMeter.Meter == nil {
		return fmt.Errorf("feature meter is required")
	}

	if i.StoredAtLT.IsZero() {
		return fmt.Errorf("stored at lt is required")
	}

	return nil
}

type GetTotalsForUsageResult struct {
	Totals totals.Totals
	// MeteredQuantity is the cumulative snapshot quantity the totals were
	// rated from, so callers can report the usage behind the amounts.
	MeteredQuantity alpacadecimal.Decimal
}

// GetTotalsForUsage returns the rated totals for the charge at the requested stored-at offset.
// It avoids generating detailed lines, so prefer it over GetDetailedRatingForUsage when only totals are needed.
func (s *TotalsRater) GetTotalsForUsage(ctx context.Context, in GetTotalsForUsageInput) (GetTotalsForUsageResult, error) {
	if err := in.Validate(); err != nil {
		return GetTotalsForUsageResult{}, err
	}

	snapshotQuantity, err := s.snapshotQuantity(ctx, snapshotQuantityInput{
		Customer:      in.Customer.Customer,
		FeatureMeter:  in.FeatureMeter,
		ServicePeriod: in.Charge.Intent.GetEffectiveServicePeriod(),
		StoredAtLT:    in.StoredAtLT,
	})
	if err != nil {
		return GetTotalsForUsageResult{}, fmt.Errorf("get snapshot quantity: %w", err)
	}

	return s.rateQuantity(GetTotalsForQuantityInput{
		Charge:                  in.Charge,
		MeteredQuantity:         snapshotQuantity,
		IgnoreMinimumCommitment: in.IgnoreMinimumCommitment,
	})
}

type GetTotalsForQuantityInput struct {
	Charge                  usagebased.Charge
	MeteredQuantity         alpacadecimal.Decimal
	IgnoreMinimumCommitment bool
}

func (i GetTotalsForQuantityInput) Validate() error {
	return i.Charge.Validate()
}

// GetTotalsForQuantity prices an already measured quantity in the meter's units.
// The caller must use the same customer, feature, service period and storage cutoff.
func (s *TotalsRater) GetTotalsForQuantity(in GetTotalsForQuantityInput) (GetTotalsForUsageResult, error) {
	if err := in.Validate(); err != nil {
		return GetTotalsForUsageResult{}, err
	}

	return s.rateQuantity(in)
}

func (s *TotalsRater) rateQuantity(in GetTotalsForQuantityInput) (GetTotalsForUsageResult, error) {
	var opts []billingrating.GenerateDetailedLinesOption
	if in.IgnoreMinimumCommitment {
		opts = append(opts, billingrating.WithMinimumCommitmentIgnored())
	}

	ratingResult, err := s.ratingService.GenerateDetailedLines(usagebased.RateableIntent{
		Intent:        in.Charge.Intent.GetEffectiveIntent(),
		MeterValue:    in.MeteredQuantity,
		ServicePeriod: in.Charge.Intent.GetEffectiveServicePeriod(),
	}, opts...)
	recorder := billing.ValidationIssueRecorder{}
	if err := recorder.Record(err); err != nil {
		return GetTotalsForUsageResult{}, fmt.Errorf("rating totals: %w", err)
	}

	return GetTotalsForUsageResult{
		Totals:          ratingResult.Totals,
		MeteredQuantity: in.MeteredQuantity,
	}, recorder.ErrorsOrNil()
}
