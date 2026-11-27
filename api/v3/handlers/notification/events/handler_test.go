package events

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
	"github.com/openmeterio/openmeter/pkg/sortx"
)

// fakeEventService records the input of each call and returns the configured
// result.
type fakeEventService struct {
	v4.UnimplementedService

	listResult pagination.Result[v4.EventWithDeliverySummary]
	listInput  *v4.ListEventsInput

	getResult *v4.EventWithDeliveryStatuses
	getErr    error
	getID     *models.NamespacedID

	resendInput *v4.ResendEventInput
}

func (f *fakeEventService) ListEvents(_ context.Context, input v4.ListEventsInput) (pagination.Result[v4.EventWithDeliverySummary], error) {
	f.listInput = &input

	return f.listResult, nil
}

func (f *fakeEventService) GetEvent(_ context.Context, id models.NamespacedID) (*v4.EventWithDeliveryStatuses, error) {
	f.getID = &id

	return f.getResult, f.getErr
}

func (f *fakeEventService) ResendEvent(_ context.Context, input v4.ResendEventInput) error {
	f.resendInput = &input

	return nil
}

func newTestHandler(service v4.EventService) Handler {
	return New(func(context.Context) (string, error) { return "ns", nil }, service)
}

func newRequest(t *testing.T, method string, body string) *http.Request {
	t.Helper()

	var reader *bytes.Reader
	if body != "" {
		reader = bytes.NewReader([]byte(body))
	}

	var r *http.Request
	if reader == nil {
		r = httptest.NewRequestWithContext(t.Context(), method, "/", nil)
	} else {
		r = httptest.NewRequestWithContext(t.Context(), method, "/", reader)
	}

	ctx := context.WithValue(r.Context(), middleware.RequestIDKey, "test-request-id")

	return r.WithContext(ctx)
}

func listEvents(t *testing.T, h Handler, params ListNotificationEventsParams) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	h.ListNotificationEvents().With(params).ServeHTTP(rec, newRequest(t, http.MethodGet, ""))

	return rec
}

func testListItem(id string, createdAt time.Time) v4.EventWithDeliverySummary {
	event := newTestV4Event()
	event.ID = id
	event.CreatedAt = createdAt

	return v4.EventWithDeliverySummary{Event: event}
}

