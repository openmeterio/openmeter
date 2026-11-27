package rules

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/oapi-codegen/nullable"
	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/api/v3/apierrors"
	"github.com/openmeterio/openmeter/api/v3/labels"
	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/jsonx"
)

// fromAPIBillingNotificationRuleRequest reads the body of a create or replace,
// which share one shape. The configuration is passed through as written:
// Notification does not know its shape, the Event Registry validates it.
func fromAPIBillingNotificationRuleRequest(ctx context.Context, body apiv3models.BillingNotificationRuleRequest) (v4.RuleSpec, error) {
	badRequest := func(field string, err error) error {
		return apierrors.NewBadRequestError(ctx, err, apierrors.InvalidParameters{
			{Field: field, Reason: err.Error(), Source: apierrors.InvalidParamSourceBody},
		})
	}

	eventType, err := v4.ParseEventType(body.EventType)
	if err != nil {
		return v4.RuleSpec{}, badRequest("event_type", err)
	}

	configuration := lo.FromPtr(body.Configuration)

	configurationObject, err := jsonx.Object(configuration)
	if err != nil {
		return v4.RuleSpec{}, badRequest("configuration", fmt.Errorf("configuration must be a JSON object: %w", err))
	}

	// An omitted or null configuration is none, not a stored null.
	if configurationObject == nil {
		configuration = nil
	}

	metadata, err := labels.ToMetadata(body.Labels)
	if err != nil {
		return v4.RuleSpec{}, apierrors.NewBadRequestError(ctx, err, apierrors.InvalidParameters{
			{Field: "labels", Reason: err.Error(), Source: apierrors.InvalidParamSourceBody},
		})
	}

	return v4.RuleSpec{
		EventType:     eventType,
		Name:          body.Name,
		Disabled:      lo.FromPtr(body.Disabled),
		Configuration: configuration,
		Metadata:      metadata,
	}, nil
}

func ToAPIBillingNotificationRule(r v4.Rule) (apiv3models.BillingNotificationRule, error) {
	configurationObject, err := jsonx.Object(r.Configuration)
	if err != nil {
		return apiv3models.BillingNotificationRule{}, fmt.Errorf("configuration of notification rule %s: %w", r.ID, err)
	}

	// A Rule of an Event type without configuration stores none.
	configuration := r.Configuration
	if configurationObject == nil {
		configuration = json.RawMessage(`{}`)
	}

	deletedAt := nullable.NewNullNullable[apiv3models.DateTime]()
	if r.DeletedAt != nil {
		deletedAt = nullable.NewNullableWithValue(*r.DeletedAt)
	}

	return apiv3models.BillingNotificationRule{
		Id:            r.ID,
		EventType:     r.EventType.String(),
		Name:          r.Name,
		Disabled:      r.Disabled,
		Configuration: configuration,
		Revision:      int64(r.Revision),
		Labels:        labels.FromMetadataAnnotations(r.Metadata, r.Annotations),
		CreatedAt:     r.CreatedAt,
		UpdatedAt:     r.UpdatedAt,
		DeletedAt:     deletedAt,
	}, nil
}
