package service

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	cachedb "github.com/openmeterio/openmeter/openmeter/ent/db/streamingcache"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	cacheadapter "github.com/openmeterio/openmeter/openmeter/streaming/cache/adapter"
	cachemetrics "github.com/openmeterio/openmeter/openmeter/streaming/cache/metrics"
	streamingtestutils "github.com/openmeterio/openmeter/openmeter/streaming/testutils"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
)

func TestEntryFreshnessWithIdentifierJitter(t *testing.T) {
	// Given the default refresh bounds and known IEEE CRC32 identifier samples.
	svc := &Service{minRefreshInterval: 24 * time.Hour, maxRefreshInterval: 72 * time.Hour}
	cutoff := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		identifier string
		interval   time.Duration
	}{
		{identifier: "entitlements/a", interval: 250346798048342},
		{identifier: "entitlements/b", interval: 159244700256559},
	} {
		t.Run(tc.identifier, func(t *testing.T) {
			entry := &cache.Entry{Key: cache.Key{Identifier: tc.identifier}, StoredAtCutoff: cutoff}
			// When checking before, exactly at, and after the identifier's deadline.
			require.Equal(t, tc.interval, svc.refreshIntervalForIdentifier(tc.identifier))
			require.True(t, svc.isEntryFresh(entry, cutoff.Add(tc.interval-time.Nanosecond)))
			require.True(t, svc.isEntryFresh(entry, cutoff.Add(tc.interval)))
			require.False(t, svc.isEntryFresh(entry, cutoff.Add(tc.interval+time.Nanosecond)))
			require.False(t, svc.isEntryFresh(entry, cutoff.Add(-time.Nanosecond)))

			// Then another phase or attribution fingerprint retains the owner's deadline.
			entry.From = cutoff.Add(-time.Hour)
			entry.QueryHash = "other-attribution"
			require.True(t, svc.isEntryFresh(entry, cutoff.Add(tc.interval)))
			require.False(t, svc.isEntryFresh(entry, cutoff.Add(tc.interval+time.Nanosecond)))
		})
	}

	// Missing entries still build immediately; equal bounds disable jitter.
	require.False(t, svc.isEntryFresh(nil, cutoff))
	svc.maxRefreshInterval = svc.minRefreshInterval
	require.Equal(t, 24*time.Hour, svc.refreshIntervalForIdentifier("entitlements/a"))
	require.Equal(t, 24*time.Hour, svc.refreshIntervalForIdentifier("entitlements/b"))

	// Large valid durations must not overflow during hash scaling.
	svc.maxRefreshInterval = time.Duration(math.MaxInt64)
	interval := svc.refreshIntervalForIdentifier("entitlements/a")
	require.Greater(t, interval, svc.minRefreshInterval)
	require.LessOrEqual(t, interval, svc.maxRefreshInterval)
}

