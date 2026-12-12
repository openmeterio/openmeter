package customerbalance

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"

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
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// The database read fixes the outstanding amounts and their matching ledger
// entries. Usage is queried separately, with the same cutoff for every charge.
type balanceChargeRead struct {
	at           time.Time
	currencies   []currencies.CurrencyReference
	eligible     []balanceChargeCandidate
	usageCharges usagebased.Charges
	pending      []creditpurchase.Charge
	live         []currencyImpact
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

func (r *balanceChargeRead) load(ctx context.Context, s *service, input GetBalancesInput) error {
	grants, err := s.listPendingGrantCandidateCharges(ctx, input.CustomerID, r.at)
	if err != nil {
		return fmt.Errorf("list pending grants: %w", err)
	}

	filter := normalizeFeatureFilter(input.FeatureFilter)
	for _, grant := range grants {
		if isPendingCreditGrantAt(grant, r.at) && featureFilterMatchesCreditPurchase(filter, grant.Intent.Filters.Features) {
			r.pending = append(r.pending, grant)
		}
	}

	if input.AsOf != nil {
		return nil
	}

	// A code-only custom scope can match several currency IDs. Leave those
	// and multi-currency reads to selectCharges, which checks the resolved values.
	var currency *currencies.CurrencyReference
	if len(r.currencies) == 1 && (r.currencies[0].IsFiat() || lo.FromPtr(r.currencies[0].CustomCurrencyID) != "") {
		currency = &r.currencies[0]
	}

	items, err := s.listChargeLiveBalanceCandidates(ctx, input.CustomerID, currency)
	if err != nil {
		return err
	}

	return r.selectCharges(items, input)
}

// Keep the charge list order because charges can consume the same funding source.
type balanceChargeCandidate struct {
	charge   charges.Charge
	currency currencies.CurrencyReference
	amount   alpacadecimal.Decimal
	usage    *usagebased.Charge
}

func (r *balanceChargeRead) selectCharges(items []charges.Charge, input GetBalancesInput) error {
	filter := normalizeFeatureFilter(input.FeatureFilter)
	for _, item := range items {
		currency, err := item.GetCurrency()
		if err != nil {
			return err
		}

		ref := currency.Reference()
		if len(r.currencies) > 0 && !slices.ContainsFunc(r.currencies, func(scope currencies.CurrencyReference) bool {
			return currencyReferenceMatches(ref, scope)
		}) {
			continue
		}

		c := balanceChargeCandidate{charge: item, currency: ref}
		switch item.Type() {
		case meta.ChargeTypeFlatFee:
			charge, err := item.AsFlatFeeCharge()
			if err != nil {
				return err
			}

			if r.at.Before(charge.Intent.GetEffectiveInvoiceAt()) || !featureFilterMatchesChargeFeatureKey(filter, charge.Intent.GetFeatureKey()) {
				continue
			}

			c.amount = charge.State.AmountAfterProration
		case meta.ChargeTypeUsageBased:
			charge, err := item.AsUsageBasedCharge()
			if err != nil {
				return err
			}

			if r.at.Before(charge.Intent.GetEffectiveServicePeriod().From) || !featureFilterMatchesChargeFeatureKey(filter, charge.Intent.GetFeatureKey()) {
				continue
			}

			c.usage = &charge
			r.usageCharges = append(r.usageCharges, charge)
		default:
			continue
		}

		r.eligible = append(r.eligible, c)
	}

	return nil
}

func (r *balanceChargeRead) rate(ctx context.Context, s *service, input GetBalancesInput) error {
	var err error
	var cust *customer.Customer
	var meters featuremeter.FeatureMeters
	if len(r.usageCharges) > 0 {
		cust, err = s.Customers.GetCustomer(ctx, customer.GetCustomerInput{CustomerID: &input.CustomerID})
		if err != nil {
			return fmt.Errorf("get usage customer: %w", err)
		}

		meters, err = s.FeatureMeters.Resolve(ctx, input.CustomerID.Namespace, r.usageCharges...)
		if err != nil {
			return fmt.Errorf("resolve charge meters: %w", err)
		}
	}

	quantities := make(measuredQuantities)
	impacts := make([]currencyImpact, 0, len(r.eligible))
	for _, c := range r.eligible {
		if charge := c.usage; charge != nil {
			featureMeter, err := meters.Get(*charge)
			if err != nil {
				return fmt.Errorf("resolve meter for charge %s: %w", charge.ID, err)
			}

			totals, err := quantities.rate(ctx, s.UsageRater, usagerating.GetTotalsForUsageInput{
				Charge:                  *charge,
				Customer:                billing.CustomerBillingProfile{Customer: cust},
				FeatureMeter:            featureMeter,
				StoredAtLT:              r.at,
				IgnoreMinimumCommitment: r.at.Before(charge.Intent.GetEffectiveServicePeriod().To),
			})
			if _, err := billing.ToValidationIssues(err, billing.RequireWarningsOnly()); err != nil {
				return fmt.Errorf("rate charge %s: %w", charge.ID, err)
			}

			c.amount = totals.Totals.Total
		}

		impact, err := newImpactOrNil(c.charge, c.amount)
		if err != nil {
			return err
		}

		if impact != nil {
			impacts = append(impacts, currencyImpact{currency: c.currency, impact: *impact})
		}
	}

	r.live = impacts

	return nil
}

// A balance read has one customer, one cutoff and one resolved definition per
// feature ID (including its meter filters). Keep quantities local to that read.
type measuredQuantities map[usageWindow]alpacadecimal.Decimal

type usageWindow struct {
	featureID string
	period    timeutil.ClosedPeriod
}

func (q measuredQuantities) rate(ctx context.Context, rater usageRater, in usagerating.GetTotalsForUsageInput) (usagerating.GetTotalsForUsageResult, error) {
	window := usageWindow{
		featureID: in.FeatureMeter.Feature.ID,
		period:    in.Charge.Intent.GetEffectiveServicePeriod(),
	}

	// Prices, units and minimum commitments can differ even for identical usage.
	if quantity, ok := q[window]; ok {
		return rater.GetTotalsForQuantity(usagerating.GetTotalsForQuantityInput{
			Charge:                  in.Charge,
			MeteredQuantity:         quantity,
			IgnoreMinimumCommitment: in.IgnoreMinimumCommitment,
		})
	}

	totals, err := rater.GetTotalsForUsage(ctx, in)
	if err == nil && window.featureID != "" {
		q[window] = totals.MeteredQuantity
	}

	return totals, err
}
