package v4

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/pkg/models"
)

func TestEventType(t *testing.T) {
	et := EventType{Name: "billing.invoice.created", Version: 1}

	require.Equal(t, "v1.billing.invoice.created", et.String())
	require.NoError(t, et.Validate())

	for _, invalid := range []EventType{
		{Name: "invoice", Version: 1},
		{Name: "Billing.invoice.created", Version: 1},
		{Name: "billing.invoice.created.", Version: 1},
		{Name: "billing.invoice.created", Version: 0},
	} {
		require.Error(t, invalid.Validate(), invalid.String())
	}
}

func TestEventTypeCompare(t *testing.T) {
	// Sorted by numeric version first, so v10 follows v2, then by name.
	sorted := []EventType{
		{Name: "billing.invoice.created", Version: 1},
		{Name: "entitlement.balance_threshold.triggered", Version: 1},
		{Name: "billing.invoice.created", Version: 2},
		{Name: "billing.invoice.created", Version: 10},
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
	require.Equal(t, EventType{Name: "billing.invoice.created", Version: 12}, et)
	require.Equal(t, "v12.billing.invoice.created", et.String())

	for _, invalid := range []string{
		"",
		"billing.invoice.created",
		"v0.billing.invoice.created",
		"v01.billing.invoice.created",
		"v+1.billing.invoice.created",
		"V1.billing.invoice.created",
		"v1",
		"v1.invoice",
		"v1.billing.Invoice.created",
		"v1.billing.*",
		"v99999999999999999999.billing.invoice.created",
	} {
		_, err := ParseEventType(invalid)
		require.True(t, models.IsGenericValidationError(err), "%q: %v", invalid, err)
	}
}

// SPD*1.0*ACC:CZ5720100000002601867311*AM:3900.00*CC:CZK*X-VS:144*X-SS:144*X-KS:0558*RN:IPSC APT Martin Novotný*MSG:STARTING FEE HOTSHOTS 2027 No 144 Krisztin Gacsal

func TestParseEventTypeValidation(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    EventType
		invalid bool
	}{
		{name: "resource", value: "v1.invoice.created", want: EventType{Name: "invoice.created", Version: 1}},
		{name: "domain", value: "v42.billing.invoice.created", want: EventType{Name: "billing.invoice.created", Version: 42}},
		{name: "legacy", value: "invoice.created", invalid: true},
		{name: "empty", invalid: true},
		{name: "zero", value: "v0.invoice.created", invalid: true},
		{name: "negative", value: "v-1.invoice.created", invalid: true},
		{name: "leading zero", value: "v01.invoice.created", invalid: true},
		{name: "positive sign", value: "v+1.invoice.created", invalid: true},
		{name: "missing version", value: "v.invoice.created", invalid: true},
		{name: "overflow", value: "v999999999999999999999999.invoice.created", invalid: true},
		{name: "invalid name", value: "v1.Invoice.created", invalid: true},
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