func TestUsageCache(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEntMigrated)
	client := testDB.EntDriver.Client()
	t.Cleanup(func() {
		_ = client.Close()
		testDB.Close(t)
	})

	t.Run("read-only policy reuses compatible entries without creating or refreshing", func(t *testing.T) {
		// Given a missing cache entry and a count of every attempted cache write.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		writes := 0
		fixture.service.adapter = &interceptAdapter{
			Adapter: fixture.adapter,
			replace: func(ctx context.Context, input cache.ReplaceInput) (bool, error) {
				writes++

				return fixture.adapter.Replace(ctx, input)
			},
		}
		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)
		fixture.input.Policy = cache.CachePolicyReadOnly

		// When a shadow read misses the cache, it queries usage without creating an entry.
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 10.0, rows[0].Value)
		require.Equal(t, []streaming.QueryParams{fixture.input.Params}, fixture.source.MeterQueries())
		require.Zero(t, writes)
		entry, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
		require.NoError(t, err)
		require.Nil(t, entry)

		// A normal query populates the shared cache before an old write becomes visible.
		fixture.input.Policy = cache.CachePolicyEnabled
		_, err = fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 1, writes)
		entry, err = fixture.adapter.Get(t.Context(), queryKey(fixture.input))
		require.NoError(t, err)
		require.NotNil(t, entry)
		fixture.source.AddSimpleEvent("usage", 7, *fixture.input.Params.From)
		beforeHit := len(fixture.source.MeterQueries())

		// Then a shadow read reuses the cached total and queries the same missing events as a normal read.
		fixture.input.Policy = cache.CachePolicyReadOnly
		rows, err = fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 10.0, rows[0].Value)
		require.Len(t, fixture.source.MeterQueries(), beforeHit+2)
		require.Equal(t, 1, writes)

		// When a refresh becomes due, shadow reads still reuse the entry without scheduling a rebuild.
		clock.FreezeTime(entry.StoredAtCutoff.Add(fixture.service.refreshIntervalForIdentifier(entry.Identifier) + time.Nanosecond))
		defer clock.UnFreeze()
		beforeExpiry := len(fixture.source.MeterQueries())
		rows, err = fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 10.0, rows[0].Value)
		require.Len(t, fixture.source.MeterQueries()[beforeExpiry:], 2)
		require.Equal(t, 1, writes)
		unchanged, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
		require.NoError(t, err)
		require.Equal(t, entry, unchanged)
		var collected metricdata.ResourceMetrics
		require.NoError(t, fixture.reader.Collect(t.Context(), &collected))
		for _, scope := range collected.ScopeMetrics {
			for _, instrument := range scope.Metrics {
				require.NotEqual(t, "openmeter.streaming.cache.refresh_queue", instrument.Name,
					"read-only queries must not submit refresh jobs")
			}
		}
	})

	t.Run("identifier jitter staggers persisted prefix refreshes", func(t *testing.T) {
		// Given two persisted prefixes with identical cutoffs but different entitlement identifiers.
		fixture := newCacheFixture(t, client)
		fixture.service.minRefreshInterval = 24 * time.Hour
		fixture.service.maxRefreshInterval = 72 * time.Hour
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		defer fixture.service.Close()
		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)
		laterInput := fixture.input.Clone()
		laterInput.Identifier = "entitlements/a"
		earlierInput := fixture.input.Clone()
		earlierInput.Identifier = "entitlements/b"
		for _, input := range []cache.QueryMeterInput{laterInput, earlierInput} {
			rows, err := fixture.service.QueryMeter(t.Context(), input)
			require.NoError(t, err)
			require.Equal(t, 10.0, rows[0].ValueDecimal.InexactFloat64())
		}

		laterEntry, err := fixture.adapter.Get(t.Context(), queryKey(laterInput))
		require.NoError(t, err)
		require.NotNil(t, laterEntry)

		// When the cutoff is two days old, B is due (~44h), but A is still fresh (~70h).
		clock.FreezeTime(laterEntry.StoredAtCutoff.Add(48 * time.Hour))
		defer clock.UnFreeze()
		for _, input := range []cache.QueryMeterInput{laterInput, earlierInput} {
			rows, err := fixture.service.QueryMeter(t.Context(), input)
			require.NoError(t, err)
			require.Equal(t, 10.0, rows[0].ValueDecimal.InexactFloat64())
		}

		require.Eventually(t, func() bool {
			_, pending := fixture.service.pending.Load(queryKey(earlierInput))
			entry, err := fixture.adapter.Get(t.Context(), queryKey(earlierInput))

			return !pending && err == nil && entry != nil && entry.Version == 2
		}, 5*time.Second, time.Millisecond)

		// Then only B was refreshed. A queued recheck must also respect A's longer interval.
		beforeRecheck := len(fixture.source.MeterQueries())
		unchanged, err := fixture.service.rebuild(t.Context(), newRefreshJob(laterInput, queryKey(laterInput)))
		require.NoError(t, err)
		require.Equal(t, laterEntry, unchanged)
		require.Len(t, fixture.source.MeterQueries(), beforeRecheck)
		require.Equal(t, map[string]int64{"success": 3, "skipped": 1}, collectRefreshCounts(t, fixture.reader))
	})

	t.Run("customer attribution is captured once for the key and every query", func(t *testing.T) {
		// Given a customer that would return a different subject on its next attribution read.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)
		reads := 0
		attribution := streaming.CustomerUsageAttribution{
			ID:          "customer",
			Key:         lo.ToPtr("customer-key"),
			SubjectKeys: []string{"subject-a"},
		}
		fixture.input.Params.FilterCustomer = []streaming.Customer{callbackCustomer{
			get: func() streaming.CustomerUsageAttribution {
				reads++
				if reads > 1 {
					return streaming.CustomerUsageAttribution{ID: "customer", SubjectKeys: []string{"subject-b"}}
				}

				return attribution
			},
		}}
		expectedInput := fixture.input
		expectedInput.Params = fixture.input.Params.Clone()
		expectedInput.Params.FilterCustomer = []streaming.Customer{testCustomer{attribution.Clone()}}
		expectedKey := queryKey(expectedInput)

		// When the first read builds a prefix and queries both tails.
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 5.0, rows[0].Value)

		// Then validation, the persisted key and all source queries used subject A.
		require.Equal(t, 1, reads)
		entry, err := fixture.adapter.Get(t.Context(), expectedKey)
		require.NoError(t, err)
		require.NotNil(t, entry)
		require.Len(t, fixture.source.MeterQueries(), 3)
		attribution.SubjectKeys[0] = "mutated-after-query"
		*attribution.Key = "mutated-key"
		for _, query := range fixture.source.MeterQueries() {
			require.Equal(t, []string{"subject-a"}, query.FilterCustomer[0].GetUsageAttribution().SubjectKeys)
			require.Equal(t, "customer-key", *query.FilterCustomer[0].GetUsageAttribution().Key)
		}
	})

	t.Run("configured visibility delay and refresh interval", func(t *testing.T) {
		// Given a cache with a longer visibility delay and shorter refresh interval.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		config := Config{
			MinimumCachePeriod: 24 * time.Hour,
			RefreshTimeout:     time.Minute,
			RefreshWorkers:     16,
			RefreshQueueSize:   8192,
			Adapter:            fixture.adapter,
			Querier:            fixture.source,
			Logger:             testutils.NewDiscardLogger(t),
			Meter:              noop.NewMeterProvider().Meter("cache-test"),
			MinRefreshInterval: 30 * time.Minute,
			MaxRefreshInterval: 30 * time.Minute,
			VisibilityDelay:    5 * time.Minute,
		}
		svc, err := New(t.Context(), config)
		require.NoError(t, err)
		defer svc.Close()
		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)

		// When the first query stores usage, its cutoff must respect the configured visibility delay.
		_, err = svc.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		entry, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
		require.NoError(t, err)
		require.NotNil(t, entry)
		require.Equal(t, fixture.now.Add(-5*time.Minute), entry.StoredAtCutoff)
		require.Equal(t, entry.StoredAtCutoff, entry.CachedEventTimeTo)
		fixture.source.AddSimpleEvent("usage", 7, fixture.input.Params.From.Add(time.Minute))

		// Then refresh is due based on the cutoff: this entry is due after
		// 25 minutes, since its cutoff was already five minutes old when created.
		clock.FreezeTime(entry.StoredAtCutoff.Add(config.MinRefreshInterval))
		defer clock.UnFreeze()
		rows, err := svc.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 10.0, rows[0].Value)
		clock.FreezeTime(entry.StoredAtCutoff.Add(config.MinRefreshInterval + time.Nanosecond))
		defer clock.UnFreeze()
		rows, err = svc.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 10.0, rows[0].Value)
		require.Eventually(t, func() bool {
			refreshed, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
			return err == nil && refreshed != nil && refreshed.Version == 2
		}, 5*time.Second, time.Millisecond)

		for _, tc := range []struct {
			name  string
			setup func(*Config)
			want  string
		}{
			{name: "zero maximum refresh interval", setup: func(c *Config) { c.MaxRefreshInterval = 0 }, want: "maximum refresh interval must be positive"},
			{name: "negative maximum refresh interval", setup: func(c *Config) { c.MaxRefreshInterval = -time.Second }, want: "maximum refresh interval must be positive"},
			{name: "reversed refresh bounds", setup: func(c *Config) { c.MinRefreshInterval = c.MaxRefreshInterval + time.Second }, want: "minimum refresh interval must not exceed maximum refresh interval"},
			{name: "zero minimum period", setup: func(c *Config) { c.MinimumCachePeriod = 0 }, want: "minimum cache period must be positive"},
			{name: "negative minimum period", setup: func(c *Config) { c.MinimumCachePeriod = -time.Second }, want: "minimum cache period must be positive"},
			{name: "zero timeout", setup: func(c *Config) { c.RefreshTimeout = 0 }, want: "refresh timeout must be positive"},
			{name: "negative timeout", setup: func(c *Config) { c.RefreshTimeout = -time.Second }, want: "refresh timeout must be positive"},
			{name: "zero workers", setup: func(c *Config) { c.RefreshWorkers = 0 }, want: "refresh workers must be positive"},
			{name: "negative workers", setup: func(c *Config) { c.RefreshWorkers = -1 }, want: "refresh workers must be positive"},
			{name: "zero queue size", setup: func(c *Config) { c.RefreshQueueSize = 0 }, want: "refresh queue size must be positive"},
			{name: "negative queue size", setup: func(c *Config) { c.RefreshQueueSize = -1 }, want: "refresh queue size must be positive"},
			{name: "zero refresh interval", setup: func(c *Config) { c.MinRefreshInterval = 0 }, want: "minimum refresh interval must be positive"},
			{name: "negative refresh interval", setup: func(c *Config) { c.MinRefreshInterval = -time.Second }, want: "minimum refresh interval must be positive"},
			{name: "zero visibility delay", setup: func(c *Config) { c.VisibilityDelay = 0 }, want: "visibility delay must be positive"},
			{name: "negative visibility delay", setup: func(c *Config) { c.VisibilityDelay = -time.Second }, want: "visibility delay must be positive"},
			{name: "visibility delay equals refresh interval", setup: func(c *Config) { c.VisibilityDelay = c.MinRefreshInterval }, want: "visibility delay must be shorter than minimum refresh interval"},
			{name: "visibility delay exceeds refresh interval", setup: func(c *Config) { c.VisibilityDelay = c.MinRefreshInterval + time.Second }, want: "visibility delay must be shorter than minimum refresh interval"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				invalidConfig := config
				tc.setup(&invalidConfig)
				_, err := New(t.Context(), invalidConfig)
				require.ErrorContains(t, err, tc.want)
			})
		}
	})

	t.Run("minimum cache period uses the cacheable prefix", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			fromOffset time.Duration
			toOffset   time.Duration
			minimum    time.Duration
			cacheable  bool
		}{
			{name: "visibility delay shortens a one day query", fromOffset: -24 * time.Hour, minimum: 24 * time.Hour},
			{name: "one second below minimum", fromOffset: -24*time.Hour - time.Minute + time.Second, minimum: 24 * time.Hour},
			{name: "exact minimum", fromOffset: -24*time.Hour - time.Minute, minimum: 24 * time.Hour, cacheable: true},
			{name: "historical end limits coverage", fromOffset: -48 * time.Hour, toOffset: -24*time.Hour - time.Second, minimum: 24 * time.Hour},
			{name: "historical exact minimum", fromOffset: -48 * time.Hour, toOffset: -24 * time.Hour, minimum: 24 * time.Hour, cacheable: true},
			{name: "future end cannot extend prefix", fromOffset: -time.Hour, toOffset: 48 * time.Hour, minimum: 24 * time.Hour},
			{name: "configured shorter minimum", fromOffset: -2*time.Hour - time.Minute, minimum: 2 * time.Hour, cacheable: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Given a query range and the minimum duration that can be cached.
				fixture := newCacheFixture(t, client)
				clock.FreezeTime(fixture.now)
				defer clock.UnFreeze()
				fixture.service.minimumCachePeriod = tc.minimum
				fixture.input.Params.From = lo.ToPtr(fixture.now.Add(tc.fromOffset))
				fixture.input.Params.To = lo.ToPtr(fixture.now.Add(tc.toOffset))
				fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)

				// When the range equals the minimum, cache it; query shorter ranges directly.
				rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
				require.NoError(t, err)
				require.Equal(t, 5.0, rows[0].Value)
				entry, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
				require.NoError(t, err)
				if tc.cacheable {
					require.NotNil(t, entry)
					require.Equal(t, tc.minimum, entry.CachedEventTimeTo.Sub(entry.From))

					return
				}

				// Then no entry or queued rebuild is created and only the source is queried.
				require.Nil(t, entry)
				require.Empty(t, fixture.service.queue)
				require.Equal(t, []streaming.QueryParams{fixture.input.Params}, fixture.source.MeterQueries())
				requireUncacheableReason(t, fixture.reader, cachemetrics.UncacheableReasonMinimumCachePeriod)
			})
		}
	})

	t.Run("existing prefix shorter than minimum passes through", func(t *testing.T) {
		// Given a fresh entry created by a writer with a smaller minimum cache period.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)
		created, err := fixture.adapter.Replace(t.Context(), cache.ReplaceInput{Entry: cache.Entry{
			Key:               queryKey(fixture.input),
			CachedEventTimeTo: fixture.input.Params.From.Add(time.Hour),
			StoredAtCutoff:    fixture.now.Add(-time.Minute),
			Value:             alpacadecimal.NewFromInt(5),
			Version:           1,
		}})
		require.NoError(t, err)
		require.True(t, created)

		// When the query covers a day but the cache entry covers only an hour.
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)

		// Then query usage directly until a refresh caches enough history.
		require.Equal(t, 5.0, rows[0].Value)
		require.Equal(t, []streaming.QueryParams{fixture.input.Params}, fixture.source.MeterQueries())
		requireUncacheableReason(t, fixture.reader, cachemetrics.UncacheableReasonMinimumCachePeriod)
	})

	t.Run("visibility delay leaves no cacheable prefix", func(t *testing.T) {
		// Given a query whose start is newer than the cache's visibility cutoff.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		fixture.input.Params.From = lo.ToPtr(fixture.now.Truncate(time.Minute))
		fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)

		// When no part of the range is old enough to cache, query usage directly.
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)

		// Then no entry is required and the source is queried only once.
		require.Len(t, rows, 1)
		require.Equal(t, 5.0, rows[0].Value)
		require.Equal(t, []streaming.QueryParams{fixture.input.Params}, fixture.source.MeterQueries())
		entry, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
		require.NoError(t, err)
		require.Nil(t, entry)
	})

	t.Run("decimal prefix survives cache storage and reuse", func(t *testing.T) {
		// Given usage totals that float64 cannot represent exactly, returned by the
		// cache build and late-event queries. The requested end matches the cached end.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		fixture.input.Params.To = lo.ToPtr(fixture.now.Add(-2 * time.Minute))
		fixture.source.AddRow("usage", meter.MeterQueryRow{
			Value:        1,
			ValueDecimal: alpacadecimal.RequireFromString("9007199254740993.123456789"),
			WindowStart:  *fixture.input.Params.From,
			WindowEnd:    *fixture.input.Params.To,
		})

		// When the first query saves the decimal usage total.
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "18014398509481986.246913578", rows[0].ValueDecimal.String())
		entry, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
		require.NoError(t, err)
		require.NotNil(t, entry)
		require.Equal(t, "9007199254740993.123456789", entry.Value.String())
		require.Len(t, fixture.source.MeterQueries(), 2)

		// Then the next read loads that exact value and adds the late-event query result.
		rows, err = fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "18014398509481986.246913578", rows[0].ValueDecimal.String())
		require.Len(t, fixture.source.MeterQueries(), 3)
	})

	t.Run("live tails preserve decimal query values", func(t *testing.T) {
		// Given a cached total and query results that float64 cannot represent exactly.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)
		_, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		entry, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
		require.NoError(t, err)
		require.NotNil(t, entry)
		fixture.source.AddRow("usage", meter.MeterQueryRow{
			Value:        1,
			ValueDecimal: alpacadecimal.RequireFromString("9007199254740993.123456789"),
			WindowStart:  *fixture.input.Params.From,
			WindowEnd:    entry.CachedEventTimeTo,
		})
		fixture.source.AddRow("usage", meter.MeterQueryRow{
			Value:        2,
			ValueDecimal: alpacadecimal.RequireFromString("0.000000001"),
			WindowStart:  entry.CachedEventTimeTo,
			WindowEnd:    *fixture.input.Params.To,
		})

		// When querying late events and events after the cached end, use their decimal values.
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)

		// Then adding the cached and queried values preserves the exact total.
		require.Len(t, rows, 1)
		require.Equal(t, "9007199254741003.12345679", rows[0].ValueDecimal.String())
		require.Equal(t, rows[0].ValueDecimal.InexactFloat64(), rows[0].Value)
	})

	t.Run("second-aligned prefix and moving end include every boundary once", func(t *testing.T) {
		// Given events on both stored-at and event-time boundaries, including a
		// future event that was already stored before the first query.
		fixture := newCacheFixture(t, client)
		fixture.now = fixture.now.Add(456 * time.Millisecond)
		fixture.input.Params.From = lo.ToPtr(fixture.input.Params.From.Add(17 * time.Second))
		fixture.input.Params.To = lo.ToPtr(fixture.input.Params.To.Add(43 * time.Second))
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()

		cutoff := fixture.now.Add(-time.Minute).Truncate(time.Second)
		boundary := cutoff
		fixture.source.AddSimpleEvent("usage", 99, fixture.input.Params.From.Add(-time.Second))
		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)
		fixture.source.AddSimpleEvent("usage", 20, boundary.Add(-time.Second), streamingtestutils.WithStoredAt(cutoff))
		fixture.source.AddSimpleEvent("usage", 30, boundary, streamingtestutils.WithStoredAt(*fixture.input.Params.From))
		fixture.source.AddSimpleEvent("usage", 40, *fixture.input.Params.To, streamingtestutils.WithStoredAt(*fixture.input.Params.From))

		// When the first read caches usage, exclude events exactly at the requested end.
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 60.0, rows[0].Value)
		require.Len(t, fixture.source.MeterQueries(), 3)
		key := queryKey(fixture.input)
		entry, err := fixture.adapter.Get(t.Context(), key)
		require.NoError(t, err)
		require.Equal(t, 10.0, entry.Value.InexactFloat64())
		require.Equal(t, *fixture.input.Params.From, entry.From)
		require.Equal(t, cutoff, entry.StoredAtCutoff)
		require.Equal(t, cutoff, entry.CachedEventTimeTo)

		// Then advancing the end reads the stored future event without rebuilding.
		fixture.input.Params.To = lo.ToPtr(fixture.input.Params.To.Add(time.Second))
		rows, err = fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 100.0, rows[0].Value)
		require.Len(t, fixture.source.MeterQueries(), 5)
		unchanged, err := fixture.adapter.Get(t.Context(), key)
		require.NoError(t, err)
		require.Equal(t, entry, unchanged)

		fixture.input.Params.To = lo.ToPtr(boundary.Add(-time.Second))
		rows, err = fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 10.0, rows[0].Value)
		require.Len(t, fixture.source.MeterQueries(), 6, "earlier historical query must pass through")
		requireUncacheableReason(t, fixture.reader, cachemetrics.UncacheableReasonHistoricalRange)
	})

	t.Run("live queries run concurrently and cancel on failure", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			failLate      bool
			failExtension bool
			wantError     string
		}{
			{name: "parallel success"},
			{name: "late query fails", failLate: true, wantError: "query late meter usage"},
			{name: "extension query fails", failExtension: true, wantError: "query extended meter usage"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Given cached usage, late events, and events after the cached end.
				fixture := newCacheFixture(t, client)
				clock.FreezeTime(fixture.now)
				defer clock.UnFreeze()
				fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)
				_, err := fixture.service.QueryMeter(t.Context(), fixture.input)
				require.NoError(t, err)
				fixture.source.AddSimpleEvent("usage", 7, *fixture.input.Params.From, streamingtestutils.WithStoredAt(fixture.now))
				fixture.source.AddSimpleEvent("usage", 3, fixture.now)
				lateStarted := make(chan struct{})
				extensionStarted := make(chan struct{})
				queryErr := errors.New("live query failed")
				fixture.service.querier = &interceptQuerier{
					MeterQuerier: fixture.source,
					beforeQuery: func(ctx context.Context, params streaming.QueryParams) error {
						// Neither query can finish until its sibling has started.
						if params.FilterStoredAt != nil {
							close(lateStarted)
							select {
							case <-extensionStarted:
							case <-ctx.Done():
								return ctx.Err()
							}
						} else {
							close(extensionStarted)
							select {
							case <-lateStarted:
							case <-ctx.Done():
								return ctx.Err()
							}
						}

						if params.FilterStoredAt != nil && tc.failLate {
							return queryErr
						}

						if params.FilterStoredAt == nil && tc.failExtension {
							return queryErr
						}

						if tc.failLate || tc.failExtension {
							<-ctx.Done()
							return ctx.Err()
						}

						return nil
					},
				}

				// When a read starts both usage queries with a timeout.
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				rows, err := fixture.service.QueryMeter(ctx, fixture.input)

				// Then both values are added, or the original failure cancels its sibling.
				if tc.wantError != "" {
					require.ErrorIs(t, err, queryErr)
					require.ErrorContains(t, err, tc.wantError)
					require.Nil(t, rows)

					return
				}

				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, 20.0, rows[0].ValueDecimal.InexactFloat64())
				require.Len(t, fixture.source.MeterQueries(), 5)
			})
		}
	})

	t.Run("expiry rebuild repairs delayed visibility", func(t *testing.T) {
		// Given an entry that missed a batch with stored_at before its cutoff.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()

		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)
		_, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		fixture.source.AddSimpleEvent("usage", 7, fixture.input.Params.From.Add(time.Minute))

		// When the batch becomes visible, reads still miss it because its stored_at is before the cutoff.
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 10.0, rows[0].Value)

		// Then the read uses the old total, while the background rebuild includes the missing batch.
		clock.FreezeTime(fixture.now.Add(2 * time.Hour))
		defer clock.UnFreeze()
		rows, err = fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 10.0, rows[0].Value)
		key := queryKey(fixture.input)
		require.Eventually(t, func() bool {
			entry, err := fixture.adapter.Get(t.Context(), key)
			return err == nil && entry != nil && entry.Version == 2
		}, 5*time.Second, time.Millisecond)
		entry, err := fixture.adapter.Get(t.Context(), key)
		require.NoError(t, err)
		require.Equal(t, int64(2), entry.Version)
		require.Equal(t, 17.0, entry.Value.InexactFloat64())
	})

	t.Run("future stored-at cutoff passes through without replacing the entry", func(t *testing.T) {
		// Given an entry with a future cutoff written by a caller whose clock is ahead.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()

		fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)
		key := queryKey(fixture.input)
		created, err := fixture.adapter.Replace(t.Context(), cache.ReplaceInput{
			Entry: cache.Entry{
				Key:               key,
				CachedEventTimeTo: fixture.now.Add(-time.Hour).Truncate(time.Minute),
				StoredAtCutoff:    fixture.now.Add(time.Hour),
				Value:             alpacadecimal.NewFromInt(999),
				Version:           1,
			},
		})
		require.NoError(t, err)
		require.True(t, created)
		before, err := fixture.adapter.Get(t.Context(), key)
		require.NoError(t, err)

		// When querying usage, only the original unrestricted query should run.
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 5.0, rows[0].Value)
		require.Equal(t, []streaming.QueryParams{fixture.input.Params}, fixture.source.MeterQueries())

		// Then the other writer's entry remains unchanged.
		after, err := fixture.adapter.Get(t.Context(), key)
		require.NoError(t, err)
		require.Equal(t, before, after)
		requireUncacheableReason(t, fixture.reader, cachemetrics.UncacheableReasonFutureStoredAtCutoff)
	})

	t.Run("cache reads and writes do not start transactions without a caller transaction", func(t *testing.T) {
		// Given a real cache adapter that checks the context of every database operation.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		reads, writes := 0, 0
		fixture.service.adapter = &interceptAdapter{
			Adapter: fixture.adapter,
			get: func(ctx context.Context, key cache.Key) (*cache.Entry, error) {
				_, err := transaction.GetDriverFromContext(ctx)
				require.ErrorAs(t, err, new(*transaction.DriverNotFoundError))
				reads++

				return fixture.adapter.Get(ctx, key)
			},
			replace: func(ctx context.Context, input cache.ReplaceInput) (bool, error) {
				_, err := transaction.GetDriverFromContext(ctx)
				require.ErrorAs(t, err, new(*transaction.DriverNotFoundError))
				writes++

				return fixture.adapter.Replace(ctx, input)
			},
		}
		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)

		// When a cold read builds a prefix and a warm read reuses it, neither starts a transaction.
		for i := range 2 {
			rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
			require.NoError(t, err)
			require.Equal(t, 10.0, rows[0].ValueDecimal.InexactFloat64())
			require.Equal(t, i+1, reads, "one lookup for either a cold or warm query")
		}

		require.Equal(t, 2, reads)
		require.Equal(t, 1, writes)
		key := queryKey(fixture.input)
		entry, err := fixture.adapter.Get(t.Context(), key)
		require.NoError(t, err)
		require.NotNil(t, entry)
		require.Equal(t, int64(1), entry.Version)

		// Then an expired prefix is rechecked and updated without starting a transaction either.
		clock.FreezeTime(fixture.now.Add(2 * time.Hour))
		defer clock.UnFreeze()
		fixture.source.AddSimpleEvent("usage", 7, *fixture.input.Params.From)
		rebuilt, err := fixture.service.rebuild(t.Context(), newRefreshJob(fixture.input, key))
		require.NoError(t, err)
		require.Equal(t, int64(2), rebuilt.Version)
		require.Equal(t, 17.0, rebuilt.Value.InexactFloat64())
		require.Equal(t, 3, reads)
		require.Equal(t, 2, writes)
		persisted, err := fixture.adapter.Get(t.Context(), key)
		require.NoError(t, err)
		require.Equal(t, rebuilt.Version, persisted.Version)
		require.Equal(t, 17.0, persisted.Value.InexactFloat64())
	})

	t.Run("cache write SQL failure aborts the caller transaction despite source fallback", func(t *testing.T) {
		// Given a cache write that raises a real PostgreSQL error inside a caller transaction.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)
		writes := 0
		fixture.service.adapter = &interceptAdapter{
			Adapter: fixture.adapter,
			replace: func(ctx context.Context, input cache.ReplaceInput) (bool, error) {
				writes++
				driver, err := entutils.GetDriverFromContext(ctx)
				require.NoError(t, err)
				txClient := entdb.NewTxClientFromRawConfig(ctx, *driver.GetConfig()).Client()
				_, err = txClient.ExecContext(ctx, "SELECT 1 / 0")
				require.Error(t, err)

				return false, err
			},
		}

		err := transaction.RunWithNoValue(t.Context(), fixture.adapter, func(ctx context.Context) error {
			// When prefix persistence fails, QueryMeter falls back to the source.
			rows, err := fixture.service.QueryMeter(ctx, fixture.input)
			require.NoError(t, err)
			require.Equal(t, 5.0, rows[0].ValueDecimal.InexactFloat64())
			require.Equal(t, 1, writes)
			queries := fixture.source.MeterQueries()
			require.Len(t, queries, 2)
			require.Equal(t, fixture.input.Params, queries[1])

			// Then source fallback has not repaired the caller's PostgreSQL transaction.
			driver, err := entutils.GetDriverFromContext(ctx)
			require.NoError(t, err)
			txClient := entdb.NewTxClientFromRawConfig(ctx, *driver.GetConfig()).Client()
			_, err = txClient.ExecContext(ctx, "SELECT 1")
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, "25P02", pgErr.Code)

			return nil
		})
		require.ErrorIs(t, err, pgx.ErrTxCommitRollback)
		entry, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
		require.NoError(t, err)
		require.Nil(t, entry)
	})

	t.Run("cache read SQL failure aborts the caller transaction despite source fallback", func(t *testing.T) {
		// Given a caller transaction in which the cache table cannot be queried.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()

		fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)
		err := transaction.RunWithNoValue(t.Context(), fixture.adapter, func(ctx context.Context) error {
			driver, err := entutils.GetDriverFromContext(ctx)
			require.NoError(t, err)
			txClient := entdb.NewTxClientFromRawConfig(ctx, *driver.GetConfig()).Client()
			_, err = txClient.ExecContext(ctx, "ALTER TABLE streaming_cache RENAME TO unavailable_streaming_cache")
			require.NoError(t, err)

			// When the lookup raises a PostgreSQL error, QueryMeter uses the source.
			rows, err := fixture.service.QueryMeter(ctx, fixture.input)
			require.NoError(t, err)
			require.Equal(t, 5.0, rows[0].Value)
			require.Equal(t, []streaming.QueryParams{fixture.input.Params}, fixture.source.MeterQueries())

			// Then subsequent SQL and commit fail, rolling back the table rename too.
			_, err = txClient.ExecContext(ctx, "SELECT 1")
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, "25P02", pgErr.Code)

			return nil
		})
		require.ErrorIs(t, err, pgx.ErrTxCommitRollback)
		entry, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
		require.NoError(t, err)
		require.Nil(t, entry)
	})

	t.Run("newly stored old events are included without refresh", func(t *testing.T) {
		// Given a cached prefix, when an old event arrives later, then the live tail includes it.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()

		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)
		_, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		fixture.source.AddSimpleEvent("usage", -3, fixture.input.Params.From.Add(time.Minute), streamingtestutils.WithStoredAt(fixture.now))
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 7.0, rows[0].Value)
	})

	t.Run("count and zero prefixes are reused", func(t *testing.T) {
		// Given no usage in the prefix, when COUNT is queried twice, then the stored zero is reused.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()

		fixture.input.Meter.Aggregation = meter.MeterAggregationCount
		fixture.source.AddSimpleEvent("usage", 1, fixture.now.Truncate(time.Minute))
		for range 2 {
			rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
			require.NoError(t, err)
			require.Equal(t, 1.0, rows[0].Value)
		}

		require.Len(t, fixture.source.MeterQueries(), 5)
		key := queryKey(fixture.input)
		entry, err := fixture.adapter.Get(t.Context(), key)
		require.NoError(t, err)
		require.Equal(t, 0.0, entry.Value.InexactFloat64())
	})

	t.Run("unsupported queries and bypass policy pass through", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(*cache.QueryMeterInput)
		}{
			{name: "default policy", setup: func(i *cache.QueryMeterInput) { i.Policy = cache.CachePolicyDisabled }},
			{name: "latest", setup: func(i *cache.QueryMeterInput) { i.Meter.Aggregation = meter.MeterAggregationLatest }},
			{name: "unique count", setup: func(i *cache.QueryMeterInput) { i.Meter.Aggregation = meter.MeterAggregationUniqueCount }},
			{name: "grouped", setup: func(i *cache.QueryMeterInput) { i.Params.GroupBy = []string{"subject"} }},
			{name: "windowed", setup: func(i *cache.QueryMeterInput) { i.Params.WindowSize = lo.ToPtr(meter.WindowSizeHour) }},
			{name: "stored at filter", setup: func(i *cache.QueryMeterInput) {
				i.Params.FilterStoredAt = &filter.FilterTimeUnix{FilterTime: filter.FilterTime{Gte: i.Params.From}}
			}},
			{name: "progress", setup: func(i *cache.QueryMeterInput) { i.Params.ClientID = lo.ToPtr("progress") }},
			{name: "partial second", setup: func(i *cache.QueryMeterInput) { i.Params.To = lo.ToPtr(i.Params.To.Add(time.Millisecond)) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fixture := newCacheFixture(t, client)
				clock.FreezeTime(fixture.now)
				defer clock.UnFreeze()

				// Given an unsupported query shape, when queried, then the source receives it unchanged.
				fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)
				tc.setup(&fixture.input)
				rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
				require.NoError(t, err)
				want := 5.0
				if fixture.input.Meter.Aggregation == meter.MeterAggregationUniqueCount {
					want = 1
				}

				require.Equal(t, want, rows[0].Value)
				require.Equal(t, []streaming.QueryParams{fixture.input.Params}, fixture.source.MeterQueries())
			})
		}
	})

	t.Run("cache errors use original query", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			getErr  error
			saveErr error
		}{
			{name: "read failure", getErr: errors.New("read failed")},
			{name: "write failure", saveErr: errors.New("write failed")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fixture := newCacheFixture(t, client)
				clock.FreezeTime(fixture.now)
				defer clock.UnFreeze()

				// Given a cache database failure, when usage is requested, then the original query succeeds.
				fixture.service.adapter = &failingAdapter{Adapter: fixture.adapter, getErr: tc.getErr, saveErr: tc.saveErr}
				fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)
				rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
				require.NoError(t, err)
				require.Equal(t, 5.0, rows[0].Value)
				queries := fixture.source.MeterQueries()
				require.Equal(t, fixture.input.Params, queries[len(queries)-1])
			})
		}
	})

	t.Run("failed initial builds pause retries per key until the cooldown expires", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(*cacheFixture)
		}{
			{
				name: "prefix scan error",
				setup: func(fixture *cacheFixture) {
					fixture.service.querier = &interceptQuerier{
						MeterQuerier: fixture.source,
						beforeQuery: func(_ context.Context, params streaming.QueryParams) error {
							if params.FilterStoredAt != nil && params.FilterStoredAt.Lt != nil {
								return errors.New("prefix unavailable")
							}

							return nil
						},
					}
				},
			},
			{
				name: "prefix scan timeout",
				setup: func(fixture *cacheFixture) {
					fixture.service.refreshTimeout = 50 * time.Millisecond
					fixture.service.querier = &interceptQuerier{
						MeterQuerier: fixture.source,
						beforeQuery: func(ctx context.Context, params streaming.QueryParams) error {
							if params.FilterStoredAt != nil && params.FilterStoredAt.Lt != nil {
								<-ctx.Done()
								return ctx.Err()
							}

							return nil
						},
					}
				},
			},
			{
				name: "prefix persistence error",
				setup: func(fixture *cacheFixture) {
					fixture.service.adapter = &failingAdapter{Adapter: fixture.adapter, saveErr: errors.New("write failed")}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Given a missing prefix whose initial build fails while the full source query succeeds.
				fixture := newCacheFixture(t, client)
				clock.FreezeTime(fixture.now)
				defer clock.UnFreeze()
				fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)
				tc.setup(&fixture)

				// When the same key is read twice, only the first read attempts a build.
				for range 2 {
					rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
					require.NoError(t, err)
					require.Equal(t, 5.0, rows[0].Value)
				}

				require.Equal(t, map[string]int64{"failed": 1}, collectRefreshCounts(t, fixture.reader))
				otherInput := fixture.input
				otherInput.Identifier += "-other"
				_, err := fixture.service.QueryMeter(t.Context(), otherInput)
				require.NoError(t, err)
				require.Equal(t, map[string]int64{"failed": 2}, collectRefreshCounts(t, fixture.reader))

				// Then recovery still waits for the cooldown boundary, and a successful retry persists usage.
				fixture.service.adapter = fixture.adapter
				fixture.service.querier = fixture.source
				fixture.service.refreshTimeout = time.Minute
				clock.FreezeTime(fixture.now.Add(initialBuildRetryDelay - time.Nanosecond))
				defer clock.UnFreeze()
				_, err = fixture.service.QueryMeter(t.Context(), fixture.input)
				require.NoError(t, err)
				require.Equal(t, map[string]int64{"failed": 2}, collectRefreshCounts(t, fixture.reader))
				clock.FreezeTime(fixture.now.Add(initialBuildRetryDelay))
				defer clock.UnFreeze()
				rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
				require.NoError(t, err)
				require.Equal(t, 5.0, rows[0].Value)
				require.Equal(t, map[string]int64{"failed": 2, "success": 1}, collectRefreshCounts(t, fixture.reader))
				entry, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
				require.NoError(t, err)
				require.NotNil(t, entry)
				require.Equal(t, 5.0, entry.Value.InexactFloat64())
				require.False(t, fixture.service.failedInitialBuilds.Contains(queryKey(fixture.input)))
			})
		}
	})

	t.Run("initial build failures back off exponentially and reset after recovery", func(t *testing.T) {
		// Given a prefix scan that consistently fails while unrestricted source queries succeed.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)
		attempts := 0
		fixture.service.querier = &interceptQuerier{
			MeterQuerier: fixture.source,
			beforeQuery: func(_ context.Context, params streaming.QueryParams) error {
				if params.FilterStoredAt != nil && params.FilterStoredAt.Lt != nil {
					attempts++
					return errors.New("prefix unavailable")
				}

				return nil
			},
		}

		// When each retry fails, the delay doubles up to thirty minutes.
		retryAt := fixture.now
		for i, minutes := range []int{1, 2, 4, 8, 16, 30, 30} {
			clock.FreezeTime(retryAt)
			defer clock.UnFreeze()
			rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
			require.NoError(t, err)
			require.Equal(t, 5.0, rows[0].Value)
			require.Equal(t, i+1, attempts)
			retryAt = retryAt.Add(time.Duration(minutes) * time.Minute)
			clock.FreezeTime(retryAt.Add(-time.Nanosecond))
			defer clock.UnFreeze()
			_, err = fixture.service.QueryMeter(t.Context(), fixture.input)
			require.NoError(t, err)
			require.Equal(t, i+1, attempts, "no build before the next retry boundary")
		}

		// Then a successful retry clears failure history so a later cold failure starts at one minute.
		failingQuerier := fixture.service.querier
		fixture.service.querier = fixture.source
		clock.FreezeTime(retryAt)
		defer clock.UnFreeze()
		_, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.False(t, fixture.service.failedInitialBuilds.Contains(queryKey(fixture.input)))
		_, err = client.StreamingCache.Delete().Where(cachedb.NamespaceEQ(fixture.input.Namespace)).Exec(t.Context())
		require.NoError(t, err)
		fixture.service.querier = failingQuerier
		_, err = fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 8, attempts)
		clock.FreezeTime(retryAt.Add(time.Minute))
		defer clock.UnFreeze()
		_, err = fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 9, attempts)
	})

	t.Run("a failed initial lookup preserves expired in-memory backoff", func(t *testing.T) {
		// Given two failed builds whose two-minute retry delay has expired.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)
		fixture.service.adapter = &failingAdapter{Adapter: fixture.adapter, saveErr: errors.New("write failed")}
		_, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		clock.FreezeTime(fixture.now.Add(time.Minute))
		defer clock.UnFreeze()
		_, err = fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		key := queryKey(fixture.input)
		failure, exists := fixture.service.failedInitialBuilds.Get(key)
		require.True(t, exists)
		require.Equal(t, 2*time.Minute, failure.retryDelay)
		clock.FreezeTime(failure.retryAt)
		defer clock.UnFreeze()
		fixture.service.adapter = &failingAdapter{Adapter: fixture.adapter, getErr: errors.New("initial lookup failed")}

		// When the initial lookup fails, usage falls back without attempting a build.
		before := len(fixture.source.MeterQueries())
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 5.0, rows[0].Value)
		require.Equal(t, []streaming.QueryParams{fixture.input.Params}, fixture.source.MeterQueries()[before:])

		// Then no cache row was saved and the next real failure advances to four minutes.
		retained, exists := fixture.service.failedInitialBuilds.Get(key)
		require.True(t, exists)
		require.Equal(t, failure, retained)
		fixture.service.adapter = &failingAdapter{Adapter: fixture.adapter, saveErr: errors.New("write failed")}
		_, err = fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		next, exists := fixture.service.failedInitialBuilds.Get(key)
		require.True(t, exists)
		require.Equal(t, 4*time.Minute, next.retryDelay)
		entry, err := fixture.adapter.Get(t.Context(), key)
		require.NoError(t, err)
		require.Nil(t, entry)
	})

	t.Run("another writer's persisted prefix is used during initial build cooldown", func(t *testing.T) {
		// Given a failed local build that starts a cooldown.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)
		fixture.service.adapter = &failingAdapter{Adapter: fixture.adapter, saveErr: errors.New("write failed")}
		_, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		fixture.service.adapter = fixture.adapter
		key := queryKey(fixture.input)
		require.True(t, fixture.service.failedInitialBuilds.Contains(key))

		// When another writer persists a prefix before the cooldown expires.
		coverage := fixture.service.calculateCacheCoverage(*fixture.input.Params.To, fixture.now)
		created, err := fixture.adapter.Replace(t.Context(), cache.ReplaceInput{
			Entry: cache.Entry{
				Key:               key,
				CachedEventTimeTo: coverage.CachedEventTimeTo,
				StoredAtCutoff:    coverage.StoredAtCutoff,
				Value:             alpacadecimal.NewFromInt(5),
				Version:           1,
			},
		})
		require.NoError(t, err)
		require.True(t, created)
		before := len(fixture.source.MeterQueries())
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)

		// Then the read uses that prefix and its live tails without attempting another build.
		require.Equal(t, 5.0, rows[0].Value)
		require.Equal(t, map[string]int64{"failed": 1}, collectRefreshCounts(t, fixture.reader))
		require.Len(t, fixture.source.MeterQueries()[before:], 2)
		require.False(t, fixture.service.failedInitialBuilds.Contains(key))
	})

	t.Run("request cancellation does not start an initial build cooldown", func(t *testing.T) {
		// Given a caller that cancels its request while the prefix query is running.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fixture.service.querier = &interceptQuerier{
			MeterQuerier: fixture.source,
			beforeQuery: func(queryCtx context.Context, params streaming.QueryParams) error {
				if params.FilterStoredAt != nil && params.FilterStoredAt.Lt != nil {
					cancel()
				}

				return queryCtx.Err()
			},
		}

		// When the canceled request returns, it has not penalized other callers.
		_, err := fixture.service.QueryMeter(ctx, fixture.input)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, fixture.service.failedInitialBuilds.Len())

		// Then a new request can build immediately.
		fixture.service.querier = fixture.source
		_, err = fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"failed": 1, "success": 1}, collectRefreshCounts(t, fixture.reader))
	})

	t.Run("background bounds checks do not count as bypassed queries", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			reason cachemetrics.UncacheableReason
			setup  func(*cache.Entry, *cache.QueryMeterInput)
		}{
			{
				name:   "historical range",
				reason: cachemetrics.UncacheableReasonHistoricalRange,
				setup: func(entry *cache.Entry, input *cache.QueryMeterInput) {
					input.Params.To = lo.ToPtr(entry.CachedEventTimeTo.Add(-time.Second))
				},
			},
			{
				name:   "future stored-at cutoff",
				reason: cachemetrics.UncacheableReasonFutureStoredAtCutoff,
				setup: func(entry *cache.Entry, _ *cache.QueryMeterInput) {
					entry.StoredAtCutoff = entry.StoredAtCutoff.Add(time.Hour)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Given a queued request whose key now has an incompatible prefix from another writer.
				fixture := newCacheFixture(t, client)
				clock.FreezeTime(fixture.now)
				defer clock.UnFreeze()
				fixture.source.AddSimpleEvent("usage", 5, *fixture.input.Params.From)
				key := queryKey(fixture.input)
				coverage := fixture.service.calculateCacheCoverage(*fixture.input.Params.To, fixture.now)
				entry := cache.Entry{
					Key:               key,
					CachedEventTimeTo: coverage.CachedEventTimeTo,
					StoredAtCutoff:    coverage.StoredAtCutoff,
					Value:             alpacadecimal.NewFromInt(5),
					Version:           1,
				}
				tc.setup(&entry, &fixture.input)
				created, err := fixture.adapter.Replace(t.Context(), cache.ReplaceInput{Entry: entry})
				require.NoError(t, err)
				require.True(t, created)

				// When the worker rechecks that record, only a skipped rebuild is recorded.
				fixture.service.enqueueRefresh(t.Context(), fixture.input, key)
				require.Eventually(t, func() bool {
					_, pending := fixture.service.pending.Load(key)
					return !pending
				}, 5*time.Second, time.Millisecond)
				require.Equal(t, map[string]int64{"skipped": 1}, collectRefreshCounts(t, fixture.reader))
				require.Empty(t, collectUncacheableCounts(t, fixture.reader))
				require.Empty(t, fixture.source.MeterQueries())

				// Then a real foreground bypass records exactly one reason.
				rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
				require.NoError(t, err)
				require.Equal(t, 5.0, rows[0].Value)
				requireUncacheableReason(t, fixture.reader, tc.reason)

				// A writer can also insert an incompatible entry after the foreground miss.
				reads := 0
				fixture.service.adapter = &interceptAdapter{
					Adapter: fixture.adapter,
					get: func(ctx context.Context, key cache.Key) (*cache.Entry, error) {
						reads++
						if reads == 1 {
							return nil, nil
						}

						return fixture.adapter.Get(ctx, key)
					},
					replace: func(ctx context.Context, input cache.ReplaceInput) (bool, error) {
						return fixture.adapter.Replace(ctx, input)
					},
				}
				rows, err = fixture.service.QueryMeter(t.Context(), fixture.input)
				require.NoError(t, err)
				require.Equal(t, 5.0, rows[0].Value)
				require.Equal(t, 2, reads, "initial miss and reload after the insert conflict")
				require.Equal(t, map[string]int64{string(tc.reason): 2}, collectUncacheableCounts(t, fixture.reader))
			})
		}
	})

	t.Run("old prefix remains usable when background refresh fails", func(t *testing.T) {
		// Given an old entry that missed a write with stored_at before its cutoff.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()

		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)
		_, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		fixture.source.AddSimpleEvent("usage", 7, fixture.input.Params.From.Add(time.Minute))
		clock.FreezeTime(fixture.now.Add(2 * time.Hour))
		defer clock.UnFreeze()

		// When refreshing fails, the read still combines the old cached total with newly queried usage.
		failed := make(chan struct{}, 1)
		fixture.service.querier = &interceptQuerier{
			MeterQuerier: fixture.source,
			beforeQuery: func(_ context.Context, params streaming.QueryParams) error {
				if params.FilterStoredAt != nil && params.FilterStoredAt.Lt != nil {
					failed <- struct{}{}
					return errors.New("prefix query failed")
				}

				return nil
			},
		}
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 10.0, rows[0].Value)
		select {
		case <-failed:
		case <-time.After(5 * time.Second):
			t.Fatal("background rebuild did not attempt the prefix query")
		}

		fixture.service.Close()
	})

	t.Run("losing refresh reloads winning prefix", func(t *testing.T) {
		// Given competing writers, when replacement loses, then the read uses the winning prefix.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()

		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)
		reads := 0
		fixture.service.adapter = &interceptAdapter{
			Adapter: fixture.adapter,
			get: func(ctx context.Context, key cache.Key) (*cache.Entry, error) {
				_, err := transaction.GetDriverFromContext(ctx)
				require.ErrorAs(t, err, new(*transaction.DriverNotFoundError))
				reads++

				return fixture.adapter.Get(ctx, key)
			},
			replace: func(ctx context.Context, input cache.ReplaceInput) (bool, error) {
				// Another refresh sees a row that became visible after our scan.
				fixture.source.AddSimpleEvent("usage", 7, fixture.input.Params.From.Add(time.Minute))
				input.Value = input.Value.Add(alpacadecimal.NewFromInt(7))
				_, err := fixture.adapter.Replace(ctx, input)

				return false, err
			},
		}
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		require.Equal(t, 17.0, rows[0].Value)
		require.Equal(t, 2, reads, "initial lookup and winning prefix reload")
	})

	t.Run("losing refresh bypasses a winner with a future stored-at cutoff", func(t *testing.T) {
		// Given another writer that saves a future cutoff while this query rebuilds.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)
		fixture.service.adapter = &interceptAdapter{
			Adapter: fixture.adapter,
			replace: func(ctx context.Context, input cache.ReplaceInput) (bool, error) {
				input.StoredAtCutoff = fixture.now.Add(time.Hour)
				input.Value = alpacadecimal.NewFromInt(999)
				_, err := fixture.adapter.Replace(ctx, input)

				return false, err
			},
		}

		// When the refresh reloads the other writer's entry, it must reject the future cutoff.
		rows, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)

		// Then usage is queried directly and the future-cutoff metric is incremented.
		require.Equal(t, 10.0, rows[0].Value)
		queries := fixture.source.MeterQueries()
		require.Len(t, queries, 2)
		require.Equal(t, fixture.input.Params, queries[1])
		requireUncacheableReason(t, fixture.reader, cachemetrics.UncacheableReasonFutureStoredAtCutoff)
	})

	t.Run("concurrent cache misses rebuild independently and persist one prefix", func(t *testing.T) {
		// Given concurrent cold reads, when their scans overlap, then each completes and one prefix is persisted.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()

		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)
		entered := make(chan struct{}, 10)
		release := make(chan struct{})
		fixture.service.querier = &interceptQuerier{
			MeterQuerier: fixture.source,
			beforeQuery: func(ctx context.Context, params streaming.QueryParams) error {
				if params.FilterStoredAt != nil && params.FilterStoredAt.Lt != nil {
					entered <- struct{}{}
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
				}

				return nil
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		var workers sync.WaitGroup
		for range 10 {
			workers.Go(func() {
				rows, err := fixture.service.QueryMeter(ctx, fixture.input)
				if err != nil {
					t.Errorf("query usage: %v", err)
					return
				}

				if len(rows) != 1 || rows[0].Value != 10 {
					t.Errorf("unexpected usage: %+v", rows)
				}
			})
		}

		for range 10 {
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("concurrent prefix query did not start")
			}
		}

		close(release)
		workers.Wait()
		prefixQueries := lo.Filter(fixture.source.MeterQueries(), func(params streaming.QueryParams, _ int) bool {
			return params.FilterStoredAt != nil && params.FilterStoredAt.Lt != nil
		})
		require.Len(t, prefixQueries, 10)
		entry, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
		require.NoError(t, err)
		require.NotNil(t, entry)
		require.Equal(t, int64(1), entry.Version)
		require.Equal(t, 10.0, entry.Value.InexactFloat64())
		counts := collectRefreshCounts(t, fixture.reader)
		require.Equal(t, int64(10), counts["success"], "each independent rebuild must record its metrics")
		require.Zero(t, counts["failed"])
	})

	t.Run("background queue deduplicates and rechecks records before rebuilding", func(t *testing.T) {
		// Given one worker, one waiting slot, and three old compatible entries.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)
		_, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		original, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
		require.NoError(t, err)
		queuedInput := fixture.input
		queuedInput.Identifier += "/queued"
		fullInput := fixture.input
		fullInput.Identifier += "/full"
		for _, input := range []cache.QueryMeterInput{queuedInput, fullInput} {
			entry := *original
			entry.ID = ""
			entry.Key = queryKey(input)
			created, err := fixture.adapter.Replace(t.Context(), cache.ReplaceInput{Entry: entry})
			require.NoError(t, err)
			require.True(t, created)
		}

		clock.FreezeTime(fixture.now.Add(2 * time.Hour))
		defer clock.UnFreeze()
		defer fixture.service.Close()
		entered := make(chan context.Context, 2)
		release := make(chan struct{})
		replacing := make(chan struct{}, 1)
		allowReplace := make(chan struct{})
		fixture.service.adapter = &interceptAdapter{
			Adapter: fixture.adapter,
			replace: func(ctx context.Context, input cache.ReplaceInput) (bool, error) {
				replacing <- struct{}{}
				select {
				case <-allowReplace:
				case <-ctx.Done():
					return false, ctx.Err()
				}

				return fixture.adapter.Replace(ctx, input)
			},
		}
		fixture.service.querier = &interceptQuerier{
			MeterQuerier: fixture.source,
			beforeQuery: func(ctx context.Context, params streaming.QueryParams) error {
				if params.FilterStoredAt != nil && params.FilterStoredAt.Lt != nil {
					entered <- ctx
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
				}

				return nil
			},
		}

		// When the first refresh blocks, the balance read still completes using the old cache entry.
		requestCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err = transaction.RunWithNoValue(requestCtx, fixture.adapter, func(ctx context.Context) error {
			rows, err := fixture.service.QueryMeter(ctx, fixture.input)
			require.NoError(t, err)
			require.Equal(t, 10.0, rows[0].Value)

			return nil
		})
		require.NoError(t, err)
		var buildCtx context.Context
		select {
		case buildCtx = <-entered:
		case <-requestCtx.Done():
			t.Fatal("background rebuild did not start")
		}

		cancel()
		require.NoError(t, buildCtx.Err(), "request cancellation must not cancel the rebuild")
		_, err = transaction.GetDriverFromContext(buildCtx)
		require.ErrorAs(t, err, new(*transaction.DriverNotFoundError))

		// A duplicate cannot consume the waiting slot. A full queue still serves usage.
		for _, input := range []cache.QueryMeterInput{fixture.input, queuedInput, fullInput} {
			result := make(chan error, 1)
			go func() {
				rows, err := fixture.service.QueryMeter(t.Context(), input)
				if err == nil && (len(rows) != 1 || rows[0].Value != 10) {
					err = errors.New("expected existing prefix usage")
				}

				result <- err
			}()
			select {
			case err := <-result:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("queue submission blocked the entitlement read")
			}
		}

		require.Len(t, fixture.service.queue, 1)
		var collected metricdata.ResourceMetrics
		require.NoError(t, fixture.reader.Collect(t.Context(), &collected))
		queueOutcomes := make(map[string]int64)
		for _, scope := range collected.ScopeMetrics {
			for _, metric := range scope.Metrics {
				if metric.Name != "openmeter.streaming.cache.refresh_queue" {
					continue
				}

				counter, ok := metric.Data.(metricdata.Sum[int64])
				require.True(t, ok)
				for _, point := range counter.DataPoints {
					outcome, ok := point.Attributes.Value(attribute.Key("outcome"))
					require.True(t, ok)
					queueOutcomes[outcome.AsString()] += point.Value
				}
			}
		}

		require.Equal(t, map[string]int64{"queued": 2, "duplicate": 1, "full": 1}, queueOutcomes)

		// Another process refreshes the waiting key before this worker can dequeue it.
		queuedEntry, err := fixture.adapter.Get(t.Context(), queryKey(queuedInput))
		require.NoError(t, err)
		winner := *queuedEntry
		winner.Version++
		winner.StoredAtCutoff = clock.Now().Add(-time.Minute)
		replaced, err := fixture.adapter.Replace(t.Context(), cache.ReplaceInput{
			Entry:           winner,
			ExpectedVersion: queuedEntry.Version,
		})
		require.NoError(t, err)
		require.True(t, replaced)
		close(release)
		select {
		case <-replacing:
		case <-time.After(5 * time.Second):
			t.Fatal("rebuild did not reach cache replacement")
		}

		// The key stays reserved after scanning, until the database write completes.
		_, err = fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		_, pending := fixture.service.pending.Load(queryKey(fixture.input))
		require.True(t, pending)
		close(allowReplace)
		require.Eventually(t, func() bool {
			_, running := fixture.service.pending.Load(queryKey(fixture.input))
			_, queued := fixture.service.pending.Load(queryKey(queuedInput))

			return !running && !queued
		}, 5*time.Second, time.Millisecond)

		// Then only the first key was scanned; the queued job observed the fresh row.
		require.Empty(t, entered)
		unchanged, err := fixture.adapter.Get(t.Context(), winner.Key)
		require.NoError(t, err)
		require.Equal(t, winner.Version, unchanged.Version)
		require.Equal(t, winner.StoredAtCutoff, unchanged.StoredAtCutoff)
		fullEntry, err := fixture.adapter.Get(t.Context(), queryKey(fullInput))
		require.NoError(t, err)
		require.Equal(t, int64(1), fullEntry.Version)
		require.Equal(t, map[string]int64{"success": 2, "skipped": 1}, collectRefreshCounts(t, fixture.reader))

		// A subsequent read can enqueue the previously skipped key once space returns.
		_, err = fixture.service.QueryMeter(t.Context(), fullInput)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			entry, err := fixture.adapter.Get(t.Context(), queryKey(fullInput))
			return err == nil && entry != nil && entry.Version == 2
		}, 5*time.Second, time.Millisecond)
	})

	t.Run("background timeout releases the key and shutdown cancels the next rebuild", func(t *testing.T) {
		// Given an old cache entry and a usage query that waits until it is canceled.
		fixture := newCacheFixture(t, client)
		clock.FreezeTime(fixture.now)
		defer clock.UnFreeze()
		fixture.source.AddSimpleEvent("usage", 10, *fixture.input.Params.From)
		_, err := fixture.service.QueryMeter(t.Context(), fixture.input)
		require.NoError(t, err)
		// The initial rebuild has completed, so no rebuild is reading this config.
		fixture.service.refreshTimeout = 250 * time.Millisecond
		clock.FreezeTime(fixture.now.Add(2 * time.Hour))
		defer clock.UnFreeze()
		defer fixture.service.Close()
		entered := make(chan struct{}, 2)
		canceled := make(chan error, 2)
		fixture.service.querier = &interceptQuerier{
			MeterQuerier: fixture.source,
			beforeQuery: func(ctx context.Context, params streaming.QueryParams) error {
				if params.FilterStoredAt != nil && params.FilterStoredAt.Lt != nil {
					entered <- struct{}{}
					<-ctx.Done()
					canceled <- ctx.Err()

					return ctx.Err()
				}

				return nil
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		// When the rebuild times out, the old result is still returned successfully.
		rows, err := fixture.service.QueryMeter(ctx, fixture.input)
		require.NoError(t, err)
		require.Equal(t, 10.0, rows[0].Value)
		select {
		case err := <-canceled:
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-ctx.Done():
			t.Fatal("rebuild did not time out")
		}

		<-entered
		require.Eventually(t, func() bool {
			_, pending := fixture.service.pending.Load(queryKey(fixture.input))
			return !pending
		}, 5*time.Second, time.Millisecond)

		// Then another request can retry, and Close waits for its cancellation.
		fixture.service.refreshTimeout = time.Minute
		_, err = fixture.service.QueryMeter(ctx, fixture.input)
		require.NoError(t, err)
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("timed-out key remained pending")
		}

		fixture.service.Close()
		require.ErrorIs(t, <-canceled, context.Canceled)
		entry, err := fixture.adapter.Get(t.Context(), queryKey(fixture.input))
		require.NoError(t, err)
		require.Equal(t, int64(1), entry.Version)
		require.Empty(t, fixture.service.queue)
		require.Equal(t, map[string]int64{"success": 1, "failed": 2}, collectRefreshCounts(t, fixture.reader))
	})
}

