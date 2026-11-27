package events

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/models"
)

func newTestV4Event() v4.Event {
	return v4.Event{
		NamespacedID: models.NamespacedID{Namespace: "ns", ID: "01J0000000000000000000EVT1"},
		EventType:    v4.EventType{Name: "billing.invoice.created", Version: 1},
		CreatedAt:    time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC),
		Payload:      json.RawMessage(`{"amount":12345678901234567890,"nested":{"a":[1,2]}}`),
		Annotations:  models.Annotations{"source": "test"},
		RuleSnapshot: &v4.RuleSnapshot{
			NamespacedID:  models.NamespacedID{Namespace: "ns", ID: "01J0000000000000000000RULE"},
			Name:          "invoices",
			EventType:     v4.EventType{Name: "billing.invoice.created", Version: 1},
			Revision:      3,
			Configuration: json.RawMessage(`{"channels":["c1"]}`),
		},
		ProviderData: map[string]string{"svix_message_id": "secret"},
	}
}

func marshalJSON(t *testing.T, v any) string {
	t.Helper()

	out, err := json.Marshal(v)
	require.NoError(t, err)

	return string(out)
}

func TestToAPIBillingNotificationEventSummary(t *testing.T) {
	t.Run("maps every field and passes the payload through", func(t *testing.T) {
		// given a stored Event with a rule snapshot and a large number in the payload
		event := v4.EventWithDeliverySummary{
			Event:           newTestV4Event(),
			DeliverySummary: v4.EventDeliverySummary{Pending: 1, Sending: 2, Resending: 3, Success: 4, Failed: 5},
		}

		// when it is mapped
		got, err := ToAPIBillingNotificationEventSummary(event)
		require.NoError(t, err)

		// then the response has the contract shape; numbers keep their written value
		assert.JSONEq(t, `{
			"id": "01J0000000000000000000EVT1",
			"event_type": "v1.billing.invoice.created",
			"created_at": "2026-11-20T10:00:00Z",
			"payload": {"amount": 12345678901234567890, "nested": {"a": [1, 2]}},
			"labels": {"openmeter_source": "test"},
			"rule_snapshot": {
				"name": "invoices",
				"event_type": "v1.billing.invoice.created",
				"revision": 3,
				"configuration": {"channels": ["c1"]}
			},
			"delivery_summary": {"pending": 1, "sending": 2, "resending": 3, "success": 4, "failed": 5}
		}`, marshalJSON(t, got))
	})

	t.Run("a missing rule snapshot is null and missing annotations are empty labels", func(t *testing.T) {
		// given a system Event without a rule snapshot or annotations
		event := newTestV4Event()
		event.RuleSnapshot = nil
		event.Annotations = nil

		// when it is mapped
		got, err := ToAPIBillingNotificationEventSummary(v4.EventWithDeliverySummary{Event: event})
		require.NoError(t, err)

		// then both fields are present
		var body map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(marshalJSON(t, got)), &body))
		assert.JSONEq(t, `null`, string(body["rule_snapshot"]))
		assert.JSONEq(t, `{}`, string(body["labels"]))
	})

	t.Run("an absent payload or snapshot configuration is an empty object", func(t *testing.T) {
		for name, raw := range map[string]json.RawMessage{
			"empty": nil,
			"null":  json.RawMessage(`null`),
		} {
			t.Run(name, func(t *testing.T) {
				event := newTestV4Event()
				event.Payload = raw
				event.RuleSnapshot.Configuration = raw

				got, err := ToAPIBillingNotificationEventSummary(v4.EventWithDeliverySummary{Event: event})
				require.NoError(t, err)

				assert.Equal(t, map[string]any{}, got.Payload)

				snapshot, err := got.RuleSnapshot.Get()
				require.NoError(t, err)
				assert.Equal(t, map[string]any{}, snapshot.Configuration)
			})
		}
	})

	t.Run("a payload that is not an object is an error", func(t *testing.T) {
		for name, payload := range map[string]json.RawMessage{
			"array":  json.RawMessage(`[]`),
			"string": json.RawMessage(`"x"`),
		} {
			t.Run(name, func(t *testing.T) {
				event := newTestV4Event()
				event.Payload = payload

				_, err := ToAPIBillingNotificationEventSummary(v4.EventWithDeliverySummary{Event: event})
				require.Error(t, err)
			})
		}
	})
}

