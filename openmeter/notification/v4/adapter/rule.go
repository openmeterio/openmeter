package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"

	"github.com/samber/lo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/openmeter/ent/db/notificationrule"
	"github.com/openmeterio/openmeter/openmeter/ent/db/predicate"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	tracexv2 "github.com/openmeterio/openmeter/pkg/framework/tracex/v2"
	"github.com/openmeterio/openmeter/pkg/models"
)

// CreateRule stores opaque configuration and initializes its revision without evaluating it.
func (a *adapter) CreateRule(ctx context.Context, input v4.CreateRuleInput) (*v4.Rule, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.create_rule",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.Rule, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid create rule input: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) (*v4.Rule, error) {
			entity, err := a.db.NotificationRule.Create().
				SetNamespace(input.Namespace).
				SetType(input.EventType.String()).
				SetName(input.Name).
				SetDisabled(input.Disabled).
				SetMetadata(input.Metadata).
				SetConfig(bytes.Clone(input.Config)).
				SetRevision(1).
				Save(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to create rule [namespace=%s]: %w", input.Namespace, err)
			}

			trace.SpanFromContext(ctx).SetAttributes(attribute.String("notification.rule.id", entity.ID))

			return FromDBNotificationRule(entity)
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// GetRule returns stored Rules, including soft-deleted ones.
func (a *adapter) GetRule(ctx context.Context, input v4.GetRuleInput) (*v4.Rule, error) {
	return a.getRule(ctx, getRuleInput{
		GetRuleForUpdateInput: v4.GetRuleForUpdateInput{
			GetRuleInput: input,
		},
	})
}

// GetRuleForUpdate reads and locks the row in the caller's transaction.
func (a *adapter) GetRuleForUpdate(ctx context.Context, input v4.GetRuleForUpdateInput) (*v4.Rule, error) {
	return a.getRule(ctx, getRuleInput{
		GetRuleForUpdateInput: input,
		ForUpdate:             true,
	})
}

// GetRulesForUpdate acquires matching rows in ID order until the caller's transaction ends.
func (a *adapter) GetRulesForUpdate(ctx context.Context, input v4.GetResourcesForUpdateInput) ([]*v4.Rule, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.get_rules_for_update",
		trace.WithAttributes(
			attribute.Int("notification.resource.count", len(input.IDs)),
		),
	).Do2(ctx, func(ctx context.Context) ([]*v4.Rule, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid get rules for update input: %w", err)
		}

		if _, err := entutils.GetDriverFromContext(ctx); err != nil {
			return nil, fmt.Errorf("failed to get rules transaction: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) ([]*v4.Rule, error) {
			predicates := lo.Map(input.IDs, func(id models.NamespacedID, _ int) predicate.NotificationRule {
				return notificationrule.And(
					notificationrule.Namespace(id.Namespace),
					notificationrule.ID(id.ID),
				)
			})

			entities, err := a.db.NotificationRule.Query().
				Where(
					notificationrule.Or(predicates...),
				).
				Order(notificationrule.ByID()).
				ForUpdate(toLockOptions(input.LockBehavior)...).
				All(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to get rules for update: %w", err)
			}

			result := make([]*v4.Rule, 0, len(entities))
			for _, entity := range entities {
				resource, err := FromDBNotificationRule(entity)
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

type getRuleInput struct {
	v4.GetRuleForUpdateInput

	ForUpdate bool
}

func (a *adapter) getRule(ctx context.Context, input getRuleInput) (*v4.Rule, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.get_rule",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.rule.id", input.ID),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.Rule, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid get rule input: %w", err)
		}

		if input.ForUpdate {
			if _, err := entutils.GetDriverFromContext(ctx); err != nil {
				return nil, fmt.Errorf("failed to get rule transaction: %w", err)
			}
		}

		fn := func(ctx context.Context, a *adapter) (*v4.Rule, error) {
			query := a.db.NotificationRule.Query().Where(
				notificationrule.Namespace(input.Namespace),
				notificationrule.ID(input.ID),
			)

			if input.ForUpdate {
				query = query.ForUpdate(toLockOptions(input.LockBehavior)...)
			}

			entity, err := query.Only(ctx)

			switch {
			case entdb.IsNotFound(err) && input.ForUpdate && input.LockBehavior == v4.LockBehaviorSkipLocked:
				return nil, nil
			case entdb.IsNotFound(err):
				return nil, models.NewGenericNotFoundError(
					fmt.Errorf("rule not found [namespace=%s id=%s]: %w", input.Namespace, input.ID, err),
				)
			case err != nil:
				return nil, fmt.Errorf("failed to get rule [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			return FromDBNotificationRule(entity)
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// UpdateRule persists supplied fields and advances the revision in the same update.
func (a *adapter) UpdateRule(ctx context.Context, input v4.UpdateRuleInput) (*v4.Rule, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.update_rule",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.rule.id", input.ID),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.Rule, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid update rule input: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) (*v4.Rule, error) {
			entity, err := a.db.NotificationRule.Query().Where(
				notificationrule.Namespace(input.Namespace),
				notificationrule.ID(input.ID),
			).ForUpdate().Only(ctx)

			switch {
			case entdb.IsNotFound(err):
				return nil, models.NewGenericNotFoundError(
					fmt.Errorf("rule not found [namespace=%s id=%s]: %w", input.Namespace, input.ID, err),
				)
			case err != nil:
				return nil, fmt.Errorf("failed to get rule [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			if entity.DeletedAt != nil {
				return FromDBNotificationRule(entity)
			}

			update := a.db.NotificationRule.UpdateOneID(entity.ID).
				Where(notificationrule.Namespace(input.Namespace)).
				AddRevision(1)

			if input.Name != nil {
				update.SetName(*input.Name)
			}

			if input.Disabled != nil {
				update.SetDisabled(*input.Disabled)
			}

			if input.Metadata != nil {
				update.SetMetadata(*input.Metadata)
			}

			if input.Config != nil {
				update.SetConfig(bytes.Clone(*input.Config))
			}

			entity, err = update.Save(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to update rule [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			return FromDBNotificationRule(entity)
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// DeleteRule soft-deletes once without modifying configuration, revision or related Events.
func (a *adapter) DeleteRule(ctx context.Context, input v4.DeleteRuleInput) error {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.delete_rule",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.rule.id", input.ID),
		),
	).Do(ctx, func(ctx context.Context) error {
		if err := input.Validate(); err != nil {
			return fmt.Errorf("invalid delete rule input: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) error {
			entity, err := a.db.NotificationRule.Query().Where(
				notificationrule.Namespace(input.Namespace),
				notificationrule.ID(input.ID),
			).ForUpdate().Only(ctx)

			switch {
			case entdb.IsNotFound(err):
				return models.NewGenericNotFoundError(
					fmt.Errorf("rule not found [namespace=%s id=%s]: %w", input.Namespace, input.ID, err),
				)
			case err != nil:
				return fmt.Errorf("failed to get rule [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			if entity.DeletedAt != nil {
				return nil
			}

			err = a.db.NotificationRule.UpdateOneID(entity.ID).
				Where(notificationrule.Namespace(input.Namespace)).
				SetDeletedAt(clock.Now()).Exec(ctx)
			if err != nil {
				return fmt.Errorf("failed to delete rule [namespace=%s id=%s]: %w", input.Namespace, input.ID, err)
			}

			return nil
		}

		return entutils.TransactingRepoWithNoValue(ctx, a, fn)
	})
}

// ListRules applies filters within one namespace using created-at/ID cursor pagination.
func (a *adapter) ListRules(ctx context.Context, input v4.ListRulesInput) (*v4.ListRulesResult, error) {
	return tracexv2.NewSpan(
		a.tracer,
		"notification.adapter.list_rules",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.ListRulesResult, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid list rules input: %w", err)
		}

		fn := func(ctx context.Context, a *adapter) (*v4.ListRulesResult, error) {
			query := a.db.NotificationRule.Query().Where(notificationrule.Namespace(input.Namespace))
			query = filter.ApplyToQuery(query, input.EventType, notificationrule.FieldType)
			query = filter.ApplyToQuery(query, input.Disabled, notificationrule.FieldDisabled)

			if input.Deleted != nil && input.Deleted.Eq != nil {
				switch *input.Deleted.Eq {
				case true:
					query = query.Where(notificationrule.DeletedAtNotNil())
				case false:
					query = query.Where(notificationrule.DeletedAtIsNil())
				}
			}

			if input.Limit != nil {
				query = query.Limit(*input.Limit)
			}

			page, err := query.Cursor(ctx, input.Cursor)
			if err != nil {
				return nil, fmt.Errorf("failed to list rules [namespace=%s]: %w", input.Namespace, err)
			}

			result := &v4.ListRulesResult{
				Items:      make([]v4.Rule, 0, len(page.Items)),
				NextCursor: page.NextCursor,
			}

			for _, entity := range page.Items {
				rule, err := FromDBNotificationRule(entity)
				if err != nil {
					return nil, err
				}

				result.Items = append(result.Items, *rule)
			}

			return result, nil
		}

		return entutils.TransactingRepo(ctx, a, fn)
	})
}

// FromDBNotificationRule preserves domain-owned JSON and requires a canonical Event type.
func FromDBNotificationRule(entity *entdb.NotificationRule) (*v4.Rule, error) {
	eventType, err := v4.ParseEventType(entity.Type)
	if err != nil {
		return nil, fmt.Errorf("invalid stored rule event type [namespace=%s id=%s]: %w", entity.Namespace, entity.ID, err)
	}

	if !json.Valid(entity.Config) {
		return nil, fmt.Errorf("invalid stored rule configuration [namespace=%s id=%s]: expected valid JSON", entity.Namespace, entity.ID)
	}

	if entity.Revision < 1 || entity.Revision > math.MaxInt32 {
		return nil, fmt.Errorf("invalid stored rule revision [namespace=%s id=%s]: must be between 1 and 2147483647", entity.Namespace, entity.ID)
	}

	managed := models.ManagedModel{
		CreatedAt: entity.CreatedAt.UTC(),
		UpdatedAt: entity.UpdatedAt.UTC(),
	}
	if entity.DeletedAt != nil {
		managed.DeletedAt = new(entity.DeletedAt.UTC())
	}

	return &v4.Rule{
		NamespacedID: models.NamespacedID{
			Namespace: entity.Namespace,
			ID:        entity.ID,
		},
		ManagedModel: managed,
		Name:         entity.Name,
		EventType:    eventType,
		Config:       bytes.Clone(entity.Config),
		Disabled:     entity.Disabled,
		Revision:     entity.Revision,
		Metadata:     maps.Clone(entity.Metadata),
		Annotations:  maps.Clone(entity.Annotations),
	}, nil
}
