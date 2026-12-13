package rte

import (
	"context"

	"github.com/openmeterio/openmeter/openmeter/rte/creditbalance"
	"github.com/openmeterio/openmeter/openmeter/rte/meteredentitlement"
)

type Service interface {
	// RefreshDemand runs the calculation for a claimed demand. Only this path
	// uses checkpoints.
	RefreshDemand(context.Context, RefreshDemandInput) error

	CreditBalances() Calculation[creditbalance.Key, creditbalance.Balance]
	MeteredEntitlements() Calculation[meteredentitlement.Key, meteredentitlement.Balance]
}

type RefreshDemandInput struct {
	Target CalculationTarget

	// UseCheckpoints allows the calculation to start from saved checkpoints.
	// Leave it unset when the context carries a transaction with uncommitted
	// postings: checkpoint reads use their own connection and would miss them.
	UseCheckpoints bool
}
