package httpdriver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apiv1 "github.com/openmeterio/openmeter/api"
	apiv1models "github.com/openmeterio/openmeter/api/models"
	"github.com/openmeterio/openmeter/openmeter/namespace/namespacedriver"
	"github.com/openmeterio/openmeter/openmeter/notification"
	"github.com/openmeterio/openmeter/openmeter/notification/httpdriver"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestChannelEventTypeFilterResponses(t *testing.T) {
	const channelID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

	operations := []struct {
		name    string
		method  string
		status  int
		list    bool
		handler func(httpdriver.Handler) http.Handler
	}{
		{
			name:   "get",
			method: http.MethodGet,
			status: http.StatusOK,
			handler: func(h httpdriver.Handler) http.Handler {
				return h.GetChannel().With(channelID)
			},
		},
		{
			name:   "list",
			method: http.MethodGet,
			status: http.StatusOK,
			list:   true,
			handler: func(h httpdriver.Handler) http.Handler {
				return h.ListChannels().With(apiv1models.ListNotificationChannelsParams{})
			},
		},
		{
			name:   "create",
			method: http.MethodPost,
			status: http.StatusCreated,
			handler: func(h httpdriver.Handler) http.Handler {
				return h.CreateChannel()
			},
		},
		{
			name:   "update",
			method: http.MethodPut,
			status: http.StatusOK,
			handler: func(h httpdriver.Handler) http.Handler {
				return h.UpdateChannel().With(channelID)
			},
		},
	}

	tests := []struct {
		name     string
		filter   []notification.EventType
		expected string
	}{
		{
			name: "unset filter is omitted",
		},
		{
			name:     "empty filter is an empty array",
			filter:   []notification.EventType{},
			expected: `[]`,
		},
		{
			name: "subscriptions use legacy names",
			filter: []notification.EventType{
				notification.EventTypeBalanceThreshold,
				notification.EventTypeEntitlementReset,
				notification.EventTypeInvoiceCreated,
				notification.EventTypeInvoiceUpdated,
			},
			expected: `["entitlements.balance.threshold","entitlements.reset","invoice.created","invoice.updated"]`,
		},
	}

	for _, operation := range operations {
		for _, tt := range tests {
			t.Run(operation.name+"/"+tt.name, func(t *testing.T) {
				// given a stored Channel with subscriptions managed through Rules
				service := &channelResponseService{
					channel: notification.Channel{
						NamespacedID:    models.NamespacedID{Namespace: "test", ID: channelID},
						Type:            notification.ChannelTypeWebhook,
						Name:            "test",
						EventTypeFilter: tt.filter,
						Config: notification.ChannelConfig{
							ChannelConfigMeta: notification.ChannelConfigMeta{Type: notification.ChannelTypeWebhook},
							WebHook:           notification.WebHookChannelConfig{URL: "https://example.com/webhook"},
						},
					},
				}
				handler := httpdriver.New(namespacedriver.StaticNamespaceDecoder("test"), service, nil, nil)
				request := httptest.NewRequest(operation.method, "/", strings.NewReader(`{"type":"WEBHOOK","name":"test","url":"https://example.com/webhook"}`)).WithContext(t.Context())
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()

				// when any Channel operation returns the stored resource
				operation.handler(handler).ServeHTTP(response, request)

				// then the response preserves both the legacy names and unset/empty distinction
				require.Equal(t, operation.status, response.Code, response.Body.String())

				var body map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))

				if operation.list {
					var items []map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(body["items"], &items))
					require.Len(t, items, 1)

					body = items[0]
				}

				if tt.expected == "" {
					require.NotContains(t, body, "eventTypeFilter")
				} else {
					require.JSONEq(t, tt.expected, string(body["eventTypeFilter"]))
				}
			})
		}
	}
}

func TestChannelEventTypeFilterSchema(t *testing.T) {
	spec, err := apiv1.GetSwagger()
	require.NoError(t, err)

	tests := []struct {
		name   string
		schema string
		read   bool
	}{
		{
			name:   "channel responses expose optional read-only subscriptions",
			schema: "NotificationChannelWebhook",
			read:   true,
		},
		{
			name:   "create and update inputs exclude subscriptions",
			schema: "NotificationChannelWebhookCreateRequest",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema := spec.Components.Schemas[tt.schema].Value
			if !tt.read {
				require.NotContains(t, schema.Properties, "eventTypeFilter")

				return
			}

			require.Contains(t, schema.Properties, "eventTypeFilter")
			require.NotContains(t, schema.Required, "eventTypeFilter")

			property := schema.Properties["eventTypeFilter"].Value
			require.True(t, property.ReadOnly)
			require.Equal(t, "#/components/schemas/NotificationEventType", property.Items.Ref)
			require.ElementsMatch(t, []any{"entitlements.balance.threshold", "entitlements.reset", "invoice.created", "invoice.updated"}, property.Items.Value.Enum)
		})
	}
}

type channelResponseService struct {
	notification.Service
	channel notification.Channel
}

func (s *channelResponseService) GetChannel(context.Context, notification.GetChannelInput) (*notification.Channel, error) {
	return &s.channel, nil
}

func (s *channelResponseService) ListChannels(context.Context, notification.ListChannelsInput) (notification.ListChannelsResult, error) {
	return notification.ListChannelsResult{Items: []notification.Channel{s.channel}, TotalCount: 1}, nil
}

func (s *channelResponseService) CreateChannel(context.Context, notification.CreateChannelInput) (*notification.Channel, error) {
	return &s.channel, nil
}

func (s *channelResponseService) UpdateChannel(context.Context, notification.UpdateChannelInput) (*notification.Channel, error) {
	return &s.channel, nil
}
