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

	amount alpacadecimal.Decimal
}

func NewImpact(charge charges.Charge, amount alpacadecimal.Decimal) (Impact, error) {
	if _, err := charge.SettlementMode(); err != nil {
		return Impact{}, err
	}

	if charge.Type() == meta.ChargeTypeUsageBased {
		usageBasedCharge, err := charge.AsUsageBasedCharge()
		if err != nil {
			return Impact{}, err
		}

		if _, err := usageBasedCharge.RecognizedRevenuesWithoutVoidedBillingHistory(); err != nil {
			return Impact{}, fmt.Errorf("resolving recognized revenue of usage based charge %s: %w", usageBasedCharge.ID, err)
		}
	}

	return Impact{
		Charge: charge,
		amount: amount,
	}, nil
}

func (i Impact) OutstandingAmount() alpacadecimal.Decimal {
	amount := i.amount.Sub(i.RealizedCredits())
	if amount.IsNegative() {
		return alpacadecimal.Zero
	}

	return amount
}

func (i Impact) RealizedCredits() alpacadecimal.Decimal {
	switch i.Type() {
	case meta.ChargeTypeFlatFee:
		charge, _ := i.AsFlatFeeCharge()
		if charge.Realizations.CurrentRun == nil {
			return alpacadecimal.Zero
		}

		if charge.Realizations.CurrentRun.IsVoidedBillingHistory() {
			return alpacadecimal.Zero
		}

		return charge.Realizations.CurrentRun.CreditRealizations.Sum()
	case meta.ChargeTypeUsageBased:
		charge, _ := i.AsUsageBasedCharge()

		// Voided billing history either has already been reversed through billing,
		// or should have been removed by prorating/credit-note support. In both
		// cases it must not reduce the customer's outstanding balance. NewImpact
		// already resolved these records, so the error cannot occur here.
		revenues, _ := charge.RecognizedRevenuesWithoutVoidedBillingHistory()

		return revenues.CreditsAllocated().Sum()
	default:
		return alpacadecimal.Zero
	}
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
	switch i.Type() {
	case meta.ChargeTypeFlatFee:
		charge, _ := i.AsFlatFeeCharge()
		return ledger.Route{Filters: charge.Intent.GetCreditFilters()}
	case meta.ChargeTypeUsageBased:
		charge, _ := i.AsUsageBasedCharge()
		return ledger.Route{Filters: charge.Intent.GetCreditFilters()}
	default:
		return ledger.Route{}
	}
}

type chargeLiveBalanceCalculator struct{}

func (chargeLiveBalanceCalculator) CalculateLiveBalance(bookedBalance alpacadecimal.Decimal, impacts []Impact) alpacadecimal.Decimal {
	boundedAmount, unboundedAmount := sumImpactAmounts(impacts)

	// credit_then_invoice can only consume positive balance, while credit_only can drive it negative.
	liveBalance := applyBoundedAmount(bookedBalance, boundedAmount)

	return liveBalance.Sub(unboundedAmount)
}

func (chargeLiveBalanceCalculator) CalculateLiveBalanceFromSources(startingBalance alpacadecimal.Decimal, sources []liveBalanceSource, impacts []Impact) alpacadecimal.Decimal {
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

func consumeLiveBalanceSources(sources []liveBalanceSource, targetRoute ledger.Route, target alpacadecimal.Decimal) alpacadecimal.Decimal {
	remaining := target
	consumed := alpacadecimal.Zero

	for idx := range sources {
		if !sources[idx].route.Filters.Matches(targetRoute) {
			continue
		}

		amount := sources[idx].amount
		if amount.GreaterThan(remaining) {
			amount = remaining
		}

		sources[idx].amount = sources[idx].amount.Sub(amount)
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