func TestListNotificationEvents(t *testing.T) {
	t.Run("filters", func(t *testing.T) {
		type testCase struct {
			name       string
			filter     apiv3models.ListNotificationEventsParamsFilter
			wantStatus int
			wantTypes  []v4.EventType
		}

		invoiceCreated := v4.EventType{Name: "billing.invoice.created", Version: 1}
		invoiceUpdated := v4.EventType{Name: "billing.invoice.updated", Version: 1}

		for _, tc := range []testCase{
			{
				name:       "eq",
				filter:     apiv3models.ListNotificationEventsParamsFilter{EventType: &filters.FilterStringExact{Eq: lo.ToPtr("v1.billing.invoice.created")}},
				wantStatus: http.StatusOK,
				wantTypes:  []v4.EventType{invoiceCreated},
			},
			{
				name: "oeq",
				filter: apiv3models.ListNotificationEventsParamsFilter{EventType: &filters.FilterStringExact{
					Oeq: []string{"v1.billing.invoice.created", "v1.billing.invoice.updated"},
				}},
				wantStatus: http.StatusOK,
				wantTypes:  []v4.EventType{invoiceCreated, invoiceUpdated},
			},
			{
				name:       "legacy type is not a canonical type",
				filter:     apiv3models.ListNotificationEventsParamsFilter{EventType: &filters.FilterStringExact{Eq: lo.ToPtr("invoice.created")}},
				wantStatus: http.StatusBadRequest,
			},
			{
				name:       "one invalid type in oeq",
				filter:     apiv3models.ListNotificationEventsParamsFilter{EventType: &filters.FilterStringExact{Oeq: []string{"v1.billing.invoice.created", "v0.x"}}},
				wantStatus: http.StatusBadRequest,
			},
			{
				name:       "neq is not supported",
				filter:     apiv3models.ListNotificationEventsParamsFilter{EventType: &filters.FilterStringExact{Neq: lo.ToPtr("v1.billing.invoice.created")}},
				wantStatus: http.StatusBadRequest,
			},
			{
				name: "eq and oeq cannot be combined",
				filter: apiv3models.ListNotificationEventsParamsFilter{EventType: &filters.FilterStringExact{
					Eq:  lo.ToPtr("v1.billing.invoice.created"),
					Oeq: []string{"v1.billing.invoice.updated"},
				}},
				wantStatus: http.StatusBadRequest,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given a service that lists nothing
				service := &fakeEventService{}

				// when the list is requested with the filter
				rec := listEvents(t, newTestHandler(service), ListNotificationEventsParams{Filter: &tc.filter})

				// then the event types reach the service, or the request is rejected
				require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())

				if tc.wantStatus != http.StatusOK {
					assert.Nil(t, service.listInput, "a rejected request must not reach the service")

					return
				}

				require.NotNil(t, service.listInput)
				assert.Equal(t, tc.wantTypes, service.listInput.EventTypes)
				assert.Equal(t, "ns", service.listInput.Namespace)
			})
		}
	})

	t.Run("delivery, customer and feature filters", func(t *testing.T) {
		type testCase struct {
			name         string
			filter       apiv3models.ListNotificationEventsParamsFilter
			wantStatus   int
			wantDelivery *v4.EventDeliveryFilter
			wantCustomer []string
			wantFeature  []string
		}

		const (
			channel1  = "01J0000000000000000000CHN1"
			channel2  = "01J0000000000000000000CHN2"
			customer1 = "01J0000000000000000000CST1"
			feature1  = "01J0000000000000000000FTR1"
		)

		for _, tc := range []testCase{
			{
				name:         "channel alone",
				filter:       apiv3models.ListNotificationEventsParamsFilter{ChannelId: &filters.FilterULID{Oeq: []string{channel1, channel2}}},
				wantStatus:   http.StatusOK,
				wantDelivery: &v4.EventDeliveryFilter{ChannelIDs: []string{channel1, channel2}},
			},
			{
				name:         "delivery state alone",
				filter:       apiv3models.ListNotificationEventsParamsFilter{DeliveryState: &filters.FilterStringExact{Eq: lo.ToPtr("failed")}},
				wantStatus:   http.StatusOK,
				wantDelivery: &v4.EventDeliveryFilter{States: []v4.EventDeliveryStatusState{v4.EventDeliveryStatusStateFailed}},
			},
			{
				name: "channel and delivery state apply to the same delivery",
				filter: apiv3models.ListNotificationEventsParamsFilter{
					ChannelId:     &filters.FilterULID{Eq: lo.ToPtr(channel1)},
					DeliveryState: &filters.FilterStringExact{Oeq: []string{"failed", "resending"}},
				},
				wantStatus: http.StatusOK,
				wantDelivery: &v4.EventDeliveryFilter{
					ChannelIDs: []string{channel1},
					States:     []v4.EventDeliveryStatusState{v4.EventDeliveryStatusStateFailed, v4.EventDeliveryStatusStateResending},
				},
			},
			{
				name: "customer and feature",
				filter: apiv3models.ListNotificationEventsParamsFilter{
					CustomerId: &filters.FilterULID{Eq: lo.ToPtr(customer1)},
					FeatureId:  &filters.FilterULID{Eq: lo.ToPtr(feature1)},
				},
				wantStatus:   http.StatusOK,
				wantCustomer: []string{customer1},
				wantFeature:  []string{feature1},
			},
			{
				name:       "unknown delivery state",
				filter:     apiv3models.ListNotificationEventsParamsFilter{DeliveryState: &filters.FilterStringExact{Eq: lo.ToPtr("succeeded")}},
				wantStatus: http.StatusBadRequest,
			},
			{
				name:       "channel neq is not supported",
				filter:     apiv3models.ListNotificationEventsParamsFilter{ChannelId: &filters.FilterULID{Neq: lo.ToPtr(channel1)}},
				wantStatus: http.StatusBadRequest,
			},
			{
				name:       "customer neq is not supported",
				filter:     apiv3models.ListNotificationEventsParamsFilter{CustomerId: &filters.FilterULID{Neq: lo.ToPtr(customer1)}},
				wantStatus: http.StatusBadRequest,
			},
			{
				name:       "malformed feature id",
				filter:     apiv3models.ListNotificationEventsParamsFilter{FeatureId: &filters.FilterULID{Eq: lo.ToPtr("feature-1")}},
				wantStatus: http.StatusBadRequest,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given a service that lists nothing
				service := &fakeEventService{}

				// when the list is requested with the filter
				rec := listEvents(t, newTestHandler(service), ListNotificationEventsParams{Filter: &tc.filter})

				// then the filters reach the service, or the request is rejected
				require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())

				if tc.wantStatus != http.StatusOK {
					assert.Nil(t, service.listInput, "a rejected request must not reach the service")

					return
				}

				require.NotNil(t, service.listInput)
				assert.Equal(t, tc.wantDelivery, service.listInput.Delivery)
				assert.Equal(t, tc.wantCustomer, service.listInput.CustomerIDs)
				assert.Equal(t, tc.wantFeature, service.listInput.FeatureIDs)
			})
		}
	})

	t.Run("created_at range", func(t *testing.T) {
		// given a created_at range
		from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		to := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
		service := &fakeEventService{}

		// when the list is requested
		rec := listEvents(t, newTestHandler(service), ListNotificationEventsParams{
			Filter: &apiv3models.ListNotificationEventsParamsFilter{
				CreatedAt: &filters.FilterDateTime{Gte: &from, Lt: &to},
			},
		})

		// then the service gets a time filter
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotNil(t, service.listInput.CreatedAt)
		require.NoError(t, service.listInput.CreatedAt.Validate())
	})

	t.Run("sort", func(t *testing.T) {
		for name, tc := range map[string]struct {
			sort      *string
			wantOrder sortx.Order
			wantErr   bool
		}{
			"default is newest first": {wantOrder: sortx.OrderDesc},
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
				service := &fakeEventService{}

				// when the list is requested with the sort
				rec := listEvents(t, newTestHandler(service), ListNotificationEventsParams{Sort: tc.sort})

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

	t.Run("default page size and empty page", func(t *testing.T) {
		// given a service with no events
		service := &fakeEventService{}

		// when the list is requested without a page
		rec := listEvents(t, newTestHandler(service), ListNotificationEventsParams{})

		// then the default size applies, and the empty page has null next and previous and an empty data list
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, defaultListNotificationEventsPageSize, service.listInput.Page.Size)
		assert.JSONEq(t, `{"data":[],"meta":{"page":{"next":null,"previous":null,"size":20}}}`, rec.Body.String())
	})

	t.Run("cursor round trip and next/previous meta", func(t *testing.T) {
		// given a page of two events with more events on both sides
		newer := testListItem("01J0000000000000000000EVT2", time.Date(2026, 11, 20, 10, 0, 5, 123456789, time.UTC))
		older := testListItem("01J0000000000000000000EVT1", time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC))
		service := &fakeEventService{listResult: pagination.Result[v4.EventWithDeliverySummary]{
			Items:          []v4.EventWithDeliverySummary{newer, older},
			NextCursor:     lo.ToPtr(pagination.NewCursor(older.CreatedAt, older.ID)),
			PreviousCursor: lo.ToPtr(pagination.NewCursor(newer.CreatedAt, newer.ID)),
		}}
		h := newTestHandler(service)

		// when the first page is listed
		rec := listEvents(t, h, ListNotificationEventsParams{Page: &apiv3models.CursorPaginationQuery{Size: lo.ToPtr(2)}})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var body response.CursorPaginationResponse[apiv3models.BillingNotificationEventSummary]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))

		// then the order is kept and the cursors are the (created_at, id) of the edge items
		require.Len(t, body.Data, 2)
		assert.Equal(t, newer.ID, body.Data[0].Id)
		assert.Equal(t, 2, service.listInput.Page.Size)

		wantFirst := pagination.NewCursor(newer.CreatedAt, newer.ID).Encode()
		wantLast := pagination.NewCursor(older.CreatedAt, older.ID).Encode()
		assert.Equal(t, wantFirst, lo.FromPtr(body.Meta.Page.First))
		assert.Equal(t, wantLast, lo.FromPtr(body.Meta.Page.Last))
		assert.Equal(t, wantLast, body.Meta.Page.Next.MustGet(), "next continues after the last item")
		assert.Equal(t, wantFirst, body.Meta.Page.Previous.MustGet(), "previous continues before the first item")

		// when the next cursor is sent back as page[after]
		next := body.Meta.Page.Next.MustGet()
		listEvents(t, h, ListNotificationEventsParams{Page: &apiv3models.CursorPaginationQuery{After: &next}})

		// then the service gets the decoded cursor, with its sub-second time
		require.NotNil(t, service.listInput.Page.After)
		assert.Nil(t, service.listInput.Page.Before)
		assert.Equal(t, older.ID, service.listInput.Page.After.ID)
		assert.True(t, older.CreatedAt.Equal(service.listInput.Page.After.Time))

		// when the previous cursor is sent back as page[before]
		previous := body.Meta.Page.Previous.MustGet()
		listEvents(t, h, ListNotificationEventsParams{Page: &apiv3models.CursorPaginationQuery{Before: &previous}})

		// then the service gets it as the before cursor
		require.NotNil(t, service.listInput.Page.Before)
		assert.Nil(t, service.listInput.Page.After)
		assert.Equal(t, newer.ID, service.listInput.Page.Before.ID)
		assert.True(t, newer.CreatedAt.Equal(service.listInput.Page.Before.Time))
	})

	t.Run("next and previous come from the service cursors", func(t *testing.T) {
		newer := testListItem("01J0000000000000000000EVT2", time.Date(2026, 11, 20, 10, 0, 5, 0, time.UTC))
		older := testListItem("01J0000000000000000000EVT1", time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC))
		// A cursor the service sets need not be an edge item: it is passed through as is.
		next := pagination.NewCursor(time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC), "01J0000000000000000000NEXT")
		previous := pagination.NewCursor(time.Date(2026, 11, 20, 11, 0, 0, 0, time.UTC), "01J0000000000000000000PREV")

		for name, tc := range map[string]struct {
			next, previous *pagination.Cursor
		}{
			"next only":     {next: &next},
			"previous only": {previous: &previous},
			"both":          {next: &next, previous: &previous},
			"none":          {},
		} {
			t.Run(name, func(t *testing.T) {
				// given a page with these cursors
				service := &fakeEventService{listResult: pagination.Result[v4.EventWithDeliverySummary]{
					Items:          []v4.EventWithDeliverySummary{newer, older},
					NextCursor:     tc.next,
					PreviousCursor: tc.previous,
				}}

				// when it is listed
				rec := listEvents(t, newTestHandler(service), ListNotificationEventsParams{})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

				var body response.CursorPaginationResponse[apiv3models.BillingNotificationEventSummary]
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))

				// then each meta cursor is the encoded service cursor, or null
				assert.Equal(t, tc.next == nil, body.Meta.Page.Next.IsNull())
				assert.Equal(t, tc.previous == nil, body.Meta.Page.Previous.IsNull())

				gotNext, _ := body.Meta.Page.Next.Get()
				gotPrevious, _ := body.Meta.Page.Previous.Get()
				assert.Equal(t, lo.FromPtr(tc.next.EncodePtr()), gotNext)
				assert.Equal(t, lo.FromPtr(tc.previous.EncodePtr()), gotPrevious)
			})
		}
	})

	t.Run("no next or previous page is null", func(t *testing.T) {
		// given a page without more events on either side
		service := &fakeEventService{listResult: pagination.Result[v4.EventWithDeliverySummary]{
			Items: []v4.EventWithDeliverySummary{testListItem("01J0000000000000000000EVT1", time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC))},
		}}

		// when it is listed
		rec := listEvents(t, newTestHandler(service), ListNotificationEventsParams{})
		require.Equal(t, http.StatusOK, rec.Code)

		var body response.CursorPaginationResponse[apiv3models.BillingNotificationEventSummary]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))

		// then both are null but the edges are set
		assert.True(t, body.Meta.Page.Next.IsNull())
		assert.True(t, body.Meta.Page.Previous.IsNull())
		assert.NotNil(t, body.Meta.Page.First)
		assert.NotNil(t, body.Meta.Page.Last)
	})

	t.Run("invalid cursor and after with before are bad requests", func(t *testing.T) {
		h := newTestHandler(&fakeEventService{})

		invalid := "not-a-cursor"
		rec := listEvents(t, h, ListNotificationEventsParams{Page: &apiv3models.CursorPaginationQuery{After: &invalid}})
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		cursor := pagination.NewCursor(time.Now(), "id").Encode()
		rec = listEvents(t, h, ListNotificationEventsParams{Page: &apiv3models.CursorPaginationQuery{After: &cursor, Before: &cursor}})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})
}

