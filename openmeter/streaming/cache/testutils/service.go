// Package testutils runs the cache against PostgreSQL and compares its results with uncached queries.
package testutils

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"

	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	cacheadapter "github.com/openmeterio/openmeter/openmeter/streaming/cache/adapter"
	cacheservice "github.com/openmeterio/openmeter/openmeter/streaming/cache/service"
)

type ServiceConfig struct {
	Client  *entdb.Client
	Querier cache.MeterQuerier
	Logger  *slog.Logger
}

type Service struct {
	*cacheservice.Service
	t       testing.TB
	querier cache.MeterQuerier
}

// NewService enables caching with entitlement defaults. Call Close before
// closing the test database; cleanup also stops workers after failed setup.
func NewService(t testing.TB, config ServiceConfig) *Service {
	t.Helper()
	adapter, err := cacheadapter.New(cacheadapter.Config{Client: config.Client, Logger: config.Logger})
	require.NoError(t, err)
	svc, err := cacheservice.New(t.Context(), cacheservice.Config{
		Adapter:            adapter,
		Querier:            config.Querier,
		Logger:             config.Logger,
		Meter:              noop.NewMeterProvider().Meter("entitlement-cache-test"),
		MinRefreshInterval: 24 * time.Hour,
		MaxRefreshInterval: 72 * time.Hour,
		VisibilityDelay:    5 * time.Minute,
		MinimumCachePeriod: 4 * time.Hour,
		RefreshTimeout:     time.Minute,
		RefreshWorkers:     16,
		RefreshQueueSize:   8192,
	})
	require.NoError(t, err)
	t.Cleanup(svc.Close)

	return &Service{Service: svc, t: t, querier: config.Querier}
}

// QueryMeter compares cached and uncached usage before entitlement unit conversion.
// Empty results and a single zero row both represent zero usage.
func (s *Service) QueryMeter(ctx context.Context, input cache.QueryMeterInput) ([]meter.MeterQueryRow, error) {
	s.t.Helper()
	cached, cachedErr := s.Service.QueryMeter(ctx, input)
	reference, referenceErr := s.querier.QueryMeter(ctx, input.Namespace, input.Meter, input.Params)
	if referenceErr != nil {
		assert.EqualError(s.t, cachedErr, referenceErr.Error())
		return cached, cachedErr
	}

	if !assert.NoError(s.t, cachedErr) {
		return cached, cachedErr
	}

	assert.LessOrEqual(s.t, len(cached), 1)
	assert.LessOrEqual(s.t, len(reference), 1)
	var cachedValue, referenceValue alpacadecimal.Decimal
	for _, row := range cached {
		cachedValue = cachedValue.Add(row.ValueDecimal)
	}

	for _, row := range reference {
		referenceValue = referenceValue.Add(row.ValueDecimal)
	}

	assert.Equal(s.t, referenceValue.InexactFloat64(), cachedValue.InexactFloat64(),
		"cached usage differs from source for %s [%s, %s)", input.Identifier, input.Params.From, input.Params.To)

	return cached, cachedErr
}
