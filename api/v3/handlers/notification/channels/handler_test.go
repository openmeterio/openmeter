package channels

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/api/v3/apierrors"
	"github.com/openmeterio/openmeter/api/v3/filters"
	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	"github.com/openmeterio/openmeter/api/v3/response"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
	"github.com/openmeterio/openmeter/pkg/sortx"
)

// fakeChannelService records the input of each call and returns the configured
// result.
type fakeChannelService struct {
	v4.UnimplementedService

	listResult pagination.Result[v4.Channel]
	listInput  *v4.ListChannelsInput

	channel *v4.Channel
	err     error

	createInput  *v4.CreateChannelInput
	replaceInput *v4.ReplaceChannelInput
	getID        *models.NamespacedID
	deleteID     *models.NamespacedID
}

func (f *fakeChannelService) ListChannels(_ context.Context, input v4.ListChannelsInput) (pagination.Result[v4.Channel], error) {
	f.listInput = &input

	return f.listResult, f.err
}

func (f *fakeChannelService) CreateChannel(_ context.Context, input v4.CreateChannelInput) (*v4.Channel, error) {
	f.createInput = &input

	return f.channel, f.err
}

func (f *fakeChannelService) GetChannel(_ context.Context, id models.NamespacedID) (*v4.Channel, error) {
	f.getID = &id

	return f.channel, f.err
}

func (f *fakeChannelService) ReplaceChannel(_ context.Context, input v4.ReplaceChannelInput) (*v4.Channel, error) {
	f.replaceInput = &input

	return f.channel, f.err
}

func (f *fakeChannelService) DeleteChannel(_ context.Context, id models.NamespacedID) (*v4.Channel, error) {
	f.deleteID = &id

	return f.channel, f.err
}

func newTestHandler(service v4.ChannelService) Handler {
	return New(func(context.Context) (string, error) { return "ns", nil }, service)
}

func newRequest(t *testing.T, method string, body string) *http.Request {
	t.Helper()

	var r *http.Request
	if body == "" {
		r = httptest.NewRequestWithContext(t.Context(), method, "/", nil)
	} else {
		r = httptest.NewRequestWithContext(t.Context(), method, "/", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}

	return r.WithContext(context.WithValue(r.Context(), middleware.RequestIDKey, "test-request-id"))
}

func listChannels(t *testing.T, h Handler, params ListNotificationChannelsParams) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	h.ListNotificationChannels().With(params).ServeHTTP(rec, newRequest(t, http.MethodGet, ""))

	return rec
}

func newTestChannel() v4.Channel {
	reconciledAt := time.Date(2026, 11, 20, 10, 0, 2, 0, time.UTC)

	return v4.Channel{
		NamespacedID: models.NamespacedID{Namespace: "ns", ID: "01J0000000000000000000CHN1"},
		ManagedModel: models.ManagedModel{
			CreatedAt: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC),
			UpdatedAt: time.Date(2026, 11, 20, 10, 0, 1, 0, time.UTC),
		},
		ChannelSpec: v4.ChannelSpec{
			Type:     v4.ChannelTypeWebhook,
			Name:     "Customer webhook",
			Disabled: false,
			Config: v4.WebhookConfig{
				URL:           "https://example.com/hook",
				SigningSecret: "whsec_c2VjcmV0LXZhbHVlLXRoYXQtaXMtbG9uZw==",
			},
		},
		Status: v4.ChannelStatus{
			State:              v4.ChannelStateInSync,
			DesiredGeneration:  2,
			ObservedGeneration: 2,
			LastReconciledAt:   &reconciledAt,
		},
	}
}

