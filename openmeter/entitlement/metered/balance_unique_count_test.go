package meteredentitlement_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func TestGetEntitlementBalanceUniqueCountAcrossSnapshotAndReset(t *testing.T) {
	connector, deps := setupConnector(t)
	defer deps.Teardown()
	ctx := t.Context()

	// Given a yearly entitlement with a snapshot halfway through its second year.
	anchor := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)
	openingPeriodStart := anchor.AddDate(1, 0, 0)
	snapshotAt := openingPeriodStart.AddDate(0, 6, 0)
	resetAt := openingPeriodStart.AddDate(1, 0, 0)
	queryAt := resetAt.Add(time.Hour)

	m, err := deps.meterAdapter.GetMeterByIDOrSlug(ctx, meter.GetMeterInput{Namespace: namespace, IDOrSlug: deps.meterID})
	require.NoError(t, err)
	m.Aggregation = meter.MeterAggregationUniqueCount
	require.NoError(t, deps.meterAdapter.ReplaceMeters(ctx, []meter.Meter{m}))

	owner := createBalanceSnapshotOwner(t, deps, anchor)
	g, err := deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
		Namespace:        owner.Namespace,
		OwnerID:          owner.ID,
		EffectiveAt:      openingPeriodStart,
		Amount:           10,
		ResetMaxRollover: 10,
	})
	require.NoError(t, err)
	require.NoError(t, deps.balanceSnapshotService.Save(ctx, owner, []balance.Snapshot{{
		At:            snapshotAt,
		Balances:      balance.Map{g.ID: 8},
		Usage:         balance.SnapshottedUsage{Since: openingPeriodStart, Usage: 2},
		UsageSnapshot: &balance.UsageSnapshot{Usage: 2, TotalGrantUsage: 2},
	}}))

	// Users 1 and 2 were counted in the snapshot. User 3 visits on both
	// sides of the reset and must burn one unit in each period.
	deps.streamingConnector.AddSimpleEvent(meterSlug, 1, openingPeriodStart.Add(time.Minute))
	deps.streamingConnector.AddSimpleEvent(meterSlug, 2, openingPeriodStart.Add(2*time.Minute))
	deps.streamingConnector.AddSimpleEvent(meterSlug, 3, resetAt.Add(-time.Minute))
	deps.streamingConnector.AddSimpleEvent(meterSlug, 3, resetAt.Add(time.Minute))

	result, err := connector.GetEntitlementBalance(ctx, owner, queryAt)
	require.NoError(t, err)
	require.Equal(t, 6.0, result.Balance)
	require.Equal(t, 1.0, result.UsageInPeriod)
	require.True(t, resetAt.Equal(result.StartOfPeriod))

	// Both cumulative reads for the opening phase must start in the snapshot's year.
	var windows []timeutil.ClosedPeriod
	for _, query := range deps.streamingConnector.MeterQueries() {
		windows = append(windows, timeutil.ClosedPeriod{From: query.From.UTC(), To: query.To.UTC()})
	}

	require.Contains(t, windows, timeutil.ClosedPeriod{From: openingPeriodStart, To: snapshotAt})
	require.Contains(t, windows, timeutil.ClosedPeriod{From: openingPeriodStart, To: resetAt})
	require.Contains(t, windows, timeutil.ClosedPeriod{From: resetAt, To: queryAt})
}
