package balanceworker

import (
	"context"
	"errors"
	"fmt"
	"time"

	watermillkafka "github.com/ThreeDotsLabs/watermill-kafka/v3/pkg/kafka"
	"github.com/ThreeDotsLabs/watermill/message"
	"go.opentelemetry.io/otel/attribute"

	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/events"
	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/scheduler"
)

func (w *Worker) enqueueScheduledRecalculation(ctx context.Context, event *events.ScheduleRecalculationEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if event == nil {
		return errors.New("nil schedule recalculation event")
	}

	topic := message.SubscribeTopicFromCtx(ctx)
	partition, ok := watermillkafka.MessagePartitionFromCtx(ctx)
	if !ok || topic != w.opts.BalanceWorkerEventsTopic {
		return errors.New("scheduled recalculation requires balance-worker Kafka partition metadata")
	}

	// Enqueue before returning from this Kafka handler so the schedule is saved
	// before the message is acknowledged. Enqueue checks the claim ID again in
	// case the partition was reassigned.
	claim, err := w.opts.PeriodicRecalculationScheduler.GetOwnedPartitionClaim(topic, partition)
	if err != nil {
		return fmt.Errorf("resolve scheduled recalculation claim: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if err := w.opts.PeriodicRecalculationScheduler.Enqueue(scheduler.EnqueueInput{Claim: claim, Event: *event}); err != nil {
		return err
	}

	return nil
}

func (w *Worker) executeScheduledRecalculation(ctx context.Context, event events.ScheduleRecalculationEvent) error {
	ctx, span := w.opts.Router.Tracer.Start(ctx, "balance_worker.scheduled_recalculation")
	defer span.End()
	span.SetAttributes(
		attribute.String("namespace", event.Entitlement.Namespace),
		attribute.String("entitlement.id", event.Entitlement.ID),
		attribute.String("recalculate_at", event.RecalculateAt.Format(time.RFC3339Nano)),
	)

	// Calculate the balance now, not at the scheduled time. Use the scheduled
	// time for filtering: a live calculation completed after it can make this
	// periodic recalculation unnecessary.
	err := w.handleEntitlementEvent(ctx, event.Entitlement,
		WithSnapshotSource(event.EventMetadata().Source), WithEventAt(event.RecalculateAt), WithSource(EventSourcePeriodicRecalculation))
	switch {
	case errors.Is(err, scheduler.ErrRecalculationPreempted):
		span.SetAttributes(attribute.Bool("preempted", true))
	case err != nil:
		span.RecordError(err)
	}

	return err
}
