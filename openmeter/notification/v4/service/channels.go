package service

import (
	"context"
	"fmt"
	"maps"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	webhooksecret "github.com/openmeterio/openmeter/openmeter/notification/webhook/secret"
	"github.com/openmeterio/openmeter/openmeter/watermill/marshaler"
	tracexv2 "github.com/openmeterio/openmeter/pkg/framework/tracex/v2"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
)

// CreateChannel persists a stable signing secret before asynchronous provider provisioning.
func (s *Service) CreateChannel(ctx context.Context, input v4.CreateChannelInput) (v4.Channel, error) {
	return tracexv2.NewSpan(s.tracer,
		"notification.service.create_channel",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
		),
	).Do2(ctx, func(ctx context.Context) (v4.Channel, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid create channel input: %w", err)
		}

		var config v4.WebhookConfig
		switch value := input.Config.(type) {
		case v4.WebhookConfig:
			config = value
		case *v4.WebhookConfig:
			config = *value
		default:
			return nil, models.NewGenericValidationError(fmt.Errorf("invalid channel configuration: %T", input.Config))
		}

		config.CustomHeaders = maps.Clone(config.CustomHeaders)
		if config.SigningSecret == "" {
			secret, err := webhooksecret.NewSigningSecretWithDefaultSize()
			if err != nil {
				return nil, fmt.Errorf("failed to generate channel signing secret: %w", err)
			}

			config.SigningSecret = secret
		}

		input.Config = config
		fn := func(ctx context.Context) (v4.Channel, error) {
			channel, err := s.adapter.CreateChannel(ctx, input)
			if err != nil {
				return nil, err
			}

			webhook, ok := channel.(*v4.WebhookChannel)
			if !ok || webhook == nil {
				return nil, fmt.Errorf("invalid created channel: expected webhook channel, got %T", channel)
			}

			trace.SpanFromContext(ctx).SetAttributes(attribute.String("notification.channel.id", webhook.ID))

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
func (s *Service) UpdateChannel(ctx context.Context, input v4.UpdateChannelInput) (v4.Channel, error) {
	return tracexv2.NewSpan(s.tracer, "notification.service.update_channel",
		trace.WithAttributes(attribute.String("namespace", input.Namespace), attribute.String("notification.channel.id", input.ID)),
	).Do2(ctx, func(ctx context.Context) (v4.Channel, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid update channel input: %w", err)
		}

		fn := func(ctx context.Context) (v4.Channel, error) {
			if err := s.locker.LockForTXWithScopes(ctx, input.Namespace, input.ID); err != nil {
				return nil, fmt.Errorf("failed to lock channel [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			current, err := s.adapter.GetChannel(ctx, v4.GetChannelInput{NamespacedID: input.NamespacedID})
			if err != nil {
				return nil, err
			}

			if err := validateChannelUpdate(current, input); err != nil {
				return nil, err
			}

			updated, err := s.adapter.UpdateChannel(ctx, input)
			if err != nil {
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

// validateChannelUpdate validates the complete configuration without mutating stored or caller-owned values.
func validateChannelUpdate(current v4.Channel, input v4.UpdateChannelInput) error {
	channel, ok := current.(*v4.WebhookChannel)
	if !ok || channel == nil {
		return fmt.Errorf("invalid stored channel: expected webhook channel, got %T", current)
	}

	if channel.DeletedAt != nil {
		return v4.NewChannelDeletedError(input.NamespacedID)
	}

	var update v4.WebhookConfigUpdate
	switch value := input.Config.(type) {
	case nil:
	case v4.WebhookConfigUpdate:
		update = value
	case *v4.WebhookConfigUpdate:
		update = *value
	default:
		return models.NewGenericValidationError(fmt.Errorf("invalid channel configuration update: %T", input.Config))
	}

	if err := channel.Config.WithUpdate(update).Validate(); err != nil {
		return fmt.Errorf("invalid updated channel configuration: %w", err)
	}

	return nil
}

// DeleteChannel preserves history and republishes the wakeup on repeated deletion.
func (s *Service) DeleteChannel(ctx context.Context, input v4.DeleteChannelInput) error {
	return tracexv2.NewSpan(s.tracer, "notification.service.delete_channel",
		trace.WithAttributes(attribute.String("namespace", input.Namespace), attribute.String("notification.channel.id", input.ID)),
	).Do(ctx, func(ctx context.Context) error {
		if err := input.Validate(); err != nil {
			return fmt.Errorf("invalid delete channel input: %w", err)
		}

		fn := func(ctx context.Context) error {
			if err := s.locker.LockForTXWithScopes(ctx, input.Namespace, input.ID); err != nil {
				return fmt.Errorf("failed to lock channel [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			if err := s.adapter.DeleteChannel(ctx, input); err != nil {
				return err
			}

			deleted, err := s.adapter.GetChannel(ctx, input)
			if err != nil {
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
func (s *Service) GetChannel(ctx context.Context, input v4.GetChannelInput) (v4.Channel, error) {
	return tracexv2.NewSpan(s.tracer, "notification.service.get_channel",
		trace.WithAttributes(attribute.String("namespace", input.Namespace), attribute.String("notification.channel.id", input.ID)),
	).Do2(ctx, func(ctx context.Context) (v4.Channel, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid get channel input: %w", err)
		}

		return s.adapter.GetChannel(ctx, input)
	})
}

// ListChannels supplies pagination defaults while preserving explicit filters, including Deleted.
func (s *Service) ListChannels(ctx context.Context, input v4.ListChannelsInput) (*v4.ListChannelsResult, error) {
	return tracexv2.NewSpan(s.tracer, "notification.service.list_channels",
		trace.WithAttributes(attribute.String("namespace", input.Namespace)),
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
