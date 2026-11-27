package eventtypes

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/api/v3/apierrors"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/openmeter/notification/v4/definitions"
	"github.com/openmeterio/openmeter/pkg/models"
)

type fakeEventService struct {
	v4.UnimplementedService

	input *v4.SendTestEventInput
}

func (f *fakeEventService) SendTestEvent(_ context.Context, input v4.SendTestEventInput) (*v4.EventWithDeliveryStatuses, error) {
	f.input = &input

	return &v4.EventWithDeliveryStatuses{
		Event: v4.Event{
			NamespacedID: models.NamespacedID{Namespace: input.Namespace, ID: "01J0000000000000000000EVT1"},
			EventType:    input.EventType,
			CreatedAt:    time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC),
			Payload:      json.RawMessage(`{"test":true}`),
		},
	}, nil
}

func testRequest(t *testing.T, h Handler, eventType string) *httptest.ResponseRecorder {
	t.Helper()

	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	r = r.WithContext(context.WithValue(r.Context(), middleware.RequestIDKey, "test-request-id"))

	rec := httptest.NewRecorder()
	h.TestNotificationEventType().With(eventType).ServeHTTP(rec, r)

	return rec
}

func TestTestNotificationEventType(t *testing.T) {
	registry, err := v4.NewEventRegistry(v4.EventRegistryConfig{
		Logger:      slog.New(slog.DiscardHandler),
		Definitions: definitions.All(),
	})
	require.NoError(t, err)

	newHandler := func(service v4.EventService) Handler {
		return New(func(context.Context) (string, error) { return "ns", nil }, registry, service)
	}

	t.Run("sends a test event and returns the event detail", func(t *testing.T) {
		// given a service that creates the test event
		service := &fakeEventService{}

		// when a test event of a type is requested
		rec := testRequest(t, newHandler(service), "v1.billing.invoice.created")

		// then the service gets the namespace and parsed type, and the response is 201 with the event
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		require.NotNil(t, service.input)
		assert.Equal(t, "ns", service.input.Namespace)
		assert.Equal(t, v4.EventType{Name: "billing.invoice.created", Version: 1}, service.input.EventType)

		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "01J0000000000000000000EVT1", body["id"])
		assert.Equal(t, "v1.billing.invoice.created", body["event_type"])
		assert.Equal(t, []any{}, body["delivery_statuses"])
		assert.Contains(t, body, "delivery_summary")
	})

	t.Run("an invalid event type is a bad request", func(t *testing.T) {
		// given a service
		service := &fakeEventService{}

		// when a legacy type name is requested
		rec := testRequest(t, newHandler(service), "invoice.created")

		// then it is rejected before the service
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Nil(t, service.input)
	})

	t.Run("the stand-in service answers 501", func(t *testing.T) {
		// when the stand-in service serves the request
		rec := testRequest(t, newHandler(v4.UnimplementedService{}), "v1.billing.invoice.created")

		// then it is a 501 problem
		assert.Equal(t, http.StatusNotImplemented, rec.Code)
		assert.Equal(t, apierrors.ContentTypeProblemValue, rec.Header().Get("Content-Type"))
	})
}
