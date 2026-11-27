package events

import (
	"fmt"

	"github.com/oapi-codegen/nullable"

	apiv1models "github.com/openmeterio/openmeter/api/models"
	"github.com/openmeterio/openmeter/api/v3/labels"
	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/jsonx"
)

func ToAPIBillingNotificationEventSummary(e v4.EventWithDeliverySummary) (apiv3models.BillingNotificationEventSummary, error) {
	payload, err := jsonx.Object(e.Payload)
	if err != nil {
		return apiv3models.BillingNotificationEventSummary{}, fmt.Errorf("payload of notification event %s: %w", e.ID, err)
	}

	if payload == nil {
		payload = map[string]any{}
	}

	ruleSnapshot := nullable.NewNullNullable[apiv3models.BillingNotificationEventRuleSnapshot]()

	if e.RuleSnapshot != nil {
		snapshot, err := toAPIBillingNotificationEventRuleSnapshot(*e.RuleSnapshot)
		if err != nil {
			return apiv3models.BillingNotificationEventSummary{}, fmt.Errorf("rule snapshot of notification event %s: %w", e.ID, err)
		}

		ruleSnapshot = nullable.NewNullableWithValue(snapshot)
	}

	return apiv3models.BillingNotificationEventSummary{
		Id:           e.ID,
		EventType:    e.EventType.String(),
		CreatedAt:    e.CreatedAt,
		Payload:      payload,
		Labels:       labels.FromMetadataAnnotations(nil, e.Annotations),
		RuleSnapshot: ruleSnapshot,
		DeliverySummary: apiv3models.BillingNotificationEventDeliverySummary{
			Pending:   int32(e.DeliverySummary.Pending),
			Sending:   int32(e.DeliverySummary.Sending),
			Resending: int32(e.DeliverySummary.Resending),
			Success:   int32(e.DeliverySummary.Success),
			Failed:    int32(e.DeliverySummary.Failed),
		},
	}, nil
}

// The summary of a single Event counts its statuses, so the Get response and the
// list items always agree.
func ToAPIBillingNotificationEvent(e v4.EventWithDeliveryStatuses) (apiv3models.BillingNotificationEvent, error) {
	summary, err := ToAPIBillingNotificationEventSummary(v4.EventWithDeliverySummary{
		Event:           e.Event,
		DeliverySummary: v4.NewEventDeliverySummary(e.DeliveryStatuses),
	})
	if err != nil {
		return apiv3models.BillingNotificationEvent{}, err
	}

	statuses := make([]apiv3models.BillingNotificationEventChannelDeliveryStatus, 0, len(e.DeliveryStatuses))

	for _, status := range e.DeliveryStatuses {
		apiStatus, err := toAPIBillingNotificationEventChannelDeliveryStatus(status)
		if err != nil {
			return apiv3models.BillingNotificationEvent{}, fmt.Errorf("delivery status of notification event %s: %w", e.ID, err)
		}

		statuses = append(statuses, apiStatus)
	}

	return apiv3models.BillingNotificationEvent{
		Id:               summary.Id,
		EventType:        summary.EventType,
		CreatedAt:        summary.CreatedAt,
		Payload:          summary.Payload,
		Labels:           summary.Labels,
		RuleSnapshot:     summary.RuleSnapshot,
		DeliverySummary:  summary.DeliverySummary,
		DeliveryStatuses: statuses,
	}, nil
}

func toAPIBillingNotificationEventRuleSnapshot(s v4.RuleSnapshot) (apiv3models.BillingNotificationEventRuleSnapshot, error) {
	configuration, err := jsonx.Object(s.Configuration)
	if err != nil {
		return apiv3models.BillingNotificationEventRuleSnapshot{}, fmt.Errorf("configuration: %w", err)
	}

	if configuration == nil {
		configuration = map[string]any{}
	}

	return apiv3models.BillingNotificationEventRuleSnapshot{
		Name:          s.Name,
		EventType:     s.EventType.String(),
		Revision:      int64(s.Revision),
		Configuration: configuration,
	}, nil
}

