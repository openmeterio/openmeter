package service

import (
	"context"
	"fmt"
	"maps"
	"math"
	"time"

	"github.com/samber/lo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	webhooksecret "github.com/openmeterio/openmeter/openmeter/notification/webhook/secret"
	"github.com/openmeterio/openmeter/openmeter/watermill/marshaler"
	"github.com/openmeterio/openmeter/pkg/clock"
	tracexv2 "github.com/openmeterio/openmeter/pkg/framework/tracex/v2"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
)

// CreateChannel persists a stable signing secret before asynchronous provider provisioning.
func (s *Service) CreateChannel(ctx context.Context, input v4.CreateChannelInput) (v4.ManagedChannel, error) {
	return tracexv2.NewSpan(s.tracer,
		"notification.service.create_channel",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
		),
	).Do2(ctx, func(ctx context.Context) (v4.ManagedChannel, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid create channel input: %w", err)
		}

		switch config := input.Config.(type) {
		case v4.WebhookConfig:
			config.CustomHeaders = maps.Clone(config.CustomHeaders)
			if config.SigningSecret == "" {
				secret, err := webhooksecret.NewSigningSecretWithDefaultSize()
				if err != nil {
					return nil, fmt.Errorf("failed to generate channel signing secret: %w", err)
				}

				config.SigningSecret = secret
			}

			input.Config = config
		}

		fn := func(ctx context.Context) (v4.ManagedChannel, error) {
			channel, err := s.adapter.CreateChannel(ctx, v4.CreateChannelAdapterInput{
				CreateChannelInput: input,
				Generation:         1,
				ReconcileStatus:    v4.ChannelReconcileStatusUnknown,
				ReconcileNextAt:    clock.Now().UTC(),
			})
			if err != nil {
				return nil, err
			}

			if channel == nil {
				return nil, fmt.Errorf("invalid created channel: missing resource")
			}

			trace.SpanFromContext(ctx).SetAttributes(
				attribute.String("notification.channel.id", channel.ManagedFields().ID),
			)

			if err := s.invokeLifecycleHooks(ctx, v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindChannel,
				Channel: &v4.ChannelLifecycleEvent{
					Operation: v4.ChannelLifecycleOperationCreate,
					Before:    nil,
					After:     channel,
				},
			}); err != nil {
				return nil, err
			}

			event, err := v4.NewChannelCreateEvent(ctx, channel)
			if err != nil {
				return nil, err
			}

			if err := s.publishChannelEvent(ctx, event); err != nil {
				return nil, err
			}

			return channel, nil
		}

		return transaction.Run(ctx, s.adapter, fn)
	})
}

