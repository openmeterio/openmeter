package service

import (
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	cachemetrics "github.com/openmeterio/openmeter/openmeter/streaming/cache/metrics"
	"github.com/openmeterio/openmeter/pkg/filter"
)

func TestCacheableUncacheableMetrics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(*cache.QueryMeterInput)
		reason cachemetrics.UncacheableReason
	}{
		{
			name:   "disabled policy",
			setup:  func(i *cache.QueryMeterInput) { i.Policy = cache.DisabledCachePolicy },
			reason: cachemetrics.UncacheableReasonPolicyDisabled,
		},
		{
			name:   "unsupported aggregation",
			setup:  func(i *cache.QueryMeterInput) { i.Meter.Aggregation = meter.MeterAggregationAvg },
			reason: cachemetrics.UncacheableReasonUnsupportedAggregation,
		},
		{
			name:   "missing from",
			setup:  func(i *cache.QueryMeterInput) { i.Params.From = nil },
			reason: cachemetrics.UncacheableReasonMissingBounds,
		},
		{
			name:   "missing to",
			setup:  func(i *cache.QueryMeterInput) { i.Params.To = nil },
			reason: cachemetrics.UncacheableReasonMissingBounds,
		},
		{
			name:   "zero from",
			setup:  func(i *cache.QueryMeterInput) { i.Params.From = lo.ToPtr(time.Time{}) },
			reason: cachemetrics.UncacheableReasonZeroFrom,
		},
		{
			name:   "unaligned from",
			setup:  func(i *cache.QueryMeterInput) { i.Params.From = lo.ToPtr(i.Params.From.Add(time.Millisecond)) },
			reason: cachemetrics.UncacheableReasonUnalignedBounds,
		},
		{
			name:   "unaligned to",
			setup:  func(i *cache.QueryMeterInput) { i.Params.To = lo.ToPtr(i.Params.To.Add(time.Millisecond)) },
			reason: cachemetrics.UncacheableReasonUnalignedBounds,
		},
		{
			name:   "group by",
			setup:  func(i *cache.QueryMeterInput) { i.Params.GroupBy = []string{"region"} },
			reason: cachemetrics.UncacheableReasonGroupBy,
		},
		{
			name:   "window size",
			setup:  func(i *cache.QueryMeterInput) { i.Params.WindowSize = lo.ToPtr(meter.WindowSizeHour) },
			reason: cachemetrics.UncacheableReasonWindowed,
		},
		{
			name:   "window timezone",
			setup:  func(i *cache.QueryMeterInput) { i.Params.WindowTimeZone = time.UTC },
			reason: cachemetrics.UncacheableReasonWindowed,
		},
		{
			name: "stored at filter",
			setup: func(i *cache.QueryMeterInput) {
				i.Params.FilterStoredAt = &filter.FilterTimeUnix{FilterTime: filter.FilterTime{Gte: i.Params.From}}
			},
			reason: cachemetrics.UncacheableReasonStoredAtFilter,
		},
		{
			name:   "progress tracking",
			setup:  func(i *cache.QueryMeterInput) { i.Params.ClientID = lo.ToPtr("progress") },
			reason: cachemetrics.UncacheableReasonProgressTracking,
		},
		{
			name: "only first uncacheable reason is counted",
			setup: func(i *cache.QueryMeterInput) {
				i.Policy = cache.DisabledCachePolicy
				i.Meter.Aggregation = meter.MeterAggregationAvg
				i.Params.GroupBy = []string{"region"}
			},
			reason: cachemetrics.UncacheableReasonPolicyDisabled,
		},
		{name: "eligible sum"},
		{
			name: "second-aligned bounds",
			setup: func(i *cache.QueryMeterInput) {
				i.Params.From = lo.ToPtr(i.Params.From.Add(17 * time.Second))
				i.Params.To = lo.ToPtr(i.Params.To.Add(43 * time.Second))
			},
		},
		{
			name:  "eligible count",
			setup: func(i *cache.QueryMeterInput) { i.Meter.Aggregation = meter.MeterAggregationCount },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given a real metric reader and an otherwise eligible meter query.
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() {
				require.NoError(t, provider.Shutdown(t.Context()))
			})
			recorder, err := cachemetrics.New(provider.Meter("cache-test"))
			require.NoError(t, err)
			service := &Service{metrics: recorder}
			from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
			input := cache.QueryMeterInput{
				Namespace:  "test",
				Identifier: "entitlements/test",
				Policy:     cache.EnabledCachePolicy,
				Meter:      meter.Meter{Aggregation: meter.MeterAggregationSum},
				Params: streaming.QueryParams{
					From: &from,
					To:   lo.ToPtr(from.Add(time.Hour)),
				},
			}
			if tc.setup != nil {
				tc.setup(&input)
			}

			// When checking eligibility twice, each bypass contributes once.
			for range 2 {
				require.Equal(t, tc.reason == "", service.cacheable(t.Context(), input))
			}

			// Then only the first reason is emitted, with no identifying labels.
			var collected metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(t.Context(), &collected))
			observed := make(map[string]int64)
			for _, scope := range collected.ScopeMetrics {
				for _, metric := range scope.Metrics {
					require.Equal(t, "openmeter.streaming.cache.uncacheable_queries", metric.Name)
					counter, ok := metric.Data.(metricdata.Sum[int64])
					require.True(t, ok)
					require.True(t, counter.IsMonotonic)
					for _, point := range counter.DataPoints {
						require.Equal(t, 1, point.Attributes.Len())
						reason, ok := point.Attributes.Value(attribute.Key("reason"))
						require.True(t, ok)
						observed[reason.AsString()] += point.Value
					}
				}
			}

			if tc.reason == "" {
				require.Empty(t, observed)
			} else {
				require.Equal(t, map[string]int64{string(tc.reason): 2}, observed)
			}
		})
	}
}