func TestListNotificationChannels(t *testing.T) {
	t.Run("filters", func(t *testing.T) {
		type testCase struct {
			name         string
			params       ListNotificationChannelsParams
			wantStatus   int
			wantTypes    []v4.ChannelType
			wantDisabled *bool
			wantDeleted  bool
		}

		for _, tc := range []testCase{
			{
				name: "type eq",
				params: ListNotificationChannelsParams{Filter: &apiv3models.ListNotificationChannelsParamsFilter{
					Type: &filters.FilterStringExact{Eq: lo.ToPtr("webhook")},
				}},
				wantStatus: http.StatusOK,
				wantTypes:  []v4.ChannelType{v4.ChannelTypeWebhook},
			},
			{
				name: "type oeq",
				params: ListNotificationChannelsParams{Filter: &apiv3models.ListNotificationChannelsParamsFilter{
					Type: &filters.FilterStringExact{Oeq: []string{"webhook"}},
				}},
				wantStatus: http.StatusOK,
				wantTypes:  []v4.ChannelType{v4.ChannelTypeWebhook},
			},
			{
				name: "unknown type",
				params: ListNotificationChannelsParams{Filter: &apiv3models.ListNotificationChannelsParamsFilter{
					Type: &filters.FilterStringExact{Eq: lo.ToPtr("carrier_pigeon")},
				}},
				wantStatus: http.StatusBadRequest,
			},
			{
				name: "type neq is not supported",
				params: ListNotificationChannelsParams{Filter: &apiv3models.ListNotificationChannelsParamsFilter{
					Type: &filters.FilterStringExact{Neq: lo.ToPtr("webhook")},
				}},
				wantStatus: http.StatusBadRequest,
			},
			{
				name: "disabled",
				params: ListNotificationChannelsParams{Filter: &apiv3models.ListNotificationChannelsParamsFilter{
					Disabled: &filters.FilterBoolean{Eq: lo.ToPtr(true)},
				}},
				wantStatus:   http.StatusOK,
				wantDisabled: lo.ToPtr(true),
			},
			{
				name:        "include deleted",
				params:      ListNotificationChannelsParams{IncludeDeleted: lo.ToPtr(true)},
				wantStatus:  http.StatusOK,
				wantDeleted: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given a service that lists nothing
				service := &fakeChannelService{}

				// when the list is requested with the parameters
				rec := listChannels(t, newTestHandler(service), tc.params)

				// then they reach the service, or the request is rejected
				require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())

				if tc.wantStatus != http.StatusOK {
					assert.Nil(t, service.listInput, "a rejected request must not reach the service")

					return
				}

				require.NotNil(t, service.listInput)
				assert.Equal(t, "ns", service.listInput.Namespace)
				assert.Equal(t, tc.wantTypes, service.listInput.Types)
				assert.Equal(t, tc.wantDisabled, service.listInput.Disabled)
				assert.Equal(t, tc.wantDeleted, service.listInput.IncludeDeleted)
			})
		}
	})

	t.Run("sort", func(t *testing.T) {
		for name, tc := range map[string]struct {
			sort      *string
			wantOrder sortx.Order
			wantErr   bool
		}{
			"default is oldest first": {wantOrder: sortx.OrderAsc},
			"created_at":              {sort: lo.ToPtr("created_at"), wantOrder: sortx.OrderAsc},
			"created_at asc":          {sort: lo.ToPtr("created_at asc"), wantOrder: sortx.OrderAsc},
			"created_at desc":         {sort: lo.ToPtr("created_at desc"), wantOrder: sortx.OrderDesc},
			"unsupported field":       {sort: lo.ToPtr("name"), wantErr: true},
			"unsupported id":          {sort: lo.ToPtr("id desc"), wantErr: true},
			"malformed order":         {sort: lo.ToPtr("created_at sideways"), wantErr: true},
			"too many parts":          {sort: lo.ToPtr("created_at asc extra"), wantErr: true},
			"empty":                   {sort: lo.ToPtr(""), wantErr: true},
		} {
			t.Run(name, func(t *testing.T) {
				// given a service that lists nothing
				service := &fakeChannelService{}

				// when the list is requested with the sort
				rec := listChannels(t, newTestHandler(service), ListNotificationChannelsParams{Sort: tc.sort})

				// then the order reaches the service, or the request is rejected
				if tc.wantErr {
					assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
					assert.Nil(t, service.listInput, "a rejected request must not reach the service")

					return
				}

				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.NotNil(t, service.listInput)
				assert.Equal(t, tc.wantOrder, service.listInput.Order)
			})
		}
	})

	t.Run("id, name and time filters", func(t *testing.T) {
		// given filters on id, name, created_at and updated_at
		from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		to := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		service := &fakeChannelService{}

		// when the list is requested
		rec := listChannels(t, newTestHandler(service), ListNotificationChannelsParams{Filter: &apiv3models.ListNotificationChannelsParamsFilter{
			Id:        &filters.FilterULID{Eq: lo.ToPtr("01J0000000000000000000AAAA")},
			Name:      &filters.FilterString{Oeq: []string{"a", "b"}},
			CreatedAt: &filters.FilterDateTime{Gte: &from},
			UpdatedAt: &filters.FilterDateTime{Lt: &to},
		}})

		// then the service gets them as predicates
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotNil(t, service.listInput)
		assert.Equal(t, &filter.FilterULID{FilterString: filter.FilterString{Eq: lo.ToPtr("01J0000000000000000000AAAA")}}, service.listInput.ID)
		assert.Equal(t, &filter.FilterString{In: &[]string{"a", "b"}}, service.listInput.Name)
		assert.Equal(t, &filter.FilterTime{Gte: &from}, service.listInput.CreatedAt)
		assert.Equal(t, &filter.FilterTime{Lt: &to}, service.listInput.UpdatedAt)
	})

	t.Run("default page size and empty page", func(t *testing.T) {
		// given a service with no channels
		service := &fakeChannelService{}

		// when the list is requested without a page
		rec := listChannels(t, newTestHandler(service), ListNotificationChannelsParams{})

		// then the default size applies and the empty page has null next and previous
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, defaultListNotificationChannelsPageSize, service.listInput.Page.Size)
		assert.JSONEq(t, `{"data":[],"meta":{"page":{"next":null,"previous":null,"size":20}}}`, rec.Body.String())
	})

	t.Run("cursor round trip and next/previous meta", func(t *testing.T) {
		// given a page of two channels with more channels on both sides
		first := newTestChannel()
		first.ID = "01J0000000000000000000CHN1"
		first.CreatedAt = time.Date(2026, 11, 20, 10, 0, 0, 123456789, time.UTC)

		second := newTestChannel()
		second.ID = "01J0000000000000000000CHN2"
		second.CreatedAt = time.Date(2026, 11, 20, 10, 0, 5, 0, time.UTC)

		service := &fakeChannelService{listResult: pagination.Result[v4.Channel]{
			Items:          []v4.Channel{first, second},
			NextCursor:     lo.ToPtr(pagination.NewCursor(second.CreatedAt, second.ID)),
			PreviousCursor: lo.ToPtr(pagination.NewCursor(first.CreatedAt, first.ID)),
		}}
		h := newTestHandler(service)

		// when the first page is listed
		rec := listChannels(t, h, ListNotificationChannelsParams{Page: &apiv3models.CursorPaginationQuery{Size: lo.ToPtr(2)}})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var body response.CursorPaginationResponse[apiv3models.BillingNotificationChannel]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))

		// then the order is kept and the cursors are the (created_at, id) of the edge items
		require.Len(t, body.Data, 2)

		wantFirst := pagination.NewCursor(first.CreatedAt, first.ID).Encode()
		wantLast := pagination.NewCursor(second.CreatedAt, second.ID).Encode()
		assert.Equal(t, wantFirst, lo.FromPtr(body.Meta.Page.First))
		assert.Equal(t, wantLast, lo.FromPtr(body.Meta.Page.Last))
		assert.Equal(t, wantLast, body.Meta.Page.Next.MustGet())
		assert.Equal(t, wantFirst, body.Meta.Page.Previous.MustGet())

		// when the next cursor is sent back as page[after]
		next := body.Meta.Page.Next.MustGet()
		listChannels(t, h, ListNotificationChannelsParams{Page: &apiv3models.CursorPaginationQuery{After: &next}})

		// then the service gets the decoded cursor, with its sub-second time
		require.NotNil(t, service.listInput.Page.After)
		assert.Equal(t, second.ID, service.listInput.Page.After.ID)
		assert.True(t, second.CreatedAt.Equal(service.listInput.Page.After.Time))
	})
}

