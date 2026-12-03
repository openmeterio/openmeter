package notification

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/entitlement/snapshot"
	"github.com/openmeterio/openmeter/openmeter/notification"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/pkg/convert"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type EntitlementResetHandlerTestSuite struct {
	BalanceNotificaiontHandlerTestSuite
}

// setupResetNamespace creates a fresh namespace with the balance threshold rule from setupNamespace
// and the given number of enabled reset rules without feature filters.
func (s *EntitlementResetHandlerTestSuite) setupResetNamespace(ctx context.Context, t *testing.T, resetRules int) []notification.Rule {
	t.Helper()

	s.setupNamespace(ctx, t)

	rules := make([]notification.Rule, 0, resetRules)

	for i := range resetRules {
		in := NewCreateRuleInput(s.namespace, fmt.Sprintf("EntitlementReset%d", i), s.channel.ID)
		in.Type = notification.EventTypeEntitlementReset
		in.Config = notification.RuleConfig{
			RuleConfigMeta:   notification.RuleConfigMeta{Type: notification.EventTypeEntitlementReset},
			EntitlementReset: &notification.EntitlementResetRuleConfig{},
		}

		rule, err := s.Env.Notification().CreateRule(ctx, in)
		require.NoError(t, err)

		rules = append(rules, *rule)
	}

	return rules
}

func (s *EntitlementResetHandlerTestSuite) newResetSnapshot(f feature.Feature, entitlementID string, period timeutil.ClosedPeriod) snapshot.SnapshotEvent {
	event := NewBalanceSnapshotEvent(BalanceSnapshotEventInput{
		Feature: f,
		Value: snapshot.EntitlementValue{
			Balance:                   convert.ToPointer(100.0),
			Usage:                     convert.ToPointer(0.0),
			TotalAvailableGrantAmount: convert.ToPointer(100.0),
		},
		Namespace: s.namespace,
	})

	event.Operation = snapshot.ValueOperationReset
	event.Entitlement.ID = entitlementID
	event.Entitlement.CurrentUsagePeriod = &period
	event.Entitlement.MeasureUsageFrom = &period.From
	event.Entitlement.LastReset = &period.From
	event.CurrentUsagePeriod = &period

	return event
}

func (s *EntitlementResetHandlerTestSuite) listResetEvents(ctx context.Context, t *testing.T) []notification.Event {
	t.Helper()

	events, err := s.Env.Notification().ListEvents(ctx, notification.ListEventsInput{
		Namespaces: []string{s.namespace},
		Type:       &filter.FilterString{Eq: lo.ToPtr(string(notification.EventTypeEntitlementReset))},
	})
	require.NoError(t, err)

	return events.Items
}

