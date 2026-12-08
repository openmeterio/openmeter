package service

import (
	"context"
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
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.Rule, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid create rule input: %w", err)
		}

		fn := func(ctx context.Context) (*v4.Rule, error) {
			if err := input.ValidateWith(func(input v4.CreateRuleInput) error {
				validateConfig := v4.ValidateRuleConfig(ctx, s.eventRegistry, input.EventType, input.Namespace)

				return validateConfig(input.Config)
			}); err != nil {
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

			if err := s.invokeLifecycleHooks(ctx, v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindRule,
				Rule: &v4.RuleLifecycleEvent{
					Operation: v4.RuleLifecycleOperationCreate,
					Before:    nil,
					After:     rule,
				},
			}); err != nil {
				return nil, err
			}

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
			current, err := s.adapter.GetRuleForUpdate(ctx, v4.GetRuleForUpdateInput{
				GetRuleInput: v4.GetRuleInput{
					NamespacedID: input.NamespacedID,
				},
			})
			if err != nil {
				return nil, err
			}

			if current == nil {
				return nil, fmt.Errorf("invalid stored rule: missing result")
			}

			if current.DeletedAt != nil {
				return current, nil
			}

			if input.Config != nil || (input.Disabled != nil && !*input.Disabled) {
				if err := input.ValidateWith(func(input v4.UpdateRuleInput) error {
					configuration := current.Config
					if input.Config != nil {
						configuration = *input.Config
					}

					validateConfig := v4.ValidateRuleConfig(ctx, s.eventRegistry, current.EventType, current.Namespace)

					return validateConfig(configuration)
				}); err != nil {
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

			if err := s.invokeLifecycleHooks(ctx, v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindRule,
				Rule: &v4.RuleLifecycleEvent{
					Operation: v4.RuleLifecycleOperationUpdate,
					Before:    current,
					After:     updated,
				},
			}); err != nil {
				return nil, err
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

// DeleteRule preserves historical configuration and revision without republishing on repeated deletion.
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
			current, err := s.adapter.GetRuleForUpdate(ctx, v4.GetRuleForUpdateInput{
				GetRuleInput: input,
			})
			if err != nil {
				return err
			}

			if current == nil {
				return fmt.Errorf("invalid stored rule: missing resource")
			}

			if current.DeletedAt != nil {
				return nil
			}

			if err := s.adapter.DeleteRule(ctx, input); err != nil {
				return err
			}

			deleted, err := s.adapter.GetRule(ctx, input)
			if err != nil {
				return err
			}

			if err := s.invokeLifecycleHooks(ctx, v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindRule,
				Rule: &v4.RuleLifecycleEvent{
					Operation: v4.RuleLifecycleOperationDelete,
					Before:    current,
					After:     deleted,
				},
			}); err != nil {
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
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.rule.id", input.ID),
		),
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
