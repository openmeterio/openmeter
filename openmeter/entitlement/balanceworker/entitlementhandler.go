package balanceworker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/samber/lo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/openmeterio/openmeter/openmeter/entitlement"
	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/filters"
	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/scheduler"
	entitlementdriver "github.com/openmeterio/openmeter/openmeter/entitlement/driver"
	entitlementmetrics "github.com/openmeterio/openmeter/openmeter/entitlement/metrics"
	"github.com/openmeterio/openmeter/openmeter/entitlement/snapshot"
	"github.com/openmeterio/openmeter/openmeter/event/metadata"
	"github.com/openmeterio/openmeter/openmeter/ingest/kafkaingest/serializer"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/watermill/marshaler"
	"github.com/openmeterio/openmeter/openmeter/watermill/router"
	"github.com/openmeterio/openmeter/pkg/convert"
	pkgmodels "github.com/openmeterio/openmeter/pkg/models"
)

const (
	EventSourceLive                  EventSource = "live"
	EventSourcePeriodicRecalculation EventSource = "periodic_recalculation"
)

// EventSource identifies what triggered the calculation, independently of the
// resource path used as the published snapshot's CloudEvents source.
type EventSource string

func (s EventSource) Validate() error {
	switch s {
	case EventSourceLive, EventSourcePeriodicRecalculation:
		return nil
	default:
		return pkgmodels.NewGenericValidationError(fmt.Errorf("invalid event source: %s", s))
	}
}

type handleEntitlementEventOptions struct {
	source EventSource
	// snapshotSource preserves the upstream resource path in the published snapshot's CloudEvents source.
	snapshotSource string

	// eventAt is the upstream live event time. Periodic runs use their execution time.
	eventAt time.Time

	// SourceOperation is the operation that caused the entitlement change (if empty update is assumed)
	sourceOperation *snapshot.ValueOperationType

	rawIngestedEvents []serializer.CloudEventsKafkaPayload
}

func (o *handleEntitlementEventOptions) Validate() error {
	var errs []error
	if o.source == EventSourceLive && o.eventAt.IsZero() {
		errs = append(errs, errors.New("eventAt is required"))
	}

	if err := o.source.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("source: %w", err))
	}

	return pkgmodels.NewNillableGenericValidationError(errors.Join(errs...))
}

type handleOption func(*handleEntitlementEventOptions)

func WithSnapshotSource(source string) handleOption {
	return func(o *handleEntitlementEventOptions) {
		o.snapshotSource = source
	}
}

func WithEventAt(eventAt time.Time) handleOption {
	return func(o *handleEntitlementEventOptions) {
		o.eventAt = eventAt
	}
}

func WithSourceOperation(sourceOperation snapshot.ValueOperationType) handleOption {
	return func(o *handleEntitlementEventOptions) {
		o.sourceOperation = &sourceOperation
	}
}

func WithRawIngestedEvents(rawIngestedEvents []serializer.CloudEventsKafkaPayload) handleOption {
	return func(o *handleEntitlementEventOptions) {
		o.rawIngestedEvents = rawIngestedEvents
	}
}

// WithSource distinguishes disposable periodic recalculations from live events.
func WithSource(source EventSource) handleOption {
	return func(o *handleEntitlementEventOptions) { o.source = source }
}

func getOptions(opts ...handleOption) handleEntitlementEventOptions {
	options := handleEntitlementEventOptions{source: EventSourceLive}

	for _, opt := range opts {
		opt(&options)
	}

	return options
}

