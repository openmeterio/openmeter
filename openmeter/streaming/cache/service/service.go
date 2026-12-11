package service

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/alpacahq/alpacadecimal"
	lru "github.com/hashicorp/golang-lru/v2"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/errgroup"

	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	cachemetrics "github.com/openmeterio/openmeter/openmeter/streaming/cache/metrics"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
)

const (
	initialBuildRetryDelay    = time.Minute
	initialBuildMaxRetryDelay = 30 * time.Minute
	initialBuildFailureLimit  = 8192
)

type Config struct {
	Adapter cache.Adapter
	Querier cache.MeterQuerier
	Logger  *slog.Logger
	Meter   metric.Meter
	// Refresh bounds spread entitlement prefix rebuilds by identifier. Both ages
	// are measured from StoredAtCutoff, including the visibility delay.
	MinRefreshInterval time.Duration
	MaxRefreshInterval time.Duration
	// VisibilityDelay keeps events with recent stored_at timestamps out of the
	// cached total, giving ClickHouse time to make those writes visible.
	VisibilityDelay time.Duration
	// MinimumCachePeriod is the shortest event-time range the service will cache.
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

	if c.MinRefreshInterval <= 0 {
		errs = append(errs, errors.New("minimum refresh interval must be positive"))
	}

	if c.MaxRefreshInterval <= 0 {
		errs = append(errs, errors.New("maximum refresh interval must be positive"))
	}

	if c.MinRefreshInterval > c.MaxRefreshInterval {
		errs = append(errs, errors.New("minimum refresh interval must not exceed maximum refresh interval"))
	}

	if c.VisibilityDelay <= 0 {
		errs = append(errs, errors.New("visibility delay must be positive"))
	}

	if c.VisibilityDelay >= c.MinRefreshInterval {
		errs = append(errs, errors.New("visibility delay must be shorter than minimum refresh interval"))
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

	failedInitialBuilds, err := lru.New[cache.Key, initialBuildFailure](initialBuildFailureLimit)
	if err != nil {
		return nil, fmt.Errorf("initialize failed cache builds: %w", err)
	}

	workerCtx, cancel := context.WithCancel(ctx)
	s := &Service{
		adapter:             config.Adapter,
		querier:             config.Querier,
		logger:              config.Logger,
		metrics:             metrics,
		failedInitialBuilds: failedInitialBuilds,
		minRefreshInterval:  config.MinRefreshInterval,
		maxRefreshInterval:  config.MaxRefreshInterval,
		visibilityDelay:     config.VisibilityDelay,
		minimumCachePeriod:  config.MinimumCachePeriod,
		refreshTimeout:      config.RefreshTimeout,
		ctx:                 workerCtx,
		cancel:              cancel,
		queue:               make(chan *refreshJob, config.RefreshQueueSize),
	}
	for range config.RefreshWorkers {
		s.workers.Go(s.runRefreshWorker)
	}

	return s, nil
}

type Service struct {
	adapter cache.Adapter
	querier cache.MeterQuerier
	logger  *slog.Logger
	metrics *cachemetrics.Metrics
	// Failed cold builds pause retries per key without retaining unbounded history.
	failedInitialBuilds *lru.Cache[cache.Key, initialBuildFailure]
	// Serialize failure increments across independent concurrent cold builds.
	initialBuildFailureMu sync.Mutex
	minRefreshInterval    time.Duration
	maxRefreshInterval    time.Duration
	visibilityDelay       time.Duration
	minimumCachePeriod    time.Duration
	refreshTimeout        time.Duration
	ctx                   context.Context
	cancel                context.CancelFunc
	queue                 chan *refreshJob
	// lifecycleMu prevents queue admission and WaitGroup.Add from racing with Close.
	lifecycleMu sync.RWMutex
	pending     sync.Map // cache.Key -> struct{}, queued and running rebuilds
	closed      bool     // guarded by lifecycleMu
	workers     sync.WaitGroup
	builds      sync.WaitGroup
}

var _ cache.Service = (*Service)(nil)

func (s *Service) QueryMeter(ctx context.Context, input cache.QueryMeterInput) ([]meter.MeterQueryRow, error) {
	// Validation, the key and all source queries must see the same customer attribution.
	input = input.Clone()
	if err := input.Validate(); err != nil {
		return nil, fmt.Errorf("query meter usage: %w", err)
	}

	if !s.cacheable(ctx, input) {
		return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
	}

	key := queryKey(input)

	lookup := s.getAvailableCache(ctx, input, key)
	if !lookup.Available {
		if lookup.UncacheableReason != "" {
			s.metrics.RecordUncacheable(ctx, lookup.UncacheableReason)
		}

		return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
	}

	entry := lookup.Entry
	if entry != nil {
		// Another writer may have recovered while this instance was backing off.
		s.initialBuildFailureMu.Lock()
		s.failedInitialBuilds.Remove(key)
		s.initialBuildFailureMu.Unlock()
	}

	if entry == nil {
		if input.Policy == cache.CachePolicyReadOnly {
			return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
		}

		// A failed prefix scan should not add another timeout to every balance read.
		// Look up the persisted entry first so another writer's success is usable immediately.
		if failure, failed := s.failedInitialBuilds.Get(key); failed && clock.Now().Before(failure.retryAt) {
			return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
		}

		var err error
		job := newRefreshJob(input, key)
		job.initialLookup = &lookup
		entry, err = s.rebuild(ctx, job)
		if err != nil {
			// Request cancellation and shutdown do not indicate that another caller's build will fail.
			if ctx.Err() == nil && s.ctx.Err() == nil {
				s.recordInitialBuildFailure(key)
			}

			s.logger.WarnContext(ctx, "usage cache initial build failed", "error", err)

			return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
		}

		// A skipped build is not evidence of recovery.
		if entry != nil && !entry.StoredAtCutoff.After(clock.Now()) && !input.Params.To.Before(entry.CachedEventTimeTo) {
			s.initialBuildFailureMu.Lock()
			s.failedInitialBuilds.Remove(key)
			s.initialBuildFailureMu.Unlock()
		}
	} else if !s.isEntryFresh(entry, clock.Now()) && input.Policy == cache.CachePolicyEnabled {
		s.enqueueRefresh(ctx, input, key)
	}

	if entry == nil {
		// The visibility delay may leave no usage range old enough to cache.
		return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
	}

	return s.queryWithCache(ctx, input, entry)
}

type initialBuildFailure struct {
	retryAt    time.Time
	retryDelay time.Duration
}

// recordInitialBuildFailure backs off repeated scans that cannot finish or persist.
// A successful build or compatible cache hit clears this history.
func (s *Service) recordInitialBuildFailure(key cache.Key) {
	s.initialBuildFailureMu.Lock()
	defer s.initialBuildFailureMu.Unlock()
	delay := initialBuildRetryDelay
	if previous, exists := s.failedInitialBuilds.Get(key); exists {
		delay = min(previous.retryDelay*2, initialBuildMaxRetryDelay)
	}

	s.failedInitialBuilds.Add(key, initialBuildFailure{
		retryAt:    clock.Now().Add(delay),
		retryDelay: delay,
	})
}

// getAvailableCache allows a read to reuse an entry or create one if missing.
// A lookup error or an entry that cannot answer this query requires an uncached read.
// It returns bypass reasons without recording metrics because background rebuilds also call it.
func (s *Service) getAvailableCache(ctx context.Context, input cache.QueryMeterInput, key cache.Key) cacheLookup {
	// Avoid transaction and savepoint round trips on cache reads. A SQL error
	// can abort a caller transaction; source fallback does not repair it.
	entry, err := s.adapter.Get(ctx, key)
	if err != nil {
		s.logger.WarnContext(ctx, "usage cache read failed", "error", err)
		return cacheLookup{}
	}

	if entry != nil && input.Params.To.Before(entry.CachedEventTimeTo) {
		// The stored total includes usage past the requested end; it cannot be split.
		return cacheLookup{Entry: entry, UncacheableReason: cachemetrics.UncacheableReasonHistoricalRange}
	}

	if entry != nil && entry.StoredAtCutoff.After(clock.Now()) {
		// Another writer's clock may be ahead of ours. Query usage directly
		// without replacing its entry.
		return cacheLookup{Entry: entry, UncacheableReason: cachemetrics.UncacheableReasonFutureStoredAtCutoff}
	}

	return cacheLookup{Entry: entry, Available: true}
}

type cacheLookup struct {
	Entry             *cache.Entry
	Available         bool
	UncacheableReason cachemetrics.UncacheableReason
}

// queryWithCache adds late events and usage after the cached range to the stored
// total. A rebuild may return another writer's entry, so check its bounds again.
func (s *Service) queryWithCache(ctx context.Context, input cache.QueryMeterInput, entry *cache.Entry) ([]meter.MeterQueryRow, error) {
	if entry.StoredAtCutoff.After(clock.Now()) {
		// A rebuild may have returned another writer's entry with a future cutoff.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonFutureStoredAtCutoff)
		return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
	}

	if input.Params.To.Before(entry.CachedEventTimeTo) {
		// Another writer may have cached usage past the requested end.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonHistoricalRange)
		return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
	}

	if entry.CachedEventTimeTo.Sub(entry.From) < s.minimumCachePeriod {
		// Another instance may use a smaller minimum cache period. Query usage
		// directly until a refresh gives this entry enough history to be useful.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonMinimumCachePeriod)
		return s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
	}

	// Query late events within the cached range, then all events after that range.
	// The ranges do not overlap. The second query has no stored-at filter so it
	// also includes events that were already stored when the cache was built.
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

	// Replace is one atomic statement. Skip transaction and savepoint round
	// trips for performance, accepting SQL errors aborting a caller transaction.
	replaced, err := s.adapter.Replace(ctx, cache.ReplaceInput{
		Entry:           entry,
		ExpectedVersion: expectedVersion,
	})
	if err != nil {
		return nil, fmt.Errorf("replace meter usage prefix: %w", err)
	}

	if !replaced {
		// Reload directly to avoid transaction and savepoint round trips here too.
		return s.adapter.Get(ctx, key)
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

// refreshIntervalForIdentifier keeps every segment of an entitlement on the same
// refresh interval, including legacy entries, without changing their cache keys.
func (s *Service) refreshIntervalForIdentifier(identifier string) time.Duration {
	span := uint64(s.maxRefreshInterval - s.minRefreshInterval)
	hash := uint64(crc32.ChecksumIEEE([]byte(identifier)))
	// Split before multiplying to avoid overflow for large duration bounds.
	offset := span/math.MaxUint32*hash + (span%math.MaxUint32)*hash/math.MaxUint32

	return s.minRefreshInterval + time.Duration(offset)
}

func (s *Service) isEntryFresh(entry *cache.Entry, now time.Time) bool {
	if entry == nil {
		// A missing entry needs a full usage query before it can be reused.
		return false
	}

	if entry.StoredAtCutoff.After(now) {
		// A future cutoff does not leave our configured delay for writes to become
		// visible, so this reader cannot rely on that cached total.
		return false
	}

	if now.After(entry.StoredAtCutoff.Add(s.refreshIntervalForIdentifier(entry.Identifier))) {
		// Refreshing includes more events in the cached total, leaving fewer for
		// each read to query. Reads can keep using the old entry in the meantime.
		return false
	}

	return true
}

type cacheCoverage struct {
	StoredAtCutoff    time.Time
	CachedEventTimeTo time.Time
}

// calculateCacheCoverage limits caching to the earlier of the requested end
// and now minus VisibilityDelay. Both event time and stored_at use whole seconds.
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

// cacheable checks whether a query can use a cached total plus queries for
// uncached events while preserving the original result and progress reporting.
// Only the first reason a query cannot use the cache is recorded.
func (s *Service) cacheable(ctx context.Context, input cache.QueryMeterInput) bool {
	if input.Policy == cache.CachePolicyDisabled {
		// Caching is opt-in. If a write has stored_at before the cutoff but becomes
		// visible after the cache is built, reads can miss it until the next rebuild.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonPolicyDisabled)
		return false
	}

	if input.Meter.Aggregation != meter.MeterAggregationSum && input.Meter.Aggregation != meter.MeterAggregationCount {
		// Only SUM and COUNT can currently combine cached and newly queried totals.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonUnsupportedAggregation)
		return false
	}

	params := input.Params
	if params.From == nil || params.To == nil {
		// Both bounds are needed to separate cached usage from the events queried on each read.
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
		// Cache queries add their own stored-at filters. Replacing a caller's filter
		// would change which events are counted.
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
		// Short entitlement phases may cost more to cache than to query directly.
		// The minimum applies only to the range old enough to cache.
		s.metrics.RecordUncacheable(ctx, cachemetrics.UncacheableReasonMinimumCachePeriod)
		return false
	}

	return true
}