func TestCreateNotificationChannel(t *testing.T) {
	create := func(t *testing.T, service *fakeChannelService, body string) *httptest.ResponseRecorder {
		t.Helper()

		rec := httptest.NewRecorder()
		newTestHandler(service).CreateNotificationChannel().ServeHTTP(rec, newRequest(t, http.MethodPost, body))

		return rec
	}

	t.Run("maps the body to the service input and never returns the signing secret", func(t *testing.T) {
		// given a service that returns the stored channel, including its secret
		channel := newTestChannel()
		service := &fakeChannelService{channel: &channel}

		// when a webhook channel is created
		rec := create(t, service, `{
			"type": "webhook",
			"name": "Customer webhook",
			"config": {
				"url": "https://example.com/hook",
				"custom_headers": {"X-Env": "prod"},
				"signing_secret": "whsec_c2VjcmV0LXZhbHVlLXRoYXQtaXMtbG9uZw=="
			},
			"disabled": true,
			"event_type_filter": ["v1.billing.invoice.created", "v1.billing.invoice.updated"],
			"labels": {"environment": "production"}
		}`)

		// then the service input carries everything and the response is 201 without the secret
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		require.NotNil(t, service.createInput)

		input := service.createInput
		assert.Equal(t, "ns", input.Namespace)
		assert.Equal(t, v4.ChannelTypeWebhook, input.Type)
		assert.Equal(t, "Customer webhook", input.Name)
		assert.True(t, input.Disabled)
		assert.Equal(t, v4.WebhookConfig{
			URL:           "https://example.com/hook",
			CustomHeaders: map[string]string{"X-Env": "prod"},
			SigningSecret: "whsec_c2VjcmV0LXZhbHVlLXRoYXQtaXMtbG9uZw==",
		}, input.Config)
		assert.Equal(t, []v4.EventType{
			{Version: 1, Name: "billing.invoice.created"},
			{Version: 1, Name: "billing.invoice.updated"},
		}, input.EventTypeFilter)
		assert.Equal(t, models.Metadata{"environment": "production"}, input.Metadata)

		assert.NotContains(t, rec.Body.String(), "signing_secret")
		assert.NotContains(t, rec.Body.String(), "whsec_")
	})

	t.Run("omitted optional fields map to defaults", func(t *testing.T) {
		// given a minimal body
		channel := newTestChannel()
		service := &fakeChannelService{channel: &channel}

		// when the channel is created
		rec := create(t, service, `{"type":"webhook","name":"n","config":{"url":"https://example.com/hook"},"event_type_filter":["v1.billing.invoice.created"]}`)

		// then the signing secret is empty, which asks for generation
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		assert.Equal(t, v4.WebhookConfig{URL: "https://example.com/hook"}, service.createInput.Config)
		assert.False(t, service.createInput.Disabled)
		assert.Empty(t, service.createInput.Metadata)
	})

	t.Run("bad requests do not reach the service", func(t *testing.T) {
		for name, body := range map[string]string{
			"invalid event type":        `{"type":"webhook","name":"n","config":{"url":"https://example.com/hook"},"event_type_filter":["invoice.created"]}`,
			"terminal wildcard":         `{"type":"webhook","name":"n","config":{"url":"https://example.com/hook"},"event_type_filter":["v1.billing.invoice.*"]}`,
			"mid-string wildcard":       `{"type":"webhook","name":"n","config":{"url":"https://example.com/hook"},"event_type_filter":["v1.*.created"]}`,
			"missing event_type_filter": `{"type":"webhook","name":"n","config":{"url":"https://example.com/hook"}}`,
			"null event_type_filter":    `{"type":"webhook","name":"n","config":{"url":"https://example.com/hook"},"event_type_filter":null}`,
			"empty event_type_filter":   `{"type":"webhook","name":"n","config":{"url":"https://example.com/hook"},"event_type_filter":[]}`,
			"unknown type":              `{"type":"carrier_pigeon","name":"n","config":{"url":"https://example.com/hook"},"event_type_filter":["v1.billing.invoice.created"]}`,
			"missing type":              `{"name":"n","config":{"url":"https://example.com/hook"},"event_type_filter":["v1.billing.invoice.created"]}`,
			"invalid label key":         `{"type":"webhook","name":"n","config":{"url":"https://example.com/hook"},"event_type_filter":["v1.billing.invoice.created"],"labels":{"bad key!":"v"}}`,
			"malformed JSON":            `{`,
		} {
			t.Run(name, func(t *testing.T) {
				service := &fakeChannelService{}

				rec := create(t, service, body)

				assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Nil(t, service.createInput)
			})
		}
	})
}

