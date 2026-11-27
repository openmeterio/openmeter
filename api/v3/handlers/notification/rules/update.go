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
	UpdateNotificationRuleRequest  = v4.ReplaceRuleInput
	UpdateNotificationRuleResponse = apiv3models.BillingNotificationRule
	UpdateNotificationRuleParams   = string
	UpdateNotificationRuleHandler  = httptransport.HandlerWithArgs[UpdateNotificationRuleRequest, UpdateNotificationRuleResponse, UpdateNotificationRuleParams]
)

// The operation is a full replace: omitted fields reset instead of being kept.
func (h *handler) UpdateNotificationRule() UpdateNotificationRuleHandler {
	return httptransport.NewHandlerWithArgs(
		func(ctx context.Context, r *http.Request, ruleID UpdateNotificationRuleParams) (UpdateNotificationRuleRequest, error) {
			body := apiv3models.BillingNotificationRuleRequest{}
			if err := request.ParseBody(r, &body); err != nil {
				return UpdateNotificationRuleRequest{}, err
			}

			ns, err := h.resolveNamespace(ctx)
			if err != nil {
				return UpdateNotificationRuleRequest{}, err
			}

			spec, err := fromAPIBillingNotificationRuleRequest(ctx, body)
			if err != nil {
				return UpdateNotificationRuleRequest{}, err
			}

			return UpdateNotificationRuleRequest{
				NamespacedID: models.NamespacedID{Namespace: ns, ID: ruleID},
				RuleSpec:     spec,
			}, nil
		},
		func(ctx context.Context, req UpdateNotificationRuleRequest) (UpdateNotificationRuleResponse, error) {
			rule, err := h.service.ReplaceRule(ctx, req)
			if err != nil {
				return UpdateNotificationRuleResponse{}, err
			}

			if rule == nil {
				return UpdateNotificationRuleResponse{}, fmt.Errorf("failed to replace notification rule: nil rule returned")
			}

			return ToAPIBillingNotificationRule(*rule)
		},
		commonhttp.JSONResponseEncoderWithStatus[UpdateNotificationRuleResponse](http.StatusOK),
		httptransport.AppendOptions(
			h.options,
			httptransport.WithOperationName("update-billing-notification-rule"),
			httptransport.WithErrorEncoder(apierrors.GenericErrorEncoder()),
		)...,
	)
}
