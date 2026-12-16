package v4_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
)

func TestUpdateChannelInputValidateWith(t *testing.T) {
	input := v4.UpdateChannelInput{
		NamespacedID: models.NamespacedID{
			Namespace: "ns-test",
			ID:        "channel-test",
		},
		Name: new("updated"),
	}
	first := errors.New("first validation failure")
	second := errors.New("second validation failure")

	type test struct {
		name     string
		failures []error
	}

	tests := []test{
		{
			name: "no validators",
		},
		{
			name:     "accepted input",
			failures: []error{nil},
		},
		{
			name:     "collect all failures",
			failures: []error{first, nil, second},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Given custom validators, each receives the input even if an earlier callback failed.
			calls := 0
			validators := make([]models.ValidatorFunc[v4.UpdateChannelInput], 0, len(tt.failures))
			for _, failure := range tt.failures {
				validators = append(validators, func(actual v4.UpdateChannelInput) error {
					calls++
					require.Equal(t, input, actual)

					return failure
				})
			}

			err := input.ValidateWith(validators...)
			require.Equal(t, len(tt.failures), calls)

			expected := errors.Join(tt.failures...)
			if expected == nil {
				require.NoError(t, err)

				return
			}

			require.ErrorAs(t, err, new(*models.GenericValidationError))

			for _, failure := range tt.failures {
				if failure != nil {
					require.ErrorIs(t, err, failure)
				}
			}
		})
	}
}

func TestRuleInputValidateWith(t *testing.T) {
	first := errors.New("registry unavailable")
	second := errors.New("feature lookup failed")
	validation := models.NewGenericValidationError(errors.New("feature unavailable"))

	type test struct {
		name     string
		failures []error
	}

	cases := []test{
		{
			name: "NoValidators",
		},
		{
			name:     "Accepted",
			failures: []error{nil},
		},
		{
			name:     "OperationalErrors",
			failures: []error{first, nil, second},
		},
		{
			name:     "Cancellation",
			failures: []error{context.Canceled, context.DeadlineExceeded},
		},
		{
			name:     "ValidationError",
			failures: []error{validation},
		},
		{
			name:     "MixedErrors",
			failures: []error{first, validation, context.Canceled},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Given callbacks with different error types, both inputs must run every callback.
			create := v4.CreateRuleInput{
				Namespace: "ns-test",
				Name:      "rule-test",
			}
			update := v4.UpdateRuleInput{
				NamespacedID: models.NamespacedID{
					Namespace: "ns-test",
					ID:        "rule-test",
				},
			}
			var createValidators []models.ValidatorFunc[v4.CreateRuleInput]
			var updateValidators []models.ValidatorFunc[v4.UpdateRuleInput]
			createCalls, updateCalls := 0, 0

			for _, failure := range tc.failures {
				createValidators = append(createValidators, func(actual v4.CreateRuleInput) error {
					createCalls++
					require.Equal(t, create, actual)

					return failure
				})
				updateValidators = append(updateValidators, func(actual v4.UpdateRuleInput) error {
					updateCalls++
					require.Equal(t, update, actual)

					return failure
				})
			}

			// When custom validation runs, structural validation remains a separate operation.
			createErr := create.ValidateWith(createValidators...)
			updateErr := update.ValidateWith(updateValidators...)

			// Then no error is lost or reclassified by the input.
			require.Equal(t, len(tc.failures), createCalls)
			require.Equal(t, len(tc.failures), updateCalls)

			for _, err := range []error{createErr, updateErr} {
				expected := errors.Join(tc.failures...)
				if expected == nil {
					require.NoError(t, err)

					continue
				}

				require.Equal(t, models.IsGenericValidationError(expected), models.IsGenericValidationError(err))

				for _, failure := range tc.failures {
					if failure != nil {
						require.ErrorIs(t, err, failure)
					}
				}
			}
		})
	}
}