type cacheFixture struct {
	service *Service
	adapter cache.Adapter
	source  *streamingtestutils.MockStreamingConnector
	input   cache.QueryMeterInput
	now     time.Time
	reader  *sdkmetric.ManualReader
}

func newCacheFixture(t *testing.T, client *entdb.Client) cacheFixture {
	t.Helper()
	logger := testutils.NewDiscardLogger(t)
	adapter, err := cacheadapter.New(cacheadapter.Config{Client: client, Logger: logger})
	require.NoError(t, err)
	source := streamingtestutils.NewMockStreamingConnector(t)
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		require.NoError(t, provider.Shutdown(t.Context()))
	})

	svc, err := New(t.Context(), Config{
		MinimumCachePeriod: 24 * time.Hour,
		RefreshTimeout:     time.Minute,
		RefreshWorkers:     1,
		RefreshQueueSize:   1,
		Adapter:            adapter,
		Querier:            source,
		Logger:             logger,
		Meter:              provider.Meter("cache-test"),
		MinRefreshInterval: 2 * time.Hour,
		MaxRefreshInterval: 2 * time.Hour,
		VisibilityDelay:    time.Minute,
	})
	require.NoError(t, err)
	t.Cleanup(svc.Close)
	now := time.Date(2025, 1, 2, 12, 0, 30, 0, time.UTC)

	return cacheFixture{
		service: svc,
		adapter: adapter,
		source:  source,
		now:     now,
		reader:  reader,
		input: cache.QueryMeterInput{
			Namespace:  ulid.Make().String(),
			Identifier: "entitlements/test-entitlement",
			Policy:     cache.CachePolicyEnabled,
			Meter: meter.Meter{
				Key:           "usage",
				Aggregation:   meter.MeterAggregationSum,
				EventType:     "usage",
				ValueProperty: lo.ToPtr("$.value"),
			},
			Params: streaming.QueryParams{
				From: lo.ToPtr(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)),
				To:   lo.ToPtr(now.Truncate(time.Minute).Add(time.Minute)),
			},
		},
	}
}

