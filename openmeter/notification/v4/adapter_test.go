package v4_test

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestCreateEventDeliveryStatusInputValidation(t *testing.T) {
	type test struct {
		name       string
		input      v4.CreateEventDeliveryStatusInput
		wantErrors []string
	}

	tests := []test{
		{
			name: "explicit destination",
			input: v4.CreateEventDeliveryStatusInput{
				DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
				Namespace:          "ns-test",
				EventID:            "event-test",
				ChannelID:          "channel-a",
				State:              v4.EventDeliveryStatusStatePending,
				DispatchGeneration: 1,
			},
		},
		{
			name: "omitted channel id",
			input: v4.CreateEventDeliveryStatusInput{
				DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
				Namespace:          "ns-test",
				EventID:            "event-test",
				State:              v4.EventDeliveryStatusStatePending,
				DispatchGeneration: 1,
			},
			wantErrors: []string{"channel id"},
		},
		{
			name: "empty channel id",
			input: v4.CreateEventDeliveryStatusInput{
				DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
				Namespace:          "ns-test",
				EventID:            "event-test",
				ChannelID:          "",
				State:              v4.EventDeliveryStatusStatePending,
				DispatchGeneration: 1,
			},
			wantErrors: []string{"channel id"},
		},
		{
			name: "caller owns state and generation",
			input: v4.CreateEventDeliveryStatusInput{
				DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
				Namespace:          "ns-test",
				EventID:            "event-test",
				ChannelID:          "channel-a",
				State:              v4.EventDeliveryStatusStateFailed,
				DispatchGeneration: 7,
			},
		},
		{
			name:       "missing fields are not defaulted",
			input:      v4.CreateEventDeliveryStatusInput{},
			wantErrors: []string{"namespace", "event id", "state", "dispatch generation", "dispatch queued at"},
		},
		{
			name: "aggregate invalid fields",
			input: v4.CreateEventDeliveryStatusInput{
				DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
				Namespace:          " \t",
				EventID:            " ",
				ChannelID:          " \t",
				State:              "unsupported",
				DispatchGeneration: 0,
			},
			wantErrors: []string{
				"namespace", "event id", "channel id", "state", "dispatch generation",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.input.Validate()

			if len(tt.wantErrors) == 0 {
				require.NoError(t, err)

				return
			}

			require.Error(t, err)
			require.True(t, models.IsGenericValidationError(err))

			for _, message := range tt.wantErrors {
				require.ErrorContains(t, err, message)
			}
		})
	}
}

