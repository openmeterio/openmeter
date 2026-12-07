package meteredentitlement_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	meteredentitlement "github.com/openmeterio/openmeter/openmeter/entitlement/metered"
	"github.com/openmeterio/openmeter/openmeter/meter"
)

func TestBalanceQuerySpans(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	connector, deps := setupConnectorWithTelemetry(t, provider.Tracer("test"), nil)
	defer deps.Teardown()
	ctx := t.Context()

	// Given one grant and a cold two-hour distinct-count replay.
	m, err := deps.meterAdapter.GetMeterByIDOrSlug(ctx, meter.GetMeterInput{Namespace: namespace, IDOrSlug: deps.meterID})
	require.NoError(t, err)
	m.Aggregation = meter.MeterAggregationUniqueCount
	require.NoError(t, deps.meterAdapter.ReplaceMeters(ctx, []meter.Meter{m}))

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Hour)
	owner := createBalanceSnapshotOwner(t, deps, start)
	const grantNote = "do not export this grant note"
	_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
		Namespace:   owner.Namespace,
		OwnerID:     owner.ID,
		EffectiveAt: start,
		Amount:      12345.625,
		Metadata:    map[string]string{"note": grantNote},
	})
	require.NoError(t, err)
	deps.streamingConnector.AddSimpleEvent(meterSlug, 7, start.Add(time.Minute))

	// When reading the current balance and then hourly history for the same usage.
	_, err = connector.GetEntitlementBalance(ctx, owner, end)
	require.NoError(t, err)
	windows, _, err := connector.GetEntitlementBalanceHistory(ctx, owner, meteredentitlement.BalanceHistoryParams{
		From: &start, To: &end, WindowSize: meteredentitlement.WindowSizeHour, WindowTimeZone: *time.UTC,
	})
	require.NoError(t, err)
	require.Len(t, windows, 2)

	// Then the query can be found by entitlement, and its time bounds explain the replay.
	attributes := make(map[string][]attribute.KeyValue)
	for _, span := range recorder.Ended() {
		for _, field := range span.Attributes() {
			require.NotContains(t, field.Value.Emit(), grantNote, "%s: %s", span.Name(), field.Key)
			require.NotContains(t, field.Value.Emit(), "12345.625", "%s: %s", span.Name(), field.Key)
		}

		attributes[span.Name()] = append(attributes[span.Name()], span.Attributes()...)
	}

	for _, span := range []string{"meteredentitlement.GetEntitlementBalance", "meteredentitlement.GetEntitlementBalanceHistory"} {
		require.Contains(t, attributes[span], attribute.String("entitlement_id", owner.ID))
		require.Contains(t, attributes[span], attribute.String("owner_namespace", owner.Namespace))
	}

	require.Contains(t, attributes["meteredentitlement.DescribeOwner"], attribute.String("owner_id", owner.ID))
	require.Contains(t, attributes["meteredentitlement.DescribeOwner"], attribute.String("owner_namespace", owner.Namespace))
	require.Contains(t, attributes["meteredentitlement.GetEntitlementBalance"], attribute.String("at", end.Format(time.RFC3339)))
	require.Contains(t, attributes["meteredentitlement.GetEntitlementBalanceHistory"], attribute.String("period_from", start.String()))
	require.Contains(t, attributes["meteredentitlement.GetEntitlementBalanceHistory"], attribute.String("period_to", end.String()))
	require.Contains(t, attributes["credit.runEngine"], attribute.String("starting_snapshot_at", start.Format(time.RFC3339)))
	require.Contains(t, attributes["credit.runEngine"], attribute.String("until", end.Format(time.RFC3339)))
	require.Contains(t, attributes["meteredentitlement.GetEntitlementBalance"], attribute.String("meter.aggregation", "UNIQUE_COUNT"))
	require.Contains(t, attributes["credit.GetLastValidSnapshotAt"], attribute.String("credit.snapshot.lookup.outcome", "missing"))
	require.Contains(t, attributes["credit.GetBalanceSinceSnapshot"], attribute.Float64("credit.snapshot.replay.seconds", 7200))
	require.Contains(t, attributes["credit.QueryUsageFn"], attribute.Float64("query.phase_range_seconds", 7200))
	require.Contains(t, attributes["credit.QueryUsageFn"], attribute.Float64("query.distinct_end_read_range_seconds", 7200))
	require.Contains(t, attributes["credit.runEngine"], attribute.Int("query.grant_count", 1))
	require.Contains(t, attributes["meteredentitlement.GetEntitlementBalanceHistory"], attribute.String("query.window_size", "HOUR"))
	require.Contains(t, attributes["meteredentitlement.GetEntitlementBalanceHistory"], attribute.Int("query.window_count", 2))
	require.Contains(t, attributes["meteredentitlement.GetEntitlementBalanceHistory"], attribute.Int("query.window_rows", 1))

	// Given the meter returns a window row but no rows for the batched boundary query.
	deps.streamingConnector.AddRow(meterSlug, meter.MeterQueryRow{WindowStart: start, WindowEnd: end, Value: 1})

	// When history fails after loading window usage.
	_, _, err = connector.GetEntitlementBalanceHistory(ctx, owner, meteredentitlement.BalanceHistoryParams{
		From: &start, To: &end, WindowSize: meteredentitlement.WindowSizeHour, WindowTimeZone: *time.UTC,
	})
	require.ErrorContains(t, err, "expected 2 distinct counts, got 0")

	// Then the failing span retains the planned workload without the underlying error text.
	spans := recorder.Ended()
	failed := spans[len(spans)-1]
	require.Equal(t, "meteredentitlement.GetEntitlementBalanceHistory", failed.Name())
	require.Equal(t, codes.Error, failed.Status().Code)
	require.Empty(t, failed.Status().Description)
	require.Empty(t, failed.Events())
	require.Contains(t, failed.Attributes(), attribute.String("entitlement_id", owner.ID))
	require.Contains(t, failed.Attributes(), attribute.String("owner_namespace", owner.Namespace))
	require.Contains(t, failed.Attributes(), attribute.Int("query.window_rows", 1))
	require.Contains(t, failed.Attributes(), attribute.Int("query.distinct_batches_planned", 1))
	require.Contains(t, failed.Attributes(), attribute.Int("query.distinct_boundaries_planned", 2))
}