func (s *EntitlementResetHandlerTestSuite) TestDeduplication(ctx context.Context, t *testing.T) {
	period := timeutil.ClosedPeriod{
		From: time.Now().Add(-time.Minute).Truncate(time.Second),
		To:   time.Now().Add(24 * time.Hour).Truncate(time.Second),
	}

	t.Run("entitlements resetting at the same time each get an event", func(t *testing.T) {
		// given two entitlements of different features with the same usage period
		s.setupResetNamespace(ctx, t, 1)

		other, err := s.Env.Feature().CreateFeature(ctx, feature.CreateFeatureInputs{
			Name:                "Other feature",
			Key:                 "other_feature",
			Namespace:           s.namespace,
			MeterID:             s.feature.MeterID,
			MeterGroupByFilters: s.feature.MeterGroupByFilters,
		})
		require.NoError(t, err)

		// when both reset
		require.NoError(t, s.handler.Handle(ctx, s.newResetSnapshot(s.feature, ulid.Make().String(), period)))
		require.NoError(t, s.handler.Handle(ctx, s.newResetSnapshot(other, ulid.Make().String(), period)))

		// then both get a reset event
		require.Len(t, s.listResetEvents(ctx, t), 2)
	})

	t.Run("unrelated event in the period does not suppress the reset", func(t *testing.T) {
		// given a balance threshold event for entitlement A in the current period
		s.setupResetNamespace(ctx, t, 1)

		thresholdEvent := NewBalanceSnapshotEvent(BalanceSnapshotEventInput{
			Feature: s.feature,
			Value: snapshot.EntitlementValue{
				Balance:                   convert.ToPointer(4.0),
				Usage:                     convert.ToPointer(96.0),
				TotalAvailableGrantAmount: convert.ToPointer(100.0),
			},
			Namespace: s.namespace,
		})
		thresholdEvent.Entitlement.CurrentUsagePeriod = &period
		require.NoError(t, s.handler.Handle(ctx, thresholdEvent))

		// when entitlement B resets
		entitlementB := ulid.Make().String()
		require.NoError(t, s.handler.Handle(ctx, s.newResetSnapshot(s.feature, entitlementB, period)))

		// then B gets a reset event
		events := s.listResetEvents(ctx, t)
		require.Len(t, events, 1)
		require.Equal(t, entitlementB, events[0].Payload.EntitlementReset.Entitlement.Id)
	})

	t.Run("each matching rule gets an event", func(t *testing.T) {
		// given two reset rules
		rules := s.setupResetNamespace(ctx, t, 2)

		// when one entitlement resets
		require.NoError(t, s.handler.Handle(ctx, s.newResetSnapshot(s.feature, ulid.Make().String(), period)))

		// then each rule gets its own event
		events := s.listResetEvents(ctx, t)
		require.ElementsMatch(t,
			[]string{rules[0].ID, rules[1].ID},
			lo.Map(events, func(e notification.Event, _ int) string { return e.Rule.ID }),
		)
	})

	t.Run("redelivered reset snapshot is idempotent", func(t *testing.T) {
		// given a handled reset snapshot
		s.setupResetNamespace(ctx, t, 1)

		event := s.newResetSnapshot(s.feature, ulid.Make().String(), period)
		require.NoError(t, s.handler.Handle(ctx, event))

		// when it is delivered again
		require.NoError(t, s.handler.Handle(ctx, event))

		// then there is still one reset event
		require.Len(t, s.listResetEvents(ctx, t), 1)
	})

	for _, test := range []struct {
		name       string
		subjectKey string
	}{
		{name: "changed subject attribution", subjectKey: "updated-subject"},
		{name: "removed subject attribution"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// given a reset that has already notified its rule
			s.setupResetNamespace(ctx, t, 1)
			event := s.newResetSnapshot(s.feature, ulid.Make().String(), period)
			originalSubjectKey := event.Subject.Key
			require.NoError(t, s.handler.Handle(ctx, event))

			// when the balance worker regenerates the same reset with current attribution
			event.Subject.Key = test.subjectKey
			require.NoError(t, s.handler.Handle(ctx, event))

			// then the reset stays deduplicated and retains its original subject annotation
			events := s.listResetEvents(ctx, t)
			require.Len(t, events, 1)
			require.Equal(t, originalSubjectKey, events[0].Annotations[notification.AnnotationEventSubjectKey])
			require.Equal(t, originalSubjectKey, events[0].Payload.EntitlementReset.Subject.Key)
		})
	}

	t.Run("reset in the next period creates a new event", func(t *testing.T) {
		// given a handled reset for period P
		s.setupResetNamespace(ctx, t, 1)

		entitlementID := ulid.Make().String()
		require.NoError(t, s.handler.Handle(ctx, s.newResetSnapshot(s.feature, entitlementID, period)))

		// when the same entitlement resets again with a new period, as a manual reset does
		next := timeutil.ClosedPeriod{From: period.From.Add(30 * time.Second), To: period.To}
		require.NoError(t, s.handler.Handle(ctx, s.newResetSnapshot(s.feature, entitlementID, next)))

		// then both resets have an event
		require.Len(t, s.listResetEvents(ctx, t), 2)
	})
}
