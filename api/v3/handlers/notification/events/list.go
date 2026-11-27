package events

import (
	"context"
	"fmt"
	"net/http"

	"github.com/oklog/ulid/v2"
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

const defaultListNotificationEventsPageSize = 20

type (
	ListNotificationEventsRequest  = v4.ListEventsInput
	ListNotificationEventsResponse = response.CursorPaginationResponse[apiv3models.BillingNotificationEventSummary]
	ListNotificationEventsParams   = apiv3models.ListBillingNotificationEventsParams
	ListNotificationEventsHandler  = httptransport.HandlerWithArgs[ListNotificationEventsRequest, ListNotificationEventsResponse, ListNotificationEventsParams]
)

func (h *handler) ListNotificationEvents() ListNotificationEventsHandler {
	return httptransport.NewHandlerWithArgs(
		func(ctx context.Context, r *http.Request, params ListNotificationEventsParams) (ListNotificationEventsRequest, error) {
			ns, err := h.resolveNamespace(ctx)
			if err != nil {
				return ListNotificationEventsRequest{}, err
			}

			page, err := request.ParseCursorPage(ctx, params.Page, defaultListNotificationEventsPageSize, pagination.DecodeCursor)
			if err != nil {
				return ListNotificationEventsRequest{}, err
			}

			order, err := request.ParseSortOrder(ctx, params.Sort, "created_at", request.SortOrderDesc)
			if err != nil {
				return ListNotificationEventsRequest{}, err
			}

			req := ListNotificationEventsRequest{
				NamespacedModel: models.NamespacedModel{Namespace: ns},
				Page:            pagination.CursorPage{Size: page.Size, After: page.After, Before: page.Before},
				Order:           order.ToSortxOrder(),
			}

			if params.Filter != nil {
				if err := applyAPIEventFilters(ctx, &req, *params.Filter); err != nil {
					return ListNotificationEventsRequest{}, err
				}
			}

			return req, nil
		},
		func(ctx context.Context, req ListNotificationEventsRequest) (ListNotificationEventsResponse, error) {
			result, err := h.service.ListEvents(ctx, req)
			if err != nil {
				return ListNotificationEventsResponse{}, err
			}

			items, err := lo.MapErr(result.Items, func(item v4.EventWithDeliverySummary, _ int) (apiv3models.BillingNotificationEventSummary, error) {
				return ToAPIBillingNotificationEventSummary(item)
			})
			if err != nil {
				return ListNotificationEventsResponse{}, err
			}

			return ListNotificationEventsResponse{
				Data: items,
				Meta: response.NewCursorMeta(req.Page.Size, response.NewCursorPageEdges(result)),
			}, nil
		},
		commonhttp.JSONResponseEncoderWithStatus[ListNotificationEventsResponse](http.StatusOK),
		httptransport.AppendOptions(
			h.options,
			httptransport.WithOperationName("list-billing-notification-events"),
			httptransport.WithErrorEncoder(apierrors.GenericErrorEncoder()),
		)...,
	)
}

func applyAPIEventFilters(ctx context.Context, req *ListNotificationEventsRequest, params apiv3models.ListNotificationEventsParamsFilter) error {
	badRequest := func(field string, err error) error {
		return apierrors.NewBadRequestError(ctx, err, apierrors.InvalidParameters{
			{Field: field, Reason: err.Error(), Source: apierrors.InvalidParamSourceQuery},
		})
	}

	if params.EventType != nil {
		eventTypes, err := fromAPIEventTypeFilter(params.EventType)
		if err != nil {
			return badRequest("filter[event_type]", err)
		}

		req.EventTypes = eventTypes
	}

	createdAt, err := filters.FromAPIFilterDateTime(params.CreatedAt)
	if err != nil {
		return badRequest("filter[created_at]", err)
	}

	req.CreatedAt = createdAt

	channelIDs, err := exactULIDs(params.ChannelId)
	if err != nil {
		return badRequest("filter[channel_id]", err)
	}

	states, err := fromAPIDeliveryStateFilter(params.DeliveryState)
	if err != nil {
		return badRequest("filter[delivery_state]", err)
	}

	if params.ChannelId != nil || params.DeliveryState != nil {
		req.Delivery = &v4.EventDeliveryFilter{ChannelIDs: channelIDs, States: states}
	}

	if req.CustomerIDs, err = exactULIDs(params.CustomerId); err != nil {
		return badRequest("filter[customer_id]", err)
	}

	if req.FeatureIDs, err = exactULIDs(params.FeatureId); err != nil {
		return badRequest("filter[feature_id]", err)
	}

	return nil
}

// These filters ask whether an Event has a matching delivery or annotation, so
// only eq and oeq apply.
func exactULIDs(f *filters.FilterULID) ([]string, error) {
	values, err := filters.ExactValues((*filters.FilterStringExact)(f))
	if err != nil {
		return nil, err
	}

	for _, value := range values {
		if _, err := ulid.ParseStrict(value); err != nil {
			return nil, fmt.Errorf("invalid id %q: %w", value, err)
		}
	}

	return values, nil
}

func fromAPIDeliveryStateFilter(f *filters.FilterStringExact) ([]v4.EventDeliveryStatusState, error) {
	values, err := filters.ExactValues(f)
	if err != nil || len(values) == 0 {
		return nil, err
	}

	states := make([]v4.EventDeliveryStatusState, 0, len(values))

	for _, value := range values {
		state, err := fromAPIDeliveryState(apiv3models.BillingNotificationEventDeliveryState(value))
		if err != nil {
			return nil, err
		}

		states = append(states, state)
	}

	return states, nil
}

// The service filters on a set of exact types, so only eq and oeq apply.
func fromAPIEventTypeFilter(f *filters.FilterStringExact) ([]v4.EventType, error) {
	values, err := filters.ExactValues(f)
	if err != nil {
		return nil, err
	}

	eventTypes := make([]v4.EventType, 0, len(values))

	for _, value := range values {
		eventType, err := v4.ParseEventType(value)
		if err != nil {
			return nil, fmt.Errorf("invalid event type: %w", err)
		}

		eventTypes = append(eventTypes, eventType)
	}

	return eventTypes, nil
}
