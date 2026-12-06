package service

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/openmeter/watermill/marshaler"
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
		trace.WithAttributes(attribute.String("namespace", input.Namespace)),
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
				ListInput: v4.ListInput{Namespace: input.Namespace},
				Disabled:  &filter.FilterBoolean{Eq: new(false)},
				Deleted:   &filter.FilterBoolean{Eq: new(false)},
			})
			if err != nil {
				return nil, err
			}

			if channels == nil {
				return nil, fmt.Errorf("invalid channel list: missing result")
			}

			channelIDs := make([]string, 0, len(channels.Items))
			for _, channel := range channels.Items {
				switch channel := channel.(type) {
				case *v4.WebhookChannel:
					if channel == nil {
						return nil, fmt.Errorf("invalid channel: missing resource")
					}

					if channel.EventTypeFilter.Matches(input.EventType) {
						channelIDs = append(channelIDs, channel.ID)
					}
				default:
					return nil, fmt.Errorf("invalid channel: unsupported type %T", channel)
				}
			}

			event, err := s.adapter.CreateEvent(ctx, input)
			if err != nil {
				return nil, err
			}

			if event == nil {
				return nil, fmt.Errorf("invalid created event: missing result")
			}

			if err := s.adapter.CreateEventDeliveryStatuses(ctx, v4.CreateEventDeliveryStatusesInput{
				Namespace: event.Namespace, EventID: event.ID, ChannelIDs: channelIDs,
				State: v4.EventDeliveryStatusStatePending, DispatchGeneration: 1,
			}); err != nil {
				return nil, err
			}

			trace.SpanFromContext(ctx).SetAttributes(attribute.String("notification.event.id", event.ID))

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
		trace.WithAttributes(attribute.String("namespace", input.Namespace), attribute.String("notification.event.id", input.ID)),
	).Do(ctx, func(ctx context.Context) error {
		if err := input.Validate(); err != nil {
			return fmt.Errorf("invalid resend event input: %w", err)
		}

		fn := func(ctx context.Context) error {
			// Discover the immutable destination IDs before taking all resource locks
			// in a single order. Eligibility is evaluated only after re-reading below.
			if _, err := s.adapter.GetEvent(ctx, v4.GetEventInput{NamespacedID: input.NamespacedID}); err != nil {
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

			lockIDs := []string{input.ID}
			for _, channelID := range channelIDs {
				status, ok := byChannel[channelID]
				if !ok {
					return models.NewGenericNotFoundError(fmt.Errorf("event delivery status not found [namespace=%s event.id=%s channel.id=%s]", input.Namespace, input.ID, channelID))
				}

				lockIDs = append(lockIDs, channelID, status.ID)
			}

			slices.Sort(lockIDs)
			for _, id := range slices.Compact(lockIDs) {
				if err := s.locker.LockForTXWithScopes(ctx, input.Namespace, id); err != nil {
					return fmt.Errorf("failed to lock resend resource [namespace=%s id=%s]: %w", input.Namespace, id, err)
				}
			}

			event, err := s.adapter.GetEvent(ctx, v4.GetEventInput{NamespacedID: input.NamespacedID})
			if err != nil {
				return err
			}

			statuses := make([]v4.EventDeliveryStatus, 0, len(channelIDs))
			for _, channelID := range channelIDs {
				status, err := s.adapter.GetEventDeliveryStatus(ctx, v4.GetEventDeliveryStatusInput{Namespace: input.Namespace, EventID: input.ID, ChannelID: channelID})
				if err != nil {
					return err
				}

				if status == nil || status.ID != byChannel[channelID].ID {
					return fmt.Errorf("invalid stored delivery status: identity changed [namespace=%s event.id=%s channel.id=%s]", input.Namespace, input.ID, channelID)
				}

				switch status.State {
				case v4.EventDeliveryStatusStateSuccess, v4.EventDeliveryStatusStateFailed:
				default:
					return models.NewGenericConflictError(fmt.Errorf("failed to resend event: delivery is not terminal [namespace=%s delivery_status.id=%s state=%s]", input.Namespace, status.ID, status.State))
				}

				// Resend must fit the shared PostgreSQL integer column without wrapping.
				if status.DispatchGeneration < 1 || status.DispatchGeneration >= math.MaxInt32 {
					return models.NewGenericConflictError(fmt.Errorf("failed to resend event: dispatch generation cannot advance [namespace=%s delivery_status.id=%s]", input.Namespace, status.ID))
				}

				channel, err := s.adapter.GetChannelForUpdate(ctx, v4.GetChannelInput{NamespacedID: models.NamespacedID{Namespace: input.Namespace, ID: channelID}})
				if err != nil {
					return err
				}

				switch channel := channel.(type) {
				case *v4.WebhookChannel:
					if channel == nil {
						return fmt.Errorf("invalid channel: missing resource")
					}

					if channel.Disabled || channel.DeletedAt != nil {
						return models.NewGenericConflictError(fmt.Errorf("failed to resend event: channel is disabled or deleted [namespace=%s channel.id=%s]", input.Namespace, channelID))
					}
				default:
					return fmt.Errorf("invalid channel: unsupported type %T", channel)
				}

				statuses = append(statuses, *status)
			}

			// Validate the whole selection before the first write. A later persistence
			// error still rolls back every update through the service-owned transaction.
			for _, status := range statuses {
				generation := status.DispatchGeneration + 1
				updated, err := s.adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
					NamespacedID: status.NamespacedID, State: new(v4.EventDeliveryStatusStateResending),
					Reason: new(""), DispatchGeneration: new(generation),
				})
				if err != nil {
					return err
				}

				if updated == nil || updated.DispatchGeneration != generation || updated.State != v4.EventDeliveryStatusStateResending {
					return fmt.Errorf("invalid updated delivery status: unexpected state or generation [namespace=%s delivery_status.id=%s]", input.Namespace, status.ID)
				}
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