func TestToAPIBillingNotificationChannel(t *testing.T) {
	t.Run("responses carry every defined field", func(t *testing.T) {
		// given a channel without optional values
		channel := newTestChannel()
		service := &fakeChannelService{channel: &channel}

		// when it is fetched
		rec := httptest.NewRecorder()
		newTestHandler(service).GetNotificationChannel().With(channel.ID).ServeHTTP(rec, newRequest(t, http.MethodGet, ""))

		// then null values are present as null, labels as {}, and the secret is absent
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, &models.NamespacedID{Namespace: "ns", ID: channel.ID}, service.getID)
		assert.JSONEq(t, `{
			"id": "01J0000000000000000000CHN1",
			"type": "webhook",
			"name": "Customer webhook",
			"config": {"url": "https://example.com/hook", "custom_headers": {}},
			"disabled": false,
			"event_type_filter": [],
			"labels": {},
			"status": {
				"state": "in_sync",
				"desired_generation": 2,
				"observed_generation": 2,
				"last_reconciled_at": "2026-11-20T10:00:02Z",
				"next_reconcile_at": null,
				"error": null
			},
			"created_at": "2026-11-20T10:00:00Z",
			"updated_at": "2026-11-20T10:00:01Z",
			"deleted_at": null
		}`, rec.Body.String())
	})

	t.Run("filter, status error and deleted_at", func(t *testing.T) {
		// given a deleted channel with an empty filter and a failed status
		channel := newTestChannel()
		deletedAt := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
		nextAt := time.Date(2026, 11, 21, 0, 1, 0, 0, time.UTC)
		channel.DeletedAt = &deletedAt
		channel.EventTypeFilter = []v4.EventType{
			{Version: 1, Name: "billing.invoice.created"},
			{Version: 1, Name: "billing.invoice.updated"},
		}
		channel.Status.State = v4.ChannelStateFailed
		channel.Status.NextReconcileAt = &nextAt
		channel.Status.Error = &v4.StatusError{Code: "provider_unavailable", Message: "try again later"}

		// when it is mapped
		out, err := ToAPIBillingNotificationChannel(channel)
		require.NoError(t, err)

		webhook, err := out.AsBillingNotificationChannelWebhook()
		require.NoError(t, err)

		// then the event types use their canonical form and the nullable values are set
		assert.Equal(t, []string{"v1.billing.invoice.created", "v1.billing.invoice.updated"}, webhook.EventTypeFilter)
		assert.Equal(t, deletedAt, webhook.DeletedAt.MustGet())
		assert.Equal(t, nextAt, webhook.Status.NextReconcileAt.MustGet())
		assert.Equal(t, apiv3models.BillingNotificationChannelStateFailed, webhook.Status.State)
		assert.Equal(t, "provider_unavailable", webhook.Status.Error.MustGet().Code)

		// and a legacy empty filter stays an empty list rather than null
		channel.EventTypeFilter = []v4.EventType{}
		out, err = ToAPIBillingNotificationChannel(channel)
		require.NoError(t, err)

		webhook, err = out.AsBillingNotificationChannelWebhook()
		require.NoError(t, err)
		assert.NotNil(t, webhook.EventTypeFilter)
		assert.Empty(t, webhook.EventTypeFilter)
	})

	t.Run("unknown channel type is an error", func(t *testing.T) {
		channel := newTestChannel()
		channel.Type = "carrier_pigeon"

		_, err := ToAPIBillingNotificationChannel(channel)
		require.Error(t, err)
	})
}

