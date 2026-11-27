package channels

import (
	"context"
	"net/http"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/api/v3/apierrors"
	"github.com/openmeterio/openmeter/api/v3/filters"
	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	"github.com/openmeterio/openmeter/api/v3/request"
	"github.com/openmeterio/openmeter/api/v3/response"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/framework/commonhttp"
	"github.com/openmeterio/openmeter/pkg/framework/transport/httptransport"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
)

const defaultListNotificationChannelsPageSize = 20

type (
	ListNotificationChannelsRequest  = v4.ListChannelsInput
	ListNotificationChannelsResponse = response.CursorPaginationResponse[apiv3models.BillingNotificationChannel]
	ListNotificationChannelsParams   = apiv3models.ListBillingNotificationChannelsParams
	ListNotificationChannelsHandler  = httptransport.HandlerWithArgs[ListNotificationChannelsRequest, ListNotificationChannelsResponse, ListNotificationChannelsParams]
)

func (h *handler) ListNotificationChannels() ListNotificationChannelsHandler {
	return httptransport.NewHandlerWithArgs(
		func(ctx context.Context, r *http.Request, params ListNotificationChannelsParams) (ListNotificationChannelsRequest, error) {
			ns, err := h.resolveNamespace(ctx)
			if err != nil {
				return ListNotificationChannelsRequest{}, err
			}

			page, err := request.ParseCursorPage(ctx, params.Page, defaultListNotificationChannelsPageSize, pagination.DecodeCursor)
			if err != nil {
				return ListNotificationChannelsRequest{}, err
			}

			order, err := request.ParseSortOrder(ctx, params.Sort, "created_at", request.SortOrderAsc)
			if err != nil {
				return ListNotificationChannelsRequest{}, err
			}

			req := ListNotificationChannelsRequest{
				NamespacedModel: models.NamespacedModel{Namespace: ns},
				Page:            pagination.CursorPage{Size: page.Size, After: page.After, Before: page.Before},
				Order:           order.ToSortxOrder(),
				IncludeDeleted:  lo.FromPtr(params.IncludeDeleted),
			}

			if params.Filter != nil {
				if err := applyAPIChannelFilters(ctx, &req, *params.Filter); err != nil {
					return ListNotificationChannelsRequest{}, err
				}
			}

			return req, nil
		},
		func(ctx context.Context, req ListNotificationChannelsRequest) (ListNotificationChannelsResponse, error) {
			result, err := h.service.ListChannels(ctx, req)
			if err != nil {
				return ListNotificationChannelsResponse{}, err
			}

			items, err := lo.MapErr(result.Items, func(item v4.Channel, _ int) (apiv3models.BillingNotificationChannel, error) {
				return ToAPIBillingNotificationChannel(item)
			})
			if err != nil {
				return ListNotificationChannelsResponse{}, err
			}

			return ListNotificationChannelsResponse{
				Data: items,
				Meta: response.NewCursorMeta(req.Page.Size, response.NewCursorPageEdges(result)),
			}, nil
		},
		commonhttp.JSONResponseEncoderWithStatus[ListNotificationChannelsResponse](http.StatusOK),
		httptransport.AppendOptions(
			h.options,
			httptransport.WithOperationName("list-billing-notification-channels"),
			httptransport.WithErrorEncoder(apierrors.GenericErrorEncoder()),
		)...,
	)
}

func applyAPIChannelFilters(ctx context.Context, req *ListNotificationChannelsRequest, params apiv3models.ListNotificationChannelsParamsFilter) error {
	badRequest := func(field string, err error) error {
		return apierrors.NewBadRequestError(ctx, err, apierrors.InvalidParameters{
			{Field: field, Reason: err.Error(), Source: apierrors.InvalidParamSourceQuery},
		})
	}

	id, err := filters.FromAPIFilterULID(params.Id)
	if err != nil {
		return badRequest("filter[id]", err)
	}

	req.ID = id

	name, err := filters.FromAPIFilterString(params.Name)
	if err != nil {
		return badRequest("filter[name]", err)
	}

	req.Name = name

	values, err := filters.ExactValues(params.Type)
	if err != nil {
		return badRequest("filter[type]", err)
	}

	for _, value := range values {
		channelType, err := fromAPIChannelType(value)
		if err != nil {
			return badRequest("filter[type]", err)
		}

		req.Types = append(req.Types, channelType)
	}

	disabled, err := filters.FromAPIFilterBoolean(params.Disabled)
	if err != nil {
		return badRequest("filter[disabled]", err)
	}

	if disabled != nil {
		req.Disabled = disabled.Eq
	}

	createdAt, err := filters.FromAPIFilterDateTime(params.CreatedAt)
	if err != nil {
		return badRequest("filter[created_at]", err)
	}

	req.CreatedAt = createdAt

	updatedAt, err := filters.FromAPIFilterDateTime(params.UpdatedAt)
	if err != nil {
		return badRequest("filter[updated_at]", err)
	}

	req.UpdatedAt = updatedAt

	return nil
}
