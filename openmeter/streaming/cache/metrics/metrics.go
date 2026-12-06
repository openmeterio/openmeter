// Package metrics owns streaming cache instruments and their bounded labels.
package metrics

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type UncacheableReason string

const (
	UncacheableReasonPolicyDisabled         UncacheableReason = "policy_disabled"
	UncacheableReasonUnsupportedAggregation UncacheableReason = "unsupported_aggregation"
	UncacheableReasonMissingBounds          UncacheableReason = "missing_bounds"
	UncacheableReasonZeroFrom               UncacheableReason = "zero_from"
	UncacheableReasonUnalignedBounds        UncacheableReason = "unaligned_bounds"
	UncacheableReasonGroupBy                UncacheableReason = "group_by"
	UncacheableReasonWindowed               UncacheableReason = "windowed"
	UncacheableReasonStoredAtFilter         UncacheableReason = "stored_at_filter"
	UncacheableReasonProgressTracking       UncacheableReason = "progress_tracking"
	UncacheableReasonHistoricalRange        UncacheableReason = "historical_range"
	UncacheableReasonFutureStoredAtCutoff   UncacheableReason = "future_stored_at_cutoff"
)

type Metrics struct {
	uncacheableQueries metric.Int64Counter
}

func New(meter metric.Meter) (*Metrics, error) {
	if meter == nil {
		return nil, errors.New("metric meter is required")
	}

	uncacheableQueries, err := meter.Int64Counter(
		"openmeter.streaming.cache.uncacheable_queries",
		metric.WithDescription("Meter queries bypassing caching, by first uncacheable reason"),
		metric.WithUnit("{query}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create uncacheable query counter: %w", err)
	}

	return &Metrics{uncacheableQueries: uncacheableQueries}, nil
}

// RecordUncacheable records the first query or entry check that causes a cache bypass.
func (m *Metrics) RecordUncacheable(ctx context.Context, reason UncacheableReason) {
	m.uncacheableQueries.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", string(reason))))
}
