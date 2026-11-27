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
	CreateNotificationChannelRequest  = v4.CreateChannelInput
	CreateNotificationChannelResponse = apiv3models.BillingNotificationChannel
	CreateNotificationChannelHandler  = httptransport.Handler[CreateNotificationChannelRequest, CreateNotificationChannelResponse]
)

func (h *handler) CreateNotificationChannel() CreateNotificationChannelHandler {
	return httptransport.NewHandler(
		func(ctx context.Context, r *http.Request) (CreateNotificationChannelRequest, error) {
			body := apiv3models.BillingNotificationChannelRequest{}
			if err := request.ParseBody(r, &body); err != nil {
				return CreateNotificationChannelRequest{}, err
			}

			ns, err := h.resolveNamespace(ctx)
			if err != nil {
				return CreateNotificationChannelRequest{}, err
			}

			spec, err := fromAPIBillingNotificationChannelRequest(ctx, body)
			if err != nil {
				return CreateNotificationChannelRequest{}, err
			}

			return CreateNotificationChannelRequest{NamespacedModel: models.NamespacedModel{Namespace: ns}, ChannelSpec: spec}, nil
		},
		func(ctx context.Context, req CreateNotificationChannelRequest) (CreateNotificationChannelResponse, error) {
			channel, err := h.service.CreateChannel(ctx, req)
			if err != nil {
				return CreateNotificationChannelResponse{}, err
			}

			if channel == nil {
				return CreateNotificationChannelResponse{}, fmt.Errorf("failed to create notification channel: nil channel returned")
			}

			return ToAPIBillingNotificationChannel(*channel)
		},
		commonhttp.JSONResponseEncoderWithStatus[CreateNotificationChannelResponse](http.StatusCreated),
		httptransport.AppendOptions(
			h.options,
			httptransport.WithOperationName("create-billing-notification-channel"),
			httptransport.WithErrorEncoder(apierrors.GenericErrorEncoder()),
		)...,
	)
}
