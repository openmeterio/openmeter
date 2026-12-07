package meteredentitlement_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	creditmetrics "github.com/openmeterio/openmeter/openmeter/credit/metrics"
	"github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/unitconfig"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func TestBalanceSnapshotLookupAndReplayMetrics(t *testing.T) {
	ctx := t.Context()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { require.NoError(t, provider.Shutdown(ctx)) }()

	snapshotMetrics, err := creditmetrics.NewSnapshots(provider.Meter("test"))
	require.NoError(t, err)
	connector, deps := setupConnectorWithTelemetry(t, noop.NewTracerProvider().Tracer("test"), snapshotMetrics)
	defer deps.Teardown()

	// Given one grant with two usage events, one on each side of the future opening.
	const day = 24 * time.Hour
	start := getAnchor(t)
	snapshotAt := start.Add(day)
	queryAt := start.Add(13 * day)
	owner := createBalanceSnapshotOwner(t, deps, start)
	g, err := deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
		Namespace:   owner.Namespace,
		OwnerID:     owner.ID,
		EffectiveAt: start,
		Amount:      100,
	})
	require.NoError(t, err)
	deps.streamingConnector.AddSimpleEvent(meterSlug, 2, start.Add(time.Minute))
	deps.streamingConnector.AddSimpleEvent(meterSlug, 3, snapshotAt.Add(time.Minute))

	var snapshotReads balanceQueryCounter
	deps.dbClient.BalanceSnapshot.Intercept(&snapshotReads)

	// A cold read replays 13 days. An opening one day after measurement began cuts that to 12.
	cold, err := connector.GetEntitlementBalance(ctx, owner, queryAt)
	require.NoError(t, err)
	require.Equal(t, 95.0, cold.Balance)

	opening := balance.Snapshot{
		At:            snapshotAt,
		Balances:      balance.Map{g.ID: 98},
		Usage:         balance.SnapshottedUsage{Since: start, Usage: 2},
		UsageSnapshot: &balance.UsageSnapshot{Usage: 2, TotalGrantUsage: 2},
	}
	require.NoError(t, deps.balanceSnapshotService.Save(ctx, owner, []balance.Snapshot{opening}))
	warm, err := connector.GetEntitlementBalance(ctx, owner, queryAt)
	require.NoError(t, err)
	require.Equal(t, cold, warm)

	// A standalone lookup only selects the opening. History replays to its
	// requested start, then runs the requested range from that calculated balance.
	_, err = deps.creditConnector.GetLastValidSnapshotAt(ctx, owner, queryAt)
	require.NoError(t, err)
	_, err = deps.creditConnector.GetBalanceForPeriod(ctx, owner, timeutil.ClosedPeriod{From: queryAt, To: queryAt.Add(time.Hour)})
	require.NoError(t, err)

	// A newer opening in different units must fall back to all 13 days again.
	opening.At = snapshotAt.Add(time.Hour)
	opening.UnitConfig = &unitconfig.UnitConfig{
		Operation:        unitconfig.UnitConfigOperationMultiply,
		ConversionFactor: alpacadecimal.NewFromInt(2),
	}
	opening.Balances[g.ID] = 900
	require.NoError(t, deps.balanceSnapshotService.Save(ctx, owner, []balance.Snapshot{opening}))
	recomputed, err := connector.GetEntitlementBalance(ctx, owner, queryAt)
	require.NoError(t, err)
	require.Equal(t, cold, recomputed)
	require.Equal(t, 5, snapshotReads.count, "each calculation or standalone lookup reads snapshot storage once")

	// A cold read for another entitlement must have its own series.
	other := createBalanceSnapshotOwner(t, deps, start)
	_, err = connector.GetEntitlementBalance(ctx, other, queryAt)
	require.NoError(t, err)

	// A storage error counts as a failed selection and starts no replay.
	lookupErr := errors.New("snapshot lookup failed")
	deps.dbClient.BalanceSnapshot.Intercept(db.InterceptFunc(func(db.Querier) db.Querier {
		return db.QuerierFunc(func(context.Context, db.Query) (db.Value, error) { return nil, lookupErr })
	}))
	_, err = connector.GetEntitlementBalance(ctx, owner, queryAt)
	require.ErrorIs(t, err, lookupErr)

	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &collected))
	type seriesKey struct {
		id, purpose, outcome string
	}
	series := func(attrs attribute.Set) seriesKey {
		require.Equal(t, 4, attrs.Len())
		ns, ok := attrs.Value("owner_namespace")
		require.True(t, ok)
		require.Equal(t, owner.Namespace, ns.AsString())
		id, ok := attrs.Value("entitlement_id")
		require.True(t, ok)
		purpose, ok := attrs.Value("purpose")
		require.True(t, ok)
		outcome, ok := attrs.Value("outcome")
		require.True(t, ok)

		return seriesKey{id.AsString(), purpose.AsString(), outcome.AsString()}
	}

	lookups := make(map[seriesKey]int64)
	ages := make(map[seriesKey]float64)
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			switch m.Name {
			case "openmeter.credit.snapshot.lookups":
				for _, pt := range m.Data.(metricdata.Sum[int64]).DataPoints {
					lookups[series(pt.Attributes)] = pt.Value
				}
			case "openmeter.credit.snapshot.replay_age":
				require.Equal(t, "s", m.Unit)
				for _, pt := range m.Data.(metricdata.Histogram[float64]).DataPoints {
					require.EqualValues(t, 1, pt.Count)
					require.Contains(t, pt.Bounds, (7 * day).Seconds())
					require.Contains(t, pt.Bounds, (12 * day).Seconds())
					ages[series(pt.Attributes)] = pt.Sum
				}
			}
		}
	}

	require.Equal(t, map[seriesKey]int64{
		{owner.ID, "balance", "missing"}:      1,
		{owner.ID, "balance", "hit"}:          1,
		{owner.ID, "balance", "incompatible"}: 1,
		{owner.ID, "balance", "error"}:        1,
		{owner.ID, "standalone", "hit"}:       1,
		{owner.ID, "history", "hit"}:          1,
		{other.ID, "balance", "missing"}:      1,
	}, lookups)
	require.Equal(t, map[seriesKey]float64{
		{owner.ID, "balance", "missing"}:      (13 * day).Seconds(),
		{owner.ID, "balance", "incompatible"}: (13 * day).Seconds(),
		{owner.ID, "balance", "hit"}:          (12 * day).Seconds(),
		{owner.ID, "history", "hit"}:          (12 * day).Seconds(),
		{other.ID, "balance", "missing"}:      (13 * day).Seconds(),
	}, ages)
}
