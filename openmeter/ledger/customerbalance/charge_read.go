package customerbalance

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagerating "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating"
	"github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/pkg/clock"
)

// A balance request visits the same customer and feature scope during currency
// discovery and again for each currency. Keep the results of those charge reads
// until the request finishes. A nil slice means the read hasn't happened yet.
type balanceChargeRead struct {
	at         time.Time
	currencies []currencies.CurrencyReference
	live       []currencyImpact
	pending    []creditpurchase.Charge
}

type currencyImpact struct {
	currency currencies.CurrencyReference
	impact   Impact
}

func newBalanceChargeRead(asOf *time.Time, scopes []currencies.CurrencyReference) *balanceChargeRead {
	at := clock.Now()
	if asOf != nil {
		at = *asOf
	}

	return &balanceChargeRead{at: at, currencies: scopes}
}

func (r *balanceChargeRead) pendingGrants(ctx context.Context, s *service, id customer.CustomerID, filter mo.Option[creditpurchase.FeatureFilters]) ([]creditpurchase.Charge, error) {
	if r.pending != nil {
		return r.pending, nil
	}

	items, err := s.listPendingGrantCandidateCharges(ctx, id)
	if err != nil {
		return nil, err
	}

	grants := make([]creditpurchase.Charge, 0, len(items))
	for _, item := range items {
		grant, err := item.AsCreditPurchaseCharge()
		if err != nil {
			return nil, err
		}

		if isPendingCreditGrantAt(grant, r.at) && featureFilterMatchesCreditPurchase(filter, grant.Intent.Filters.Features) {
			grants = append(grants, grant)
		}
	}

	r.pending = grants

	return grants, nil
}

func (r *balanceChargeRead) liveImpacts(ctx context.Context, s *service, id customer.CustomerID, filter mo.Option[creditpurchase.FeatureFilters]) ([]currencyImpact, error) {
	if r.live != nil {
		return r.live, nil
	}

	items, err := s.listChargeLiveBalanceCandidates(ctx, id)
	if err != nil {
		return nil, err
	}

	// Keep the charge list order because charges can consume the same funding source.
	type candidate struct {
		charge   charges.Charge
		currency currencies.CurrencyReference
		amount   alpacadecimal.Decimal
		usage    *usagebased.Charge
	}
	var eligible []candidate
	var usageCharges usagebased.Charges
	for _, item := range items {
		currency, err := item.GetCurrency()
		if err != nil {
			return nil, err
		}

		ref := currency.Reference()
		if len(r.currencies) > 0 && !slices.ContainsFunc(r.currencies, func(scope currencies.CurrencyReference) bool {
			return currencyReferenceMatches(ref, scope)
		}) {
			continue
		}

		c := candidate{charge: item, currency: ref}
		switch item.Type() {
		case meta.ChargeTypeFlatFee:
			charge, err := item.AsFlatFeeCharge()
			if err != nil {
				return nil, err
			}

			if r.at.Before(charge.Intent.GetEffectiveInvoiceAt()) || !featureFilterMatchesChargeFeatureKey(filter, charge.Intent.GetFeatureKey()) {
				continue
			}

			c.amount = charge.State.AmountAfterProration
		case meta.ChargeTypeUsageBased:
			charge, err := item.AsUsageBasedCharge()
			if err != nil {
				return nil, err
			}

			if r.at.Before(charge.Intent.GetEffectiveServicePeriod().From) || !featureFilterMatchesChargeFeatureKey(filter, charge.Intent.GetFeatureKey()) {
				continue
			}

			c.usage = &charge
			usageCharges = append(usageCharges, charge)
		default:
			continue
		}

		eligible = append(eligible, c)
	}

	var cust *customer.Customer
	var meters featuremeter.FeatureMeters
	if len(usageCharges) > 0 {
		cust, err = s.Customers.GetCustomer(ctx, customer.GetCustomerInput{CustomerID: &id})
		if err != nil {
			return nil, fmt.Errorf("get usage customer: %w", err)
		}

		meters, err = s.FeatureMeters.Resolve(ctx, id.Namespace, usageCharges...)
		if err != nil {
			return nil, fmt.Errorf("resolve charge meters: %w", err)
		}
	}

	impacts := make([]currencyImpact, 0, len(eligible))
	for _, c := range eligible {
		if charge := c.usage; charge != nil {
			featureMeter, err := meters.Get(*charge)
			if err != nil {
				return nil, fmt.Errorf("resolve meter for charge %s: %w", charge.ID, err)
			}

			totals, err := s.UsageRater.GetTotalsForUsage(ctx, usagerating.GetTotalsForUsageInput{
				Charge:                  *charge,
				Customer:                billing.CustomerBillingProfile{Customer: cust},
				FeatureMeter:            featureMeter,
				StoredAtLT:              r.at,
				IgnoreMinimumCommitment: r.at.Before(charge.Intent.GetEffectiveServicePeriod().To),
			})
			if _, err := billing.ToValidationIssues(err, billing.RequireWarningsOnly()); err != nil {
				return nil, fmt.Errorf("rate charge %s: %w", charge.ID, err)
			}

			c.amount = totals.Totals.Total
		}

		impact, err := newImpactOrNil(c.charge, c.amount)
		if err != nil {
			return nil, err
		}

		if impact != nil {
			impacts = append(impacts, currencyImpact{currency: c.currency, impact: *impact})
		}
	}

	r.live = impacts

	return impacts, nil
}
