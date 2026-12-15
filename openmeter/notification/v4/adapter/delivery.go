package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql/sqlgraph"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	channeldb "github.com/openmeterio/openmeter/openmeter/ent/db/notificationchannel"
	eventdb "github.com/openmeterio/openmeter/openmeter/ent/db/notificationevent"
	statusdb "github.com/openmeterio/openmeter/openmeter/ent/db/notificationeventdeliverystatus"
	"github.com/openmeterio/openmeter/openmeter/ent/db/predicate"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	tracexv2 "github.com/openmeterio/openmeter/pkg/framework/tracex/v2"
	"github.com/openmeterio/openmeter/pkg/models"
)

// CreateEventDeliveryStatuses stores explicit destinations in the caller's Event-creation transaction.
func (a *adapter) CreateEventDeliveryStatuses(ctx context.Context, inputs ...v4.CreateEventDeliveryStatusInput) error {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.create_event_delivery_statuses",
	).Do(ctx, func(ctx context.Context) error {
		var errs []error
		type destination struct {
			namespace string
			eventID   string
			channelID string
		}

		seen := make(map[destination]struct{}, len(inputs))
		for idx, input := range inputs {
			if err := input.Validate(); err != nil {
				errs = append(errs, fmt.Errorf("invalid delivery input[%d]: %w", idx, err))
			}

			key := destination{
				namespace: input.Namespace,
				eventID:   input.EventID,
				channelID: input.ChannelID,
			}
			if _, ok := seen[key]; ok {
				errs = append(errs, fmt.Errorf("invalid delivery input[%d]: duplicate destination", idx))
			}

			seen[key] = struct{}{}
		}

		if err := models.NewNillableGenericValidationError(errors.Join(errs...)); err != nil {
			return err
		}

		if len(inputs) == 0 {
			return nil
		}

		fn := func(ctx context.Context, a *adapter) error {
			// Validate references in batches without loading Channel configuration or applying routing rules.
			byNamespace := make(map[string][]v4.CreateEventDeliveryStatusInput)
			for _, input := range inputs {
				byNamespace[input.Namespace] = append(byNamespace[input.Namespace], input)
			}

			for namespace, group := range byNamespace {
				eventIDs := make([]string, 0, len(group))
				channelIDs := make([]string, 0, len(group))
				for _, input := range group {
					eventIDs = append(eventIDs, input.EventID)
					channelIDs = append(channelIDs, input.ChannelID)
				}

				slices.Sort(eventIDs)
				eventIDs = slices.Compact(eventIDs)
				slices.Sort(channelIDs)
				channelIDs = slices.Compact(channelIDs)

				count, err := a.db.NotificationEvent.Query().Where(
					eventdb.Namespace(namespace), eventdb.IDIn(eventIDs...),
				).Count(ctx)
				if err != nil {
					return fmt.Errorf("failed to get delivery events [namespace=%s]: %w", namespace, err)
				}

				if count != len(eventIDs) {
					return models.NewGenericNotFoundError(fmt.Errorf("delivery event not found [namespace=%s]", namespace))
				}

				count, err = a.db.NotificationChannel.Query().Where(
					channeldb.Namespace(namespace), channeldb.IDIn(channelIDs...),
				).Count(ctx)
				if err != nil {
					return fmt.Errorf("failed to get delivery channels [namespace=%s]: %w", namespace, err)
				}

				if count != len(channelIDs) {
					return models.NewGenericNotFoundError(fmt.Errorf("delivery channel not found [namespace=%s]", namespace))
				}
			}

			creates := make([]*entdb.NotificationEventDeliveryStatusCreate, 0, len(inputs))
			for _, input := range inputs {
				// TODO(notification-v4): retain the legacy join until all Event readers use scalar IDs.
				creates = append(creates, a.db.NotificationEventDeliveryStatus.Create().
					SetNamespace(input.Namespace).SetEventID(input.EventID).SetChannelID(input.ChannelID).
					SetState(string(input.State)).SetReason(input.Reason).SetDispatchGeneration(input.DispatchGeneration).
					SetDispatchQueuedAt(input.DispatchQueuedAt.UTC()).
					AddEventIDs(input.EventID))
			}

			err := a.db.NotificationEventDeliveryStatus.CreateBulk(creates...).Exec(ctx)
			switch {
			case sqlgraph.IsUniqueConstraintError(err):
				return models.NewGenericConflictError(fmt.Errorf("failed to create event delivery statuses: duplicate destination: %w", err))
			case err != nil:
				return fmt.Errorf("failed to create event delivery statuses: %w", err)
			}

			return nil
		}

		return entutils.TransactingRepoWithNoValue(ctx, a, fn)
	})
}

