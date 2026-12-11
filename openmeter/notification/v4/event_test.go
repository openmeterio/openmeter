package v4

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/pkg/models"
)

func TestEventType(t *testing.T) {
	et := EventType{
		Name:    "billing.invoice.created",
		Version: 1,
	}

	require.Equal(t, "v1.billing.invoice.created", et.String())
	require.NoError(t, et.Validate())

	type test struct {
		name    string
		invalid EventType
	}

	cases := []test{
		{
			name: "missing operation",
			invalid: EventType{
				Name:    "invoice",
				Version: 1,
			},
		},
		{
			name: "uppercase subsystem",
			invalid: EventType{
				Name:    "Billing.invoice.created",
				Version: 1,
			},
		},
		{
			name: "trailing dot",
			invalid: EventType{
				Name:    "billing.invoice.created.",
				Version: 1,
			},
		},
		{
			name: "zero version",
			invalid: EventType{
				Name:    "billing.invoice.created",
				Version: 0,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, tc.invalid.Validate(), tc.invalid.String())
		})
	}
}

func TestEventTypeCompare(t *testing.T) {
	// Sorted by numeric version first, so v10 follows v2, then by name.
	sorted := []EventType{
		{
			Name:    "billing.invoice.created",
			Version: 1,
		},
		{
			Name:    "entitlement.balance_threshold.triggered",
			Version: 1,
		},
		{
			Name:    "billing.invoice.created",
			Version: 2,
		},
		{
			Name:    "billing.invoice.created",
			Version: 10,
		},
	}

	for i := range sorted {
		require.Zero(t, sorted[i].Compare(sorted[i]), sorted[i].String())

		for j := i + 1; j < len(sorted); j++ {
			require.Negative(t, sorted[i].Compare(sorted[j]), "%s < %s", sorted[i], sorted[j])
			require.Positive(t, sorted[j].Compare(sorted[i]), "%s > %s", sorted[j], sorted[i])
		}
	}
}

func TestParseEventType(t *testing.T) {
	et, err := ParseEventType("v12.billing.invoice.created")
	require.NoError(t, err)
	require.Equal(t, EventType{
		Name:    "billing.invoice.created",
		Version: 12,
	}, et)
	require.Equal(t, "v12.billing.invoice.created", et.String())

	type test struct {
		name    string
		invalid string
	}

	cases := []test{
		{
			name:    "empty",
			invalid: "",
		},
		{
			name:    "billing.invoice.created",
			invalid: "billing.invoice.created",
		},
		{
			name:    "v0.billing.invoice.created",
			invalid: "v0.billing.invoice.created",
		},
		{
			name:    "v01.billing.invoice.created",
			invalid: "v01.billing.invoice.created",
		},
		{
			name:    "v+1.billing.invoice.created",
			invalid: "v+1.billing.invoice.created",
		},
		{
			name:    "V1.billing.invoice.created",
			invalid: "V1.billing.invoice.created",
		},
		{
			name:    "v1",
			invalid: "v1",
		},
		{
			name:    "v1.invoice",
			invalid: "v1.invoice",
		},
		{
			name:    "v1.billing.Invoice.created",
			invalid: "v1.billing.Invoice.created",
		},
		{
			name:    "v1.billing.*",
			invalid: "v1.billing.*",
		},
		{
			name:    "v99999999999999999999.billing.invoice.created",
			invalid: "v99999999999999999999.billing.invoice.created",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseEventType(tc.invalid)
			require.True(t, models.IsGenericValidationError(err), "%q: %v", tc.invalid, err)
		})
	}
}

func TestParseEventTypeValidation(t *testing.T) {
	type test struct {
		name    string
		value   string
		want    EventType
		invalid bool
	}

	tests := []test{
		{
			name:  "resource",
			value: "v1.invoice.created",
			want: EventType{
				Name:    "invoice.created",
				Version: 1,
			},
		},
		{
			name:  "domain",
			value: "v42.billing.invoice.created",
			want: EventType{
				Name:    "billing.invoice.created",
				Version: 42,
			},
		},
		{
			name:    "legacy",
			value:   "invoice.created",
			invalid: true,
		},
		{
			name:    "empty",
			invalid: true,
		},
		{
			name:    "zero",
			value:   "v0.invoice.created",
			invalid: true,
		},
		{
			name:    "negative",
			value:   "v-1.invoice.created",
			invalid: true,
		},
		{
			name:    "leading zero",
			value:   "v01.invoice.created",
			invalid: true,
		},
		{
			name:    "positive sign",
			value:   "v+1.invoice.created",
			invalid: true,
		},
		{
			name:    "missing version",
			value:   "v.invoice.created",
			invalid: true,
		},
		{
			name:    "overflow",
			value:   "v999999999999999999999999.invoice.created",
			invalid: true,
		},
		{
			name:    "invalid name",
			value:   "v1.Invoice.created",
			invalid: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual, err := ParseEventType(tt.value)
			if tt.invalid {
				require.Error(t, err)
				require.Equal(t, EventType{}, actual)

				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.want, actual)
		})
	}
}
