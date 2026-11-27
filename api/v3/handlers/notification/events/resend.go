package events

import (
	"context"
	"errors"
	"net/http"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/api/v3/apierrors"
	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	"github.com/openmeterio/openmeter/api/v3/request"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/framework/commonhttp"
	"github.com/openmeterio/openmeter/pkg/framework/transport/httptransport"
	"github.com/openmeterio/openmeter/pkg/models"
)

type (
	ResendNotificationEventRequest  = v4.ResendEventInput
	ResendNotificationEventResponse = any
	ResendNotificationEventParams   = string
	ResendNotificationEventHandler  = httptransport.HandlerWithArgs[ResendNotificationEventRequest, ResendNotificationEventResponse, ResendNotificationEventParams]
)

// The service only resets the selected delivery statuses; the delivery worker
// picks them up afterwards, hence the bodyless 202.
func (h *handler) ResendNotificationEvent() ResendNotificationEventHandler {
	return httptransport.NewHandlerWithArgs(
		func(ctx context.Context, r *http.Request, eventID ResendNotificationEventParams) (ResendNotificationEventRequest, error) {
			ns, err := h.resolveNamespace(ctx)
			if err != nil {
				return ResendNotificationEventRequest{}, err
			}

			// The body is optional: without it, every channel is resent.
			body := apiv3models.ResendBillingNotificationEventRequest{}
			if err := request.ParseOptionalBody(r, &body); err != nil {
				return ResendNotificationEventRequest{}, err
			}

			// An explicit empty list selects nothing, so it is rejected instead of
			// being read as "all".
			if body.ChannelIds != nil && len(*body.ChannelIds) == 0 {
				err := errors.New("channel_ids must not be empty when provided")

				return ResendNotificationEventRequest{}, apierrors.NewBadRequestError(ctx, err, apierrors.InvalidParameters{
					{Field: "channel_ids", Reason: err.Error(), Source: apierrors.InvalidParamSourceBody},
				})
			}

			return ResendNotificationEventRequest{
				NamespacedID: models.NamespacedID{Namespace: ns, ID: eventID},
				ChannelIDs:   lo.FromPtr(body.ChannelIds),
			}, nil
		},
		func(ctx context.Context, req ResendNotificationEventRequest) (ResendNotificationEventResponse, error) {
			return nil, h.service.ResendEvent(ctx, req)
		},
		commonhttp.EmptyResponseEncoder[ResendNotificationEventResponse](http.StatusAccepted),
		httptransport.AppendOptions(
			h.options,
			httptransport.WithOperationName("resend-billing-notification-event"),
			httptransport.WithErrorEncoder(apierrors.GenericErrorEncoder()),
		)...,
	)
}