func TestReplaceNotificationChannel(t *testing.T) {
	replace := func(t *testing.T, service *fakeChannelService, body string) *httptest.ResponseRecorder {
		t.Helper()

		rec := httptest.NewRecorder()
		newTestHandler(service).UpdateNotificationChannel().With("01J0000000000000000000CHN1").ServeHTTP(rec, newRequest(t, http.MethodPut, body))

		return rec
	}

	const body = `{"type":"webhook","name":"n","config":{"url":"https://example.com/hook"},"event_type_filter":["v1.billing.invoice.created"]}`

	t.Run("maps to the replace input", func(t *testing.T) {
		// given a service that returns the replaced channel
		channel := newTestChannel()
		service := &fakeChannelService{channel: &channel}

		// when the channel is replaced without a signing secret
		rec := replace(t, service, body)

		// then the config is a full replace except the secret, which stays nil and keeps the stored one
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotNil(t, service.replaceInput)
		assert.Equal(t, models.NamespacedID{Namespace: "ns", ID: "01J0000000000000000000CHN1"}, service.replaceInput.NamespacedID)
		assert.Equal(t, v4.ChannelTypeWebhook, service.replaceInput.Type)
		assert.Equal(t, v4.WebhookConfigUpdate{
			URL:           lo.ToPtr("https://example.com/hook"),
			CustomHeaders: lo.ToPtr(map[string]string{}),
		}, service.replaceInput.Config)
		assert.Equal(t, []v4.EventType{{Version: 1, Name: "billing.invoice.created"}}, service.replaceInput.EventTypeFilter)
	})

	t.Run("an explicit signing secret and headers replace the stored ones", func(t *testing.T) {
		// given a service that returns the replaced channel
		channel := newTestChannel()
		service := &fakeChannelService{channel: &channel}

		// when the channel is replaced with a secret and headers
		rec := replace(t, service, `{"type":"webhook","name":"n","config":{"url":"https://example.com/hook","custom_headers":{"x-a":"b"},"signing_secret":"whsec_c2VjcmV0LXZhbHVlLXRoYXQtaXMtbG9uZw=="},"event_type_filter":["v1.billing.invoice.created"]}`)

		// then they map onto the update pointers
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotNil(t, service.replaceInput)
		assert.Equal(t, v4.WebhookConfigUpdate{
			URL:           lo.ToPtr("https://example.com/hook"),
			CustomHeaders: lo.ToPtr(map[string]string{"x-a": "b"}),
			SigningSecret: lo.ToPtr("whsec_c2VjcmV0LXZhbHVlLXRoYXQtaXMtbG9uZw=="),
		}, service.replaceInput.Config)
		assert.Equal(t, []v4.EventType{{Version: 1, Name: "billing.invoice.created"}}, service.replaceInput.EventTypeFilter)
	})

	t.Run("a deleted channel is gone", func(t *testing.T) {
		// given a service that rejects the replace of a deleted channel
		service := &fakeChannelService{err: &v4.ChannelDeletedError{ID: models.NamespacedID{Namespace: "ns", ID: "01J0000000000000000000CHN1"}}}

		// when the channel is replaced
		rec := replace(t, service, body)

		// then it is a 410 problem
		require.Equal(t, http.StatusGone, rec.Code, rec.Body.String())
		assert.Equal(t, apierrors.ContentTypeProblemValue, rec.Header().Get("Content-Type"))
	})
}

