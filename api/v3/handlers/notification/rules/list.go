package rules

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

const defaultListNotificationRulesPageSize = 20

type (
	ListNotificationRulesRequest  = v4.ListRulesInput
	ListNotificationRulesResponse = response.CursorPaginationResponse[apiv3models.BillingNotificationRule]
	ListNotificationRulesParams   = apiv3models.ListBillingNotificationRulesParams
	ListNotificationRulesHandler  = httptransport.HandlerWithArgs[ListNotificationRulesRequest, ListNotificationRulesResponse, ListNotificationRulesParams]
)

func (h *handler) ListNotificationRules() ListNotificationRulesHandler {
	return httptransport.NewHandlerWithArgs(
		func(ctx context.Context, r *http.Request, params ListNotificationRulesParams) (ListNotificationRulesRequest, error) {
			ns, err := h.resolveNamespace(ctx)
			if err != nil {
				return ListNotificationRulesRequest{}, err
			}

			page, err := request.ParseCursorPage(ctx, params.Page, defaultListNotificationRulesPageSize, pagination.DecodeCursor)
			if err != nil {
				return ListNotificationRulesRequest{}, err
			}

			order, err := request.ParseSortOrder(ctx, params.Sort, "created_at", request.SortOrderAsc)
			if err != nil {
				return ListNotificationRulesRequest{}, err
			}

			req := ListNotificationRulesRequest{
				NamespacedModel: models.NamespacedModel{Namespace: ns},
				Page:            pagination.CursorPage{Size: page.Size, After: page.After, Before: page.Before},
				Order:           order.ToSortxOrder(),
				IncludeDeleted:  lo.FromPtr(params.IncludeDeleted),
			}

			if params.Filter != nil {
				if err := applyAPIRuleFilters(ctx, &req, *params.Filter); err != nil {
					return ListNotificationRulesRequest{}, err
				}
			}

			return req, nil
		},
		func(ctx context.Context, req ListNotificationRulesRequest) (ListNotificationRulesResponse, error) {
			result, err := h.service.ListRules(ctx, req)
			if err != nil {
				return ListNotificationRulesResponse{}, err
			}

			items, err := lo.MapErr(result.Items, func(item v4.Rule, _ int) (apiv3models.BillingNotificationRule, error) {
				return ToAPIBillingNotificationRule(item)
			})
			if err != nil {
				return ListNotificationRulesResponse{}, err
			}

			return ListNotificationRulesResponse{
				Data: items,
				Meta: response.NewCursorMeta(req.Page.Size, response.NewCursorPageEdges(result)),
			}, nil
		},
		commonhttp.JSONResponseEncoderWithStatus[ListNotificationRulesResponse](http.StatusOK),
		httptransport.AppendOptions(
			h.options,
			httptransport.WithOperationName("list-billing-notification-rules"),
			httptransport.WithErrorEncoder(apierrors.GenericErrorEncoder()),
		)...,
	)
}

func applyAPIRuleFilters(ctx context.Context, req *ListNotificationRulesRequest, params apiv3models.ListNotificationRulesParamsFilter) error {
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

	values, err := filters.ExactValues(params.EventType)
	if err != nil {
		return badRequest("filter[event_type]", err)
	}

	for _, value := range values {
		eventType, err := v4.ParseEventType(value)
		if err != nil {
			return badRequest("filter[event_type]", err)
		}

		req.EventTypes = append(req.EventTypes, eventType)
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
