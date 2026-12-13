package eventpayload

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openmeterio/openmeter/openmeter/notification"
	"github.com/openmeterio/openmeter/pkg/models"
)

type FromDBEventPayloadInput struct {
	EventType string
	Payload   json.RawMessage
}

var _ models.Validator = FromDBEventPayloadInput{}

func (i FromDBEventPayloadInput) Validate() error {
	var errs []error

	if strings.TrimSpace(i.EventType) == "" {
		errs = append(errs, errors.New("event type is required"))
	}

	if !json.Valid(i.Payload) {
		errs = append(errs, errors.New("payload must contain valid JSON"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// FromDBEventPayload unwraps historical Notification envelopes without consulting
// live domain state. Canonical payloads retain their original JSON representation.
// Legacy invoice snapshots are assumed to use the API Invoice representation;
// the envelope's version is not interpreted.
//
// TODO(notification-v4): remove legacy conversion after retention has removed
// every legacy payload and the supported rollback path cannot reintroduce them.
func FromDBEventPayload(input FromDBEventPayloadInput) (json.RawMessage, error) {
	if err := input.Validate(); err != nil {
		return nil, fmt.Errorf("invalid stored event payload: %w", err)
	}

	var expectedType notification.EventType
	var payloadField string

	switch input.EventType {
	case "v1.billing.invoice.created":
		expectedType = notification.EventTypeInvoiceCreated
		payloadField = "invoice"
	case "v1.billing.invoice.updated":
		expectedType = notification.EventTypeInvoiceUpdated
		payloadField = "invoice"
	case "v1.entitlement.balance_threshold.triggered":
		expectedType = notification.EventTypeBalanceThreshold
		payloadField = "balanceThreshold"
	case "v1.entitlement.usage_period.reset":
		expectedType = notification.EventTypeEntitlementReset
		payloadField = "entitlementReset"
	default:
		// Other Event types and versions have no legacy storage contract.
		return bytes.Clone(input.Payload), nil
	}

	data := bytes.TrimSpace(input.Payload)
	if data[0] != '{' {
		return bytes.Clone(input.Payload), nil
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, fmt.Errorf("invalid stored event payload: %w", err)
	}

	var storedType notification.EventType

	// A bare Invoice has its own "type" discriminator, such as "standard".
	// Only the historical Notification discriminator identifies an envelope.
	if err := json.Unmarshal(fields["type"], &storedType); err != nil {
		return bytes.Clone(input.Payload), nil
	}

	if storedType.Validate() != nil {
		return bytes.Clone(input.Payload), nil
	}

	if storedType != expectedType {
		return nil, fmt.Errorf("invalid stored event payload type: got %q, expected %q", storedType, expectedType)
	}

	snapshot := bytes.TrimSpace(fields[payloadField])
	if len(snapshot) == 0 || snapshot[0] != '{' {
		return nil, fmt.Errorf("invalid stored event payload: %s must be an object", payloadField)
	}

	mapped, err := mapJSONFields(snapshot, toSnakeCase)
	if err != nil {
		return nil, fmt.Errorf("invalid stored event payload: %w", err)
	}

	return mapped, nil
}
