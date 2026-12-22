package v4_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestLifecycleEventValidation(t *testing.T) {
	id := models.NamespacedID{
		Namespace: "ns",
		ID:        "resource",
	}
	channel := &v4.WebhookChannel{NamespacedID: id}
	rule := &v4.Rule{NamespacedID: id}
	deletedChannel := *channel
	deletedChannel.DeletedAt = new(time.Now())
	deletedRule := *rule
	deletedRule.DeletedAt = new(time.Now())
	event := &v4.Event{NamespacedID: id}
	state := &v4.EventLifecycleState{
		Event: event,
		DeliveryStatuses: []v4.EventDeliveryStatus{
			{
				NamespacedID: models.NamespacedID{
					Namespace: "ns",
					ID:        "delivery",
				},
				EventID:   id.ID,
				ChannelID: "channel",
			},
		},
	}
	var nilChannel *v4.WebhookChannel

	type test struct {
		name      string
		event     v4.LifecycleEvent
		wantError string
	}

	cases := []test{
		{
			name: "missing payload",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindChannel,
			},
			wantError: "channel lifecycle payload",
		},
		{
			name: "unknown kind",
			event: v4.LifecycleEvent{
				Kind: "unknown",
			},
			wantError: "invalid lifecycle event kind",
		},
		{
			name: "mismatch",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindChannel,
				Rule: &v4.RuleLifecycleEvent{},
			},
			wantError: "channel lifecycle payload",
		},
		{
			name: "multiple payloads",
			event: v4.LifecycleEvent{
				Kind:    v4.LifecycleEventKindChannel,
				Channel: &v4.ChannelLifecycleEvent{},
				Rule:    &v4.RuleLifecycleEvent{},
			},
			wantError: "exactly one",
		},
		{
			name: "channel create",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindChannel,
				Channel: &v4.ChannelLifecycleEvent{
					Operation: v4.ChannelLifecycleOperationCreate,
					After:     channel,
				},
			},
		},
		{
			name: "channel update",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindChannel,
				Channel: &v4.ChannelLifecycleEvent{
					Operation: v4.ChannelLifecycleOperationUpdate,
					Before:    channel,
					After:     channel,
				},
			},
		},
		{
			name: "channel delete",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindChannel,
				Channel: &v4.ChannelLifecycleEvent{
					Operation: v4.ChannelLifecycleOperationDelete,
					Before:    channel,
					After:     &deletedChannel,
				},
			},
		},
		{
			name: "typed nil",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindChannel,
				Channel: &v4.ChannelLifecycleEvent{
					Operation: v4.ChannelLifecycleOperationCreate,
					After:     nilChannel,
				},
			},
			wantError: "after state",
		},
		{
			name: "missing before",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindChannel,
				Channel: &v4.ChannelLifecycleEvent{
					Operation: v4.ChannelLifecycleOperationUpdate,
					After:     channel,
				},
			},
			wantError: "before state",
		},
		{
			name: "create with before",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindChannel,
				Channel: &v4.ChannelLifecycleEvent{
					Operation: v4.ChannelLifecycleOperationCreate,
					Before:    channel,
					After:     channel,
				},
			},
			wantError: "must not have before",
		},
		{
			name: "rule create",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindRule,
				Rule: &v4.RuleLifecycleEvent{
					Operation: v4.RuleLifecycleOperationCreate,
					After:     rule,
				},
			},
		},
		{
			name: "rule update",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindRule,
				Rule: &v4.RuleLifecycleEvent{
					Operation: v4.RuleLifecycleOperationUpdate,
					Before:    rule,
					After:     rule,
				},
			},
		},
		{
			name: "rule delete",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindRule,
				Rule: &v4.RuleLifecycleEvent{
					Operation: v4.RuleLifecycleOperationDelete,
					Before:    rule,
					After:     &deletedRule,
				},
			},
		},
		{
			name: "delete without timestamp",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindRule,
				Rule: &v4.RuleLifecycleEvent{
					Operation: v4.RuleLifecycleOperationDelete,
					Before:    rule,
					After:     rule,
				},
			},
			wantError: "deletion timestamp",
		},
		{
			name: "invalid operation",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindRule,
				Rule: &v4.RuleLifecycleEvent{
					Operation: "resend",
					Before:    rule,
					After:     rule,
				},
			},
			wantError: "invalid rule lifecycle operation",
		},
		{
			name: "channel rejects resend",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindChannel,
				Channel: &v4.ChannelLifecycleEvent{
					Operation: "resend",
					Before:    channel,
					After:     channel,
				},
			},
			wantError: "invalid channel lifecycle operation",
		},
		{
			name: "event rejects update",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindEvent,
				Event: &v4.EventLifecycleEvent{
					Operation: "update",
					Before:    state,
					After:     state,
				},
			},
			wantError: "invalid event lifecycle operation",
		},
		{
			name: "event create",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindEvent,
				Event: &v4.EventLifecycleEvent{
					Operation: v4.EventLifecycleOperationCreate,
					After:     state,
				},
			},
		},
		{
			name: "event resend",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindEvent,
				Event: &v4.EventLifecycleEvent{
					Operation: v4.EventLifecycleOperationResend,
					Before:    state,
					After:     state,
				},
			},
		},
		{
			name: "resend missing before",
			event: v4.LifecycleEvent{
				Kind: v4.LifecycleEventKindEvent,
				Event: &v4.EventLifecycleEvent{
					Operation: v4.EventLifecycleOperationResend,
					After:     state,
				},
			},
			wantError: "requires before",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.event.Validate()
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
				require.ErrorAs(t, err, new(*models.GenericValidationError))
			}
		})
	}
}

