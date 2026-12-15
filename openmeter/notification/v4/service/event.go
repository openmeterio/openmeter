package service

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/openmeter/watermill/marshaler"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/filter"
	tracexv2 "github.com/openmeterio/openmeter/pkg/framework/tracex/v2"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
)

// GetEvent reads persisted state without registry validation or provider calls.
func (s *Service) GetEvent(ctx context.Context, input v4.GetEventInput) (*v4.Event, error) {
	return tracexv2.NewSpan(
		s.tracer,
		"notification.service.get_event",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.event.id", input.ID),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.Event, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid get event input: %w", err)
		}

		return s.adapter.GetEvent(ctx, input)
	})
}

// ListEvents reads persisted state without registry validation or provider calls.
func (s *Service) ListEvents(ctx context.Context, input v4.ListEventsInput) (*v4.ListEventsResult, error) {
	return tracexv2.NewSpan(
		s.tracer,
		"notification.service.list_events",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.ListEventsResult, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid list events input: %w", err)
		}

		if input.Limit == nil {
			input.Limit = new(defaultListLimit)
		}

		return s.adapter.ListEvents(ctx, input)
	})
}

// CreateEvent persists immutable content and its initial destinations atomically.
// Every call creates a new Event; the producer must deduplicate before calling.
func (s *Service) CreateEvent(ctx context.Context, input v4.CreateEventInput) (*v4.Event, error) {
	return tracexv2.NewSpan(
		s.tracer,
		"notification.service.create_event",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.event.type", input.EventType.String()),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.Event, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid create event input: %w", err)
		}

		validator, err := s.eventRegistry.PayloadValidator(input.EventType)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve payload validator [event_type=%s]: %w", input.EventType, err)
		}

		if validator == nil {
			return nil, fmt.Errorf("invalid payload validator [event_type=%s]: missing validator", input.EventType)
		}

		if err := validator(ctx, input.Namespace, bytes.Clone(input.Payload)); err != nil {
			return nil, fmt.Errorf("invalid event payload [event_type=%s]: %w", input.EventType, err)
		}

		if input.RuleSnapshot != nil {
			validator, err := s.eventRegistry.RuleConfigSchemaValidator(input.EventType)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve rule configuration schema validator [event_type=%s]: %w", input.EventType, err)
			}

			if validator == nil {
				return nil, fmt.Errorf("invalid rule configuration schema validator [event_type=%s]: missing validator", input.EventType)
			}

			if err := validator(ctx, input.Namespace, bytes.Clone(input.RuleSnapshot.Configuration)); err != nil {
				return nil, fmt.Errorf("invalid rule snapshot configuration [event_type=%s]: %w", input.EventType, err)
			}
		}

		fn := func(ctx context.Context) (*v4.Event, error) {
			// One unbounded query defines the routing snapshot; service list defaults
			// or paging could omit destinations or mix different committed states.
			channels, err := s.adapter.ListChannels(ctx, v4.ListChannelsInput{
				ListInput: v4.ListInput{
					Namespace: input.Namespace,
				},

				Disabled:  &filter.FilterBoolean{Eq: new(false)},
				Deleted:   &filter.FilterBoolean{Eq: new(false)},
				EventType: &filter.FilterString{Eq: new(input.EventType.String())},
			})
			if err != nil {
				return nil, err
			}

			if channels == nil {
				return nil, fmt.Errorf("invalid channel list: missing result")
			}

			channelIDs := make([]string, 0, len(channels.Items))
			for _, channel := range channels.Items {
				if channel == nil || channel.ManagedFields().ID == "" {
					return nil, fmt.Errorf("invalid channel: missing resource")
				}

				channelIDs = append(channelIDs, channel.ManagedFields().ID)
			}

			event, err := s.adapter.CreateEvent(ctx, input)
			if err != nil {
				return nil, err
			}

			if event == nil {
				return nil, fmt.Errorf("invalid created event: missing result")
			}

			queuedAt := clock.Now().UTC()
			deliveriesToCreate := make([]v4.CreateEventDeliveryStatusInput, 0, len(channelIDs))
			for _, channelID := range channelIDs {
				deliveriesToCreate = append(deliveriesToCreate, v4.CreateEventDeliveryStatusInput{
					Namespace:          event.Namespace,
					EventID:            event.ID,
					ChannelID:          channelID,
					State:              v4.EventDeliveryStatusStatePending,
					DispatchGeneration: 1,
					DispatchQueuedAt:   queuedAt,
				})
			}

			if err := s.adapter.CreateEventDeliveryStatuses(ctx, deliveriesToCreate...); err != nil {
				return nil, err
			}

			trace.SpanFromContext(ctx).SetAttributes(attribute.String("notification.event.id", event.ID))

			deliveries, err := s.adapter.ListEventDeliveryStatuses(ctx, v4.ListEventDeliveryStatusesInput{
				ListInput: v4.ListInput{
					Namespace: event.Namespace,
				},
				EventID: &filter.FilterULID{
					FilterString: filter.FilterString{
						Eq: new(event.ID),
					},
				},
			})
			if err != nil {
				return nil, err
			}

			if deliveries == nil {
				return nil, fmt.Errorf("invalid created delivery statuses: missing result")
			}

			if err := s.invokeLifecycleHooks(ctx, v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindEvent,
				Event: &v4.EventLifecycleEvent{
					Operation: v4.EventLifecycleOperationCreate,
					After: &v4.EventLifecycleState{
						Event:            event,
						DeliveryStatuses: deliveries.Items,
					},
				},
			}); err != nil {
				return nil, err
			}

			notification, err := v4.NewEventCreateEvent(ctx, event)
			if err != nil {
				return nil, err
			}

			if err := s.publishEvent(ctx, notification); err != nil {
				return nil, err
			}

			return event, nil
		}

		return transaction.Run(ctx, s.adapter, fn)
	})
}

