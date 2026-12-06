package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/openmeter/watermill/marshaler"
	tracexv2 "github.com/openmeterio/openmeter/pkg/framework/tracex/v2"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
)

// CreateRule validates configuration even for disabled Rules. Evaluation belongs to domain workers.
func (s *Service) CreateRule(ctx context.Context, input v4.CreateRuleInput) (*v4.Rule, error) {
	return tracexv2.NewSpan(s.tracer, "notification.service.create_rule",
		trace.WithAttributes(attribute.String("namespace", input.Namespace)),
	).Do2(ctx, func(ctx context.Context) (*v4.Rule, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid create rule input: %w", err)
		}

		fn := func(ctx context.Context) (*v4.Rule, error) {
			if err := s.validateRuleConfig(ctx, input.EventType, input.Namespace, input.Config); err != nil {
				return nil, err
			}

			rule, err := s.adapter.CreateRule(ctx, input)
			if err != nil {
				return nil, err
			}

			if rule == nil || rule.Revision != 1 {
				return nil, fmt.Errorf("invalid created rule: expected initial revision 1")
			}

			trace.SpanFromContext(ctx).SetAttributes(attribute.String("notification.rule.id", rule.ID))

			event, err := v4.NewRuleCreateEvent(ctx, rule)
			if err != nil {
				return nil, err
			}

			if err := s.publishRuleEvent(ctx, event); err != nil {
				return nil, err
			}

			return rule, nil
		}

		return transaction.Run(ctx, s.adapter, fn)
	})
}

// UpdateRule validates configuration changes and enabling under the resource lock.
// Renaming, metadata edits, and disabling do not depend on domain validation succeeding.
func (s *Service) UpdateRule(ctx context.Context, input v4.UpdateRuleInput) (*v4.Rule, error) {
	return tracexv2.NewSpan(s.tracer,
		"notification.service.update_rule",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.rule.id", input.ID),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.Rule, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid update rule input: %w", err)
		}

		fn := func(ctx context.Context) (*v4.Rule, error) {
			if err := s.locker.LockForTXWithScopes(ctx, input.Namespace, input.ID); err != nil {
				return nil, fmt.Errorf("failed to lock rule [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			current, err := s.adapter.GetRule(ctx, v4.GetRuleInput{NamespacedID: input.NamespacedID})
			if err != nil {
				return nil, err
			}

			if current == nil {
				return nil, fmt.Errorf("invalid stored rule: missing result")
			}

			if current.DeletedAt != nil {
				return nil, v4.NewRuleDeletedError(input.NamespacedID)
			}

			if input.Config != nil || (input.Disabled != nil && !*input.Disabled) {
				configuration := current.Config
				if input.Config != nil {
					configuration = *input.Config
				}

				if err := s.validateRuleConfig(ctx, current.EventType, current.Namespace, configuration); err != nil {
					return nil, err
				}
			}

			updated, err := s.adapter.UpdateRule(ctx, input)
			if err != nil {
				return nil, err
			}

			// Compare the difference to avoid overflowing when calculating the expected revision.
			if updated == nil || updated.Revision <= current.Revision || updated.Revision-current.Revision != 1 {
				return nil, fmt.Errorf("invalid updated rule revision [namespace=%s id=%s previous_revision=%d]", input.Namespace, input.ID, current.Revision)
			}

			event, err := v4.NewRuleUpdateEvent(ctx, updated)
			if err != nil {
				return nil, err
			}

			if err := s.publishRuleEvent(ctx, event); err != nil {
				return nil, err
			}

			return updated, nil
		}

		return transaction.Run(ctx, s.adapter, fn)
	})
}

// validateRuleConfig keeps registry callbacks from modifying caller-owned or persisted configuration.
func (s *Service) validateRuleConfig(ctx context.Context, eventType v4.EventType, namespace string, configuration json.RawMessage) error {
	validator, err := s.eventRegistry.RuleConfigValidator(eventType)
	if err != nil {
		return fmt.Errorf("failed to resolve rule configuration validator [event_type=%s]: %w", eventType, err)
	}

	if validator == nil {
		return fmt.Errorf("invalid rule configuration validator [event_type=%s]: missing validator", eventType)
	}

	if err := validator(ctx, namespace, bytes.Clone(configuration)); err != nil {
		return fmt.Errorf("invalid rule configuration [event_type=%s]: %w", eventType, err)
	}

	return nil
}

// DeleteRule preserves historical configuration and revision, including on repeated deletion.
func (s *Service) DeleteRule(ctx context.Context, input v4.DeleteRuleInput) error {
	return tracexv2.NewSpan(
		s.tracer,
		"notification.service.delete_rule",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.rule.id", input.ID),
		),
	).Do(ctx, func(ctx context.Context) error {
		if err := input.Validate(); err != nil {
			return fmt.Errorf("invalid delete rule input: %w", err)
		}

		fn := func(ctx context.Context) error {
			if err := s.locker.LockForTXWithScopes(ctx, input.Namespace, input.ID); err != nil {
				return fmt.Errorf("failed to lock rule [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			if err := s.adapter.DeleteRule(ctx, input); err != nil {
				return err
			}

			deleted, err := s.adapter.GetRule(ctx, input)
			if err != nil {
				return err
			}

			event, err := v4.NewRuleDeleteEvent(ctx, deleted)
			if err != nil {
				return err
			}

			return s.publishRuleEvent(ctx, event)
		}

		return transaction.RunWithNoValue(ctx, s.adapter, fn)
	})
}

// GetRule returns soft-deleted Rules as well as active ones without registry lookups.
func (s *Service) GetRule(ctx context.Context, input v4.GetRuleInput) (*v4.Rule, error) {
	return tracexv2.NewSpan(s.tracer, "notification.service.get_rule",
		trace.WithAttributes(attribute.String("namespace", input.Namespace), attribute.String("notification.rule.id", input.ID)),
	).Do2(ctx, func(ctx context.Context) (*v4.Rule, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid get rule input: %w", err)
		}

		return s.adapter.GetRule(ctx, input)
	})
}

// ListRules preserves explicit filters, including Deleted, while supplying the default page size.
func (s *Service) ListRules(ctx context.Context, input v4.ListRulesInput) (*v4.ListRulesResult, error) {
	return tracexv2.NewSpan(
		s.tracer,
		"notification.service.list_rules",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.ListRulesResult, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid list rules input: %w", err)
		}

		if input.Limit == nil {
			input.Limit = new(defaultListLimit)
		}

		return s.adapter.ListRules(ctx, input)
	})
}

// publishRuleEvent discards notifications when the owning transaction rolls back.
func (s *Service) publishRuleEvent(ctx context.Context, event marshaler.Event) error {
	driver, err := transaction.GetDriverFromContext(ctx)
	if err != nil {
		return fmt.Errorf("failed to get rule transaction: %w", err)
	}

	tx, ok := driver.(interface{ AfterCommit(func()) error })
	if !ok {
		return fmt.Errorf("invalid rule transaction: after-commit notifications are unsupported")
	}

	if err := event.Validate(); err != nil {
		return fmt.Errorf("invalid rule reconciliation event: %w", err)
	}

	// The outer transaction may commit after the child request is canceled.
	if err := tx.AfterCommit(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()

		if err := s.publisher.Publish(ctx, event); err != nil {
			s.logger.ErrorContext(ctx, "failed to publish rule reconciliation event",
				"event_name", event.EventName(), "error", err)
		}
	}); err != nil {
		return fmt.Errorf("failed to register rule reconciliation event: %w", err)
	}

	return nil
}
