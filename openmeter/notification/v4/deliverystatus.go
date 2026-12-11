package v4

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/openmeterio/openmeter/pkg/models"
)

type EventDeliveryStatusState string

const (
	EventDeliveryStatusStatePending   EventDeliveryStatusState = "pending"
	EventDeliveryStatusStateSending   EventDeliveryStatusState = "sending"
	EventDeliveryStatusStateSuccess   EventDeliveryStatusState = "success"
	EventDeliveryStatusStateFailed    EventDeliveryStatusState = "failed"
	EventDeliveryStatusStateResending EventDeliveryStatusState = "resending"
)

var _ models.Validator = (*EventDeliveryStatusState)(nil)

func (s EventDeliveryStatusState) Validate() error {
	switch s {
	case EventDeliveryStatusStatePending, EventDeliveryStatusStateSending,
		EventDeliveryStatusStateSuccess, EventDeliveryStatusStateFailed,
		EventDeliveryStatusStateResending:
		return nil
	default:
		return models.NewGenericValidationError(errors.New("invalid event delivery status state"))
	}
}

// EventDeliveryStatus stores one Event–Channel delivery and its provider attempt history.
type EventDeliveryStatus struct {
	models.NamespacedID

	EventID            string
	ChannelID          string
	State              EventDeliveryStatusState
	Reason             string
	DispatchGeneration int
	CreatedAt          time.Time
	UpdatedAt          time.Time
	NextAttempt        *time.Time
	Attempts           []EventDeliveryAttempt
	ProviderData       ProviderDataCollection
	Annotations        models.Annotations
}

// EventDeliveryAttempt is a Provider observation stored with the Event-Channel
// delivery status. Response is optional Provider-owned JSON; Notification stores
// it without interpreting it. Any truncation marker belongs inside Response.
type EventDeliveryAttempt struct {
	State        EventDeliveryStatusState
	Timestamp    time.Time
	Response     json.RawMessage
	ProviderData ProviderDataCollection
}

var _ models.Validator = (*EventDeliveryAttempt)(nil)

// Validate checks the observation's structure without interpreting its provider-owned response.
func (a EventDeliveryAttempt) Validate() error {
	var errs []error

	if err := a.State.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid state: %w", err))
	}

	if a.Timestamp.IsZero() {
		errs = append(errs, errors.New("timestamp is required"))
	}

	if len(a.Response) > 0 && !json.Valid(a.Response) {
		errs = append(errs, errors.New("response must be valid JSON"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