func TestDeleteNotificationChannel(t *testing.T) {
	deleteChannel := func(t *testing.T, service *fakeChannelService) *httptest.ResponseRecorder {
		t.Helper()

		rec := httptest.NewRecorder()
		newTestHandler(service).DeleteNotificationChannel().With("01J0000000000000000000CHN1").ServeHTTP(rec, newRequest(t, http.MethodDelete, ""))

		return rec
	}

	t.Run("deletion in progress is accepted", func(t *testing.T) {
		// given a channel whose deletion the provider has not confirmed
		channel := newTestChannel()
		channel.Status.State = v4.ChannelStateDeleting
		service := &fakeChannelService{channel: &channel}

		// when it is deleted
		rec := deleteChannel(t, service)

		// then it is 202 with the channel
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		assert.Equal(t, &models.NamespacedID{Namespace: "ns", ID: channel.ID}, service.deleteID)

		var body apiv3models.BillingNotificationChannelWebhook
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, apiv3models.BillingNotificationChannelStateDeleting, body.Status.State)
		assert.True(t, body.DeletedAt.IsNull())
	})

	t.Run("confirmed deletion is ok", func(t *testing.T) {
		// given a channel the provider has deleted
		channel := newTestChannel()
		deletedAt := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
		channel.DeletedAt = &deletedAt
		service := &fakeChannelService{channel: &channel}

		// when the deletion is repeated
		rec := deleteChannel(t, service)

		// then it is 200 with the channel and its deleted_at
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var body apiv3models.BillingNotificationChannelWebhook
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, deletedAt, body.DeletedAt.MustGet())
	})

	t.Run("not found", func(t *testing.T) {
		// given an unknown channel
		service := &fakeChannelService{err: models.NewGenericNotFoundError(errors.New("channel not found"))}

		// when it is deleted
		rec := deleteChannel(t, service)

		// then it is a 404 problem
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})
}

