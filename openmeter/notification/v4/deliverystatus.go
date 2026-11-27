package v4

import (
	"encoding/json"
	"time"
)

type EventDeliveryStatusState string

const (
	EventDeliveryStatusStatePending   EventDeliveryStatusState = "pending"
	EventDeliveryStatusStateSending   EventDeliveryStatusState = "sending"
	EventDeliveryStatusStateSuccess   EventDeliveryStatusState = "success"
	EventDeliveryStatusStateFailed    EventDeliveryStatusState = "failed"
	EventDeliveryStatusStateResending EventDeliveryStatusState = "resending"
)

// EventDeliveryAttempt is a Provider observation stored with the Event-Channel
// delivery status. Response is optional Provider-owned JSON; Notification stores
// it without interpreting it, but it must be a JSON object because the API
// returns it as one. Any truncation marker belongs inside Response.
type EventDeliveryAttempt struct {
	State        EventDeliveryStatusState
	Timestamp    time.Time
	Response     json.RawMessage
	ProviderData map[string]string
}

// EventDeliveryStatus is the delivery of one Event to one Channel. Resend
// increments DispatchGeneration; automatic retries do not.
type EventDeliveryStatus struct {
	ChannelID          string
	State              EventDeliveryStatusState
	DispatchGeneration uint64
	Error              *StatusError
	NextReconcileAt    *time.Time
	UpdatedAt          time.Time
	Attempts           []EventDeliveryAttempt
}

// EventDeliverySummary counts an Event's delivery statuses by state.
type EventDeliverySummary struct {
	Pending   int
	Sending   int
	Resending int
	Success   int
	Failed    int
}

func NewEventDeliverySummary(statuses []EventDeliveryStatus) EventDeliverySummary {
	var s EventDeliverySummary

	for _, status := range statuses {
		switch status.State {
		case EventDeliveryStatusStatePending:
			s.Pending++
		case EventDeliveryStatusStateSending:
			s.Sending++
		case EventDeliveryStatusStateResending:
			s.Resending++
		case EventDeliveryStatusStateSuccess:
			s.Success++
		case EventDeliveryStatusStateFailed:
			s.Failed++
		}
	}

	return s
}
