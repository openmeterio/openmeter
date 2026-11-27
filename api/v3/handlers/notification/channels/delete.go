package channels

import (
	"context"
	"fmt"
	"net/http"

	"github.com/openmeterio/openmeter/api/v3/apierrors"
	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	"github.com/openmeterio/openmeter/pkg/framework/commonhttp"
	"github.com/openmeterio/openmeter/pkg/framework/transport/httptransport"
	"github.com/openmeterio/openmeter/pkg/models"
)

type (
	DeleteNotificationChannelRequest  = models.NamespacedID
	DeleteNotificationChannelParams   = string
	DeleteNotificationChannelResponse struct {
		Channel apiv3models.BillingNotificationChannel

		// Deleted is true once the provider confirmed the deletion.
		Deleted bool
	}
	DeleteNotificationChannelHandler = httptransport.HandlerWithArgs[DeleteNotificationChannelRequest, DeleteNotificationChannelResponse, DeleteNotificationChannelParams]
)

// Deleting a Channel is asynchronous: 202 until the provider confirmed it, 200
// after. Both carry the Channel.
func (h *handler) DeleteNotificationChannel() DeleteNotificationChannelHandler {
	return httptransport.NewHandlerWithArgs(
		func(ctx context.Context, r *http.Request, channelID DeleteNotificationChannelParams) (DeleteNotificationChannelRequest, error) {
			ns, err := h.resolveNamespace(ctx)
			if err != nil {
				return DeleteNotificationChannelRequest{}, err
			}

			return DeleteNotificationChannelRequest{Namespace: ns, ID: channelID}, nil
		},
		func(ctx context.Context, req DeleteNotificationChannelRequest) (DeleteNotificationChannelResponse, error) {
			channel, err := h.service.DeleteChannel(ctx, req)
			if err != nil {
				return DeleteNotificationChannelResponse{}, err
			}

			if channel == nil {
				return DeleteNotificationChannelResponse{}, fmt.Errorf("failed to delete notification channel: nil channel returned")
			}

			apiChannel, err := ToAPIBillingNotificationChannel(*channel)
			if err != nil {
				return DeleteNotificationChannelResponse{}, err
			}

			return DeleteNotificationChannelResponse{Channel: apiChannel, Deleted: channel.DeletedAt != nil}, nil
		},
		func(ctx context.Context, w http.ResponseWriter, r *http.Request, resp DeleteNotificationChannelResponse) error {
			status := http.StatusAccepted
			if resp.Deleted {
				status = http.StatusOK
			}

			return commonhttp.JSONResponseEncoderWithStatus[apiv3models.BillingNotificationChannel](status)(ctx, w, r, resp.Channel)
		},
		httptransport.AppendOptions(
			h.options,
			httptransport.WithOperationName("delete-billing-notification-channel"),
			httptransport.WithErrorEncoder(apierrors.GenericErrorEncoder()),
		)...,
	)
}
