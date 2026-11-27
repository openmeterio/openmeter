package eventtypes

import (
	"context"
	"fmt"
	"net/http"

	"github.com/openmeterio/openmeter/api/v3/apierrors"
	"github.com/openmeterio/openmeter/api/v3/handlers/notification/events"
	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/framework/commonhttp"
	"github.com/openmeterio/openmeter/pkg/framework/transport/httptransport"
	"github.com/openmeterio/openmeter/pkg/models"
)

type (
	TestNotificationEventTypeRequest  = v4.SendTestEventInput
	TestNotificationEventTypeResponse = apiv3models.BillingNotificationEvent
	TestNotificationEventTypeParams   = string
	TestNotificationEventTypeHandler  = httptransport.HandlerWithArgs[TestNotificationEventTypeRequest, TestNotificationEventTypeResponse, TestNotificationEventTypeParams]
)

func (h *handler) TestNotificationEventType() TestNotificationEventTypeHandler {
	return httptransport.NewHandlerWithArgs(
		func(ctx context.Context, r *http.Request, eventType TestNotificationEventTypeParams) (TestNotificationEventTypeRequest, error) {
			ns, err := h.resolveNamespace(ctx)
			if err != nil {
				return TestNotificationEventTypeRequest{}, err
			}

			t, err := v4.ParseEventType(eventType)
			if err != nil {
				return TestNotificationEventTypeRequest{}, apierrors.NewBadRequestError(ctx, err, apierrors.InvalidParameters{
					{Field: "notificationEventType", Reason: err.Error(), Source: apierrors.InvalidParamSourcePath},
				})
			}

			return TestNotificationEventTypeRequest{NamespacedModel: models.NamespacedModel{Namespace: ns}, EventType: t}, nil
		},
		func(ctx context.Context, req TestNotificationEventTypeRequest) (TestNotificationEventTypeResponse, error) {
			event, err := h.events.SendTestEvent(ctx, req)
			if err != nil {
				return TestNotificationEventTypeResponse{}, err
			}

			if event == nil {
				return TestNotificationEventTypeResponse{}, fmt.Errorf("failed to send test notification event: nil event returned")
			}

			return events.ToAPIBillingNotificationEvent(*event)
		},
		commonhttp.JSONResponseEncoderWithStatus[TestNotificationEventTypeResponse](http.StatusCreated),
		httptransport.AppendOptions(
			h.options,
			httptransport.WithOperationName("test-billing-notification-event-type"),
			httptransport.WithErrorEncoder(apierrors.GenericErrorEncoder()),
		)...,
	)
}