// Each rebuild attempt must record one count and one duration,
// including failures and jobs that find an entry already refreshed.
func collectRefreshCounts(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &collected))
	counts := make(map[string]int64)
	durationCounts := make(map[string]int64)
	for _, scope := range collected.ScopeMetrics {
		for _, metric := range scope.Metrics {
			switch metric.Name {
			case "openmeter.streaming.cache.refreshes":
				require.Equal(t, "{rebuild}", metric.Unit)
				counter, ok := metric.Data.(metricdata.Sum[int64])
				require.True(t, ok)
				for _, point := range counter.DataPoints {
					outcome, ok := point.Attributes.Value(attribute.Key("outcome"))
					require.True(t, ok)
					counts[outcome.AsString()] += point.Value
				}
			case "openmeter.streaming.cache.refresh_duration":
				require.Equal(t, "s", metric.Unit)
				histogram, ok := metric.Data.(metricdata.Histogram[float64])
				require.True(t, ok)
				for _, point := range histogram.DataPoints {
					outcome, ok := point.Attributes.Value(attribute.Key("outcome"))
					require.True(t, ok)
					require.Positive(t, point.Sum)
					durationCounts[outcome.AsString()] += int64(point.Count)
				}
			}
		}
	}

	require.NotEmpty(t, counts)
	require.Equal(t, counts, durationCounts)

	return counts
}