func TestServiceInputValidation(t *testing.T) {
	id := models.NamespacedID{
		Namespace: "ns-test",
		ID:        "resource-test",
	}
	list := v4.ListInput{
		Namespace: id.Namespace,
	}
	eventType := v4.EventType{
		Name:    "billing.invoice.created",
		Version: 1,
	}
	payload := json.RawMessage(`{"invoice_id":"invoice-test"}`)
	config := v4.WebhookConfig{URL: "https://example.com/webhook"}
	snapshot := v4.RuleSnapshot{
		Name:          "Invoice rule",
		EventType:     eventType,
		Revision:      1,
		Configuration: json.RawMessage(`{}`),
	}

	type test struct {
		name       string
		input      models.Validator
		wantErrors []string
	}

	tests := []test{
		{
			name:  "list defaults",
			input: list,
		},
		{
			name: "list cursor and limit",
			input: v4.ListInput{
				Namespace: id.Namespace,
				Cursor:    new(pagination.NewCursor(time.Now(), id.ID)),
				Limit:     new(20),
			},
		},
		{
			name: "list aggregates invalid fields",
			input: v4.ListInput{
				Namespace: " ",
				Cursor:    &pagination.Cursor{},
				Limit:     new(0),
			},
			wantErrors: []string{"namespace", "cursor", "limit"},
		},
		{
			name: "get channel",
			input: v4.GetChannelInput{
				NamespacedID: id,
			},
		},
		{
			name: "resource identity aggregates errors",
			input: v4.ResourceInput{
				NamespacedID: models.NamespacedID{
					Namespace: " ",
					ID:        "\t",
				},
			},
			wantErrors: []string{"namespace", "id"},
		},
		{
			name: "list channels",
			input: v4.ListChannelsInput{
				ListInput: list,
				ChannelType: &filter.FilterString{
					Eq: new(string(v4.ChannelTypeWebhook)),
				},
				Disabled: &filter.FilterBoolean{
					Eq: new(false),
				},
				Deleted: &filter.FilterBoolean{
					Eq: new(true),
				},
			},
		},
		{
			name: "invalid channel list",
			input: v4.ListChannelsInput{
				ChannelType: &filter.FilterString{
					Eq: new("webhook"),
					Ne: new("webhook"),
				},
			},
			wantErrors: []string{"namespace", "channel type"},
		},
		{
			name: "create channel without subscriptions",
			input: v4.CreateChannelInput{
				Namespace:   id.Namespace,
				ChannelType: v4.ChannelTypeWebhook,
				Name:        "Webhook",
				Config:      config,
			},
		},
		{
			name: "create filtered channel with value config",
			input: v4.CreateChannelInput{
				Namespace:       id.Namespace,
				ChannelType:     v4.ChannelTypeWebhook,
				Name:            "Webhook",
				Config:          config,
				EventTypeFilter: v4.EventTypeFilter{"v1.billing.invoice.created"},
			},
		},
		{
			name:       "create channel requires fields",
			input:      v4.CreateChannelInput{},
			wantErrors: []string{"namespace", "name", "channel type", "configuration"},
		},
		{
			name: "typed nil channel config",
			input: v4.CreateChannelInput{
				Namespace:   id.Namespace,
				ChannelType: v4.ChannelTypeWebhook,
				Name:        "Webhook",
				Config:      (*v4.WebhookConfig)(nil),
			},
			wantErrors: []string{"expected WebhookConfig value"},
		},
		{
			name: "pointer channel config",
			input: v4.CreateChannelInput{
				Namespace:   id.Namespace,
				ChannelType: v4.ChannelTypeWebhook,
				Name:        "Webhook",
				Config:      &config,
			},
			wantErrors: []string{"expected WebhookConfig value"},
		},
		{
			name: "create channel validates config and filter",
			input: v4.CreateChannelInput{
				Namespace:       id.Namespace,
				ChannelType:     v4.ChannelTypeWebhook,
				Name:            "Webhook",
				Config:          v4.WebhookConfig{},
				EventTypeFilter: v4.EventTypeFilter{"billing.*"},
			},
			wantErrors: []string{"configuration", "filter[0]"},
		},
		{
			name: "empty channel update",
			input: v4.UpdateChannelInput{
				NamespacedID: id,
			},
			wantErrors: []string{"at least one channel update field"},
		},
		{
			name: "empty channel config update",
			input: v4.UpdateChannelInput{
				NamespacedID: id,
				Config:       v4.WebhookConfigUpdate{},
			},
			wantErrors: []string{"at least one channel update field"},
		},
		{
			name: "empty channel config pointer update",
			input: v4.UpdateChannelInput{
				NamespacedID: id,
				Config:       &v4.WebhookConfigUpdate{},
			},
			wantErrors: []string{"expected WebhookConfigUpdate value"},
		},
		{
			name: "empty config with name update",
			input: v4.UpdateChannelInput{
				NamespacedID: id,
				Name:         new("Renamed"),
				Config:       v4.WebhookConfigUpdate{},
			},
		},
		{
			name: "explicit false is an update",
			input: v4.UpdateChannelInput{
				NamespacedID: id,
				Disabled:     new(false),
			},
		},
		{
			name: "explicitly clear config headers",
			input: v4.UpdateChannelInput{
				NamespacedID: id,
				Config: v4.WebhookConfigUpdate{
					CustomHeaders: new(map[string]string(nil)),
				},
			},
		},
		{
			name: "config URL only",
			input: v4.UpdateChannelInput{
				NamespacedID: id,
				Config: v4.WebhookConfigUpdate{
					URL: new("https://example.com/new"),
				},
			},
		},
		{
			name: "clear channel collections and disable",
			input: v4.UpdateChannelInput{
				NamespacedID:    id,
				Metadata:        new(models.Metadata),
				Disabled:        new(true),
				EventTypeFilter: new(v4.EventTypeFilter),
				Config: v4.WebhookConfigUpdate{
					CustomHeaders: new(map[string]string),
				},
			},
		},
		{
			name: "typed nil channel update",
			input: v4.UpdateChannelInput{
				NamespacedID: id,
				Config:       (*v4.WebhookConfigUpdate)(nil),
			},
			wantErrors: []string{"expected WebhookConfigUpdate value"},
		},
		{
			name: "pointer configuration with name update",
			input: v4.UpdateChannelInput{
				NamespacedID: id,
				Name:         new("Renamed"),
				Config: &v4.WebhookConfigUpdate{
					URL: new("https://example.com/rejected"),
				},
			},
			wantErrors: []string{"expected WebhookConfigUpdate value"},
		},
		{
			name: "invalid channel update",
			input: v4.UpdateChannelInput{
				Name: new(" "),
				Config: v4.WebhookConfigUpdate{
					URL: new(""),
				},
				EventTypeFilter: new(v4.EventTypeFilter{"v1.*.created"}),
			},
			wantErrors: []string{"namespace", "id", "name", "configuration", "filter[0]"},
		},
		{
			name: "delete channel",
			input: v4.DeleteChannelInput{
				NamespacedID: id,
			},
		},
		{
			name: "list enabled rules by event type",
			input: v4.ListRulesInput{
				ListInput: list,
				EventType: &filter.FilterString{
					Eq: new(eventType.String()),
				},
				Disabled: &filter.FilterBoolean{
					Eq: new(false),
				},
			},
		},
		{
			name: "invalid rule list",
			input: v4.ListRulesInput{
				EventType: &filter.FilterString{
					Eq: new(""),
				},
			},
			wantErrors: []string{"namespace", "event type filter"},
		},
		{
			name: "get rule",
			input: v4.GetRuleInput{
				NamespacedID: id,
			},
		},
		{
			name: "create rule with opaque configuration",
			input: v4.CreateRuleInput{
				Namespace: id.Namespace,
				Name:      "Rule",
				EventType: eventType,
				Config:    json.RawMessage(`{}`),
			},
		},
		{
			name:       "invalid rule creation",
			input:      v4.CreateRuleInput{},
			wantErrors: []string{"namespace", "name", "event type", "configuration"},
		},
		{
			name: "empty rule update",
			input: v4.UpdateRuleInput{
				NamespacedID: id,
			},
			wantErrors: []string{"at least one rule update field"},
		},
		{
			name: "rule config update",
			input: v4.UpdateRuleInput{
				NamespacedID: id,
				Config:       new(json.RawMessage(`{}`)),
				Disabled:     new(false),
			},
		},
		{
			name: "invalid rule update",
			input: v4.UpdateRuleInput{
				Name:   new(""),
				Config: new(json.RawMessage(`{`)),
			},
			wantErrors: []string{"namespace", "id", "name", "configuration"},
		},
		{
			name: "delete rule",
			input: v4.DeleteRuleInput{
				NamespacedID: id,
			},
		},
		{
			name: "list events",
			input: v4.ListEventsInput{
				ListInput: list,
				EventType: &filter.FilterString{
					In: &[]string{eventType.String()},
				},
				CreatedAt: &filter.FilterTime{
					Gte: new(time.Now()),
				},
			},
		},
		{
			name: "invalid event list",
			input: v4.ListEventsInput{
				EventType: &filter.FilterString{
					Eq: new(""),
				},
				CreatedAt: &filter.FilterTime{
					Eq: new(time.Now()),
					Gt: new(time.Now()),
				},
			},
			wantErrors: []string{"namespace", "event type filter", "created at"},
		},
		{
			name: "get event",
			input: v4.GetEventInput{
				NamespacedID: id,
			},
		},
		{
			name: "create system event",
			input: v4.CreateEventInput{
				Namespace: id.Namespace,
				EventType: eventType,
				Payload:   payload,
			},
		},
		{
			name: "create dynamic event without live rule reference",
			input: v4.CreateEventInput{
				Namespace:    id.Namespace,
				EventType:    eventType,
				Payload:      payload,
				RuleSnapshot: &snapshot,
			},
		},
		{
			name: "invalid event creation",
			input: v4.CreateEventInput{
				RuleSnapshot: &v4.RuleSnapshot{},
			},
			wantErrors: []string{"namespace", "event type", "payload", "rule snapshot", "revision"},
		},
		{
			name: "mismatched rule snapshot event type",
			input: v4.CreateEventInput{
				Namespace: id.Namespace,
				EventType: v4.EventType{
					Name:    "invoice.updated",
					Version: 1,
				},
				Payload:      payload,
				RuleSnapshot: &snapshot,
			},
			wantErrors: []string{"must match event type"},
		},
		{
			name: "reserved annotation",
			input: v4.CreateEventInput{
				Namespace: id.Namespace,
				EventType: eventType,
				Payload:   payload,
				Annotations: models.Annotations{
					"notification.test": true,
				},
			},
			wantErrors: []string{"annotation prefix is reserved"},
		},
		{
			name: "non-JSON annotation",
			input: v4.CreateEventInput{
				Namespace: id.Namespace,
				EventType: eventType,
				Payload:   payload,
				Annotations: models.Annotations{
					"custom": func() {
					},
				},
			},
			wantErrors: []string{"annotations"},
		},
		{
			name: "resend all existing destinations",
			input: v4.ResendEventInput{
				NamespacedID: id,
			},
		},
		{
			name: "resend selected destinations",
			input: v4.ResendEventInput{
				NamespacedID: id,
				ChannelIDs:   new([]string{"channel-a", "channel-b"}),
			},
		},
		{
			name: "resend empty selection",
			input: v4.ResendEventInput{
				NamespacedID: id,
				ChannelIDs:   new([]string{}),
			},
			wantErrors: []string{"must not be empty"},
		},
		{
			name: "resend nil slice selection",
			input: v4.ResendEventInput{
				NamespacedID: id,
				ChannelIDs:   new([]string),
			},
			wantErrors: []string{"must not be empty"},
		},
		{
			name: "resend malformed selection",
			input: v4.ResendEventInput{
				ChannelIDs: new([]string{" ", "channel-a", "channel-a"}),
			},
			wantErrors: []string{"namespace", "id", "channel ids[0]", "channel ids[2]"},
		},
		{
			name: "list delivery statuses",
			input: v4.ListEventDeliveryStatusesInput{
				ListInput: list,
				EventID: &filter.FilterULID{
					FilterString: filter.FilterString{
						Eq: new("01ARZ3NDEKTSV4RRFFQ69G5FAV"),
					},
				},
				ChannelID: &filter.FilterULID{
					FilterString: filter.FilterString{
						Eq: new("01ARZ3NDEKTSV4RRFFQ69G5FAW"),
					},
				},
				State: &filter.FilterString{
					In: &[]string{string(v4.EventDeliveryStatusStateFailed)},
				},
			},
		},
		{
			name: "invalid delivery list",
			input: v4.ListEventDeliveryStatusesInput{
				EventID: &filter.FilterULID{
					FilterString: filter.FilterString{
						Eq: new("invalid"),
					},
				},
				ChannelID: &filter.FilterULID{
					FilterString: filter.FilterString{
						Eq: new(""),
					},
				},
				State: &filter.FilterString{
					Eq: new("failed"),
					Ne: new("failed"),
				},
			},
			wantErrors: []string{"namespace", "event id", "channel id", "state filter"},
		},
		{
			name: "get delivery by event and channel",
			input: v4.GetEventDeliveryStatusInput{
				Namespace: id.Namespace,
				EventID:   "event-test",
				ChannelID: "channel-test",
			},
		},
		{
			name:       "invalid delivery identity",
			input:      v4.GetEventDeliveryStatusInput{},
			wantErrors: []string{"namespace", "event id", "channel id"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.input.Validate()

			switch {
			case len(tt.wantErrors) > 0:
				require.Error(t, err)
				require.True(t, models.IsGenericValidationError(err))

				for _, message := range tt.wantErrors {
					require.ErrorContains(t, err, message)
				}
			default:
				require.NoError(t, err)
			}
		})
	}
}

