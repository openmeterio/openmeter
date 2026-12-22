package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"entgo.io/ent/dialect/sql"
	"github.com/samber/lo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	eventdb "github.com/openmeterio/openmeter/openmeter/ent/db/notificationevent"
	"github.com/openmeterio/openmeter/openmeter/ent/db/predicate"
	"github.com/openmeterio/openmeter/openmeter/notification/internal/eventpayload"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	tracexv2 "github.com/openmeterio/openmeter/pkg/framework/tracex/v2"
	"github.com/openmeterio/openmeter/pkg/models"
)

// CreateEvent persists a new Event in the caller's transaction; producers own deduplication.
// The service selects destinations and creates delivery statuses separately in that transaction.
func (a *adapter) CreateEvent(ctx context.Context, input v4.CreateEventInput) (*v4.Event, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.create_event",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.event.type", input.EventType.String()),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.Event, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid create event input: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) (*v4.Event, error) {
			create := a.db.NotificationEvent.Create().
				SetNamespace(input.Namespace).
				SetType(input.EventType.String()).
				SetPayload(bytes.Clone(input.Payload)).
				SetAnnotations(input.Annotations)

			if input.RuleSnapshot != nil {
				snapshot, err := json.Marshal(input.RuleSnapshot)
				if err != nil {
					return nil, fmt.Errorf("failed to serialize rule snapshot: %w", err)
				}

				create.SetRuleSnapshot(snapshot)
			}

			entity, err := create.Save(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to create event [namespace=%s]: %w", input.Namespace, err)
			}

			trace.SpanFromContext(ctx).SetAttributes(attribute.String("notification.event.id", entity.ID))

			return FromDBNotificationEvent(entity)
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// GetEvent reads persisted content without resolving a live Rule or delivery destination.
func (a *adapter) GetEvent(ctx context.Context, input v4.GetEventInput) (*v4.Event, error) {
	return a.getEvent(ctx, getEventInput{
		GetEventForUpdateInput: v4.GetEventForUpdateInput{
			GetEventInput: input,
		},
	})
}

// GetEventForUpdate reads and locks the row in the caller's transaction.
func (a *adapter) GetEventForUpdate(ctx context.Context, input v4.GetEventForUpdateInput) (*v4.Event, error) {
	return a.getEvent(ctx, getEventInput{
		GetEventForUpdateInput: input,
		ForUpdate:              true,
	})
}

// GetEventsForUpdate acquires matching rows in ID order until the caller's transaction ends.
func (a *adapter) GetEventsForUpdate(ctx context.Context, input v4.GetResourcesForUpdateInput) ([]*v4.Event, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.get_events_for_update",
		trace.WithAttributes(
			attribute.Int("notification.resource.count", len(input.IDs)),
		),
	).Do2(ctx, func(ctx context.Context) ([]*v4.Event, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid get events for update input: %w", err)
		}

		if _, err := entutils.GetDriverFromContext(ctx); err != nil {
			return nil, fmt.Errorf("failed to get events transaction: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) ([]*v4.Event, error) {
			predicates := lo.Map(input.IDs, func(id models.NamespacedID, _ int) predicate.NotificationEvent {
				return eventdb.And(
					eventdb.Namespace(id.Namespace),
					eventdb.ID(id.ID),
				)
			})

			entities, err := a.db.NotificationEvent.Query().
				Where(
					eventdb.Or(predicates...),
				).Where(selectEventAnnotations).
				Order(eventdb.ByID()).
				ForUpdate(toLockOptions(input.LockBehavior)...).
				All(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to get events for update: %w", err)
			}

			result := make([]*v4.Event, 0, len(entities))
			for _, entity := range entities {
				resource, err := FromDBNotificationEvent(entity)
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

type getEventInput struct {
	v4.GetEventForUpdateInput

	ForUpdate bool
}

func (a *adapter) getEvent(ctx context.Context, input getEventInput) (*v4.Event, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.get_event",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.event.id", input.ID),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.Event, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid get event input: %w", err)
		}

		if input.ForUpdate {
			if _, err := entutils.GetDriverFromContext(ctx); err != nil {
				return nil, fmt.Errorf("failed to get event transaction: %w", err)
			}
		}

		fn := func(ctx context.Context, a *adapter) (*v4.Event, error) {
			query := a.db.NotificationEvent.Query().Where(eventdb.Namespace(input.Namespace), eventdb.ID(input.ID)).Where(selectEventAnnotations)

			if input.ForUpdate {
				query = query.ForUpdate(toLockOptions(input.LockBehavior)...)
			}

			entity, err := query.Only(ctx)

			switch {
			case entdb.IsNotFound(err) && input.ForUpdate && input.LockBehavior == v4.LockBehaviorSkipLocked:
				return nil, nil
			case entdb.IsNotFound(err):
				return nil, models.NewGenericNotFoundError(fmt.Errorf("event not found [namespace=%s id=%s]: %w", input.Namespace, input.ID, err))
			case err != nil:
				return nil, fmt.Errorf("failed to get event [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			return FromDBNotificationEvent(entity)
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// ListEvents applies filters within one namespace using created-at/ID cursor pagination.
func (a *adapter) ListEvents(ctx context.Context, input v4.ListEventsInput) (*v4.ListEventsResult, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.list_events",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.ListEventsResult, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid list events input: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) (*v4.ListEventsResult, error) {
			query := a.db.NotificationEvent.Query().Where(eventdb.Namespace(input.Namespace)).Where(selectEventAnnotations)
			query = filter.ApplyToQuery(query, input.EventType, eventdb.FieldType)
			query = filter.ApplyToQuery(query, input.CreatedAt, eventdb.FieldCreatedAt)

			if input.Limit != nil {
				query = query.Limit(*input.Limit)
			}

			page, err := query.Cursor(ctx, input.Cursor)
			if err != nil {
				return nil, fmt.Errorf("failed to list events [namespace=%s]: %w", input.Namespace, err)
			}

			result := &v4.ListEventsResult{
				Items:      make([]v4.Event, 0, len(page.Items)),
				NextCursor: page.NextCursor,
			}
			for _, entity := range page.Items {
				event, err := FromDBNotificationEvent(entity)
				if err != nil {
					return nil, err
				}

				result.Items = append(result.Items, *event)
			}

			return result, nil
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// Preserve JSON numbers when reading annotations. Ent's map decoder uses float64,
// which can round large annotation values before the service sees them.
func selectEventAnnotations(selector *sql.Selector) {
	columns := slices.DeleteFunc(slices.Clone(eventdb.Columns), func(column string) bool {
		return column == eventdb.FieldAnnotations
	})
	for i := range columns {
		columns[i] = selector.C(columns[i])
	}

	selector.Select(columns...).AppendSelectAs(selector.C(eventdb.FieldAnnotations), "raw_event_annotations")
}

// FromDBNotificationEvent reads captured content without consulting live domain resources.
func FromDBNotificationEvent(entity *entdb.NotificationEvent) (*v4.Event, error) {
	if entity == nil {
		return nil, fmt.Errorf("invalid stored event: nil entity")
	}

	eventType, err := v4.ParseEventType(entity.Type)
	if err != nil {
		return nil, fmt.Errorf("invalid stored event type [namespace=%s id=%s]: %w", entity.Namespace, entity.ID, err)
	}

	payload, err := eventpayload.FromDBEventPayload(eventpayload.FromDBEventPayloadInput{
		EventType: eventType.String(),
		Payload:   entity.Payload,
	})
	if err != nil {
		return nil, fmt.Errorf("invalid stored event payload [namespace=%s id=%s]: %w", entity.Namespace, entity.ID, err)
	}

	var snapshot *v4.RuleSnapshot
	if len(entity.RuleSnapshot) > 0 {
		if err := json.Unmarshal(entity.RuleSnapshot, &snapshot); err != nil {
			return nil, fmt.Errorf("invalid stored rule snapshot [namespace=%s id=%s]: %w", entity.Namespace, entity.ID, err)
		}

		if snapshot != nil {
			if err := snapshot.Validate(); err != nil {
				return nil, fmt.Errorf("invalid stored rule snapshot [namespace=%s id=%s]: %w", entity.Namespace, entity.ID, err)
			}

			if snapshot.EventType != eventType {
				return nil, fmt.Errorf("invalid stored rule snapshot [namespace=%s id=%s]: event type mismatch", entity.Namespace, entity.ID)
			}
		}
	}

	annotations := maps.Clone(entity.Annotations)
	// Create builders already hold the original map; query results also carry
	// the raw JSON so reading an Event does not change its immutable content.
	if raw, err := entity.Value("raw_event_annotations"); err == nil && raw != nil {
		var data []byte
		switch value := raw.(type) {
		case []byte:
			data = value
		case string:
			data = []byte(value)
		default:
			return nil, fmt.Errorf("invalid stored event annotations [namespace=%s id=%s]: unexpected type %T", entity.Namespace, entity.ID, raw)
		}

		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		annotations = nil
		if err := decoder.Decode(&annotations); err != nil {
			return nil, fmt.Errorf("invalid stored event annotations [namespace=%s id=%s]: %w", entity.Namespace, entity.ID, err)
		}
	}

	return &v4.Event{
		NamespacedID: models.NamespacedID{
			Namespace: entity.Namespace,
			ID:        entity.ID,
		},
		EventType:    eventType,
		CreatedAt:    entity.CreatedAt.UTC(),
		Payload:      payload,
		Annotations:  annotations,
		RuleSnapshot: snapshot,
		ProviderData: v4.ProviderDataCollection(entity.ProviderData),
	}, nil
}
