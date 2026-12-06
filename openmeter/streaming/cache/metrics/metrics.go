// Package metrics records cache bypass reasons, refresh queue activity, and rebuild results.
package metrics

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type UncacheableReason string

const (
	UncacheableReasonMinimumCachePeriod     UncacheableReason = "minimum_cache_period"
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
	refreshQueue       metric.Int64Counter
	queueDepth         metric.Int64UpDownCounter
	refreshes          metric.Int64Counter
	refreshDuration    metric.Float64Histogram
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

	refreshQueue, err := meter.Int64Counter("openmeter.streaming.cache.refresh_queue", metric.WithDescription("Refresh queue submissions by outcome"))
	if err != nil {
		return nil, fmt.Errorf("create refresh queue counter: %w", err)
	}

	queueDepth, err := meter.Int64UpDownCounter("openmeter.streaming.cache.refresh_queue_depth", metric.WithDescription("Queued cache refresh jobs"))
	if err != nil {
		return nil, fmt.Errorf("create refresh queue depth: %w", err)
	}

	refreshes, err := meter.Int64Counter(
		"openmeter.streaming.cache.refreshes",
		metric.WithDescription("Completed cache rebuild attempts by outcome"),
		metric.WithUnit("{rebuild}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create refresh counter: %w", err)
	}

	refreshDuration, err := meter.Float64Histogram(
		"openmeter.streaming.cache.refresh_duration",
		metric.WithDescription("Cache rebuild duration including record lookup and replacement, excluding queue wait"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("create refresh duration: %w", err)
	}

	return &Metrics{
		uncacheableQueries: uncacheableQueries,
		refreshQueue:       refreshQueue,
		queueDepth:         queueDepth,
		refreshes:          refreshes,
		refreshDuration:    refreshDuration,
	}, nil
}

// RecordUncacheable records the first query or entry check that causes a cache bypass.
func (m *Metrics) RecordUncacheable(ctx context.Context, reason UncacheableReason) {
	m.uncacheableQueries.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", string(reason))))
}

func (m *Metrics) RecordRefreshQueue(ctx context.Context, outcome string) {
	m.refreshQueue.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

func (m *Metrics) RecordQueueDepth(ctx context.Context, delta int64) {
	m.queueDepth.Add(ctx, delta)
}

func (m *Metrics) RecordRefresh(ctx context.Context, outcome string, duration time.Duration) {
	attrs := metric.WithAttributes(attribute.String("outcome", outcome))
	m.refreshes.Add(ctx, 1, attrs)
	m.refreshDuration.Record(ctx, duration.Seconds(), attrs)
}
