package eventpayload

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFromDBEventPayload(t *testing.T) {
	const invoiceType = "v1.billing.invoice.created"

	type test struct {
		name      string
		eventType string
		payload   string
		want      string
		message   string
	}

	tests := []test{
		{
			name:      "invoice created envelope",
			eventType: invoiceType,
			payload:   `{"type":"invoice.created","version":1,"invoice":{"id":"invoice-1","createdAt":"historical"}}`,
			want:      `{"id":"invoice-1","created_at":"historical"}`,
		},
		{
			name:      "invoice updated envelope",
			eventType: "v1.billing.invoice.updated",
			payload:   `{"type":"invoice.updated","version":1,"invoice":{"updatedAt":"historical"}}`,
			want:      `{"updated_at":"historical"}`,
		},
		{
			name:      "balance threshold envelope without version",
			eventType: "v1.entitlement.balance_threshold.triggered",
			payload:   `{"type":"entitlements.balance.threshold","balanceThreshold":{"value":{"usageInPeriod":42},"threshold":{"value":10}}}`,
			want:      `{"value":{"usage_in_period":42},"threshold":{"value":10}}`,
		},
		{
			name:      "reset envelope with historical version",
			eventType: "v1.entitlement.usage_period.reset",
			payload:   `{"type":"entitlements.reset","version":0,"entitlementReset":{"subject":{"currentUsagePeriod":{"from":"historical"}}}}`,
			want:      `{"subject":{"current_usage_period":{"from":"historical"}}}`,
		},
		{
			name:      "bare invoice discriminator",
			eventType: invoiceType,
			payload:   " {\n\"id\":\"invoice-1\",\"type\":\"standard\",\"created_at\":\"historical\"} ",
		},
		{
			name:      "bare entitlement",
			eventType: "v1.entitlement.usage_period.reset",
			payload:   `{"entitlement":{"id":"entitlement-1"},"value":{"usage_in_period":42}}`,
		},
		{
			name:      "other event type retains envelope-like fields",
			eventType: "v1.custom.created",
			payload:   `{"type":"invoice.created","version":99,"invoice":{"User_Key":true}}`,
		},
		{
			name:      "newer version retains envelope-like fields",
			eventType: "v2.billing.invoice.created",
			payload:   `{"type":"invoice.created","version":99,"invoice":{"User_Key":true}}`,
		},
		{
			name:      "non-string domain discriminator",
			eventType: invoiceType,
			payload:   `{"type":{"domain":"value"},"invoice":{"User_Key":true}}`,
		},
		{
			name:      "array remains opaque",
			eventType: invoiceType,
			payload:   `[{"User_Key":9007199254740993}]`,
		},
		{
			name:      "null remains opaque",
			eventType: invoiceType,
			payload:   `null`,
		},
		{
			name:      "exact numbers and unknown snapshot fields",
			eventType: invoiceType,
			payload:   `{"type":"invoice.created","version":1,"invoice":{"largeNumber":9007199254740993,"preciseNumber":0.1234567890123456789,"futureField":{"anotherField":42}}}`,
			want:      `{"large_number":9007199254740993,"precise_number":0.1234567890123456789,"future_field":{"another_field":42}}`,
		},
		{
			name:      "user keys and model fields",
			eventType: invoiceType,
			payload:   `{"type":"invoice.created","version":1,"invoice":{"metadata":{"User_Key":"value"},"annotations":{"Nested_Key":{"Inner_Key":9007199254740993}},"meterGroupByFilters":{"Region_Key":"us"},"advancedMeterGroupByFilters":{"Region_Key":{"$in":["us"]}},"maskedAPIKey":"masked","intervalISO":"P1M"}}`,
			want:      `{"metadata":{"User_Key":"value"},"annotations":{"Nested_Key":{"Inner_Key":9007199254740993}},"meter_group_by_filters":{"Region_Key":"us"},"advanced_meter_group_by_filters":{"Region_Key":{"$in":["us"]}},"masked_api_key":"masked","interval_iso":"P1M"}`,
		},
		{
			name:    "missing event type",
			payload: `{}`,
			message: "event type is required",
		},
		{
			name:      "invalid JSON",
			eventType: invoiceType,
			payload:   `{`,
			message:   "payload must contain valid JSON",
		},
		{
			name:      "missing payload",
			eventType: invoiceType,
			message:   "payload must contain valid JSON",
		},
		{
			name:      "mismatched type",
			eventType: invoiceType,
			payload:   `{"type":"invoice.updated","version":1,"invoice":{}}`,
			message:   "invalid stored event payload type",
		},
		{
			name:      "missing invoice version",
			eventType: invoiceType,
			payload:   `{"type":"invoice.created","invoice":{}}`,
			want:      `{}`,
		},
		{
			name:      "invoice envelope version ignored",
			eventType: invoiceType,
			payload:   `{"type":"invoice.created","version":99,"invoice":{}}`,
			want:      `{}`,
		},
		{
			name:      "reset envelope version ignored",
			eventType: "v1.entitlement.usage_period.reset",
			payload:   `{"type":"entitlements.reset","version":"invalid","entitlementReset":{}}`,
			want:      `{}`,
		},
		{
			name:      "missing snapshot",
			eventType: invoiceType,
			payload:   `{"type":"invoice.created","version":1}`,
			message:   "invoice must be an object",
		},
		{
			name:      "null snapshot",
			eventType: invoiceType,
			payload:   `{"type":"invoice.created","version":1,"invoice":null}`,
			message:   "invoice must be an object",
		},
		{
			name:      "array snapshot",
			eventType: invoiceType,
			payload:   `{"type":"invoice.created","version":1,"invoice":[]}`,
			message:   "invoice must be an object",
		},
		{
			name:      "mapped field collision",
			eventType: invoiceType,
			payload:   `{"type":"invoice.created","version":1,"invoice":{"createdAt":1,"created_at":2}}`,
			message:   "duplicate mapped field created_at",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := FromDBEventPayloadInput{
				EventType: tt.eventType,
				Payload:   json.RawMessage(tt.payload),
			}
			actual, err := FromDBEventPayload(input)
			if tt.message != "" {
				require.ErrorContains(t, err, tt.message)
				require.Nil(t, actual)

				return
			}

			require.NoError(t, err)

			switch tt.want {
			case "":
				require.Equal(t, tt.payload, string(actual))
			default:
				// UseNumber makes precision loss visible to structural comparisons.
				var expectedJSON, actualJSON any
				decoder := json.NewDecoder(bytes.NewBufferString(tt.want))
				decoder.UseNumber()
				require.NoError(t, decoder.Decode(&expectedJSON))

				decoder = json.NewDecoder(bytes.NewReader(actual))
				decoder.UseNumber()
				require.NoError(t, decoder.Decode(&actualJSON))

				require.Equal(t, expectedJSON, actualJSON)
			}

			// Both paths return independent data and leave persisted input untouched.
			actual[0] = '!'
			require.Equal(t, tt.payload, string(input.Payload))
		})
	}
}