// Provider data is not mapped: it is internal to the Provider.
func toAPIBillingNotificationEventChannelDeliveryStatus(s v4.EventDeliveryStatus) (apiv3models.BillingNotificationEventChannelDeliveryStatus, error) {
	state, err := toAPIBillingNotificationEventDeliveryState(s.State)
	if err != nil {
		return apiv3models.BillingNotificationEventChannelDeliveryStatus{}, err
	}

	attempts := make([]apiv3models.BillingNotificationEventChannelDeliveryAttempt, 0, len(s.Attempts))

	for _, attempt := range s.Attempts {
		attemptState, err := toAPIBillingNotificationEventDeliveryState(attempt.State)
		if err != nil {
			return apiv3models.BillingNotificationEventChannelDeliveryStatus{}, fmt.Errorf("attempt: %w", err)
		}

		out := apiv3models.BillingNotificationEventChannelDeliveryAttempt{
			State:     attemptState,
			Timestamp: attempt.Timestamp,
		}

		response, err := jsonx.Object(attempt.Response)
		if err != nil {
			return apiv3models.BillingNotificationEventChannelDeliveryStatus{}, fmt.Errorf("attempt response: %w", err)
		}

		if response != nil {
			out.Response = &response
		}

		attempts = append(attempts, out)
	}

	out := apiv3models.BillingNotificationEventChannelDeliveryStatus{
		ChannelId:          s.ChannelID,
		State:              state,
		DispatchGeneration: int64(s.DispatchGeneration),
		Error:              nullable.NewNullNullable[apiv3models.BillingNotificationEventDeliveryError](),
		NextReconcileAt:    nullable.NewNullNullable[apiv3models.DateTime](),
		UpdatedAt:          s.UpdatedAt,
		Attempts:           attempts,
	}

	if s.Error != nil {
		out.Error = nullable.NewNullableWithValue(apiv3models.BillingNotificationEventDeliveryError{
			Code:    s.Error.Code,
			Message: s.Error.Message,
		})
	}

	if s.NextReconcileAt != nil {
		out.NextReconcileAt = nullable.NewNullableWithValue(*s.NextReconcileAt)
	}

	return out, nil
}

func toAPIBillingNotificationEventDeliveryState(v v4.EventDeliveryStatusState) (apiv3models.BillingNotificationEventDeliveryState, error) {
	switch v {
	case v4.EventDeliveryStatusStatePending:
		return apiv3models.BillingNotificationEventDeliveryStatePending, nil
	case v4.EventDeliveryStatusStateSending:
		return apiv3models.BillingNotificationEventDeliveryStateSending, nil
	case v4.EventDeliveryStatusStateSuccess:
		return apiv3models.BillingNotificationEventDeliveryStateSuccess, nil
	case v4.EventDeliveryStatusStateFailed:
		return apiv3models.BillingNotificationEventDeliveryStateFailed, nil
	case v4.EventDeliveryStatusStateResending:
		return apiv3models.BillingNotificationEventDeliveryStateResending, nil
	default:
		return "", fmt.Errorf("invalid notification event delivery state: %s", v)
	}
}

// The stored value is the v1 API model, where `NUMBER` and `PERCENT` are deprecated
// aliases of `usage_value` and `usage_percentage`. Rules written before the rename
// must not show the legacy spelling on the v3 rules API.
func ToAPIBillingNotificationBalanceThresholdType(v apiv1models.NotificationRuleBalanceThresholdValueType) (apiv3models.BillingNotificationBalanceThresholdType, error) {
	switch v {
	case apiv1models.NotificationRuleBalanceThresholdValueTypeBalanceValue:
		return apiv3models.BillingNotificationBalanceThresholdTypeBalanceValue, nil
	case apiv1models.NotificationRuleBalanceThresholdValueTypeUsagePercentage,
		apiv1models.NotificationRuleBalanceThresholdValueTypePercent:
		return apiv3models.BillingNotificationBalanceThresholdTypeUsagePercentage, nil
	case apiv1models.NotificationRuleBalanceThresholdValueTypeUsageValue,
		apiv1models.NotificationRuleBalanceThresholdValueTypeNumber:
		return apiv3models.BillingNotificationBalanceThresholdTypeUsageValue, nil
	default:
		return "", fmt.Errorf("invalid notification balance threshold type: %s", v)
	}
}

func fromAPIDeliveryState(v apiv3models.BillingNotificationEventDeliveryState) (v4.EventDeliveryStatusState, error) {
	switch v {
	case apiv3models.BillingNotificationEventDeliveryStatePending:
		return v4.EventDeliveryStatusStatePending, nil
	case apiv3models.BillingNotificationEventDeliveryStateSending:
		return v4.EventDeliveryStatusStateSending, nil
	case apiv3models.BillingNotificationEventDeliveryStateSuccess:
		return v4.EventDeliveryStatusStateSuccess, nil
	case apiv3models.BillingNotificationEventDeliveryStateFailed:
		return v4.EventDeliveryStatusStateFailed, nil
	case apiv3models.BillingNotificationEventDeliveryStateResending:
		return v4.EventDeliveryStatusStateResending, nil
	default:
		return "", fmt.Errorf("unknown delivery state %q", v)
	}
}
