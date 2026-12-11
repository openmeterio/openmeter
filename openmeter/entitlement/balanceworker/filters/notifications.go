package filters

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/entitlement/snapshot"
	"github.com/openmeterio/openmeter/openmeter/notification"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/lrux"
	"github.com/openmeterio/openmeter/pkg/models"
)

var _ models.Validator = (*NotificationsFilterConfig)(nil)

type NotificationsFilterConfig struct {
	NotificationService notification.Service
	CacheTTL            time.Duration
	CacheSize           int
}

func (c NotificationsFilterConfig) Validate() error {
	if c.NotificationService == nil {
		return fmt.Errorf("notificationService is required")
	}

	if c.CacheTTL <= 0 {
		return fmt.Errorf("cache ttl must be positive")
	}

	if c.CacheSize <= 0 {
		return fmt.Errorf("cache size must be positive")
	}

	return nil
}

var _ Filter = (*NotificationsFilter)(nil)

type NotificationsFilter struct {
	notificationService notification.Service

	ruleCache *lrux.CacheWithItemTTL[string, []notification.Rule]
}

func NewNotificationsFilter(cfg NotificationsFilterConfig) (NamedFilter, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	filter := &NotificationsFilter{
		notificationService: cfg.NotificationService,
	}

	ruleCache, err := lrux.NewCacheWithItemTTL(cfg.CacheSize, filter.fetchRulesForNamespace, lrux.WithTTL(cfg.CacheTTL))
	if err != nil {
		return nil, err
	}

	filter.ruleCache = ruleCache

	return filter, nil
}

func (f *NotificationsFilter) Name() string {
	return "notification_rules"
}

func (f *NotificationsFilter) IsNamespaceInScope(ctx context.Context, namespace string) (bool, error) {
	rules, err := f.ruleCache.Get(ctx, namespace)
	if err != nil {
		return false, err
	}

	return len(rules) > 0, nil
}

func (f *NotificationsFilter) IsEntitlementInScope(ctx context.Context, req EntitlementFilterRequest) (bool, error) {
	if err := req.Validate(); err != nil {
		return false, err
	}

	rules, err := f.ruleCache.Get(ctx, req.Entitlement.Namespace)
	if err != nil {
		return false, err
	}

	for _, rule := range rules {
		var features []string
		switch {
		case rule.Config.BalanceThreshold != nil:
			features = rule.Config.BalanceThreshold.Features
		case rule.Config.EntitlementReset != nil && req.Operation == snapshot.ValueOperationReset:
			// Reset-only rules need snapshots even when no balance-threshold rule matches.
			features = rule.Config.EntitlementReset.Features
		default:
			continue
		}

		if len(features) == 0 {
			// Active for all features => entitlement is in scope
			return true, nil
		}

		if slices.Contains(features, req.Entitlement.FeatureKey) {
			return true, nil
		}

		if slices.Contains(features, req.Entitlement.FeatureID) {
			return true, nil
		}
	}

	return false, nil
}

func (f *NotificationsFilter) fetchRulesForNamespace(ctx context.Context, namespace string) ([]notification.Rule, error) {
	rulesPage, err := f.notificationService.ListRules(ctx, notification.ListRulesInput{
		Namespace: namespace,
		Type: &filter.FilterString{In: lo.ToPtr([]string{
			string(notification.EventTypeBalanceThreshold),
			string(notification.EventTypeEntitlementReset),
		})},
		Disabled: &filter.FilterBoolean{Eq: lo.ToPtr(false)},
	})
	if err != nil {
		return nil, err
	}

	return rulesPage.Items, nil
}
