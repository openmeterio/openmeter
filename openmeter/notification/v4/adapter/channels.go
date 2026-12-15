package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/openmeter/ent/db/notificationchannel"
	"github.com/openmeterio/openmeter/openmeter/ent/db/predicate"
	"github.com/openmeterio/openmeter/openmeter/notification"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	tracexv2 "github.com/openmeterio/openmeter/pkg/framework/tracex/v2"
	"github.com/openmeterio/openmeter/pkg/models"
)

// GetChannel returns stored Channels, including soft-deleted ones.
func (a *adapter) GetChannel(ctx context.Context, input v4.GetChannelAdapterInput) (v4.ManagedChannel, error) {
	return a.getChannel(ctx, getChannelInput{
		GetChannelForUpdateInput: v4.GetChannelForUpdateInput{
			GetChannelInput: input,
		},
	})
}

// GetChannelForUpdate reads and locks the Channel in the caller's transaction.
func (a *adapter) GetChannelForUpdate(ctx context.Context, input v4.GetChannelForUpdateAdapterInput) (v4.ManagedChannel, error) {
	return a.getChannel(ctx, getChannelInput{
		GetChannelForUpdateInput: input,
		ForUpdate:                true,
	})
}

// GetChannelsForUpdate acquires matching rows in ID order until the caller's transaction ends.
func (a *adapter) GetChannelsForUpdate(ctx context.Context, input v4.GetResourcesForUpdateInput) ([]v4.ManagedChannel, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.get_channels_for_update",
		trace.WithAttributes(
			attribute.Int("notification.resource.count", len(input.IDs)),
		),
	).Do2(ctx, func(ctx context.Context) ([]v4.ManagedChannel, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid get channels for update input: %w", err)
		}

		if _, err := entutils.GetDriverFromContext(ctx); err != nil {
			return nil, fmt.Errorf("failed to get channels transaction: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) ([]v4.ManagedChannel, error) {
			predicates := make([]predicate.NotificationChannel, 0, len(input.IDs))
			for _, id := range input.IDs {
				predicates = append(predicates, notificationchannel.And(
					notificationchannel.Namespace(id.Namespace),
					notificationchannel.ID(id.ID),
				))
			}

			entities, err := a.db.NotificationChannel.Query().
				Where(
					notificationchannel.Or(predicates...),
				).
				Order(notificationchannel.ByID()).
				ForUpdate(toLockOptions(input.LockBehavior)...).
				All(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to get channels for update: %w", err)
			}

			result := make([]v4.ManagedChannel, 0, len(entities))
			for _, entity := range entities {
				resource, err := FromDBNotificationChannel(entity)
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

type getChannelInput struct {
	v4.GetChannelForUpdateInput

	ForUpdate bool
}

func (a *adapter) getChannel(ctx context.Context, input getChannelInput) (v4.ManagedChannel, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.get_channel",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.channel.id", input.ID),
		),
	).Do2(ctx, func(ctx context.Context) (v4.ManagedChannel, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid get channel input: %w", err)
		}

		if input.ForUpdate {
			if _, err := entutils.GetDriverFromContext(ctx); err != nil {
				return nil, fmt.Errorf("failed to get channel transaction: %w", err)
			}
		}

		fn := func(ctx context.Context, a *adapter) (v4.ManagedChannel, error) {
			query := a.db.NotificationChannel.
				Query().
				Where(
					notificationchannel.Namespace(input.Namespace),
					notificationchannel.ID(input.ID),
				)

			if input.ForUpdate {
				query.ForUpdate(toLockOptions(input.LockBehavior)...)
			}

			entity, err := query.Only(ctx)

			switch {
			case entdb.IsNotFound(err) && input.ForUpdate && input.LockBehavior == v4.LockBehaviorSkipLocked:
				return nil, nil
			case entdb.IsNotFound(err):
				return nil, models.NewGenericNotFoundError(
					fmt.Errorf("channel not found [namespace=%s id=%s]: %w", input.Namespace, input.ID, err),
				)
			case err != nil:
				return nil, fmt.Errorf("failed to get channel [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			return FromDBNotificationChannel(entity)
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// CreateChannel persists desired state without contacting a provider.
func (a *adapter) CreateChannel(ctx context.Context, input v4.CreateChannelAdapterInput) (v4.ManagedChannel, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.create_channel",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
		),
	).Do2(ctx, func(ctx context.Context) (v4.ManagedChannel, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid create channel input: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) (v4.ManagedChannel, error) {
			configJSON, err := json.Marshal(input.Config)
			if err != nil {
				return nil, fmt.Errorf("failed to serialize channel configuration: %w", err)
			}

			entity, err := a.db.NotificationChannel.Create().
				SetNamespace(input.Namespace).
				SetType(notification.ChannelType(input.ChannelType)).
				SetName(input.Name).
				SetDisabled(input.Disabled).
				SetMetadata(input.Metadata).
				SetEventTypeFilter([]string(input.EventTypeFilter)).
				SetConfig(configJSON).
				SetGeneration(input.Generation).
				SetReconcileStatus(notification.ChannelReconcileStatus(input.ReconcileStatus)).
				SetReconcileNextAt(input.ReconcileNextAt.UTC()).
				Save(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to create channel [namespace=%s]: %w", input.Namespace, err)
			}

			trace.SpanFromContext(ctx).SetAttributes(attribute.String("notification.channel.id", entity.ID))

			return FromDBNotificationChannel(entity)
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// UpdateChannel applies supplied fields and replaces the config only when config attributes are supplied.
func (a *adapter) UpdateChannel(ctx context.Context, input v4.UpdateChannelAdapterInput) (v4.ManagedChannel, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.update_channel",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.channel.id", input.ID),
		),
	).Do2(ctx, func(ctx context.Context) (v4.ManagedChannel, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid update channel input: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) (v4.ManagedChannel, error) {
			entity, err := a.db.NotificationChannel.
				Query().
				Where(
					notificationchannel.Namespace(input.Namespace),
					notificationchannel.ID(input.ID),
				).
				ForUpdate().
				Only(ctx)

			switch {
			case entdb.IsNotFound(err):
				return nil, models.NewGenericNotFoundError(fmt.Errorf("channel not found [namespace=%s id=%s]: %w", input.Namespace, input.ID, err))
			case err != nil:
				return nil, fmt.Errorf("failed to get channel [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			if entity.DeletedAt != nil {
				return FromDBNotificationChannel(entity)
			}

			// The row lock protects the complete configuration read–modify–write.
			if entity.Type != notification.ChannelTypeWebhook {
				return nil, fmt.Errorf("invalid stored channel type [namespace=%s id=%s type=%s]", entity.Namespace, entity.ID, entity.Type)
			}

			var config v4.WebhookConfig
			if err := json.Unmarshal(entity.Config, &config); err != nil {
				return nil, fmt.Errorf("invalid stored channel configuration [namespace=%s id=%s]: %w", entity.Namespace, entity.ID, err)
			}

			var configUpdate v4.WebhookConfigUpdate

			switch value := input.Config.(type) {
			case nil:
			case v4.WebhookConfigUpdate:
				configUpdate = value
			default:
				return nil, models.NewGenericValidationError(fmt.Errorf("invalid channel configuration update: %T", input.Config))
			}

			config = config.WithUpdate(configUpdate)

			update := a.db.NotificationChannel.
				UpdateOneID(input.ID).
				Where(notificationchannel.Namespace(input.Namespace))

			if input.Name != nil {
				update.SetName(*input.Name)
			}

			if input.Disabled != nil {
				update.SetDisabled(*input.Disabled)
			}

			if input.Metadata != nil {
				update.SetMetadata(*input.Metadata)
			}

			if input.EventTypeFilter != nil {
				update.SetEventTypeFilter([]string(*input.EventTypeFilter))
			}

			if !configUpdate.IsEmpty() {
				configJSON, err := json.Marshal(config)
				if err != nil {
					return nil, fmt.Errorf("failed to serialize channel configuration: %w", err)
				}

				update.SetConfig(configJSON)
			}

			if input.Generation != nil {
				update.SetGeneration(*input.Generation).
					SetReconcileStatus(notification.ChannelReconcileStatus(*input.ReconcileStatus)).
					SetReconcileNextAt(input.ReconcileNextAt.UTC())
			}

			entity, err = update.Save(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to update channel [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			return FromDBNotificationChannel(entity)
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// DeleteChannel soft-deletes once, preserving identity, configuration and provider data.
func (a *adapter) DeleteChannel(ctx context.Context, input v4.DeleteChannelAdapterInput) error {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.delete_channel",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.channel.id", input.ID),
		),
	).Do(ctx, func(ctx context.Context) error {
		if err := input.Validate(); err != nil {
			return fmt.Errorf("invalid delete channel input: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) error {
			entity, err := a.db.NotificationChannel.
				Query().
				Where(
					notificationchannel.Namespace(input.Namespace),
					notificationchannel.ID(input.ID),
				).
				ForUpdate().
				Only(ctx)

			switch {
			case entdb.IsNotFound(err):
				return models.NewGenericNotFoundError(fmt.Errorf("channel not found [namespace=%s id=%s]: %w", input.Namespace, input.ID, err))
			case err != nil:
				return fmt.Errorf("failed to get channel [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			if entity.DeletedAt != nil {
				return nil
			}

			err = a.db.NotificationChannel.
				UpdateOneID(input.ID).
				Where(notificationchannel.Namespace(input.Namespace)).
				SetDeletedAt(clock.Now()).
				SetGeneration(input.Generation).
				SetReconcileStatus(notification.ChannelReconcileStatus(input.ReconcileStatus)).
				SetReconcileNextAt(input.ReconcileNextAt.UTC()).
				Exec(ctx)
			if err != nil {
				return fmt.Errorf("failed to delete channel [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			return nil
		}

		return entutils.TransactingRepoWithNoValue(ctx, a, fn)
	})
}

// ListChannels filters within a namespace and orders by the existing created-at/ID cursor.
func (a *adapter) ListChannels(ctx context.Context, input v4.ListChannelsAdapterInput) (*v4.ListChannelsResult, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.list_channels",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.ListChannelsResult, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid list channels input: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) (*v4.ListChannelsResult, error) {
			query := a.db.NotificationChannel.
				Query().
				Where(notificationchannel.Namespace(input.Namespace))

			query = filter.ApplyToQuery(query, input.Disabled, notificationchannel.FieldDisabled)

			query = filter.ApplyToQuery(query, input.ChannelType, notificationchannel.FieldType)

			if input.EventType != nil {
				query.Where(func(selector *sql.Selector) {
					selector.Where(channelEventTypePredicate(*input.EventType, selector.C(notificationchannel.FieldEventTypeFilter)))
				})
			}

			if input.Deleted != nil && input.Deleted.Eq != nil {
				switch *input.Deleted.Eq {
				case true:
					query.Where(notificationchannel.DeletedAtNotNil())
				case false:
					query.Where(notificationchannel.DeletedAtIsNil())
				}
			}

			if input.Limit != nil {
				query.Limit(*input.Limit)
			}

			page, err := query.Cursor(ctx, input.Cursor)
			if err != nil {
				return nil, fmt.Errorf("failed to list channels [namespace=%s]: %w", input.Namespace, err)
			}

			result := &v4.ListChannelsResult{
				Items:      make([]v4.ManagedChannel, 0, len(page.Items)),
				NextCursor: page.NextCursor,
			}

			for _, entity := range page.Items {
				channel, err := FromDBNotificationChannel(entity)
				if err != nil {
					return nil, err
				}

				result.Items = append(result.Items, channel)
			}

			return result, nil
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// FromDBNotificationChannel decodes channel-type-specific configuration from shared storage.
func FromDBNotificationChannel(entity *entdb.NotificationChannel) (v4.ManagedChannel, error) {
	if entity.Type != notification.ChannelTypeWebhook {
		return nil, fmt.Errorf("invalid stored channel type [namespace=%s id=%s type=%s]", entity.Namespace, entity.ID, entity.Type)
	}

	var config v4.WebhookConfig
	if err := json.Unmarshal(entity.Config, &config); err != nil {
		return nil, fmt.Errorf("invalid stored channel configuration [namespace=%s id=%s]: %w", entity.Namespace, entity.ID, err)
	}

	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("invalid stored channel configuration [namespace=%s id=%s]: %w", entity.Namespace, entity.ID, err)
	}

	managed := models.ManagedModel{
		CreatedAt: entity.CreatedAt.UTC(),
		UpdatedAt: entity.UpdatedAt.UTC(),
	}

	if entity.DeletedAt != nil {
		managed.DeletedAt = new(entity.DeletedAt.UTC())
	}

	return &v4.WebhookChannel{
		NamespacedID: models.NamespacedID{
			Namespace: entity.Namespace,
			ID:        entity.ID,
		},
		ManagedModel: managed,
		ChannelMeta: v4.ChannelMeta{
			Type:            v4.ChannelTypeWebhook,
			Name:            entity.Name,
			Disabled:        entity.Disabled,
			Metadata:        maps.Clone(entity.Metadata),
			Annotations:     maps.Clone(entity.Annotations),
			EventTypeFilter: slices.Clone(entity.EventTypeFilter),
		},
		Generation:   entity.Generation,
		ProviderData: v4.ProviderDataCollection(entity.ProviderData),
		Config:       config,
	}, nil
}

// channelEventTypePredicate applies exact comparisons to subscription membership,
// rather than comparing the JSON array itself. NULL subscriptions match no types.
func channelEventTypePredicate(f filter.FilterString, field string) *sql.Predicate {
	contains := func(value string) *sql.Predicate {
		return sql.And(sql.NotNull(field), sqljson.ValueContains(field, value))
	}

	switch {
	case f.Eq != nil:
		return contains(*f.Eq)
	case f.Ne != nil:
		return sql.Not(contains(*f.Ne))
	case f.In != nil, f.Nin != nil:
		values := f.In
		if f.Nin != nil {
			values = f.Nin
		}

		predicates := make([]*sql.Predicate, 0, len(*values))
		for _, value := range *values {
			predicates = append(predicates, contains(value))
		}

		matched := sql.False()
		if len(predicates) > 0 {
			matched = sql.Or(predicates...)
		}

		if f.Nin != nil {
			return sql.Not(matched)
		}

		return matched
	case f.And != nil, f.Or != nil:
		children := f.And
		if f.Or != nil {
			children = f.Or
		}

		predicates := make([]*sql.Predicate, 0, len(*children))
		for _, child := range *children {
			if child.IsEmpty() {
				continue
			}

			predicates = append(predicates, channelEventTypePredicate(child, field))
		}

		if len(predicates) == 0 {
			if f.Or != nil {
				return sql.False()
			}

			return sql.Not(sql.False())
		}

		if f.Or != nil {
			return sql.Or(predicates...)
		}

		return sql.And(predicates...)
	default:
		return sql.Not(sql.False())
	}
}