// publishEvent discards wakeups when the owning transaction rolls back.
func (s *Service) publishEvent(ctx context.Context, event marshaler.Event) error {
	driver, err := transaction.GetDriverFromContext(ctx)
	if err != nil {
		return fmt.Errorf("failed to get event transaction: %w", err)
	}

	tx, ok := driver.(interface{ AfterCommit(func()) error })
	if !ok {
		return fmt.Errorf("invalid event transaction: after-commit notifications are unsupported")
	}

	if err := event.Validate(); err != nil {
		return fmt.Errorf("invalid event reconciliation event: %w", err)
	}

	// The outer transaction may commit after the child request is canceled.
	if err := tx.AfterCommit(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()

		if err := s.publisher.Publish(ctx, event); err != nil {
			s.logger.ErrorContext(ctx, "failed to publish event reconciliation event", "event_name", event.EventName(), "error", err)
		}
	}); err != nil {
		return fmt.Errorf("failed to register event reconciliation event: %w", err)
	}

	return nil
}

// ResendEvent advances selected terminal deliveries atomically. It preserves the
// original destinations, attempts and provider observation data used for idempotency.
func (s *Service) ResendEvent(ctx context.Context, input v4.ResendEventInput) error {
	return tracexv2.NewSpan(s.tracer, "notification.service.resend_event",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.event.id", input.ID),
		),
	).Do(ctx, func(ctx context.Context) error {
		if err := input.Validate(); err != nil {
			return fmt.Errorf("invalid resend event input: %w", err)
		}

		fn := func(ctx context.Context) error {
			// Serialize resends of one Event before discovering its destinations.
			event, err := s.adapter.GetEventForUpdate(ctx, v4.GetEventForUpdateInput{
				GetEventInput: v4.GetEventInput{
					NamespacedID: input.NamespacedID,
				},
			})
			if err != nil {
				return err
			}

			result, err := s.adapter.ListEventDeliveryStatuses(ctx, v4.ListEventDeliveryStatusesInput{
				ListInput: v4.ListInput{Namespace: input.Namespace},
				EventID:   &filter.FilterULID{FilterString: filter.FilterString{Eq: new(input.ID)}},
			})
			if err != nil {
				return err
			}

			if result == nil {
				return fmt.Errorf("invalid delivery status list: missing result")
			}

			byChannel := make(map[string]v4.EventDeliveryStatus, len(result.Items))
			channelIDs := make([]string, 0, len(result.Items))
			for _, status := range result.Items {
				byChannel[status.ChannelID] = status
				channelIDs = append(channelIDs, status.ChannelID)
			}

			if input.ChannelIDs != nil {
				channelIDs = slices.Clone(*input.ChannelIDs)
			}

			if len(channelIDs) == 0 {
				return models.NewGenericConflictError(fmt.Errorf("failed to resend event: no existing destinations [namespace=%s event.id=%s]", input.Namespace, input.ID))
			}

			selected := make([]v4.EventDeliveryStatus, 0, len(channelIDs))
			for _, channelID := range channelIDs {
				status, ok := byChannel[channelID]
				if !ok {
					return models.NewGenericNotFoundError(fmt.Errorf("event delivery status not found [namespace=%s event.id=%s channel.id=%s]", input.Namespace, input.ID, channelID))
				}

				selected = append(selected, status)
			}

			// Take row locks in Event, Channel ID, then delivery-status ID order.
			// Different Events may share Channels, so request order must not affect locking.
			slices.Sort(channelIDs)
			for _, channelID := range channelIDs {
				channel, err := s.adapter.GetChannelForUpdate(ctx, v4.GetChannelForUpdateInput{
					GetChannelInput: v4.GetChannelInput{
						NamespacedID: models.NamespacedID{
							Namespace: input.Namespace,
							ID:        channelID,
						},
					},
				})
				if err != nil {
					return err
				}

				if channel == nil || channel.ManagedFields().ID == "" {
					return fmt.Errorf("invalid channel: missing resource")
				}

				if channel.AsMeta().Disabled || channel.ManagedFields().DeletedAt != nil {
					return models.NewGenericConflictError(fmt.Errorf("failed to resend event: channel is disabled or deleted [namespace=%s channel.id=%s]", input.Namespace, channelID))
				}
			}

			slices.SortFunc(selected, func(a, b v4.EventDeliveryStatus) int {
				return cmp.Compare(a.ID, b.ID)
			})

			var conflicts []error

			statuses := make([]v4.EventDeliveryStatus, 0, len(channelIDs))
			for _, destination := range selected {
				channelID := destination.ChannelID
				status, err := s.adapter.GetEventDeliveryStatusForUpdate(ctx, v4.GetEventDeliveryStatusForUpdateInput{
					GetEventDeliveryStatusInput: v4.GetEventDeliveryStatusInput{
						Namespace: input.Namespace,
						EventID:   input.ID,
						ChannelID: channelID,
					},
				})
				if err != nil {
					return err
				}

				if status == nil || status.ID != destination.ID {
					return fmt.Errorf("invalid stored delivery status: identity changed [namespace=%s event.id=%s channel.id=%s]", input.Namespace, input.ID, channelID)
				}

				switch status.State {
				case v4.EventDeliveryStatusStateSuccess, v4.EventDeliveryStatusStateFailed:
				default:
					conflicts = append(conflicts, fmt.Errorf("failed to resend event: delivery is not terminal [namespace=%s channel.id=%s delivery_status.id=%s state=%s]", input.Namespace, channelID, status.ID, status.State))
				}

				// Resend must fit the shared PostgreSQL integer column without wrapping.
				if status.DispatchGeneration < 1 || status.DispatchGeneration >= math.MaxInt32 {
					conflicts = append(conflicts, fmt.Errorf("failed to resend event: dispatch generation cannot advance [namespace=%s channel.id=%s delivery_status.id=%s]", input.Namespace, channelID, status.ID))
				}

				statuses = append(statuses, *status)
			}

			if err := errors.Join(conflicts...); err != nil {
				return models.NewGenericConflictError(err)
			}

			afterStatuses := make([]v4.EventDeliveryStatus, 0, len(statuses))
			queuedAt := clock.Now().UTC()

			// Validate the whole selection before the first write. A later persistence
			// error still rolls back every update through the service-owned transaction.
			for _, status := range statuses {
				generation := status.DispatchGeneration + 1
				updated, err := s.adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
					NamespacedID:       status.NamespacedID,
					State:              new(v4.EventDeliveryStatusStateResending),
					Reason:             new(""),
					DispatchGeneration: new(generation),
					DispatchQueuedAt:   new(queuedAt),
					ClearNextAttempt:   true,
				})
				if err != nil {
					return err
				}

				if updated == nil || updated.DispatchGeneration != generation || updated.State != v4.EventDeliveryStatusStateResending {
					return fmt.Errorf("invalid updated delivery status: unexpected state or generation [namespace=%s delivery_status.id=%s]", input.Namespace, status.ID)
				}

				afterStatuses = append(afterStatuses, *updated)
			}

			if err := s.invokeLifecycleHooks(ctx, v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindEvent,
				Event: &v4.EventLifecycleEvent{
					Operation: v4.EventLifecycleOperationResend,
					Before: &v4.EventLifecycleState{
						Event:            event,
						DeliveryStatuses: statuses,
					},
					After: &v4.EventLifecycleState{
						Event:            event,
						DeliveryStatuses: afterStatuses,
					},
				},
			}); err != nil {
				return err
			}

			notification, err := v4.NewEventResendEvent(ctx, event, channelIDs)
			if err != nil {
				return err
			}

			return s.publishEvent(ctx, notification)
		}

		return transaction.RunWithNoValue(ctx, s.adapter, fn)
	})
}