func TestListStringFilterValidation(t *testing.T) {
	list := v4.ListInput{
		Namespace: "ns-test",
	}

	type test struct {
		name  string
		input func(*filter.FilterString) models.Validator
	}

	inputs := []test{
		{
			name: "channel type",
			input: func(f *filter.FilterString) models.Validator {
				return v4.ListChannelsInput{
					ListInput:   list,
					ChannelType: f,
				}
			},
		},
		{
			name: "delivery state",
			input: func(f *filter.FilterString) models.Validator {
				return v4.ListEventDeliveryStatusesInput{
					ListInput: list,
					State:     f,
				}
			},
		},
	}

	type filterTest struct {
		name    string
		filter  *filter.FilterString
		wantErr error
	}

	tests := []filterTest{
		{
			name: "omitted",
		},
		{
			name:   "empty",
			filter: &filter.FilterString{},
		},
		{
			name: "unknown exact value",
			filter: &filter.FilterString{
				Eq: new("unknown"),
			},
		},
		{
			name: "multiple values",
			filter: &filter.FilterString{
				In: &[]string{"first", "second"},
			},
		},
		{
			name: "SQL pattern",
			filter: &filter.FilterString{
				Like: new("v1.billing.%"),
			},
		},
		{
			name: "one level of nesting",
			filter: &filter.FilterString{
				Or: &[]filter.FilterString{
					{
						Eq: new("first"),
					},
					{
						Eq: new("second"),
					},
				},
			},
		},
		{
			name: "multiple operators",
			filter: &filter.FilterString{
				Eq: new("first"),
				Ne: new("second"),
			},
			wantErr: filter.ErrFilterMultipleOperators,
		},
		{
			name: "empty operand",
			filter: &filter.FilterString{
				In: &[]string{"valid", ""},
			},
			wantErr: filter.ErrFilterFormatMismatch,
		},
		{
			name: "nested logical filters",
			filter: &filter.FilterString{
				Or: &[]filter.FilterString{
					{
						And: &[]filter.FilterString{{
							Eq: new("value"),
						}},
					},
				},
			},
		},
	}

	for _, input := range inputs {
		t.Run(input.name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					err := input.input(tt.filter).Validate()

					if tt.wantErr == nil {
						require.NoError(t, err)

						return
					}

					require.ErrorIs(t, err, tt.wantErr)
					require.True(t, models.IsGenericValidationError(err))
				})
			}
		})
	}
}