func TestUpdateEventDeliveryStatusInputValidation(t *testing.T) {
	id := models.NamespacedID{
		Namespace: "ns-test",
		ID:        "status-test",
	}
	at := time.Date(2026, time.October, 27, 12, 0, 0, 0, time.UTC)

	type test struct {
		name       string
		input      v4.UpdateEventDeliveryStatusInput
		wantErrors []string
	}

	tests := []test{
		{
			name: "set dispatch timestamp",
			input: v4.UpdateEventDeliveryStatusInput{
				NamespacedID:     id,
				DispatchQueuedAt: new(at),
			},
		},
		{
			name: "reject zero dispatch timestamp",
			input: v4.UpdateEventDeliveryStatusInput{
				NamespacedID:     id,
				DispatchQueuedAt: new(time.Time{}),
			},
			wantErrors: []string{"dispatch queued at"},
		},
		{
			name: "clear retry schedule only",
			input: v4.UpdateEventDeliveryStatusInput{
				NamespacedID:     id,
				ClearNextAttempt: true,
			},
		},
		{
			name: "omitted updates",
			input: v4.UpdateEventDeliveryStatusInput{
				NamespacedID: id,
			},
			wantErrors: []string{"at least one field must be provided"},
		},
		{
			name: "state without generation",
			input: v4.UpdateEventDeliveryStatusInput{
				NamespacedID: id,
				State:        new(v4.EventDeliveryStatusStateSuccess),
			},
		},
		{
			name: "generation without state",
			input: v4.UpdateEventDeliveryStatusInput{
				NamespacedID:       id,
				DispatchGeneration: new(2),
			},
		},
		{
			name: "resend fields",
			input: v4.UpdateEventDeliveryStatusInput{
				NamespacedID:       id,
				State:              new(v4.EventDeliveryStatusStateResending),
				Reason:             new(""),
				DispatchGeneration: new(2),
			},
		},
		{
			name: "set reason",
			input: v4.UpdateEventDeliveryStatusInput{
				NamespacedID: id,
				Reason:       new("delivery_timeout"),
			},
		},
		{
			name: "replace collections",
			input: v4.UpdateEventDeliveryStatusInput{
				NamespacedID: id,
				Attempts: &[]v4.EventDeliveryAttempt{
					{
						State:        v4.EventDeliveryStatusStateSuccess,
						Timestamp:    at,
						Response:     json.RawMessage(`{"provider_field":"opaque","truncated":false}`),
						ProviderData: v4.ProviderDataCollection{"svix": {"attempt_id": "attempt-test"}},
					},
				},
				ProviderData: &v4.ProviderDataCollection{"svix": {"dispatch_generation": "1"}, "other": {"key": "value"}},
				Annotations: &models.Annotations{
					"notification.test": true,
				},
			},
		},
		{
			name: "clear collections with empty values",
			input: v4.UpdateEventDeliveryStatusInput{
				NamespacedID: id,
				Attempts:     &[]v4.EventDeliveryAttempt{},
				ProviderData: &v4.ProviderDataCollection{},
				Annotations:  &models.Annotations{},
			},
		},
		{
			name: "clear collections with nil values",
			input: v4.UpdateEventDeliveryStatusInput{
				NamespacedID: id,
				Attempts:     new([]v4.EventDeliveryAttempt),
				ProviderData: new(v4.ProviderDataCollection),
				Annotations:  new(models.Annotations),
			},
		},
		{
			name: "aggregate invalid fields",
			input: v4.UpdateEventDeliveryStatusInput{
				NamespacedID: models.NamespacedID{
					Namespace: " ",
					ID:        "\t",
				},
				State:              new(v4.EventDeliveryStatusState("unsupported")),
				DispatchGeneration: new(0),
				Attempts: &[]v4.EventDeliveryAttempt{
					{
						State:     v4.EventDeliveryStatusStateSuccess,
						Timestamp: at,
					},
					{
						State:    "unsupported",
						Response: json.RawMessage(`{`),
					},
				},
				Annotations: &models.Annotations{
					"invalid": func() {
					},
				},
			},
			wantErrors: []string{
				"namespace", "id", "state", "dispatch generation",
				"attempts[1]", "timestamp", "response", "annotations",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.input.Validate()

			if len(tt.wantErrors) == 0 {
				require.NoError(t, err)

				return
			}

			require.Error(t, err)
			require.True(t, models.IsGenericValidationError(err))

			for _, message := range tt.wantErrors {
				require.ErrorContains(t, err, message)
			}
		})
	}
}

func TestEventDeliveryAttemptValidation(t *testing.T) {
	at := time.Date(2026, time.October, 27, 12, 0, 0, 0, time.UTC)

	type test struct {
		name       string
		attempt    v4.EventDeliveryAttempt
		wantErrors []string
	}

	tests := []test{
		{
			name: "response omitted",
			attempt: v4.EventDeliveryAttempt{
				State:     v4.EventDeliveryStatusStateSuccess,
				Timestamp: at,
			},
		},
		{
			name: "response empty",
			attempt: v4.EventDeliveryAttempt{
				State:     v4.EventDeliveryStatusStateFailed,
				Timestamp: at,
				Response:  json.RawMessage{},
			},
		},
		{
			name: "response is opaque JSON",
			attempt: v4.EventDeliveryAttempt{
				State:     v4.EventDeliveryStatusStateFailed,
				Timestamp: at,
				Response:  json.RawMessage(`"provider response"`),
			},
		},
		{
			name: "null response",
			attempt: v4.EventDeliveryAttempt{
				State:     v4.EventDeliveryStatusStateSuccess,
				Timestamp: at,
				Response:  json.RawMessage(`null`),
			},
		},
		{
			name: "invalid response JSON",
			attempt: v4.EventDeliveryAttempt{
				State:     v4.EventDeliveryStatusStateFailed,
				Timestamp: at,
				Response:  json.RawMessage(`{`),
			},
			wantErrors: []string{"response"},
		},
		{
			name:       "missing state and timestamp",
			attempt:    v4.EventDeliveryAttempt{},
			wantErrors: []string{"state", "timestamp"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.attempt.Validate()

			if len(tt.wantErrors) == 0 {
				require.NoError(t, err)

				return
			}

			require.Error(t, err)
			require.True(t, models.IsGenericValidationError(err))

			for _, message := range tt.wantErrors {
				require.ErrorContains(t, err, message)
			}
		})
	}
}