// BalanceWorker simply calculates the entitlement value when a relevant lifecycle change occurs (e.g. granting, voiding, entitlement creation, etc...), thus we can have a unified handler for multiple event types.
// The handler usually fetches the live state of dependent resources which helps with migration across event versions.
func (w *Worker) handleEntitlementEvent(ctx context.Context, entitlementID pkgmodels.NamespacedID, options ...handleOption) (resultErr error) {
	opts := getOptions(options...)
	if err := opts.Validate(); err != nil {
		return fmt.Errorf("handling entitlement event: %w", err)
	}

	lease, err := w.calculations.acquire(ctx, calculationLockInput{
		Entitlement: entitlementID,
		Operation:   lo.FromPtrOr(opts.sourceOperation, snapshot.ValueOperationUpdate),
		Source:      opts.source,
	})
	switch {
	case err == scheduler.ErrRecalculationPreempted:
		return scheduler.ErrRecalculationPreempted
	case err != nil:
		return fmt.Errorf("wait for entitlement calculation: %w", err)
	}

	if lease == nil {
		w.opts.PeriodicRecalculationScheduler.RecordBusySkip(ctx)
		return nil
	}

	defer lease.release()
	ctx = lease.ctx
	defer func() {
		// Only cooperative cancellation is preemption. A query or publication
		// failure racing with live work must still be reported as a failure.
		if errors.Is(resultErr, context.Canceled) && errors.Is(context.Cause(ctx), scheduler.ErrRecalculationPreempted) {
			resultErr = scheduler.ErrRecalculationPreempted
		}
	}()

	// Capture time after waiting so serialized calculations cannot move the watermark backwards.
	calculatedAt := time.Now()
	filterEventAt := opts.eventAt
	if opts.source == EventSourcePeriodicRecalculation {
		// An overdue run checks the balance now. Earlier calculations must not
		// suppress it just because they completed after its scheduled due time.
		filterEventAt = calculatedAt
	}

	inScope, err := w.filters.IsNamespaceInScope(ctx, entitlementID.Namespace)
	if err != nil {
		return fmt.Errorf("failed to check if entitlement is in scope: %w", err)
	}

	if !inScope {
		return nil
	}

	entitlements, err := w.opts.Entitlement.Entitlement.ListEntitlements(ctx, entitlement.ListEntitlementsParams{
		Namespaces:     []string{entitlementID.Namespace},
		IDs:            []string{entitlementID.ID},
		IncludeDeleted: true,
	})
	if err != nil {
		return fmt.Errorf("failed to get entitlement: %w", err)
	}

	if len(entitlements.Items) == 0 {
		// Given that rolled back transactions also fire events, we can expect that sometimes the entitlement is not found
		// we still need to retry, as if the originating transaction is running for a while, the entitlement might
		// appear after the transaction is committed.
		return router.NewWarningLogSeverityError(fmt.Errorf("entitlement not found: %s", entitlementID.ID))
	}

	if len(entitlements.Items) > 1 {
		return fmt.Errorf("multiple entitlements found: %s", entitlementID.ID)
	}

	entitlementEntity := entitlements.Items[0]

	inScope, err = w.filters.IsEntitlementInScope(ctx, filters.EntitlementFilterRequest{
		Entitlement: entitlementEntity,
		EventAt:     filterEventAt,
		Operation:   lo.FromPtrOr(opts.sourceOperation, snapshot.ValueOperationUpdate),
	})
	if err != nil {
		return fmt.Errorf("failed to check if entitlement is in scope: %w", err)
	}

	if !inScope {
		return nil
	}

	if entitlementEntity.ActiveFrom != nil && entitlementEntity.ActiveFrom.After(calculatedAt) {
		// This request will not calculate a balance. A periodic seed waiting
		// for activation must not skip behind it as an ongoing calculation.
		return nil
	}

	lease.markCalculating()

	return w.processEntitlementEntity(ctx, &entitlementEntity, calculatedAt, options...)
}