// UpdateChannel validates merged desired state under the same lock held through persistence.
func (s *Service) UpdateChannel(ctx context.Context, input v4.UpdateChannelInput) (v4.ManagedChannel, error) {
	return tracexv2.NewSpan(s.tracer, "notification.service.update_channel",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.channel.id", input.ID),
		),
	).Do2(ctx, func(ctx context.Context) (v4.ManagedChannel, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid update channel input: %w", err)
		}

		fn := func(ctx context.Context) (v4.ManagedChannel, error) {
			current, err := s.adapter.GetChannelForUpdate(ctx, v4.GetChannelForUpdateInput{
				GetChannelInput: v4.GetChannelInput{
					NamespacedID: input.NamespacedID,
				},
			})
			if err != nil {
				return nil, err
			}

			if current == nil || current.ManagedFields().ID == "" {
				return nil, fmt.Errorf("invalid stored channel: missing resource")
			}

			if current.ManagedFields().DeletedAt != nil {
				return current, nil
			}

			if err := input.ValidateWith(validateChannelConfigUpdate(current)); err != nil {
				return nil, fmt.Errorf("invalid channel update: %w", err)
			}

			meta := current.AsMeta()
			requiresReconciliation := (input.Name != nil && *input.Name != meta.Name) ||
				(input.Disabled != nil && *input.Disabled != meta.Disabled)

			// Reordering or repeating a subscription does not change provider routing.
			if !requiresReconciliation && input.EventTypeFilter != nil {
				removed, added := lo.Difference(meta.EventTypeFilter, *input.EventTypeFilter)
				requiresReconciliation = len(removed) > 0 || len(added) > 0
			}

			if !requiresReconciliation {
				switch update := input.Config.(type) {
				case nil:
				case v4.WebhookConfigUpdate:
					config, ok := current.GetConfig().(v4.WebhookConfig)
					if !ok {
						return nil, fmt.Errorf("invalid stored channel configuration: expected WebhookConfig, got %T", current.GetConfig())
					}

					desired := config.WithUpdate(update)
					requiresReconciliation = config.URL != desired.URL ||
						config.SigningSecret != desired.SigningSecret ||
						!maps.Equal(config.CustomHeaders, desired.CustomHeaders)
				default:
					return nil, fmt.Errorf("invalid channel configuration update: %T", input.Config)
				}
			}

			adapterInput := v4.UpdateChannelAdapterInput{
				UpdateChannelInput: input,
			}

			if requiresReconciliation {
				generation := current.ManagedFields().Generation
				if generation < 1 || generation >= math.MaxInt32 {
					return nil, models.NewGenericConflictError(fmt.Errorf("failed to update channel: generation cannot advance [namespace=%s id=%s]", input.Namespace, input.ID))
				}

				adapterInput.Generation = new(generation + 1)
				adapterInput.ReconcileStatus = new(v4.ChannelReconcileStatusUnknown)
				adapterInput.ReconcileNextAt = new(clock.Now().UTC())
			}

			updated, err := s.adapter.UpdateChannel(ctx, adapterInput)
			if err != nil {
				return nil, err
			}

			if adapterInput.Generation != nil && (updated == nil || updated.ManagedFields().Generation != *adapterInput.Generation) {
				return nil, fmt.Errorf("invalid updated channel: unexpected generation")
			}

			if err := s.invokeLifecycleHooks(ctx, v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindChannel,
				Channel: &v4.ChannelLifecycleEvent{
					Operation: v4.ChannelLifecycleOperationUpdate,
					Before:    current,
					After:     updated,
				},
			}); err != nil {
				return nil, err
			}

			event, err := v4.NewChannelUpdateEvent(ctx, updated)
			if err != nil {
				return nil, err
			}

			if err := s.publishChannelEvent(ctx, event); err != nil {
				return nil, err
			}

			return updated, nil
		}

		return transaction.Run(ctx, s.adapter, fn)
	})
}

// Validate the full configuration against the locked Channel, including fields omitted from the update.
func validateChannelConfigUpdate(current v4.Channel) models.ValidatorFunc[v4.UpdateChannelInput] {
	return func(input v4.UpdateChannelInput) error {
		switch channel := current.(type) {
		case *v4.WebhookChannel:
			if input.Config == nil {
				return channel.Config.Validate()
			}

			update, ok := input.Config.(v4.WebhookConfigUpdate)
			if !ok {
				return fmt.Errorf("invalid channel configuration update: %T", input.Config)
			}

			return channel.Config.WithUpdate(update).Validate()
		default:
			if input.Config != nil {
				return fmt.Errorf("invalid channel configuration update for channel type %q", current.AsMeta().Type)
			}

			return nil
		}
	}
}

