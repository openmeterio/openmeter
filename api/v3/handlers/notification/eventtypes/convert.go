package eventtypes

import (
	"fmt"

	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/jsonx"
)

func ToAPIBillingNotificationEventTypeSummary(d v4.EventTypeDefinition) apiv3models.BillingNotificationEventTypeSummary {
	out := apiv3models.BillingNotificationEventTypeSummary{
		Type:        d.EventType.String(),
		Description: d.Description,
	}

	if d.DeprecatedBy != nil {
		deprecatedBy := d.DeprecatedBy.String()
		out.DeprecatedBy = &deprecatedBy
	}

	return out
}

func ToAPIBillingNotificationEventTypeDefinition(d v4.EventTypeDefinition) (apiv3models.BillingNotificationEventTypeDefinition, error) {
	summary := ToAPIBillingNotificationEventTypeSummary(d)

	payload, err := jsonx.Object(d.PayloadJSONSchema)
	if err != nil {
		return apiv3models.BillingNotificationEventTypeDefinition{}, fmt.Errorf("payload JSON schema of %s: %w", d.EventType, err)
	}

	if payload == nil {
		payload = map[string]any{}
	}

	out := apiv3models.BillingNotificationEventTypeDefinition{
		Type:              summary.Type,
		Description:       summary.Description,
		DeprecatedBy:      summary.DeprecatedBy,
		PayloadJsonSchema: payload,
	}

	if d.Rule != nil {
		ruleConfig, err := jsonx.Object(d.Rule.JSONSchema)
		if err != nil {
			return apiv3models.BillingNotificationEventTypeDefinition{}, fmt.Errorf("rule config JSON schema of %s: %w", d.EventType, err)
		}

		// Omitted when the schema is absent.
		if ruleConfig != nil {
			out.RuleConfigJsonSchema = &ruleConfig
		}
	}

	return out, nil
}