// GetEventDeliveryStatus reads delivery history even when its Channel is soft-deleted.
func (a *adapter) GetEventDeliveryStatus(ctx context.Context, input v4.GetEventDeliveryStatusInput) (*v4.EventDeliveryStatus, error) {
	return a.getEventDeliveryStatus(ctx, getEventDeliveryStatusInput{
		GetEventDeliveryStatusForUpdateInput: v4.GetEventDeliveryStatusForUpdateInput{
			GetEventDeliveryStatusInput: input,
		},
	})
}

// GetEventDeliveryStatusForUpdate reads and locks the row in the caller's transaction.
func (a *adapter) GetEventDeliveryStatusForUpdate(ctx context.Context, input v4.GetEventDeliveryStatusForUpdateInput) (*v4.EventDeliveryStatus, error) {
	return a.getEventDeliveryStatus(ctx, getEventDeliveryStatusInput{
		GetEventDeliveryStatusForUpdateInput: input,
		ForUpdate:                            true,
	})
}

// GetEventDeliveryStatusesForUpdate acquires matching rows in ID order until the caller's transaction ends.
func (a *adapter) GetEventDeliveryStatusesForUpdate(ctx context.Context, input v4.GetResourcesForUpdateInput) ([]*v4.EventDeliveryStatus, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.get_event_delivery_statuses_for_update",
		trace.WithAttributes(
			attribute.Int("notification.resource.count", len(input.IDs)),
		),
	).Do2(ctx, func(ctx context.Context) ([]*v4.EventDeliveryStatus, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid get event delivery statuses for update input: %w", err)
		}

		if _, err := entutils.GetDriverFromContext(ctx); err != nil {
			return nil, fmt.Errorf("failed to get event delivery statuses transaction: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) ([]*v4.EventDeliveryStatus, error) {
			predicates := make([]predicate.NotificationEventDeliveryStatus, 0, len(input.IDs))
			for _, id := range input.IDs {
				predicates = append(predicates, statusdb.And(
					statusdb.Namespace(id.Namespace),
					statusdb.ID(id.ID),
				))
			}

			entities, err := a.db.NotificationEventDeliveryStatus.Query().
				Where(
					statusdb.Or(predicates...),
				).
				Order(statusdb.ByID()).
				ForUpdate(toLockOptions(input.LockBehavior)...).
				All(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to get event delivery statuses for update: %w", err)
			}

			result := make([]*v4.EventDeliveryStatus, 0, len(entities))
			for _, entity := range entities {
				resource, err := FromDBNotificationEventDeliveryStatus(entity)
				if err != nil {
					return nil, err
				}

				result = append(result, resource)
			}

			return result, nil
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

type getEventDeliveryStatusInput struct {
	v4.GetEventDeliveryStatusForUpdateInput

	ForUpdate bool
}

func (a *adapter) getEventDeliveryStatus(ctx context.Context, input getEventDeliveryStatusInput) (*v4.EventDeliveryStatus, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.get_event_delivery_status",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.event.id", input.EventID),
			attribute.String("notification.channel.id", input.ChannelID),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid get event delivery status input: %w", err)
		}

		if input.ForUpdate {
			if _, err := entutils.GetDriverFromContext(ctx); err != nil {
				return nil, fmt.Errorf("failed to get event delivery status transaction: %w", err)
			}
		}

		fn := func(ctx context.Context, a *adapter) (*v4.EventDeliveryStatus, error) {
			query := a.db.NotificationEventDeliveryStatus.Query().Where(
				statusdb.Namespace(input.Namespace), statusdb.EventID(input.EventID), statusdb.ChannelID(input.ChannelID),
			)

			if input.ForUpdate {
				query.ForUpdate(toLockOptions(input.LockBehavior)...)
			}

			entity, err := query.Only(ctx)

			switch {
			case entdb.IsNotFound(err) && input.ForUpdate && input.LockBehavior == v4.LockBehaviorSkipLocked:
				return nil, nil
			case entdb.IsNotFound(err):
				return nil, models.NewGenericNotFoundError(fmt.Errorf("event delivery status not found [namespace=%s event.id=%s channel.id=%s]: %w", input.Namespace, input.EventID, input.ChannelID, err))
			case err != nil:
				return nil, fmt.Errorf("failed to get event delivery status [namespace=%s event.id=%s channel.id=%s]: %w", input.Namespace, input.EventID, input.ChannelID, err)
			}

			return FromDBNotificationEventDeliveryStatus(entity)
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// ListEventDeliveryStatuses filters persisted destinations without reevaluating Channel eligibility.
func (a *adapter) ListEventDeliveryStatuses(ctx context.Context, input v4.ListEventDeliveryStatusesInput) (*v4.ListEventDeliveryStatusesResult, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.list_event_delivery_statuses",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.ListEventDeliveryStatusesResult, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid list event delivery statuses input: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) (*v4.ListEventDeliveryStatusesResult, error) {
			query := a.db.NotificationEventDeliveryStatus.Query().Where(statusdb.Namespace(input.Namespace))
			query = filter.ApplyToQuery(query, input.EventID, statusdb.FieldEventID)
			query = filter.ApplyToQuery(query, input.ChannelID, statusdb.FieldChannelID)
			query = filter.ApplyToQuery(query, input.State, statusdb.FieldState)

			if input.Limit != nil {
				query.Limit(*input.Limit)
			}

			page, err := query.Cursor(ctx, input.Cursor)
			if err != nil {
				return nil, fmt.Errorf("failed to list event delivery statuses [namespace=%s]: %w", input.Namespace, err)
			}

			result := &v4.ListEventDeliveryStatusesResult{
				Items:      make([]v4.EventDeliveryStatus, 0, len(page.Items)),
				NextCursor: page.NextCursor,
			}
			for _, entity := range page.Items {
				status, err := FromDBNotificationEventDeliveryStatus(entity)
				if err != nil {
					return nil, err
				}

				result.Items = append(result.Items, *status)
			}

			return result, nil
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// UpdateEventDeliveryStatus replaces supplied fields without deciding state transitions or advancing generation.
func (a *adapter) UpdateEventDeliveryStatus(ctx context.Context, input v4.UpdateEventDeliveryStatusInput) (*v4.EventDeliveryStatus, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.update_event_delivery_status",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.delivery_status.id", input.ID),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid update event delivery status input: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) (*v4.EventDeliveryStatus, error) {
			entity, err := a.db.NotificationEventDeliveryStatus.Query().Where(
				statusdb.Namespace(input.Namespace), statusdb.ID(input.ID),
			).ForUpdate().Only(ctx)
			switch {
			case entdb.IsNotFound(err):
				return nil, models.NewGenericNotFoundError(fmt.Errorf("event delivery status not found [namespace=%s id=%s]: %w", input.Namespace, input.ID, err))
			case err != nil:
				return nil, fmt.Errorf("failed to get event delivery status [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			update := a.db.NotificationEventDeliveryStatus.UpdateOneID(entity.ID).Where(statusdb.Namespace(input.Namespace))
			if input.State != nil {
				update.SetState(string(*input.State))
			}

			if input.Reason != nil {
				update.SetReason(*input.Reason)
			}

			if input.DispatchGeneration != nil {
				update.SetDispatchGeneration(*input.DispatchGeneration)
			}

			if input.DispatchQueuedAt != nil {
				update.SetDispatchQueuedAt(input.DispatchQueuedAt.UTC())
			}

			if input.ClearNextAttempt {
				update.ClearNextAttemptAt()
			}

			if input.Attempts != nil {
				switch {
				case len(*input.Attempts) == 0:
					update.ClearAttempts()
				default:
					stored := make([]deliveryAttempt, 0, len(*input.Attempts))
					for _, attempt := range *input.Attempts {
						if len(attempt.Response) == 0 {
							attempt.Response = nil
						}

						stored = append(stored, deliveryAttempt{
							// TODO(notification-v4): use lowercase once V1 readers no longer require uppercase attempt states.
							State:        strings.ToUpper(string(attempt.State)),
							Timestamp:    attempt.Timestamp,
							Response:     attempt.Response,
							ProviderData: attempt.ProviderData,
						})
					}

					attempts, err := json.Marshal(stored)
					if err != nil {
						return nil, fmt.Errorf("failed to serialize event delivery attempts: %w", err)
					}

					update.SetAttempts(attempts)
				}
			}

			if input.ProviderData != nil {
				switch {
				case len(*input.ProviderData) == 0:
					update.ClearProviderData()
				default:
					update.SetProviderData(*input.ProviderData)
				}
			}

			if input.Annotations != nil {
				switch {
				case len(*input.Annotations) == 0:
					update.ClearAnnotations()
				default:
					update.SetAnnotations(maps.Clone(*input.Annotations))
				}
			}

			entity, err = update.Save(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to update event delivery status [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			return FromDBNotificationEventDeliveryStatus(entity)
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// deliveryAttempt keeps the shared storage envelope readable by V1 without
// interpreting or restricting provider-owned response JSON.
type deliveryAttempt struct {
	State        string                    `json:"state"`
	Timestamp    time.Time                 `json:"timestamp"`
	Response     json.RawMessage           `json:"response"`
	ProviderData v4.ProviderDataCollection `json:"provider_data,omitempty"`
}

// FromDBNotificationEventDeliveryStatus decodes attempt history without interpreting provider responses.
func FromDBNotificationEventDeliveryStatus(entity *entdb.NotificationEventDeliveryStatus) (*v4.EventDeliveryStatus, error) {
	if entity == nil {
		return nil, fmt.Errorf("invalid stored event delivery status: nil entity")
	}

	state := v4.EventDeliveryStatusState(entity.State)
	if err := state.Validate(); err != nil {
		return nil, fmt.Errorf("invalid stored delivery state [namespace=%s id=%s]: %w", entity.Namespace, entity.ID, err)
	}

	if entity.DispatchGeneration < 1 || entity.DispatchGeneration > math.MaxInt32 {
		return nil, fmt.Errorf("invalid stored dispatch generation [namespace=%s id=%s]: must be positive and at most 2147483647", entity.Namespace, entity.ID)
	}

	var stored []deliveryAttempt
	if len(entity.Attempts) > 0 {
		if err := json.Unmarshal(entity.Attempts, &stored); err != nil {
			return nil, fmt.Errorf("invalid stored delivery attempts [namespace=%s id=%s]: %w", entity.Namespace, entity.ID, err)
		}
	}

	var attempts []v4.EventDeliveryAttempt
	if stored != nil {
		attempts = make([]v4.EventDeliveryAttempt, 0, len(stored))
	}

	for idx, attempt := range stored {
		mapped := v4.EventDeliveryAttempt{
			// TODO(notification-v4): retain uppercase decoding until historical attempts and V1 writers are migrated.
			State:        v4.EventDeliveryStatusState(strings.ToLower(attempt.State)),
			Timestamp:    attempt.Timestamp.UTC(),
			Response:     attempt.Response,
			ProviderData: attempt.ProviderData,
		}
		if err := mapped.Validate(); err != nil {
			return nil, fmt.Errorf("invalid stored delivery attempts[%d] [namespace=%s id=%s]: %w", idx, entity.Namespace, entity.ID, err)
		}

		attempts = append(attempts, mapped)
	}

	var nextAttempt *time.Time
	if entity.NextAttemptAt != nil {
		nextAttempt = new(entity.NextAttemptAt.UTC())
	}

	return &v4.EventDeliveryStatus{
		NamespacedID: models.NamespacedID{
			Namespace: entity.Namespace,
			ID:        entity.ID,
		},
		EventID:            entity.EventID,
		ChannelID:          entity.ChannelID,
		State:              state,
		Reason:             entity.Reason,
		DispatchGeneration: entity.DispatchGeneration,
		CreatedAt:          entity.CreatedAt.UTC(),
		UpdatedAt:          entity.UpdatedAt.UTC(),
		NextAttempt:        nextAttempt,
		Attempts:           attempts,
		ProviderData:       v4.ProviderDataCollection(entity.ProviderData),
		Annotations:        maps.Clone(entity.Annotations),
	}, nil
}