// DeleteChannel preserves history and skips already-deleted Channels without publishing a wakeup.
func (s *Service) DeleteChannel(ctx context.Context, input v4.DeleteChannelInput) error {
	return tracexv2.NewSpan(s.tracer, "notification.service.delete_channel",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.channel.id", input.ID),
		),
	).Do(ctx, func(ctx context.Context) error {
		if err := input.Validate(); err != nil {
			return fmt.Errorf("invalid delete channel input: %w", err)
		}

		fn := func(ctx context.Context) error {
			current, err := s.adapter.GetChannelForUpdate(ctx, v4.GetChannelForUpdateInput{
				GetChannelInput: input,
			})
			if err != nil {
				return err
			}

			if current == nil || current.ManagedFields().ID == "" {
				return fmt.Errorf("invalid stored channel: missing resource")
			}

			if current.ManagedFields().DeletedAt != nil {
				return nil
			}

			generation := current.ManagedFields().Generation
			if generation < 1 || generation >= math.MaxInt32 {
				return models.NewGenericConflictError(fmt.Errorf("failed to delete channel: generation cannot advance [namespace=%s id=%s]", input.Namespace, input.ID))
			}

			if err := s.adapter.DeleteChannel(ctx, v4.DeleteChannelAdapterInput{
				DeleteChannelInput: input,

				Generation:      generation + 1,
				ReconcileStatus: v4.ChannelReconcileStatusUnknown,
				ReconcileNextAt: clock.Now().UTC(),
			}); err != nil {
				return err
			}

			deleted, err := s.adapter.GetChannel(ctx, input)
			if err != nil {
				return err
			}

			if err := s.invokeLifecycleHooks(ctx, v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindChannel,
				Channel: &v4.ChannelLifecycleEvent{
					Operation: v4.ChannelLifecycleOperationDelete,
					Before:    current,
					After:     deleted,
				},
			}); err != nil {
				return err
			}

			event, err := v4.NewChannelDeleteEvent(ctx, deleted)
			if err != nil {
				return err
			}

			return s.publishChannelEvent(ctx, event)
		}

		return transaction.RunWithNoValue(ctx, s.adapter, fn)
	})
}

// GetChannel returns persisted state, including deleted Channels, without contacting providers.
func (s *Service) GetChannel(ctx context.Context, input v4.GetChannelInput) (v4.ManagedChannel, error) {
	return tracexv2.NewSpan(s.tracer, "notification.service.get_channel",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.channel.id", input.ID),
		),
	).Do2(ctx, func(ctx context.Context) (v4.ManagedChannel, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid get channel input: %w", err)
		}

		return s.adapter.GetChannel(ctx, input)
	})
}

// ListChannels supplies pagination defaults while preserving explicit filters, including Deleted.
func (s *Service) ListChannels(ctx context.Context, input v4.ListChannelsInput) (*v4.ListChannelsResult, error) {
	return tracexv2.NewSpan(s.tracer, "notification.service.list_channels",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.ListChannelsResult, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid list channels input: %w", err)
		}

		if input.Limit == nil {
			input.Limit = new(defaultListLimit)
		}

		return s.adapter.ListChannels(ctx, input)
	})
}

// publishChannelEvent waits for the outer commit, including when this operation
// runs inside a caller's transaction. Wakeup failures cannot undo committed desired state.
func (s *Service) publishChannelEvent(ctx context.Context, event marshaler.Event) error {
	driver, err := transaction.GetDriverFromContext(ctx)
	if err != nil {
		return fmt.Errorf("failed to get channel transaction: %w", err)
	}

	tx, ok := driver.(interface{ AfterCommit(func()) error })
	if !ok {
		return fmt.Errorf("invalid channel transaction: after-commit notifications are unsupported")
	}

	if err := event.Validate(); err != nil {
		return fmt.Errorf("invalid channel reconciliation event: %w", err)
	}

	// The outer transaction may commit after the child request is canceled.
	if err := tx.AfterCommit(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()

		if err := s.publisher.Publish(ctx, event); err != nil {
			s.logger.ErrorContext(ctx, "failed to publish channel reconciliation event",
				"event_name", event.EventName(), "error", err)
		}
	}); err != nil {
		return fmt.Errorf("failed to register channel reconciliation event: %w", err)
	}

	return nil
}
