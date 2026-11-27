package channels

import (
	"context"
	"fmt"
	"net/http"

	"github.com/openmeterio/openmeter/api/v3/apierrors"
	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	"github.com/openmeterio/openmeter/api/v3/request"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/framework/commonhttp"
	"github.com/openmeterio/openmeter/pkg/framework/transport/httptransport"
	"github.com/openmeterio/openmeter/pkg/models"
)

type (
	UpdateNotificationChannelRequest  = v4.ReplaceChannelInput
	UpdateNotificationChannelResponse = apiv3models.BillingNotificationChannel
	UpdateNotificationChannelParams   = string
	UpdateNotificationChannelHandler  = httptransport.HandlerWithArgs[UpdateNotificationChannelRequest, UpdateNotificationChannelResponse, UpdateNotificationChannelParams]
)

// The operation is a full replace. A replace of a deleted Channel answers 410.
func (h *handler) UpdateNotificationChannel() UpdateNotificationChannelHandler {
	return httptransport.NewHandlerWithArgs(
		func(ctx context.Context, r *http.Request, channelID UpdateNotificationChannelParams) (UpdateNotificationChannelRequest, error) {
			body := apiv3models.BillingNotificationChannelRequest{}
			if err := request.ParseBody(r, &body); err != nil {
				return UpdateNotificationChannelRequest{}, err
			}

			ns, err := h.resolveNamespace(ctx)
			if err != nil {
				return UpdateNotificationChannelRequest{}, err
			}

			return fromAPIBillingNotificationChannelReplaceRequest(ctx, models.NamespacedID{Namespace: ns, ID: channelID}, body)
		},
		func(ctx context.Context, req UpdateNotificationChannelRequest) (UpdateNotificationChannelResponse, error) {
			channel, err := h.service.ReplaceChannel(ctx, req)
			if err != nil {
				return UpdateNotificationChannelResponse{}, err
			}

			if channel == nil {
				return UpdateNotificationChannelResponse{}, fmt.Errorf("failed to replace notification channel: nil channel returned")
			}

			return ToAPIBillingNotificationChannel(*channel)
		},
		commonhttp.JSONResponseEncoderWithStatus[UpdateNotificationChannelResponse](http.StatusOK),
		httptransport.AppendOptions(
			h.options,
			httptransport.WithOperationName("update-billing-notification-channel"),
			httptransport.WithErrorEncoder(apierrors.GenericErrorEncoder()),
			httptransport.WithErrorEncoder(errorEncoder()),
		)...,
	)
}