func TestToAPIBillingNotificationEvent(t *testing.T) {
	updatedAt := time.Date(2026, 11, 20, 11, 0, 0, 0, time.UTC)
	nextReconcileAt := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	t.Run("maps delivery statuses and derives the summary from them", func(t *testing.T) {
		// given statuses in several states, one failed with an error and an attempt response
		event := v4.EventWithDeliveryStatuses{
			Event: newTestV4Event(),
			DeliveryStatuses: []v4.EventDeliveryStatus{
				{
					ChannelID:          "ch-failed",
					State:              v4.EventDeliveryStatusStateFailed,
					DispatchGeneration: 2,
					Error:              &v4.StatusError{Code: "http_500", Message: "boom"},
					NextReconcileAt:    &nextReconcileAt,
					UpdatedAt:          updatedAt,
					Attempts: []v4.EventDeliveryAttempt{
						{
							State:        v4.EventDeliveryStatusStateFailed,
							Timestamp:    updatedAt,
							Response:     json.RawMessage(`{"status":500}`),
							ProviderData: map[string]string{"secret": "x"},
						},
						{State: v4.EventDeliveryStatusStateSending, Timestamp: updatedAt},
					},
				},
				{
					ChannelID: "ch-ok",
					State:     v4.EventDeliveryStatusStateSuccess,
					UpdatedAt: updatedAt,
				},
				{ChannelID: "ch-pending", State: v4.EventDeliveryStatusStatePending, UpdatedAt: updatedAt},
			},
		}

		// when it is mapped
		got, err := ToAPIBillingNotificationEvent(event)
		require.NoError(t, err)

		out := marshalJSON(t, got)

		// then the summary counts the statuses
		var body struct {
			DeliverySummary  json.RawMessage   `json:"delivery_summary"`
			DeliveryStatuses []json.RawMessage `json:"delivery_statuses"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &body))
		assert.JSONEq(t, `{"pending":1,"sending":0,"resending":0,"success":1,"failed":1}`, string(body.DeliverySummary))

		// and a failed status carries its error, next reconcile time and attempts
		require.Len(t, body.DeliveryStatuses, 3)
		assert.JSONEq(t, `{
			"channel_id": "ch-failed",
			"state": "failed",
			"dispatch_generation": 2,
			"error": {"code": "http_500", "message": "boom"},
			"next_reconcile_at": "2026-11-20T12:00:00Z",
			"updated_at": "2026-11-20T11:00:00Z",
			"attempts": [
				{"state": "failed", "timestamp": "2026-11-20T11:00:00Z", "response": {"status": 500}},
				{"state": "sending", "timestamp": "2026-11-20T11:00:00Z"}
			]
		}`, string(body.DeliveryStatuses[0]))

		// and nullable fields are null and attempts an empty list when absent
		assert.JSONEq(t, `{
			"channel_id": "ch-ok",
			"state": "success",
			"dispatch_generation": 0,
			"error": null,
			"next_reconcile_at": null,
			"updated_at": "2026-11-20T11:00:00Z",
			"attempts": []
		}`, string(body.DeliveryStatuses[1]))

		// and provider data never appears
		assert.NotContains(t, out, "secret")
		assert.NotContains(t, out, "svix_message_id")
	})

	t.Run("no statuses is an empty list", func(t *testing.T) {
		got, err := ToAPIBillingNotificationEvent(v4.EventWithDeliveryStatuses{Event: newTestV4Event()})
		require.NoError(t, err)

		assert.Contains(t, marshalJSON(t, got), `"delivery_statuses":[]`)
	})

	t.Run("every delivery state maps to its wire value", func(t *testing.T) {
		for _, state := range []v4.EventDeliveryStatusState{
			v4.EventDeliveryStatusStatePending,
			v4.EventDeliveryStatusStateSending,
			v4.EventDeliveryStatusStateSuccess,
			v4.EventDeliveryStatusStateFailed,
			v4.EventDeliveryStatusStateResending,
		} {
			got, err := toAPIBillingNotificationEventDeliveryState(state)
			require.NoError(t, err)
			assert.Equal(t, string(state), string(got))
		}
	})

	t.Run("an unknown delivery state is an error", func(t *testing.T) {
		_, err := ToAPIBillingNotificationEvent(v4.EventWithDeliveryStatuses{
			Event:            newTestV4Event(),
			DeliveryStatuses: []v4.EventDeliveryStatus{{ChannelID: "c", State: "SUCCEEDED"}},
		})
		require.Error(t, err)
	})
}
