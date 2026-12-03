package customerbalance

import (
	"testing"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/ledger"
)

func TestLiveBalanceConsumesOnlyMatchingPlanSources(t *testing.T) {
	// given: the same feature has credits for two distinct plan versions.
	plans := []ledger.CreditFilters{
		{Version: ledger.CreditFiltersVersion2, Features: []string{"api-calls"}, Plans: []ledger.PlanFilter{{Key: "pro", Version: &ledger.VersionFilter{Eq: lo.ToPtr(1)}}}},
		{Version: ledger.CreditFiltersVersion2, Features: []string{"api-calls"}, Plans: []ledger.PlanFilter{{Key: "pro", Version: &ledger.VersionFilter{Eq: lo.ToPtr(2)}}}},
	}
	sources := []SpendableSource{
		{Filters: plans[0], Amount: alpacadecimal.NewFromInt(40)},
		{Filters: plans[1], Amount: alpacadecimal.NewFromInt(30)},
		{Amount: alpacadecimal.NewFromInt(10)},
	}
	// when: a v2 impact exceeds all matching sources.
	consumed := consumeLiveBalanceSources(sources, ledger.Route{Filters: plans[1]}, alpacadecimal.NewFromInt(100))
	// then: live allocation leaves v1 untouched, matching booked collection behavior.
	require.Equal(t, float64(40), consumed.InexactFloat64())
	require.Equal(t, float64(40), sources[0].Amount.InexactFloat64())
	require.Equal(t, float64(0), sources[1].Amount.InexactFloat64())
	require.Equal(t, float64(0), sources[2].Amount.InexactFloat64())
}
