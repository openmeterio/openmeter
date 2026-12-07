package balanceworker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/errgroup"

	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/entitlement"
	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/events"
	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/scheduler"
	meteredentitlement "github.com/openmeterio/openmeter/openmeter/entitlement/metered"
	"github.com/openmeterio/openmeter/openmeter/entitlement/snapshot"
	"github.com/openmeterio/openmeter/openmeter/event/metadata"
	"github.com/openmeterio/openmeter/openmeter/notification"
	"github.com/openmeterio/openmeter/openmeter/registry"
	ingestevents "github.com/openmeterio/openmeter/openmeter/sink/flushhandler/ingestnotification/events"
	"github.com/openmeterio/openmeter/openmeter/subject"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/openmeter/watermill/grouphandler"
	"github.com/openmeterio/openmeter/openmeter/watermill/router"
	pkgmodels "github.com/openmeterio/openmeter/pkg/models"
)

const (
	defaultHighWatermarkCacheSize = 100_000
)

type BatchedIngestEventHandler = func(ctx context.Context, event ingestevents.EventBatchedIngest) error

type WorkerOptions struct {
	SystemEventsTopic        string
	IngestEventsTopic        string
	BalanceWorkerEventsTopic string

	Router   router.Options
	EventBus eventbus.Publisher

	Entitlement *registry.Entitlement
	Repo        BalanceWorkerRepository

	// External connectors
	NotificationService notification.Service
	Subject             subject.Service
	Customer            customer.Service

	MetricMeter metric.Meter

	Logger *slog.Logger

	PeriodicRecalculationScheduler *scheduler.PeriodicRecalculationScheduler
	HighWatermarkCacheSize         int
}

func (o *WorkerOptions) Validate() error {
	var errs []error
	if o.PeriodicRecalculationScheduler == nil {
		errs = append(errs, errors.New("periodic recalculation scheduler is required"))
	}

	if o.Entitlement == nil {
		errs = append(errs, errors.New("entitlement is required"))
	}

	if o.Repo == nil {
		errs = append(errs, errors.New("repo is required"))
	}

	if o.EventBus == nil {
		errs = append(errs, errors.New("event bus is required"))
	}

	if o.Logger == nil {
		errs = append(errs, errors.New("logger is required"))
	}

	if o.SystemEventsTopic == "" {
		errs = append(errs, errors.New("system events topic is required"))
	}

	if o.IngestEventsTopic == "" {
		errs = append(errs, errors.New("ingest events topic is required"))
	}

	if o.BalanceWorkerEventsTopic == "" {
		errs = append(errs, errors.New("balance worker events topic is required"))
	}

	if o.MetricMeter == nil {
		errs = append(errs, errors.New("metric meter is required"))
	}

	if o.NotificationService == nil {
		errs = append(errs, errors.New("notification service is required"))
	}

	if o.Customer == nil {
		errs = append(errs, errors.New("customer service is required"))
	}

	if o.Subject == nil {
		errs = append(errs, errors.New("subject service is required"))
	}

	if o.HighWatermarkCacheSize <= 0 {
		errs = append(errs, errors.New("high watermark cache size must be positive"))
	}

	return pkgmodels.NewNillableGenericValidationError(errors.Join(errs...))
}

type Worker struct {
	opts   WorkerOptions
	router *message.Router

	filters      *EntitlementFilters
	calculations calculationLocks
	closing      chan struct{}
	closeOnce    sync.Once

	metricRecalculationTime metric.Int64Histogram

	// Handlers
	nonPublishingHandler *grouphandler.NoPublishingHandler
}

func (w *Worker) initMetrics() error {
	var err error

	w.metricRecalculationTime, err = w.opts.MetricMeter.Int64Histogram(
		metricNameRecalculationTime,
		metric.WithDescription("Entitlement recalculation time"),
	)
	if err != nil {
		return fmt.Errorf("failed to create recalculation time histogram: %w", err)
	}

	return nil
}