func TestDeliveryStatusDispatchGenerationBounds(t *testing.T) {
	type test struct {
		name       string
		generation int
		valid      bool
	}

	tests := []test{
		{
			name:       "negative",
			generation: -1,
		},
		{
			name:       "zero",
			generation: 0,
		},
		{
			name:       "initial",
			generation: 1,
			valid:      true,
		},
		{
			name:       "maximum",
			generation: math.MaxInt32,
			valid:      true,
		},
		{
			name:       "overflow",
			generation: math.MaxInt32 + 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			type test struct {
				name  string
				input models.Validator
			}

			inputs := []test{
				{
					name: "create",
					input: v4.CreateEventDeliveryStatusInput{
						DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
						Namespace:          "namespace",
						EventID:            "event",
						ChannelID:          "channel",
						State:              v4.EventDeliveryStatusStatePending,
						DispatchGeneration: tt.generation,
					},
				},
				{
					name: "update",
					input: v4.UpdateEventDeliveryStatusInput{
						NamespacedID: models.NamespacedID{
							Namespace: "namespace",
							ID:        "status",
						},
						DispatchGeneration: new(tt.generation),
					},
				},
			}

			for _, tc := range inputs {
				t.Run(tc.name, func(t *testing.T) {
					err := tc.input.Validate()
					if tt.valid {
						require.NoError(t, err)

						return
					}

					require.ErrorContains(t, err, "dispatch generation")
					require.True(t, models.IsGenericValidationError(err))
				})
			}
		})
	}
}

func TestLockedReadInputValidation(t *testing.T) {
	type test struct {
		name     string
		behavior v4.LockBehavior
		valid    bool
	}

	cases := []test{
		{
			name:  "wait default",
			valid: true,
		},
		{
			name:     "nowait",
			behavior: v4.LockBehaviorNoWait,
			valid:    true,
		},
		{
			name:     "skip locked",
			behavior: v4.LockBehaviorSkipLocked,
			valid:    true,
		},
		{
			name:     "negative",
			behavior: v4.LockBehavior(-1),
		},
		{
			name:     "unknown",
			behavior: v4.LockBehavior(3),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := models.NamespacedID{
				Namespace: "test",
				ID:        "resource",
			}

			type test struct {
				name            string
				validIdentity   models.Validator
				missingIdentity models.Validator
			}

			inputs := []test{
				{
					name: "Channel",
					validIdentity: v4.GetChannelForUpdateInput{
						GetChannelInput: v4.GetChannelInput{
							NamespacedID: id,
						},
						LockBehavior: tc.behavior,
					},
					missingIdentity: v4.GetChannelForUpdateInput{
						LockBehavior: tc.behavior,
					},
				},
				{
					name: "Rule",
					validIdentity: v4.GetRuleForUpdateInput{
						GetRuleInput: v4.GetRuleInput{
							NamespacedID: id,
						},
						LockBehavior: tc.behavior,
					},
					missingIdentity: v4.GetRuleForUpdateInput{
						LockBehavior: tc.behavior,
					},
				},
				{
					name: "Event",
					validIdentity: v4.GetEventForUpdateInput{
						GetEventInput: v4.GetEventInput{
							NamespacedID: id,
						},
						LockBehavior: tc.behavior,
					},
					missingIdentity: v4.GetEventForUpdateInput{
						LockBehavior: tc.behavior,
					},
				},
				{
					name: "EventDeliveryStatus",
					validIdentity: v4.GetEventDeliveryStatusForUpdateInput{
						GetEventDeliveryStatusInput: v4.GetEventDeliveryStatusInput{
							Namespace: id.Namespace,
							EventID:   id.ID,
							ChannelID: "channel",
						},
						LockBehavior: tc.behavior,
					},
					missingIdentity: v4.GetEventDeliveryStatusForUpdateInput{
						LockBehavior: tc.behavior,
					},
				},
			}

			for _, input := range inputs {
				t.Run(input.name, func(t *testing.T) {
					err := input.validIdentity.Validate()
					if tc.valid {
						require.NoError(t, err)
					} else {
						require.ErrorContains(t, err, "invalid lock behavior")
						require.ErrorAs(t, err, new(*models.GenericValidationError))
					}

					err = input.missingIdentity.Validate()
					require.ErrorContains(t, err, "namespace")

					if !tc.valid {
						require.ErrorContains(t, err, "invalid lock behavior")
					}
				})
			}
		})
	}
}