func (w *Worker) processEntitlementEntity(ctx context.Context, entitlementEntity *entitlement.Entitlement, calculatedAt time.Time, options ...handleOption) error {
	if entitlementEntity == nil {
		return fmt.Errorf("entitlement entity is nil")
	}

	opts := getOptions(options...)

	if entitlementEntity.DeletedAt != nil ||
		(entitlementEntity.ActiveTo != nil && entitlementEntity.ActiveTo.Before(calculatedAt)) {
		// entitlement got deleted while processing changes => let's create a delete event so that we are not working
		snap, err := w.createDeletedSnapshotEvent(ctx, entitlementEntity, calculatedAt)
		if err != nil {
			return fmt.Errorf("failed to create entitlement delete snapshot event: %w", err)
		}

		return w.publishSnapshot(ctx, snap, &filters.RecordLastCalculationRequest{
			Entitlement:  *entitlementEntity,
			CalculatedAt: calculatedAt,
			IsDeleted:    true,
		})
	}

	// Reset events are always recalculated asOf the time of reset, so that we have a snapshot of initial grants
	// and overages.
	if lo.FromPtr(opts.sourceOperation) == snapshot.ValueOperationReset {
		if entitlementEntity.CurrentUsagePeriod == nil {
			return fmt.Errorf("entitlement has no current usage period, cannot create snapshot event")
		}

		snap, err := w.createSnapshotEvent(ctx, entitlementEntity, entitlementEntity.CurrentUsagePeriod.From, opts)
		if err != nil {
			return fmt.Errorf("failed to create entitlement update snapshot event: %w", err)
		}

		return w.publishSnapshot(ctx, snap, nil)
	}

	metricsCtx := entitlementmetrics.WithMetricsContext(ctx, entitlementmetrics.MetricsContext{
		Operation: entitlement.CurrentValueOperationCalculate,
	})
	snap, err := w.createSnapshotEvent(metricsCtx, entitlementEntity, calculatedAt, opts)
	if err != nil {
		return fmt.Errorf("failed to create entitlement update snapshot event: %w", err)
	}

	return w.publishSnapshot(ctx, snap, &filters.RecordLastCalculationRequest{
		Entitlement:  *entitlementEntity,
		CalculatedAt: calculatedAt,
	})
}

// Keep publication and watermark recording inside the entitlement calculation lock.
// A failed publish must remain retryable; marking it complete would suppress its retry.
func (w *Worker) publishSnapshot(ctx context.Context, event marshaler.Event, calculation *filters.RecordLastCalculationRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := w.opts.EventBus.Publish(ctx, event); err != nil {
		return fmt.Errorf("publish entitlement snapshot: %w", err)
	}

	if calculation != nil {
		if err := w.filters.RecordLastCalculation(ctx, *calculation); err != nil {
			// Publication succeeded. A missing watermark only causes redundant work.
			w.opts.Logger.WarnContext(ctx, "failed to record last entitlement calculation", "error", err, "entitlement", calculation.Entitlement.ID)
		}
	}

	return nil
}

type snapshotToEventInput struct {
	Entitlement       *entitlement.Entitlement
	Feature           *feature.Feature
	Value             *snapshot.EntitlementValue
	CalculatedAt      time.Time
	Source            string
	OverrideOperation *snapshot.ValueOperationType
}

func (i *snapshotToEventInput) Validate() error {
	var errs []error

	if i.Value == nil {
		errs = append(errs, fmt.Errorf("entitlement value is required"))
	}

	if i.Entitlement == nil {
		errs = append(errs, fmt.Errorf("entitlement is required"))
	}

	if i.Feature == nil {
		errs = append(errs, fmt.Errorf("feature is required"))
	}

	if i.CalculatedAt.IsZero() {
		errs = append(errs, fmt.Errorf("calculatedAt is required"))
	}

	if i.Source == "" {
		errs = append(errs, fmt.Errorf("source is required"))
	}

	if i.OverrideOperation != nil {
		if err := i.OverrideOperation.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("overrideOperation is invalid: %w", err))
		}
	}

	return errors.Join(errs...)
}

