package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/errgroup"

	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	cachemetrics "github.com/openmeterio/openmeter/openmeter/streaming/cache/metrics"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
)

type Config struct {
	Adapter cache.Adapter
	Querier cache.MeterQuerier
	Logger  *slog.Logger
	Meter   metric.Meter
	// RefreshInterval is the stored-at cutoff age that schedules a rebuild.
	RefreshInterval time.Duration
	// VisibilityDelay holds recent stored-at timestamps out of the cached prefix
	// to give ClickHouse writes time to become visible.
	VisibilityDelay time.Duration
	// MinimumCachePeriod is the minimum event-time coverage worth caching.
	MinimumCachePeriod time.Duration
	RefreshTimeout     time.Duration
	RefreshWorkers     int
	RefreshQueueSize   int
}

func (c Config) Validate() error {
	var errs []error
	if c.Adapter == nil {
		errs = append(errs, errors.New("adapter is required"))
	}

	if c.Querier == nil {
		errs = append(errs, errors.New("meter querier is required"))
	}

	if c.Logger == nil {
		errs = append(errs, errors.New("logger is required"))
	}

	if c.Meter == nil {
		errs = append(errs, errors.New("metric meter is required"))
	}

	if c.RefreshInterval <= 0 {
		errs = append(errs, errors.New("refresh interval must be positive"))
	}

	if c.VisibilityDelay <= 0 {
		errs = append(errs, errors.New("visibility delay must be positive"))
	}

	if c.VisibilityDelay >= c.RefreshInterval {
		errs = append(errs, errors.New("visibility delay must be shorter than refresh interval"))
	}

	if c.MinimumCachePeriod <= 0 {
		errs = append(errs, errors.New("minimum cache period must be positive"))
	}

	if c.RefreshTimeout <= 0 {
		errs = append(errs, errors.New("refresh timeout must be positive"))
	}

	if c.RefreshWorkers <= 0 {
		errs = append(errs, errors.New("refresh workers must be positive"))
	}

	if c.RefreshQueueSize <= 0 {
		errs = append(errs, errors.New("refresh queue size must be positive"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func New(ctx context.Context, config Config) (*Service, error) {
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("usage cache config: %w", err)
	}

	metrics, err := cachemetrics.New(config.Meter)
	if err != nil {
		return nil, fmt.Errorf("initialize cache metrics: %w", err)
	}

	workerCtx, cancel := context.WithCancel(ctx)
	s := &Service{
		adapter:            config.Adapter,
		querier:            config.Querier,
		logger:             config.Logger,
		metrics:            metrics,
		refreshInterval:    config.RefreshInterval,
		visibilityDelay:    config.VisibilityDelay,
		minimumCachePeriod: config.MinimumCachePeriod,
		refreshTimeout:     config.RefreshTimeout,
		ctx:                workerCtx,
		cancel:             cancel,
		queue:              make(chan *refreshJob, config.RefreshQueueSize),
	}
	for range config.RefreshWorkers {
		s.workers.Go(s.runRefreshWorker)
	}

	return s, nil
}

type Service struct {
	adapter            cache.Adapter
	querier            cache.MeterQuerier
	logger             *slog.Logger
	metrics            *cachemetrics.Metrics
	refreshInterval    time.Duration
	visibilityDelay    time.Duration
	minimumCachePeriod time.Duration
	refreshTimeout     time.Duration
	ctx                context.Context
	cancel             context.CancelFunc
	queue              chan *refreshJob
	// lifecycleMu prevents queue admission and WaitGroup.Add from racing with Close.
	lifecycleMu sync.RWMutex
	pending     sync.Map // cache.Key -> struct{}, queued and running rebuilds
	closed      bool     // guarded by lifecycleMu
	workers     sync.WaitGroup
	builds      sync.WaitGroup
}

var _ cache.Service = (*Service)(nil)

func (s *Service) QueryMeter(ctx context.Context, input cache.QueryMeterInput) ([]meter.MeterQueryRow, error) {
	if err := input.Validate(); err != nil {
		return nil, fmt.Errorf("query meter usage: %w", err)
	}

	if !s.cacheable(ctx, input) {
		return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
	}

	key := queryKey(input)

	entry, available := s.getAvailableCache(ctx, input, key)
	if !available {
		return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
	}

	if entry == nil {
		if input.Policy == cache.ReadOnlyCachePolicy {
			return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
		}

		var err error
		entry, err = s.rebuild(ctx, newRefreshJob(input, key))
		if err != nil {
			s.logger.WarnContext(ctx, "usage cache initial build failed", "error", err)
			return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
		}
	} else if !s.isEntryFresh(entry, clock.Now()) && input.Policy == cache.EnabledCachePolicy {
		s.enqueueRefresh(ctx, input, key)
	}

	if entry == nil {
		// The visibility delay may leave no event-time prefix to cache.
		return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
	}

	return s.queryWithCache(ctx, input, entry)
}

// getAvailableCache checks whether this query can use or populate the cache.
// A missing entry is available for refresh; read failures and incompatible
// cached boundaries require the original meter query instead.
func (s *Service) getAvailableCache(ctx context.Context, input cache.QueryMeterInput, key cache.Key) (*cache.Entry, bool) {
	entry, err := transaction.Run(ctx, s.adapter, func(ctx context.Context) (*cache.Entry, error) {
		return s.adapter.Get(ctx, key)
	})
	if err != nil {
		s.logger.WarnContext(ctx, "usage cache read failed", "error", err)
		return nil, false
	}

	if entry != nil && input.Params.To.Before(entry.CachedEventTimeTo) {
		// A scalar prefix cannot isolate usage before an earlier query end.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonHistoricalRange)
		return nil, false
	}

	if entry != nil && entry.StoredAtCutoff.After(clock.Now()) {
		// A future stored-at cutoff may belong to a writer with an ahead clock.
		// Query the source without replacing that writer's prefix.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonFutureStoredAtCutoff)
		return nil, false
	}

	return entry, true
}

// queryWithCache checks the current prefix and adds usage outside its coverage.
// Refresh can reload a competing writer's entry, so its boundaries must still
// match the query. QueryMeter handles missing entries and the refresh decision.
func (s *Service) queryWithCache(ctx context.Context, input cache.QueryMeterInput, entry *cache.Entry) ([]meter.MeterQueryRow, error) {
	if entry.StoredAtCutoff.After(clock.Now()) {
		// Refresh may have reloaded a prefix with a future stored-at cutoff.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonFutureStoredAtCutoff)
		return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
	}

	if input.Params.To.Before(entry.CachedEventTimeTo) {
		// A concurrent refresh may have extended the prefix past this query's end.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonHistoricalRange)
		return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
	}

	if entry.CachedEventTimeTo.Sub(entry.From) < s.minimumCachePeriod {
		// An entry created with a smaller configured minimum may not save enough
		// scanning to justify the extra live queries. Its normal refresh can grow it.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonMinimumCachePeriod)
		return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
	}

	// Late arrivals within the cached event-time period are disjoint from the
	// unrestricted extension period, including previously stored future events.
	// TODO: Support one query over [From, To) with the combined predicate
	// (event_time < CachedEventTimeTo AND stored_at >= StoredAtCutoff)
	// OR event_time >= CachedEventTimeTo, replacing these two queries.
	queries, queryCtx := errgroup.WithContext(ctx)
	var lateUsage, extensionUsage alpacadecimal.Decimal
	queries.Go(func() error {
		params := input.Params.Clone()
		params.To = &entry.CachedEventTimeTo
		params.FilterStoredAt = &filter.FilterTimeUnix{FilterTime: filter.FilterTime{Gte: &entry.StoredAtCutoff}}
		var err error
		lateUsage, err = s.queryValue(queryCtx, input, params)
		if err != nil {
			return fmt.Errorf("query late meter usage: %w", err)
		}

		return nil
	})

	if input.Params.To.After(entry.CachedEventTimeTo) {
		queries.Go(func() error {
			params := input.Params.Clone()
			params.From = &entry.CachedEventTimeTo
			var err error
			extensionUsage, err = s.queryValue(queryCtx, input, params)
			if err != nil {
				return fmt.Errorf("query extended meter usage: %w", err)
			}

			return nil
		})
	}

	if err := queries.Wait(); err != nil {
		return nil, err
	}

	valueDecimal := entry.Value.Add(lateUsage).Add(extensionUsage)
	legacyValue := valueDecimal.InexactFloat64()
	if math.IsNaN(legacyValue) || math.IsInf(legacyValue, 0) {
		return nil, errors.New("combined meter value is not finite")
	}

	return []meter.MeterQueryRow{{
		Value:        legacyValue,
		ValueDecimal: valueDecimal,
		WindowStart:  *input.Params.From,
		WindowEnd:    *input.Params.To,
	}}, nil
}

func (s *Service) refresh(ctx context.Context, input cache.QueryMeterInput, key cache.Key, previous *cache.Entry) (*cache.Entry, error) {
	coverage := s.calculateCacheCoverage(*input.Params.To, clock.Now())
	if coverage.CachedEventTimeTo.Sub(key.From) < s.minimumCachePeriod {
		return nil, nil
	}

	params := input.Params.Clone()
	params.To = &coverage.CachedEventTimeTo
	params.FilterStoredAt = &filter.FilterTimeUnix{FilterTime: filter.FilterTime{Lt: &coverage.StoredAtCutoff}}
	value, err := s.queryValue(ctx, input, params)
	if err != nil {
		return nil, fmt.Errorf("rebuild meter usage prefix: %w", err)
	}

	var expectedVersion int64
	if previous != nil {
		expectedVersion = previous.Version
	}

	entry := cache.Entry{
		Key:               key,
		CachedEventTimeTo: coverage.CachedEventTimeTo,
		StoredAtCutoff:    coverage.StoredAtCutoff,
		Value:             value,
		Version:           expectedVersion + 1,
	}
	if previous != nil {
		entry.ID = previous.ID
	}

	replaced, err := transaction.Run(ctx, s.adapter, func(ctx context.Context) (bool, error) {
		return s.adapter.Replace(ctx, cache.ReplaceInput{
			Entry:           entry,
			ExpectedVersion: expectedVersion,
		})
	})
	if err != nil {
		return nil, fmt.Errorf("replace meter usage prefix: %w", err)
	}

	if !replaced {
		return transaction.Run(ctx, s.adapter, func(ctx context.Context) (*cache.Entry, error) {
			return s.adapter.Get(ctx, key)
		})
	}

	return &entry, nil
}

func (s *Service) queryValue(ctx context.Context, input cache.QueryMeterInput, params streaming.QueryParams) (alpacadecimal.Decimal, error) {
	rows, err := s.querier.QueryMeter(ctx, input.Namespace, input.Meter, params)
	if err != nil {
		return alpacadecimal.Zero, fmt.Errorf("query meter: %w", err)
	}

	if len(rows) == 0 {
		return alpacadecimal.Zero, nil
	}

	if len(rows) != 1 {
		return alpacadecimal.Zero, errors.New("expected one scalar meter result")
	}

	return rows[0].ValueDecimal, nil
}

func (s *Service) isEntryFresh(entry *cache.Entry, now time.Time) bool {
	if entry == nil {
		// Without a cached prefix, the service must calculate usage from the source.
		return false
	}

	if entry.StoredAtCutoff.After(now) {
		// Clock skew can put the stored-at cutoff in the future. Such a prefix
		// cannot establish which writes should already be visible to this reader.
		return false
	}

	if !now.Before(entry.StoredAtCutoff.Add(s.refreshInterval)) {
		// Rebuilding moves the cutoff forward and bounds the work in live tails.
		// The old prefix remains usable while its background refresh is pending.
		return false
	}

	return true
}

type cacheCoverage struct {
	StoredAtCutoff    time.Time
	CachedEventTimeTo time.Time
}

// calculateCacheCoverage returns second-aligned boundaries for eligibility and rebuilds.
// A future query end cannot extend the cached prefix past that cutoff.
func (s *Service) calculateCacheCoverage(queryTo, now time.Time) cacheCoverage {
	cutoff := now.UTC().Add(-s.visibilityDelay).Truncate(time.Second)
	cachedEventTimeTo := cutoff
	if queryTo.Before(cutoff) {
		cachedEventTimeTo = queryTo.UTC().Truncate(time.Second)
	}

	return cacheCoverage{
		StoredAtCutoff:    cutoff,
		CachedEventTimeTo: cachedEventTimeTo,
	}
}

// cacheable accepts queries that can be split into one cached scalar prefix
// and additive live tails without losing query bounds, dimensions or progress.
// Only the first reason a query cannot use the cache is recorded.
func (s *Service) cacheable(ctx context.Context, input cache.QueryMeterInput) bool {
	if input.Policy == cache.DisabledCachePolicy {
		// Callers must opt into reuse because delayed writes can be absent from
		// the cached prefix until its next full rebuild.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonPolicyDisabled)
		return false
	}

	if input.Meter.Aggregation != meter.MeterAggregationSum && input.Meter.Aggregation != meter.MeterAggregationCount {
		// Only SUM and COUNT currently support adding the prefix and tail values.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonUnsupportedAggregation)
		return false
	}

	params := input.Params
	if params.From == nil || params.To == nil {
		// Explicit bounds define the cached period and its disjoint live tails.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonMissingBounds)
		return false
	}

	if params.From.IsZero() {
		// Cache entries require a concrete measurement start, not an unset time.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonZeroFrom)
		return false
	}

	if !params.From.Equal(params.From.Truncate(time.Second)) || !params.To.Equal(params.To.Truncate(time.Second)) {
		// ClickHouse filters event times at second precision. Keep subsecond
		// queries on the original path rather than changing their bounds here.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonUnalignedBounds)
		return false
	}

	if len(params.GroupBy) != 0 {
		// A single stored value cannot preserve separate dimension totals.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonGroupBy)
		return false
	}

	if params.WindowSize != nil || params.WindowTimeZone != nil {
		// The cache stores a period total, not a series of time-windowed rows.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonWindowed)
		return false
	}

	if params.FilterStoredAt != nil {
		// Prefix and tail queries supply their own stored-at predicates. Replacing
		// a caller's predicate would change which events the query includes.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonStoredAtFilter)
		return false
	}

	if params.ClientID != nil {
		// Progress tracking describes one connector query; split queries cannot
		// report a single coherent progress value under the same client ID.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonProgressTracking)
		return false
	}

	coverage := s.calculateCacheCoverage(*params.To, clock.Now())
	if coverage.CachedEventTimeTo.Sub(*params.From) < s.minimumCachePeriod {
		// Entitlement phases with little cacheable history cost less as a single
		// source query. Exclude the live visibility tail from the cached duration.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonMinimumCachePeriod)
		return false
	}

	return true
}