func TestGetNotificationEvent(t *testing.T) {
	t.Run("returns the event with its delivery statuses", func(t *testing.T) {
		// given an event with one delivery status
		service := &fakeEventService{getResult: &v4.EventWithDeliveryStatuses{
			Event: newTestV4Event(),
			DeliveryStatuses: []v4.EventDeliveryStatus{{
				ChannelID: "ch-1",
				State:     v4.EventDeliveryStatusStateSuccess,
				UpdatedAt: time.Date(2026, 11, 20, 11, 0, 0, 0, time.UTC),
			}},
		}}

		// when it is read
		rec := httptest.NewRecorder()
		newTestHandler(service).GetNotificationEvent().With("01J0000000000000000000EVT1").ServeHTTP(rec, newRequest(t, http.MethodGet, ""))

		// then the id is namespaced and the detail is returned
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, models.NamespacedID{Namespace: "ns", ID: "01J0000000000000000000EVT1"}, *service.getID)

		var body apiv3models.BillingNotificationEvent
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, int32(1), body.DeliverySummary.Success)
		require.Len(t, body.DeliveryStatuses, 1)
		assert.Equal(t, "ch-1", body.DeliveryStatuses[0].ChannelId)
	})

	t.Run("not found is a 404 problem", func(t *testing.T) {
		// given a service that does not know the event
		service := &fakeEventService{getErr: models.NewGenericNotFoundError(assert.AnError)}

		// when it is read
		rec := httptest.NewRecorder()
		newTestHandler(service).GetNotificationEvent().With("missing").ServeHTTP(rec, newRequest(t, http.MethodGet, ""))

		// then the response is a not found problem
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Equal(t, apierrors.ContentTypeProblemValue, rec.Header().Get("Content-Type"))
	})
}

