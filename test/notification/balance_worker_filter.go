package notification

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/filters"
	"github.com/openmeterio/openmeter/openmeter/entitlement/snapshot"
	"github.com/openmeterio/openmeter/openmeter/notification"
)

func (s *BalanceNotificaiontHandlerTestSuite) TestBalanceWorkerFilter(ctx context.Context, t *testing.T) {
	for _, test := range []struct {
		name            string
		ruleType        notification.EventType
		featureScope    string
		disabled        bool
		operation       snapshot.ValueOperationType
		wantNamespace   bool
		wantEntitlement bool
	}{
		{
			name:            "reset rule without feature scope",
			ruleType:        notification.EventTypeEntitlementReset,
			operation:       snapshot.ValueOperationReset,
			wantNamespace:   true,
			wantEntitlement: true,
		},
		{
			name:            "reset rule with matching feature ID",
			ruleType:        notification.EventTypeEntitlementReset,
			featureScope:    "id",
			operation:       snapshot.ValueOperationReset,
			wantNamespace:   true,
			wantEntitlement: true,
		},
		{
			name:            "reset rule with historical feature key",
			ruleType:        notification.EventTypeEntitlementReset,
			featureScope:    "legacy-key",
			operation:       snapshot.ValueOperationReset,
			wantNamespace:   true,
			wantEntitlement: true,
		},
		{
			name:          "reset rule excludes another feature",
			ruleType:      notification.EventTypeEntitlementReset,
			featureScope:  "other",
			operation:     snapshot.ValueOperationReset,
			wantNamespace: true,
		},
		{
			name:      "disabled reset rule is ignored",
			ruleType:  notification.EventTypeEntitlementReset,
			disabled:  true,
			operation: snapshot.ValueOperationReset,
		},
		{
			name:          "reset rule does not select usage updates",
			ruleType:      notification.EventTypeEntitlementReset,
			operation:     snapshot.ValueOperationUpdate,
			wantNamespace: true,
		},
		{
			name:          "reset rule does not select deletions",
			ruleType:      notification.EventTypeEntitlementReset,
			operation:     snapshot.ValueOperationDelete,
			wantNamespace: true,
		},
		{
			name:            "balance rule still selects usage updates",
			ruleType:        notification.EventTypeBalanceThreshold,
			featureScope:    "id",
			operation:       snapshot.ValueOperationUpdate,
			wantNamespace:   true,
			wantEntitlement: true,
		},
		{
			name:            "balance rule still selects resets",
			ruleType:        notification.EventTypeBalanceThreshold,
			featureScope:    "id",
			operation:       snapshot.ValueOperationReset,
			wantNamespace:   true,
			wantEntitlement: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			// given a namespace containing only the rule under test, with no implicit balance rule
			s.setupNamespace(ctx, t)
			require.NoError(t, s.Env.Notification().DeleteRule(ctx, notification.DeleteRuleInput{
				Namespace: s.namespace,
				ID:        s.rule.ID,
			}))

			var features []string
			switch test.featureScope {
			case "id", "other":
				features = []string{s.feature.ID}
			case "legacy-key":
				features = []string{s.feature.Key}
			}

			input := NewCreateRuleInput(s.namespace, test.name, s.channel.ID)
			input.Type = test.ruleType
			input.Disabled = test.disabled
			if test.ruleType == notification.EventTypeEntitlementReset {
				input.Config = notification.RuleConfig{
					RuleConfigMeta:   notification.RuleConfigMeta{Type: notification.EventTypeEntitlementReset},
					EntitlementReset: &notification.EntitlementResetRuleConfig{Features: features},
				}
			} else {
				input.Config = newBalanceThresholdRuleConfig(features...)
			}

			if test.featureScope == "legacy-key" {
				// Service writes normalize keys to IDs; preserve a historical key through the repository.
				_, err := s.Env.NotificationRepo().CreateRule(ctx, input)
				require.NoError(t, err)
			} else {
				_, err := s.Env.Notification().CreateRule(ctx, input)
				require.NoError(t, err)
			}

			workerFilter, err := filters.NewNotificationsFilter(filters.NotificationsFilterConfig{
				NotificationService: s.Env.Notification(),
				CacheTTL:            time.Minute,
				CacheSize:           1,
			})
			require.NoError(t, err)

			event := NewBalanceSnapshotEvent(BalanceSnapshotEventInput{Feature: s.feature, Namespace: s.namespace})
			if test.featureScope == "other" {
				event.Entitlement.FeatureID = "other-feature-id"
				event.Entitlement.FeatureKey = "other-feature-key"
			}

			// when the balance worker checks both gates before creating a snapshot
			namespaceInScope, err := workerFilter.IsNamespaceInScope(ctx, s.namespace)
			require.NoError(t, err)

			entitlementInScope, err := workerFilter.IsEntitlementInScope(ctx, filters.EntitlementFilterRequest{
				Entitlement: event.Entitlement,
				EventAt:     time.Now(),
				Operation:   test.operation,
			})
			require.NoError(t, err)

			// then reset rules independently admit matching resets while retaining feature and operation scope
			require.Equal(t, test.wantNamespace, namespaceInScope, "namespace scope")
			require.Equal(t, test.wantEntitlement, entitlementInScope, "entitlement scope")
		})
	}
}