func TestLifecycleEventClone(t *testing.T) {
	source := &v4.EventLifecycleState{
		Event: &v4.Event{
			Payload:      json.RawMessage(`{"value":1}`),
			ProviderData: v4.ProviderDataCollection{"provider": {"id": "original"}},
			Annotations:  models.Annotations{"nested": map[string]any{"value": "original"}},
		},
		DeliveryStatuses: []v4.EventDeliveryStatus{
			{
				ProviderData: v4.ProviderDataCollection{"provider": {"id": "original"}},
				Attempts: []v4.EventDeliveryAttempt{
					{Response: json.RawMessage(`{"value":1}`)},
				},
			},
		},
	}
	event := v4.LifecycleEvent{
		Kind: v4.LifecycleEventKindEvent,
		Event: &v4.EventLifecycleEvent{
			Operation: v4.EventLifecycleOperationResend,
			Before:    source,
			After:     source,
		},
	}
	cloned, err := event.Clone()
	require.NoError(t, err)

	cloned.Event.After.Event.Payload[0] = '!'
	cloned.Event.After.Event.ProviderData["provider"]["id"] = "changed"
	cloned.Event.After.Event.Annotations["nested"].(map[string]any)["value"] = "changed"
	cloned.Event.After.DeliveryStatuses[0].Attempts[0].Response[0] = '!'
	cloned.Event.After.DeliveryStatuses[0].ProviderData["provider"]["id"] = "changed"

	require.Equal(t, byte('{'), source.Event.Payload[0])
	require.Equal(t, "original", source.Event.ProviderData["provider"]["id"])
	require.Equal(t, "original", source.Event.Annotations["nested"].(map[string]any)["value"])
	require.Equal(t, byte('{'), source.DeliveryStatuses[0].Attempts[0].Response[0])
	require.Equal(t, "original", source.DeliveryStatuses[0].ProviderData["provider"]["id"])
	require.Equal(t, byte('{'), cloned.Event.Before.Event.Payload[0])
}

func TestEventLifecycleStateValidation(t *testing.T) {
	event := &v4.Event{
		NamespacedID: models.NamespacedID{
			Namespace: "ns",
			ID:        "event",
		},
	}
	valid := v4.EventDeliveryStatus{
		NamespacedID: models.NamespacedID{
			Namespace: "ns",
			ID:        "delivery",
		},
		EventID:   "event",
		ChannelID: "channel",
	}
	foreign := valid
	foreign.Namespace = "other"
	missingChannel := valid
	missingChannel.ChannelID = ""

	type test struct {
		name      string
		state     v4.EventLifecycleState
		wantError string
	}

	cases := []test{
		{
			name:      "missing event",
			state:     v4.EventLifecycleState{},
			wantError: "event is required",
		},
		{
			name:  "no destinations",
			state: v4.EventLifecycleState{Event: event},
		},
		{
			name: "matching destination",
			state: v4.EventLifecycleState{
				Event:            event,
				DeliveryStatuses: []v4.EventDeliveryStatus{valid},
			},
		},
		{
			name: "foreign namespace",
			state: v4.EventLifecycleState{
				Event:            event,
				DeliveryStatuses: []v4.EventDeliveryStatus{foreign},
			},
			wantError: "destination must belong to the event",
		},
		{
			name: "missing channel",
			state: v4.EventLifecycleState{
				Event:            event,
				DeliveryStatuses: []v4.EventDeliveryStatus{missingChannel},
			},
			wantError: "destination must belong to the event",
		},
		{
			name: "duplicate destination",
			state: v4.EventLifecycleState{
				Event:            event,
				DeliveryStatuses: []v4.EventDeliveryStatus{valid, valid},
			},
			wantError: "duplicate delivery destination",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.state.Validate()

			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
		})
	}
}