func TestResendNotificationEvent(t *testing.T) {
	resend := func(t *testing.T, service v4.EventService, body string) *httptest.ResponseRecorder {
		t.Helper()

		rec := httptest.NewRecorder()
		newTestHandler(service).ResendNotificationEvent().With("evt-1").ServeHTTP(rec, newRequest(t, http.MethodPost, body))

		return rec
	}

	for _, tc := range []struct {
		name         string
		body         string
		wantStatus   int
		wantChannels []string
	}{
		{name: "no body selects all channels", wantStatus: http.StatusAccepted},
		{name: "empty object selects all channels", body: `{}`, wantStatus: http.StatusAccepted},
		{name: "null channel_ids selects all channels", body: `{"channel_ids":null}`, wantStatus: http.StatusAccepted},
		{name: "explicit channels", body: `{"channel_ids":["a","b"]}`, wantStatus: http.StatusAccepted, wantChannels: []string{"a", "b"}},
		{name: "empty channel_ids is a bad request", body: `{"channel_ids":[]}`, wantStatus: http.StatusBadRequest},
		{name: "malformed body is a bad request", body: `{`, wantStatus: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given a service
			service := &fakeEventService{}

			// when the event is resent with the body
			rec := resend(t, service, tc.body)

			// then the status matches, and the service gets nil for all channels or the selection
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())

			if tc.wantStatus != http.StatusAccepted {
				assert.Nil(t, service.resendInput)

				return
			}

			assert.Empty(t, rec.Body.String())
			require.NotNil(t, service.resendInput)
			assert.Equal(t, models.NamespacedID{Namespace: "ns", ID: "evt-1"}, service.resendInput.NamespacedID)
			assert.Equal(t, tc.wantChannels, service.resendInput.ChannelIDs)
			assert.Equal(t, tc.wantChannels == nil, service.resendInput.ChannelIDs == nil)
		})
	}
}