func (w *Worker) snapshotToEvent(ctx context.Context, in snapshotToEventInput) (marshaler.Event, error) {
	if err := in.Validate(); err != nil {
		return nil, fmt.Errorf("invalid input: %w", err)
	}

	cust, subj, err := resolveCustomerAndSubject(ctx, w.opts.Customer, w.opts.Subject, in.Entitlement.Namespace, in.Entitlement.CustomerID)
	if err != nil {
		return nil, fmt.Errorf("failed to get customer and subject: %w", err)
	}

	snap := snapshot.NewSnapshotEvent(
		*in.Entitlement,
		subj, // may be nil for customers without usage attribution
		cust,
		*in.Feature,
		lo.FromPtrOr(in.OverrideOperation, snapshot.ValueOperationUpdate),
		&in.CalculatedAt,
		in.Value,
		in.Entitlement.CurrentUsagePeriod,
	)

	return marshaler.WithSource(
		in.Source,
		snap,
	), nil
}

func (w *Worker) createSnapshotEvent(ctx context.Context, entitlementEntity *entitlement.Entitlement, calculatedAt time.Time, opts handleEntitlementEventOptions) (marshaler.Event, error) {
	feat, err := w.opts.Entitlement.Feature.GetFeature(ctx, entitlementEntity.Namespace, entitlementEntity.FeatureID, feature.IncludeArchivedFeatureTrue)
	if err != nil {
		return nil, fmt.Errorf("failed to get feature: %w", err)
	}

	calculationStart := time.Now()

	value, err := w.opts.Entitlement.Entitlement.GetEntitlementValue(ctx, entitlementEntity.Namespace, entitlementEntity.CustomerID, entitlementEntity.ID, calculatedAt)
	if err != nil {
		return nil, fmt.Errorf("failed to get entitlement value: %w", err)
	}

	if value == nil {
		return nil, fmt.Errorf("unexpected nil: entitlement value")
	}

	w.metricRecalculationTime.Record(ctx, time.Since(calculationStart).Milliseconds(), metric.WithAttributes(
		attribute.String(metricAttributeKeyEntitltementType, string(entitlementEntity.EntitlementType)),
		attribute.String(metricAttributeKeySource, string(opts.source)),
	))

	mappedValues, err := entitlementdriver.MapEntitlementValueToAPI(value)
	if err != nil {
		return nil, fmt.Errorf("failed to map entitlement value: %w", err)
	}

	return w.snapshotToEvent(ctx, snapshotToEventInput{
		Entitlement:       entitlementEntity,
		Feature:           feat,
		Value:             convert.ToPointer(snapshot.EntitlementValue(mappedValues)),
		CalculatedAt:      calculatedAt,
		Source:            opts.snapshotSource,
		OverrideOperation: opts.sourceOperation,
	})
}

func (w *Worker) createDeletedSnapshotEvent(ctx context.Context, entitlementEntity *entitlement.Entitlement, calculationTime time.Time) (marshaler.Event, error) {
	namespace := entitlementEntity.Namespace

	feature, err := w.opts.Entitlement.Feature.GetFeature(ctx, namespace, entitlementEntity.FeatureID, feature.IncludeArchivedFeatureTrue)
	if err != nil {
		return nil, fmt.Errorf("failed to get feature: %w", err)
	}

	cust, subj, err := resolveCustomerAndSubject(ctx, w.opts.Customer, w.opts.Subject, namespace, entitlementEntity.CustomerID)
	if err != nil {
		return nil, fmt.Errorf("failed to get customer and subject: %w", err)
	}

	// Build snapshot payload via constructor (namespace derived from entitlement)
	snap := snapshot.NewSnapshotEvent(
		*entitlementEntity,
		subj, // may be nil for customers without usage attribution
		cust,
		*feature,
		snapshot.ValueOperationDelete,
		convert.ToPointer(calculationTime),
		nil,
		entitlementEntity.CurrentUsagePeriod,
	)
	event := marshaler.WithSource(
		metadata.ComposeResourcePath(namespace, metadata.EntityEntitlement, entitlementEntity.ID),
		snap,
	)

	return event, nil
}
