package service

import (
	"context"
	"fmt"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagebasedrating "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating"
	"github.com/openmeterio/openmeter/pkg/clock"
)

func (s *service) GetCurrentTotals(ctx context.Context, input usagebased.GetCurrentTotalsInput) (usagebased.GetCurrentTotalsResult, error) {
	if err := input.Validate(); err != nil {
		return usagebased.GetCurrentTotalsResult{}, err
	}

	charge, err := s.adapter.GetByID(ctx, usagebased.GetByIDInput{
		ChargeID: input.ChargeID,
		Expands:  meta.Expands{meta.ExpandRealizations},
	})
	if err != nil {
		return usagebased.GetCurrentTotalsResult{}, fmt.Errorf("get charge: %w", err)
	}

	chargeAccessor, err := charge.AsChargeAccessor()
	if err != nil {
		return usagebased.GetCurrentTotalsResult{}, err
	}

	chargeBase := chargeAccessor.GetBase()

	customerOverride, err := s.customerOverrideService.GetCustomerBillingProfile(ctx, billing.GetCustomerBillingProfileInput{
		Customer: chargeBase.GetCustomerID(),
		Expand: billing.CustomerBillingProfileExpand{
			Customer: true,
		},
	})
	if err != nil {
		return usagebased.GetCurrentTotalsResult{}, fmt.Errorf("get customer override: %w", err)
	}

	featureMeters, err := s.featureMeterResolver.Resolve(ctx, chargeBase.Namespace, chargeBase)
	if err != nil {
		return usagebased.GetCurrentTotalsResult{}, fmt.Errorf("resolve feature meters: %w", err)
	}

	featureMeter, err := featureMeters.Get(chargeBase)
	if err != nil {
		return usagebased.GetCurrentTotalsResult{}, fmt.Errorf("resolve feature meter: %w", err)
	}

	now := clock.Now()

	dueTotals, err := s.rater.GetTotalsForUsage(ctx, usagebasedrating.GetTotalsForUsageInput{
		Charge:                  chargeAccessor,
		Customer:                customerOverride,
		FeatureMeter:            featureMeter,
		StoredAtLT:              now,
		IgnoreMinimumCommitment: now.Before(chargeBase.Intent.GetEffectiveServicePeriod().To),
	})
	issues, err := billing.ToValidationIssues(err, billing.RequireWarningsOnly())
	if err != nil {
		return usagebased.GetCurrentTotalsResult{}, fmt.Errorf("get totals for usage: %w", err)
	}

	return usagebased.GetCurrentTotalsResult{
		Charge:           charge,
		DueTotals:        dueTotals.Totals,
		MeteredQuantity:  dueTotals.MeteredQuantity,
		ValidationIssues: issues,
	}, nil
}