func TestUnimplementedServiceIsNotImplemented(t *testing.T) {
	h := newTestHandler(v4.UnimplementedService{})

	for name, serve := range map[string]func(rec *httptest.ResponseRecorder){
		"list": func(rec *httptest.ResponseRecorder) {
			h.ListNotificationEvents().With(ListNotificationEventsParams{}).ServeHTTP(rec, newRequest(t, http.MethodGet, ""))
		},
		"get": func(rec *httptest.ResponseRecorder) {
			h.GetNotificationEvent().With("evt-1").ServeHTTP(rec, newRequest(t, http.MethodGet, ""))
		},
		"resend": func(rec *httptest.ResponseRecorder) {
			h.ResendNotificationEvent().With("evt-1").ServeHTTP(rec, newRequest(t, http.MethodPost, ""))
		},
	} {
		t.Run(name, func(t *testing.T) {
			// when an endpoint is served by the stand-in service
			rec := httptest.NewRecorder()
			serve(rec)

			// then it is a 501 problem
			assert.Equal(t, http.StatusNotImplemented, rec.Code)
			assert.Equal(t, apierrors.ContentTypeProblemValue, rec.Header().Get("Content-Type"))

			var body struct {
				Status int `json:"status"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, http.StatusNotImplemented, body.Status)
		})
	}
}
