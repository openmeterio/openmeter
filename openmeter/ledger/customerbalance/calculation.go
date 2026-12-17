package customerbalance

import (
	"fmt"

	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
)

type Impact struct {
	charges.Charge

	amount          alpacadecimal.Decimal
	realizedCredits alpacadecimal.Decimal
	creditRoute     ledger.Route
}

// NewImpact reads the realized credits and the credit route off the charge up
// front, so a charge that cannot be read fails here instead of counting as
// zero credits later.
func NewImpact(charge charges.Charge, amount alpacadecimal.Decimal) (Impact, error) {
	if _, err := charge.SettlementMode(); err != nil {
		return Impact{}, err
	}

	impact := Impact{
		Charge: charge,
		amount: amount,
	}

	switch charge.Type() {
	case meta.ChargeTypeFlatFee:
		flatFee, err := charge.AsFlatFeeCharge()
		if err != nil {
			return Impact{}, err
		}

		impact.creditRoute = ledger.Route{Filters: flatFee.Intent.GetCreditFilters()}

		if currentRun := flatFee.Realizations.CurrentRun; currentRun != nil && !currentRun.IsVoidedBillingHistory() {
			impact.realizedCredits = currentRun.CreditRealizations.Sum()
		}
	case meta.ChargeTypeUsageBased:
		usageBased, err := charge.UsageBasedAccessor()
		if err != nil {
			return Impact{}, err
		}

		impact.creditRoute = ledger.Route{Filters: usageBased.GetIntent().GetCreditFilters()}

		revenues := usageBased.GetRevenueRecognitionBases()

		// Voided billing history either has already been reversed through billing,
		// or should have been removed by prorating/credit-note support. In both
		// cases it must not reduce the customer's outstanding balance.
		for _, run := range usageBased.GetRealizationBases().WithoutVoidedBillingHistory() {
			revenue, err := revenues.GetByRealizationRun(run)
			if err != nil {
				return Impact{}, fmt.Errorf("realized credits of charge %s: %w", usageBased.GetChargeID().ID, err)
			}

			impact.realizedCredits = impact.realizedCredits.Add(revenue.CreditsAllocated.Sum())
		}
	}

	return impact, nil
}

func (i Impact) OutstandingAmount() alpacadecimal.Decimal {
	amount := i.amount.Sub(i.RealizedCredits())
	if amount.IsNegative() {
		return alpacadecimal.Zero
	}

	return amount
}

func (i Impact) RealizedCredits() alpacadecimal.Decimal {
	return i.realizedCredits
}

func (i Impact) BoundedAmount() alpacadecimal.Decimal {
	settlementMode, err := i.SettlementMode()
	if err != nil || settlementMode != productcatalog.CreditThenInvoiceSettlementMode {
		return alpacadecimal.Zero
	}

	return i.OutstandingAmount()
}

func (i Impact) UnboundedAmount() alpacadecimal.Decimal {
	settlementMode, err := i.SettlementMode()
	if err != nil || settlementMode != productcatalog.CreditOnlySettlementMode {
		return alpacadecimal.Zero
	}

	return i.OutstandingAmount()
}

func (i Impact) CreditRoute() ledger.Route {
	return i.creditRoute
}

type chargeLiveBalanceCalculator struct{}

func (chargeLiveBalanceCalculator) CalculateLiveBalance(bookedBalance alpacadecimal.Decimal, impacts []Impact) alpacadecimal.Decimal {
	boundedAmount, unboundedAmount := sumImpactAmounts(impacts)

	// credit_then_invoice can only consume positive balance, while credit_only can drive it negative.
	liveBalance := applyBoundedAmount(bookedBalance, boundedAmount)

	return liveBalance.Sub(unboundedAmount)
}

func (chargeLiveBalanceCalculator) CalculateLiveBalanceFromSources(startingBalance alpacadecimal.Decimal, sources []SpendableSource, impacts []Impact) alpacadecimal.Decimal {
	liveBalance := startingBalance

	for _, impact := range impacts {
		if boundedAmount := impact.BoundedAmount(); boundedAmount.IsPositive() {
			liveBalance = liveBalance.Sub(consumeLiveBalanceSources(sources, impact.CreditRoute(), boundedAmount))
		}

		// credit_only can create feature-attributed advance/negative balance, so
		// it still changes live balance even when no positive eligible source
		// exists for the impact.
		liveBalance = liveBalance.Sub(impact.UnboundedAmount())
	}

	return liveBalance
}

func consumeLiveBalanceSources(sources []SpendableSource, targetRoute ledger.Route, target alpacadecimal.Decimal) alpacadecimal.Decimal {
	remaining := target
	consumed := alpacadecimal.Zero

	for idx := range sources {
		if !sources[idx].Filters.Matches(targetRoute) {
			continue
		}

		amount := sources[idx].Amount
		if amount.GreaterThan(remaining) {
			amount = remaining
		}

		sources[idx].Amount = sources[idx].Amount.Sub(amount)
		remaining = remaining.Sub(amount)
		consumed = consumed.Add(amount)
		if remaining.IsZero() {
			break
		}
	}

	return consumed
}

func sumImpactAmounts(impacts []Impact) (bounded alpacadecimal.Decimal, unbounded alpacadecimal.Decimal) {
	bounded = alpacadecimal.Zero
	unbounded = alpacadecimal.Zero

	for _, impact := range impacts {
		bounded = bounded.Add(impact.BoundedAmount())
		unbounded = unbounded.Add(impact.UnboundedAmount())
	}

	return bounded, unbounded
}

func applyBoundedAmount(balance alpacadecimal.Decimal, amount alpacadecimal.Decimal) alpacadecimal.Decimal {
	if !balance.GreaterThan(alpacadecimal.Zero) {
		return balance
	}

	if amount.GreaterThan(balance) {
		return alpacadecimal.Zero
	}

	return balance.Sub(amount)
}