func TestErrorEncoder(t *testing.T) {
	ctx := context.WithValue(t.Context(), middleware.RequestIDKey, "test-request-id")
	r := httptest.NewRequestWithContext(ctx, http.MethodPut, "/", nil)

	t.Run("channel deleted is gone", func(t *testing.T) {
		// given a replace of a deleted channel, wrapped by the service
		err := errors.Join(errors.New("replace failed"), &v4.ChannelDeletedError{ID: models.NamespacedID{Namespace: "ns", ID: "id"}})
		w := httptest.NewRecorder()

		// when the error is encoded
		handled := errorEncoder()(ctx, err, w, r)

		// then it is a 410 problem
		require.True(t, handled)
		assert.Equal(t, http.StatusGone, w.Code)
		assert.Equal(t, apierrors.ContentTypeProblemValue, w.Header().Get("Content-Type"))
		assert.Contains(t, w.Body.String(), apierrors.GoneType)
	})

	t.Run("other errors are not handled", func(t *testing.T) {
		w := httptest.NewRecorder()

		assert.False(t, errorEncoder()(ctx, errors.New("boom"), w, r))
		assert.Empty(t, w.Body.String())
	})
}

func TestUnimplementedServiceIsNotImplemented(t *testing.T) {
	h := newTestHandler(v4.UnimplementedService{})

	const body = `{"type":"webhook","name":"n","config":{"url":"https://example.com/hook"},"event_type_filter":["v1.billing.invoice.created"]}`

	for name, serve := range map[string]func(rec *httptest.ResponseRecorder){
		"list": func(rec *httptest.ResponseRecorder) {
			h.ListNotificationChannels().With(ListNotificationChannelsParams{}).ServeHTTP(rec, newRequest(t, http.MethodGet, ""))
		},
		"create": func(rec *httptest.ResponseRecorder) {
			h.CreateNotificationChannel().ServeHTTP(rec, newRequest(t, http.MethodPost, body))
		},
		"get": func(rec *httptest.ResponseRecorder) {
			h.GetNotificationChannel().With("ch-1").ServeHTTP(rec, newRequest(t, http.MethodGet, ""))
		},
		"replace": func(rec *httptest.ResponseRecorder) {
			h.UpdateNotificationChannel().With("ch-1").ServeHTTP(rec, newRequest(t, http.MethodPut, body))
		},
		"delete": func(rec *httptest.ResponseRecorder) {
			h.DeleteNotificationChannel().With("ch-1").ServeHTTP(rec, newRequest(t, http.MethodDelete, ""))
		},
	} {
		t.Run(name, func(t *testing.T) {
			// when an endpoint is served by the stand-in service
			rec := httptest.NewRecorder()
			serve(rec)

			// then it is a 501 problem
			assert.Equal(t, http.StatusNotImplemented, rec.Code)
			assert.Equal(t, apierrors.ContentTypeProblemValue, rec.Header().Get("Content-Type"))

			var problem struct {
				Status int `json:"status"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
			assert.Equal(t, http.StatusNotImplemented, problem.Status)
		})
	}
}