func TestGetResourcesForUpdateInputValidation(t *testing.T) {
	type test struct {
		name      string
		input     v4.GetResourcesForUpdateInput
		wantError string
	}

	cases := []test{
		{
			name: "default wait",
			input: v4.GetResourcesForUpdateInput{
				IDs: []models.NamespacedID{
					{
						Namespace: "test",
						ID:        "a",
					},
					{
						Namespace: "other",
						ID:        "b",
					},
				},
			},
		},
		{
			name: "same id in different namespaces",
			input: v4.GetResourcesForUpdateInput{
				IDs: []models.NamespacedID{
					{
						Namespace: "first",
						ID:        "a",
					},
					{
						Namespace: "second",
						ID:        "a",
					},
				},
			},
		},
		{
			name: "missing namespace",
			input: v4.GetResourcesForUpdateInput{
				IDs: []models.NamespacedID{
					{ID: "a"},
				},
			},
			wantError: "namespace is required",
		},
		{
			name:      "empty ids",
			input:     v4.GetResourcesForUpdateInput{},
			wantError: "resource ids are required",
		},
		{
			name: "blank id",
			input: v4.GetResourcesForUpdateInput{
				IDs: []models.NamespacedID{
					{
						Namespace: "test",
						ID:        " ",
					},
				},
			},
			wantError: "id is required",
		},
		{
			name: "duplicate id",
			input: v4.GetResourcesForUpdateInput{
				IDs: []models.NamespacedID{
					{
						Namespace: "test",
						ID:        "a",
					},
					{
						Namespace: "test",
						ID:        "a",
					},
				},
			},
			wantError: "duplicated",
		},
		{
			name: "invalid behavior",
			input: v4.GetResourcesForUpdateInput{
				IDs: []models.NamespacedID{
					{
						Namespace: "test",
						ID:        "a",
					},
				},
				LockBehavior: v4.LockBehavior(-1),
			},
			wantError: "invalid lock behavior",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.input.Validate()
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
				require.ErrorAs(t, err, new(*models.GenericValidationError))
			}
		})
	}
}

func TestChannelAdapterInputValidation(t *testing.T) {
	now := time.Now().UTC()
	id := models.NamespacedID{
		Namespace: "namespace",
		ID:        "channel",
	}
	type test struct {
		name      string
		input     models.Validator
		wantError bool
	}
	cases := []test{
		{
			name: "create with reconciliation",
			input: v4.CreateChannelAdapterInput{
				CreateChannelInput: v4.CreateChannelInput{
					Namespace:   id.Namespace,
					Name:        "channel",
					ChannelType: v4.ChannelTypeWebhook,
					Config:      v4.WebhookConfig{URL: "https://example.com"},
				},

				Generation:      1,
				ReconcileStatus: v4.ChannelReconcileStatusUnknown,
				ReconcileNextAt: now,
			},
		},
		{
			name: "create missing reconciliation",
			input: v4.CreateChannelAdapterInput{
				CreateChannelInput: v4.CreateChannelInput{
					Namespace:   id.Namespace,
					Name:        "channel",
					ChannelType: v4.ChannelTypeWebhook,
					Config:      v4.WebhookConfig{URL: "https://example.com"},
				},
			},
			wantError: true,
		},
		{
			name: "update preserves operational state",
			input: v4.UpdateChannelAdapterInput{
				UpdateChannelInput: v4.UpdateChannelInput{
					NamespacedID: id,
					Name:         new("changed"),
				},
			},
		},
		{
			name: "partial reconciliation rejected",
			input: v4.UpdateChannelAdapterInput{
				UpdateChannelInput: v4.UpdateChannelInput{
					NamespacedID: id,
					Name:         new("changed"),
				},

				Generation: new(2),
			},
			wantError: true,
		},
		{
			name: "invalid reconciliation values",
			input: v4.UpdateChannelAdapterInput{
				UpdateChannelInput: v4.UpdateChannelInput{
					NamespacedID: id,
					Name:         new("changed"),
				},

				Generation:      new(0),
				ReconcileStatus: new(v4.ChannelReconcileStatus("invalid")),
				ReconcileNextAt: new(time.Time{}),
			},
			wantError: true,
		},
		{
			name: "delete schedules cleanup",
			input: v4.DeleteChannelAdapterInput{
				DeleteChannelInput: v4.DeleteChannelInput{
					NamespacedID: id,
				},

				Generation:      2,
				ReconcileStatus: v4.ChannelReconcileStatusUnknown,
				ReconcileNextAt: now,
			},
		},
		{
			name: "delete missing reconciliation",
			input: v4.DeleteChannelAdapterInput{
				DeleteChannelInput: v4.DeleteChannelInput{
					NamespacedID: id,
				},
			},
			wantError: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.input.Validate()

			if tc.wantError {
				require.Error(t, err)
				require.True(t, models.IsGenericValidationError(err))

				return
			}

			require.NoError(t, err)
		})
	}
}