func TestListBooleanFilterValidation(t *testing.T) {
	list := v4.ListInput{
		Namespace: "ns-test",
	}

	type test struct {
		name   string
		filter *filter.FilterBoolean
	}

	tests := []test{
		{
			name: "omitted",
		},
		{
			name:   "empty",
			filter: &filter.FilterBoolean{},
		},
		{
			name: "false",
			filter: &filter.FilterBoolean{
				Eq: new(false),
			},
		},
		{
			name: "true",
			filter: &filter.FilterBoolean{
				Eq: new(true),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			channels := v4.ListChannelsInput{
				ListInput: list,
				Deleted:   tt.filter,
				Disabled:  tt.filter,
			}
			rules := v4.ListRulesInput{
				ListInput: list,
				Deleted:   tt.filter,
				Disabled:  tt.filter,
			}

			require.NoError(t, channels.Validate())
			require.NoError(t, rules.Validate())

			// Validation must preserve omitted filters and explicit false values.
			require.Equal(t, tt.filter, channels.Deleted)
			require.Equal(t, tt.filter, rules.Deleted)
		})
	}
}

func TestListTimeAndIDFilterValidation(t *testing.T) {
	list := v4.ListInput{
		Namespace: "ns-test",
	}
	from := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	id := "01ARZ3NDEKTSV4RRFFQ69G5FAV"

	type test struct {
		name    string
		input   models.Validator
		wantErr error
	}

	tests := []test{
		{
			name: "creation time range",
			input: v4.ListEventsInput{
				ListInput: list,
				CreatedAt: &filter.FilterTime{
					And: &[]filter.FilterTime{{
						Gte: &from,
					}, {
						Lt: &to,
					}},
				},
			},
		},
		{
			name: "nested creation time filters",
			input: v4.ListEventsInput{
				ListInput: list,
				CreatedAt: &filter.FilterTime{
					And: &[]filter.FilterTime{{
						Or: &[]filter.FilterTime{{
							Gte: &from,
						}},
					}},
				},
			},
		},
		{
			name: "delivery filters omitted",
			input: v4.ListEventDeliveryStatusesInput{
				ListInput: list,
			},
		},
		{
			name: "delivery filters empty",
			input: v4.ListEventDeliveryStatusesInput{
				ListInput: list,
				EventID:   &filter.FilterULID{},
				ChannelID: &filter.FilterULID{},
			},
		},
		{
			name: "ID inclusion and exclusion",
			input: v4.ListEventDeliveryStatusesInput{
				ListInput: list,
				EventID: &filter.FilterULID{
					FilterString: filter.FilterString{
						In: &[]string{id},
					},
				},
				ChannelID: &filter.FilterULID{
					FilterString: filter.FilterString{
						Nin: &[]string{id},
					},
				},
			},
		},
		{
			name: "invalid nested event ID",
			input: v4.ListEventDeliveryStatusesInput{
				ListInput: list,
				EventID: &filter.FilterULID{
					Or: &[]filter.FilterULID{{
						FilterString: filter.FilterString{
							Eq: new("invalid"),
						},
					}},
				},
			},
			wantErr: filter.ErrFilterFormatMismatch,
		},
		{
			name: "nested channel ID filters",
			input: v4.ListEventDeliveryStatusesInput{
				ListInput: list,
				ChannelID: &filter.FilterULID{
					And: &[]filter.FilterULID{{
						Or: &[]filter.FilterULID{{
							FilterString: filter.FilterString{
								Eq: &id,
							},
						}},
					}},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.input.Validate()

			if tt.wantErr == nil {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, tt.wantErr)
			require.True(t, models.IsGenericValidationError(err))
		})
	}
}

func TestResolvedEventTypeQueryFilters(t *testing.T) {
	type test struct {
		name    string
		value   *filter.FilterString
		invalid bool
	}

	tests := []test{
		{
			name: "omitted",
		},
		{
			name:  "empty",
			value: &filter.FilterString{},
		},
		{
			name: "exact",
			value: &filter.FilterString{
				Eq: new("v1.invoice.created"),
			},
		},
		{
			name: "unknown exact",
			value: &filter.FilterString{
				Eq: new("v99.unknown.created"),
			},
		},
		{
			name: "exclude exact",
			value: &filter.FilterString{
				Ne: new("v1.invoice.created"),
			},
		},
		{
			name: "resolved set",
			value: &filter.FilterString{
				In: &[]string{"v1.invoice.created", "v2.invoice.created"},
			},
		},
		{
			name: "exclude resolved set",
			value: &filter.FilterString{
				Nin: &[]string{"v1.invoice.created"},
			},
		},
		{
			name: "nested exact",
			value: &filter.FilterString{
				And: &[]filter.FilterString{{
					Or: &[]filter.FilterString{{
						Eq: new("v1.invoice.created"),
					}, {
						Eq: new("v2.invoice.created"),
					}},
				}},
			},
		},
		{
			name: "wildcard operand",
			value: &filter.FilterString{
				Eq: new("v1.invoice.*"),
			},
			invalid: true,
		},
		{
			name: "wildcard in set",
			value: &filter.FilterString{
				In: &[]string{"v1.invoice.created", "v1.*"},
			},
			invalid: true,
		},
		{
			name: "unversioned",
			value: &filter.FilterString{
				Eq: new("invoice.created"),
			},
			invalid: true,
		},
		{
			name: "noncanonical",
			value: &filter.FilterString{
				Eq: new("v01.invoice.created"),
			},
			invalid: true,
		},
		{
			name: "exists is not an event type comparison",
			value: &filter.FilterString{
				Exists: new(true),
			},
			invalid: true,
		},

		{
			name: "like",
			value: &filter.FilterString{
				Like: new("v1.%"),
			},
			invalid: true,
		},
		{
			name: "not like",
			value: &filter.FilterString{
				Nlike: new("v1.%"),
			},
			invalid: true,
		},
		{
			name: "case insensitive",
			value: &filter.FilterString{
				Ilike: new("v1.invoice.created"),
			},
			invalid: true,
		},
		{
			name: "not case insensitive",
			value: &filter.FilterString{
				Nilike: new("v1.invoice.created"),
			},
			invalid: true,
		},
		{
			name: "contains",
			value: &filter.FilterString{
				Contains: new("invoice"),
			},
			invalid: true,
		},
		{
			name: "not contains",
			value: &filter.FilterString{
				Ncontains: new("invoice"),
			},
			invalid: true,
		},
		{
			name: "range",
			value: &filter.FilterString{
				Gt: new("v1.invoice.created"),
			},
			invalid: true,
		},
		{
			name: "nested pattern",
			value: &filter.FilterString{
				Or: &[]filter.FilterString{{
					And: &[]filter.FilterString{{
						Like: new("v1.%"),
					}},
				}},
			},
			invalid: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			type test struct {
				name  string
				input models.Validator
			}

			cases := []test{
				{
					name: "channels",
					input: v4.ListChannelsInput{
						ListInput: v4.ListInput{
							Namespace: "ns",
						},

						EventType: tc.value,
					},
				},
				{
					name: "rules",
					input: v4.ListRulesInput{
						ListInput: v4.ListInput{
							Namespace: "ns",
						},
						EventType: tc.value,
					},
				},
				{
					name: "events",
					input: v4.ListEventsInput{
						ListInput: v4.ListInput{
							Namespace: "ns",
						},
						EventType: tc.value,
					},
				},
			}

			for _, input := range cases {
				t.Run(input.name, func(t *testing.T) {
					err := input.input.Validate()
					if tc.invalid {
						require.Error(t, err)
						require.True(t, models.IsGenericValidationError(err))

						return
					}

					require.NoError(t, err)
				})
			}
		})
	}
}

func TestRuleSnapshotRevision(t *testing.T) {
	type test struct {
		name     string
		revision int
		valid    bool
	}

	tests := []test{
		{
			name:     "negative",
			revision: -1,
		},
		{
			name:     "zero",
			revision: 0,
		},
		{
			name:     "initial",
			revision: 1,
			valid:    true,
		},
		{
			name:     "maximum",
			revision: math.MaxInt32,
			valid:    true,
		},
		{
			name:     "overflow",
			revision: math.MaxInt32 + 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snapshot := v4.RuleSnapshot{
				Name: "Rule",
				EventType: v4.EventType{
					Name:    "invoice.created",
					Version: 1,
				},
				Revision:      tt.revision,
				Configuration: json.RawMessage(`{}`),
			}
			err := snapshot.Validate()
			if tt.valid {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "revision")
			}
		})
	}
}
