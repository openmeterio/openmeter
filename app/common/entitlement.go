package common

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/wire"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/openmeterio/openmeter/app/config"
	creditmetrics "github.com/openmeterio/openmeter/openmeter/credit/metrics"
	"github.com/openmeterio/openmeter/openmeter/customer"
	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	meteredentitlement "github.com/openmeterio/openmeter/openmeter/entitlement/metered"
	entitlementvalidator "github.com/openmeterio/openmeter/openmeter/entitlement/validators/customer"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/registry"
	registrybuilder "github.com/openmeterio/openmeter/openmeter/registry/builder"
	"github.com/openmeterio/openmeter/openmeter/rte/shadow"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	cacheadapter "github.com/openmeterio/openmeter/openmeter/streaming/cache/adapter"
	cacheservice "github.com/openmeterio/openmeter/openmeter/streaming/cache/service"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/framework/lockr"
)

var Entitlement = wire.NewSet(NewEntitlementRegistryWithRTEReplay)

func NewEntitlementRegistry(
	ctx context.Context,
	logger *slog.Logger,
	db *entdb.Client,
	tracer trace.Tracer,
	entitlementConfig config.EntitlementsConfiguration,
	streamingConnector streaming.Connector,
	meterService meter.Service,
	eventPublisher eventbus.Publisher,
	locker *lockr.Locker,
	customerService customer.Service,
	metricMeter metric.Meter,
) (*registry.Entitlement, func(), error) {
	return NewEntitlementRegistryWithRTEReplay(ctx, logger, db, tracer, entitlementConfig, streamingConnector, meterService, eventPublisher, locker, customerService, metricMeter, nil)
}

// NewEntitlementRegistryWithRTEReplay records sampled metered reads and recalculations for the RTE worker to replay.
func NewEntitlementRegistryWithRTEReplay(
	ctx context.Context,
	logger *slog.Logger,
	db *entdb.Client,
	tracer trace.Tracer,
	entitlementConfig config.EntitlementsConfiguration,
	streamingConnector streaming.Connector,
	meterService meter.Service,
	eventPublisher eventbus.Publisher,
	locker *lockr.Locker,
	customerService customer.Service,
	metricMeter metric.Meter,
	recorder *shadow.Recorder,
) (*registry.Entitlement, func(), error) {
	snapshotMetrics, err := creditmetrics.NewSnapshots(metricMeter)
	if err != nil {
		return nil, nil, fmt.Errorf("initialize entitlement snapshot metrics: %w", err)
	}

	opts := registrybuilder.EntitlementOptions{
		SnapshotMetrics:           snapshotMetrics,
		DatabaseClient:            db,
		StreamingConnector:        streamingConnector,
		MeterService:              meterService,
		CustomerService:           customerService,
		Logger:                    logger,
		Publisher:                 eventPublisher,
		EntitlementsConfiguration: entitlementConfig,
		Tracer:                    tracer,
		Locker:                    locker,
	}
	var usageCache *cacheservice.Service
	if entitlementConfig.UsageCache.Enabled {
		adapter, err := cacheadapter.New(cacheadapter.Config{Client: db, Logger: logger})
		if err != nil {
			return nil, nil, fmt.Errorf("initialize entitlement usage cache adapter: %w", err)
		}

		usageCache, err = cacheservice.New(ctx, cacheservice.Config{
			Adapter:            adapter,
			Querier:            streamingConnector,
			Logger:             logger,
			Meter:              metricMeter,
			MinRefreshInterval: entitlementConfig.UsageCache.MinRefreshInterval,
			MaxRefreshInterval: entitlementConfig.UsageCache.MaxRefreshInterval,
			MinimumCachePeriod: entitlementConfig.UsageCache.MinimumCachePeriod,
			VisibilityDelay:    entitlementConfig.UsageCache.VisibilityDelay,
			RefreshTimeout:     entitlementConfig.UsageCache.RefreshTimeout,
			RefreshWorkers:     entitlementConfig.UsageCache.RefreshWorkers,
			RefreshQueueSize:   entitlementConfig.UsageCache.RefreshQueueSize,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("initialize entitlement usage cache: %w", err)
		}

		opts.UsageCache = usageCache
	}

	if recorder != nil {
		opts.WrapMeteredConnector = func(connector meteredentitlement.Connector) meteredentitlement.Connector {
			return shadow.ObserveMeteredValues(connector, recorder)
		}
	}

	entRegistry := registrybuilder.GetEntitlementRegistry(opts)

	// Create and register the entitlement validator
	validator, err := entitlementvalidator.NewValidator(entRegistry.EntitlementRepo)
	if err != nil {
		usageCache.Close()
		return nil, nil, fmt.Errorf("failed to create entitlement validator: %w", err)
	}

	customerService.RegisterRequestValidator(validator)

	return entRegistry, usageCache.Close, nil
}
