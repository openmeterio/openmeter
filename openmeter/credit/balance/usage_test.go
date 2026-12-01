package balance_test

import (
	"context"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/unitconfig"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	streamingtestutils "github.com/openmeterio/openmeter/openmeter/streaming/testutils"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func TestPhaseUsageQuery(t *testing.T) {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	phase := timeutil.ClosedPeriod{From: from, To: from.Add(2 * time.Minute)}
	prefix := timeutil.ClosedPeriod{From: from, To: from.Add(time.Minute)}
	owner := grant.Owner{
		NamespacedID: models.NamespacedID{Namespace: "ns", ID: "owner"},
		Meter:        meter.Meter{Key: "quantity", Aggregation: meter.MeterAggregationSum},
		DefaultQueryParams: streaming.QueryParams{
			FilterSubject: []string{"subject"},
			FilterGroupBy: map[string]filter.FilterString{"region": {Eq: lo.ToPtr("east")}},
		},
		UnitConfig: &unitconfig.UnitConfig{
			Operation:        unitconfig.UnitConfigOperationDivide,
			ConversionFactor: alpacadecimal.NewFromInt(10),
		},
	}
	source := streamingtestutils.NewMockStreamingConnector(t)
	source.AddSimpleEvent(owner.Meter.Key, 5, from)
	source.AddSimpleEvent(owner.Meter.Key, -5, from)
	source.AddSimpleEvent(owner.Meter.Key, 17, prefix.To)
	config := balance.UsageQuerierConfig{
		StreamingConnector: source,
		DescribeOwner: func(context.Context, models.NamespacedID) (grant.Owner, error) {
			return owner, nil
		},
	}

	t.Run("reads the owner's raw usage and converts the result once", func(t *testing.T) {
		config.PhaseUsageQuery = func(p timeutil.ClosedPeriod, reader balance.PhaseUsageReader) (float64, error) {
			require.Equal(t, phase, p)
			found, err := reader.HasEvents(prefix)
			require.NoError(t, err)
			require.True(t, found)
			raw, empty, err := reader.Value(p)
			require.NoError(t, err)
			require.False(t, empty)
			require.Equal(t, 17.0, raw)

			return raw, nil
		}
		value, err := balance.NewUsageQuerier(config).QueryUsage(t.Context(), owner.NamespacedID, phase)
		require.NoError(t, err)
		require.Equal(t, 1.7, value)
		queries := source.MeterQueries()
		require.Len(t, queries, 2)
		for i, p := range []timeutil.ClosedPeriod{prefix, phase} {
			expected := owner.DefaultQueryParams
			expected.From, expected.To = &p.From, &p.To
			require.Equal(t, expected, queries[i])
		}
	})

	t.Run("a zero count fixture cannot certify an empty prefix containing events", func(t *testing.T) {
		owner.Meter.Aggregation = meter.MeterAggregationCount
		config.PhaseUsageQuery = func(_ timeutil.ClosedPeriod, reader balance.PhaseUsageReader) (float64, error) {
			found, err := reader.HasEvents(prefix)
			require.NoError(t, err)
			require.True(t, found)

			return 10, nil
		}
		value, err := balance.NewUsageQuerier(config).QueryUsage(t.Context(), owner.NamespacedID, phase)
		require.NoError(t, err)
		require.Equal(t, 1.0, value)
	})

	t.Run("latest reads the original interval", func(t *testing.T) {
		owner.Meter.Aggregation = meter.MeterAggregationLatest
		config.PhaseUsageQuery = func(timeutil.ClosedPeriod, balance.PhaseUsageReader) (float64, error) {
			t.Fatal("LATEST cannot combine phase usage")
			return 0, nil
		}
		value, err := balance.NewUsageQuerier(config).QueryUsage(t.Context(), owner.NamespacedID, phase)
		require.NoError(t, err)
		require.Equal(t, 1.7, value)
	})
}

func TestUniqueCountUsage(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	middle := start.Add(time.Hour)
	end := middle.Add(time.Hour)
	owner := grant.Owner{
		NamespacedID: models.NamespacedID{Namespace: "ns", ID: "owner"},
		Meter:        meter.Meter{Key: "visitors", Aggregation: meter.MeterAggregationUniqueCount},
	}

	// Five distinct visitors have appeared by the middle of the period, eight by its end.
	source := streamingtestutils.NewMockStreamingConnector(t)
	source.AddRow(owner.Meter.Key, meter.MeterQueryRow{WindowStart: start, WindowEnd: middle, Value: 5})
	source.AddRow(owner.Meter.Key, meter.MeterQueryRow{WindowStart: start, WindowEnd: end, Value: 8})
	querier := balance.NewUsageQuerier(balance.UsageQuerierConfig{
		StreamingConnector: source,
		DescribeOwner: func(context.Context, models.NamespacedID) (grant.Owner, error) {
			return owner, nil
		},
		GetUsagePeriodStartAt: func(context.Context, models.NamespacedID, time.Time) (time.Time, error) {
			return start, nil
		},
	})

	// An interval starting at the period boundary needs only its ending count.
	value, err := querier.QueryUsage(t.Context(), owner.NamespacedID, timeutil.ClosedPeriod{From: start, To: middle})
	require.NoError(t, err)
	require.Equal(t, 5.0, value)
	require.Equal(t, []streaming.QueryParams{{From: &start, To: &middle}}, source.MeterQueries())

	// Inside the period, the increase is the difference of two counts from that same boundary.
	value, err = querier.QueryUsage(t.Context(), owner.NamespacedID, timeutil.ClosedPeriod{From: middle, To: end})
	require.NoError(t, err)
	require.Equal(t, 3.0, value)
	require.ElementsMatch(t, []streaming.QueryParams{{From: &start, To: &middle}, {From: &start, To: &end}}, source.MeterQueries()[1:])
}

func TestPhaseUsageWithoutEventChecker(t *testing.T) {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	period := timeutil.ClosedPeriod{From: from, To: from.Add(time.Hour)}

	for _, tt := range []struct {
		aggregation meter.MeterAggregation
		want        float64
	}{
		{meter.MeterAggregationCount, 10}, // The callback can use the count to check for events.
		{meter.MeterAggregationSum, 7},    // Fall back to the ordinary meter value.
	} {
		t.Run(string(tt.aggregation), func(t *testing.T) {
			owner := grant.Owner{
				NamespacedID: models.NamespacedID{Namespace: "ns", ID: "owner"},
				Meter:        meter.Meter{Key: "quantity", Aggregation: tt.aggregation},
			}
			source := streamingtestutils.NewMockStreamingConnector(t)
			source.AddRow(owner.Meter.Key, meter.MeterQueryRow{WindowStart: period.From, WindowEnd: period.To, Value: 7})
			querier := balance.NewUsageQuerier(balance.UsageQuerierConfig{
				// Expose only the ordinary meter queries supported by this connector.
				StreamingConnector: struct{ streaming.Connector }{source},
				DescribeOwner: func(context.Context, models.NamespacedID) (grant.Owner, error) {
					return owner, nil
				},
				PhaseUsageQuery: func(p timeutil.ClosedPeriod, reader balance.PhaseUsageReader) (float64, error) {
					require.Equal(t, meter.MeterAggregationCount, tt.aggregation, "a SUM cannot certify that a phase has no events")
					found, err := reader.HasEvents(p)
					require.NoError(t, err)
					require.True(t, found)

					return 10, nil
				},
			})

			value, err := querier.QueryUsage(t.Context(), owner.NamespacedID, period)
			require.NoError(t, err)
			require.Equal(t, tt.want, value)
		})
	}
}
