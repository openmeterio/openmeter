package rules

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
	CreateNotificationRuleRequest  = v4.CreateRuleInput
	CreateNotificationRuleResponse = apiv3models.BillingNotificationRule
	CreateNotificationRuleHandler  = httptransport.Handler[CreateNotificationRuleRequest, CreateNotificationRuleResponse]
)

func (h *handler) CreateNotificationRule() CreateNotificationRuleHandler {
	return httptransport.NewHandler(
		func(ctx context.Context, r *http.Request) (CreateNotificationRuleRequest, error) {
			body := apiv3models.BillingNotificationRuleRequest{}
			if err := request.ParseBody(r, &body); err != nil {
				return CreateNotificationRuleRequest{}, err
			}

			ns, err := h.resolveNamespace(ctx)
			if err != nil {
				return CreateNotificationRuleRequest{}, err
			}

			spec, err := fromAPIBillingNotificationRuleRequest(ctx, body)
			if err != nil {
				return CreateNotificationRuleRequest{}, err
			}

			return CreateNotificationRuleRequest{NamespacedModel: models.NamespacedModel{Namespace: ns}, RuleSpec: spec}, nil
		},
		func(ctx context.Context, req CreateNotificationRuleRequest) (CreateNotificationRuleResponse, error) {
			rule, err := h.service.CreateRule(ctx, req)
			if err != nil {
				return CreateNotificationRuleResponse{}, err
			}

			if rule == nil {
				return CreateNotificationRuleResponse{}, fmt.Errorf("failed to create notification rule: nil rule returned")
			}

			return ToAPIBillingNotificationRule(*rule)
		},
		commonhttp.JSONResponseEncoderWithStatus[CreateNotificationRuleResponse](http.StatusCreated),
		httptransport.AppendOptions(
			h.options,
			httptransport.WithOperationName("create-billing-notification-rule"),
			httptransport.WithErrorEncoder(apierrors.GenericErrorEncoder()),
		)...,
	)
}