func requireUncacheableReason(t *testing.T, reader *sdkmetric.ManualReader, expected cachemetrics.UncacheableReason) {
	t.Helper()
	require.Equal(t, map[string]int64{string(expected): 1}, collectUncacheableCounts(t, reader))
}

func collectUncacheableCounts(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &collected))
	observed := make(map[string]int64)
	for _, scope := range collected.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if metric.Name != "openmeter.streaming.cache.uncacheable_queries" {
				continue
			}

			counter, ok := metric.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, point := range counter.DataPoints {
				reason, ok := point.Attributes.Value(attribute.Key("reason"))
				require.True(t, ok)
				observed[reason.AsString()] += point.Value
			}
		}
	}

	return observed
}

type failingAdapter struct {
	cache.Adapter
	getErr  error
	saveErr error
}

func (a *failingAdapter) Get(ctx context.Context, key cache.Key) (*cache.Entry, error) {
	if a.getErr != nil {
		return nil, a.getErr
	}

	return a.Adapter.Get(ctx, key)
}

func (a *failingAdapter) Replace(ctx context.Context, input cache.ReplaceInput) (bool, error) {
	if a.saveErr != nil {
		return false, a.saveErr
	}

	return a.Adapter.Replace(ctx, input)
}

type interceptQuerier struct {
	cache.MeterQuerier
	beforeQuery func(context.Context, streaming.QueryParams) error
}

func (q *interceptQuerier) QueryMeter(ctx context.Context, namespace string, m meter.Meter, params streaming.QueryParams) ([]meter.MeterQueryRow, error) {
	if err := q.beforeQuery(ctx, params); err != nil {
		return nil, err
	}

	return q.MeterQuerier.QueryMeter(ctx, namespace, m, params)
}

type interceptAdapter struct {
	cache.Adapter
	get     func(context.Context, cache.Key) (*cache.Entry, error)
	replace func(context.Context, cache.ReplaceInput) (bool, error)
}

func (a *interceptAdapter) Get(ctx context.Context, key cache.Key) (*cache.Entry, error) {
	if a.get != nil {
		return a.get(ctx, key)
	}

	return a.Adapter.Get(ctx, key)
}

func (a *interceptAdapter) Replace(ctx context.Context, input cache.ReplaceInput) (bool, error) {
	return a.replace(ctx, input)
}

type callbackCustomer struct {
	get func() streaming.CustomerUsageAttribution
}

func (c callbackCustomer) GetUsageAttribution() streaming.CustomerUsageAttribution {
	return c.get()
}