func New(opts WorkerOptions) (*Worker, error) {
	if err := opts.Validate(); err != nil {
		return nil, fmt.Errorf("failed to validate worker options: %w", err)
	}

	filters, err := NewEntitlementFilters(EntitlementFiltersConfig{
		NotificationService:    opts.NotificationService,
		MetricMeter:            opts.MetricMeter,
		HighWatermarkCacheSize: opts.HighWatermarkCacheSize,
		Logger:                 opts.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create entitlement filters: %w", err)
	}

	worker := &Worker{
		opts:    opts,
		filters: filters,
		closing: make(chan struct{}),
	}

	if err := worker.initMetrics(); err != nil {
		return nil, fmt.Errorf("failed to init metrics: %w", err)
	}

	r, err := router.NewDefaultRouter(opts.Router)
	if err != nil {
		return nil, err
	}

	worker.router = r

	eventHandler, err := worker.eventHandler(opts.Router.MetricMeter)
	if err != nil {
		return nil, err
	}

	r.AddConsumerHandler(
		"balance_worker_system_events",
		opts.SystemEventsTopic,
		opts.Router.Subscriber,
		eventHandler,
	)

	r.AddConsumerHandler(
		"balance_worker_ingest_events",
		opts.IngestEventsTopic,
		opts.Router.Subscriber,
		eventHandler,
	)

	r.AddConsumerHandler(
		"balance_worker_balance_worker_events",
		opts.BalanceWorkerEventsTopic,
		opts.Router.Subscriber,
		eventHandler,
	)

	return worker, nil
}

// AddHandler adds an additional handler to the list of batched ingest event handlers.
// Handlers are called in the order they are added and run after the riginal balance worker handler.
// In the case of any handler returning an error, the event will be retried so it is important that all handlers are idempotent.
func (w *Worker) AddHandler(handler grouphandler.GroupEventHandler) {
	w.nonPublishingHandler.AddHandler(handler)
}

func (w *Worker) eventHandler(metricMeter metric.Meter) (message.NoPublishHandlerFunc, error) {
	publishingHandler, err := grouphandler.NewNoPublishingHandler(
		w.opts.EventBus.Marshaler(),
		metricMeter,

		// Entitlement created event v2
		grouphandler.NewGroupEventHandler(func(ctx context.Context, event *entitlement.EntitlementCreatedEventV2) error {
			return w.opts.EventBus.Publish(ctx, events.RecalculateEvent{
				Entitlement: pkgmodels.NamespacedID{Namespace: event.Namespace.ID, ID: event.Entitlement.ID},

				OriginalEventSource: metadata.ComposeResourcePath(event.Namespace.ID, metadata.EntityEntitlement, event.Entitlement.ID),
				AsOf:                event.Entitlement.ManagedModel.CreatedAt,
				SourceOperation:     events.OperationTypeEntitlementCreated,
			})
		}),

		// Grant changes and entitlement deletion arrive through the transactional outbox.
		// Use receipt time for their watermark cutoff: resource timestamps can predate
		// commit, so a newer balance read may still have missed the mutation.
		// Entitlement deleted event v2
		grouphandler.NewGroupEventHandler(func(ctx context.Context, event *entitlement.EntitlementDeletedEventV2) error {
			return w.opts.EventBus.Publish(ctx, events.RecalculateEvent{
				Entitlement: pkgmodels.NamespacedID{Namespace: event.Namespace.ID, ID: event.Entitlement.ID},

				OriginalEventSource: metadata.ComposeResourcePath(event.Namespace.ID, metadata.EntityEntitlement, event.Entitlement.ID),
				AsOf:                time.Now(),
				SourceOperation:     events.OperationTypeEntitlementDeleted,
			})
		}),

		// Grant created event
		grouphandler.NewGroupEventHandler(func(ctx context.Context, event *grant.CreatedEvent) error {
			return w.opts.EventBus.Publish(ctx, events.RecalculateEvent{
				Entitlement: pkgmodels.NamespacedID{Namespace: event.Namespace.ID, ID: event.OwnerID},

				OriginalEventSource: metadata.ComposeResourcePath(event.Namespace.ID, metadata.EntityEntitlement, event.OwnerID, metadata.EntityGrant, event.ID),
				AsOf:                time.Now(),
				SourceOperation:     events.OperationTypeGrantCreated,
			})
		}),

		// Grant created event v2
		grouphandler.NewGroupEventHandler(func(ctx context.Context, event *grant.CreatedEventV2) error {
			return w.opts.EventBus.Publish(ctx, events.RecalculateEvent{
				Entitlement: pkgmodels.NamespacedID{Namespace: event.Namespace.ID, ID: event.Grant.OwnerID},

				OriginalEventSource: metadata.ComposeResourcePath(event.Namespace.ID, metadata.EntityEntitlement, event.Grant.OwnerID, metadata.EntityGrant, event.Grant.ID),
				AsOf:                time.Now(),
				SourceOperation:     events.OperationTypeGrantCreated,
			})
		}),

		// Grant voided event
		grouphandler.NewGroupEventHandler(func(ctx context.Context, event *grant.VoidedEvent) error {
			return w.opts.EventBus.Publish(ctx, events.RecalculateEvent{
				Entitlement: pkgmodels.NamespacedID{Namespace: event.Namespace.ID, ID: event.OwnerID},

				OriginalEventSource: metadata.ComposeResourcePath(event.Namespace.ID, metadata.EntityEntitlement, event.OwnerID, metadata.EntityGrant, event.ID),
				AsOf:                time.Now(),
				SourceOperation:     events.OperationTypeGrantVoided,
			})
		}),

		// Grant voided event v2
		grouphandler.NewGroupEventHandler(func(ctx context.Context, event *grant.VoidedEventV2) error {
			return w.opts.EventBus.Publish(ctx, events.RecalculateEvent{
				Entitlement: pkgmodels.NamespacedID{Namespace: event.Namespace.ID, ID: event.Grant.OwnerID},

				OriginalEventSource: metadata.ComposeResourcePath(event.Namespace.ID, metadata.EntityEntitlement, event.Grant.OwnerID, metadata.EntityGrant, event.Grant.ID),
				AsOf:                time.Now(),
				SourceOperation:     events.OperationTypeGrantVoided,
			})
		}),

		// Metered entitlement reset event
		grouphandler.NewGroupEventHandler(func(ctx context.Context, event *meteredentitlement.EntitlementResetEvent) error {
			return w.opts.EventBus.Publish(ctx, events.RecalculateEvent{
				Entitlement: pkgmodels.NamespacedID{Namespace: event.Namespace.ID, ID: event.EntitlementID},

				OriginalEventSource: metadata.ComposeResourcePath(event.Namespace.ID, metadata.EntityEntitlement, event.EntitlementID),
				AsOf:                event.ResetAt,
				SourceOperation:     events.OperationTypeMeteredEntitlementReset,
			})
		}),

		// Metered entitlement reset event v3
		grouphandler.NewGroupEventHandler(func(ctx context.Context, event *meteredentitlement.EntitlementResetEventV3) error {
			return w.handleEntitlementEvent(
				ctx,
				pkgmodels.NamespacedID{Namespace: event.Namespace.ID, ID: event.EntitlementID},
				WithSnapshotSource(metadata.ComposeResourcePath(event.Namespace.ID, metadata.EntityEntitlement, event.EntitlementID)),
				WithEventAt(event.ResetAt),
				WithSourceOperation(snapshot.ValueOperationReset),
			)
		}),

		// Ingest batched event
		grouphandler.NewGroupEventHandler(func(ctx context.Context, event *ingestevents.EventBatchedIngest) error {
			if event == nil {
				return errors.New("nil batched ingest event")
			}

			return w.handleBatchedIngestEvent(ctx, *event)
		}),

		grouphandler.NewGroupEventHandler(w.enqueueScheduledRecalculation),

		// Balance worker triggered recalculation event
		grouphandler.NewGroupEventHandler(func(ctx context.Context, event *events.RecalculateEvent) error {
			if event == nil {
				return errors.New("nil recalculate event")
			}

			// Let's map the operation type to the target snapshot operation type
			snapshotOperation := snapshot.ValueOperationUpdate
			switch event.SourceOperation {
			case events.OperationTypeMeteredEntitlementReset:
				snapshotOperation = snapshot.ValueOperationReset
			case events.OperationTypeEntitlementDeleted:
				snapshotOperation = snapshot.ValueOperationDelete
			}

			options := []handleOption{
				WithSnapshotSource(event.OriginalEventSource),
				WithEventAt(event.AsOf),
				WithSourceOperation(snapshotOperation),
			}

			if len(event.RawIngestedEvents) > 0 {
				options = append(options, WithRawIngestedEvents(event.RawIngestedEvents))
			}

			return w.handleEntitlementEvent(
				ctx,
				pkgmodels.NamespacedID{Namespace: event.Entitlement.Namespace, ID: event.Entitlement.ID},
				options...,
			)
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create publishing handler: %w", err)
	}

	w.nonPublishingHandler = publishingHandler

	return publishingHandler.Handle, nil
}

func (w *Worker) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	group, runCtx := errgroup.WithContext(ctx)
	group.Go(func() error {
		select {
		case <-w.closing:
			cancel()
		case <-runCtx.Done():
		}

		return nil
	})
	group.Go(func() error {
		defer cancel()
		return w.router.Run(runCtx)
	})
	group.Go(func() error {
		defer cancel()
		return w.opts.PeriodicRecalculationScheduler.Run(runCtx, w.executeScheduledRecalculation)
	})

	return group.Wait()
}

func (w *Worker) Close() error {
	w.closeOnce.Do(func() { close(w.closing) })
	return w.router.Close()
}
