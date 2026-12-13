package notification_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	entitlementnotification "github.com/openmeterio/openmeter/openmeter/entitlement/notification"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestRuleConfigDecoding(t *testing.T) {
	tests := []struct {
		name      string
		validate  v4.RuleConfigValidatorFunc
		config    json.RawMessage
		wantError string
	}{
		{
			name:      "balance threshold decodes threshold configuration",
			validate:  entitlementnotification.BalanceThresholdRuleConfigValidator(nil),
			config:    json.RawMessage(`{"thresholds":"invalid"}`),
			wantError: "invalid balance threshold rule config",
		},
		{
			name:      "balance threshold rejects malformed json",
			validate:  entitlementnotification.BalanceThresholdRuleConfigValidator(nil),
			config:    json.RawMessage(`{`),
			wantError: "invalid balance threshold rule config",
		},
		{
			name:      "reset decodes feature references",
			validate:  entitlementnotification.UsagePeriodResetRuleConfigValidator(nil),
			config:    json.RawMessage(`{"features":["invalid"]}`),
			wantError: "invalid usage period reset rule config",
		},
		{
			name:      "reset rejects malformed json",
			validate:  entitlementnotification.UsagePeriodResetRuleConfigValidator(nil),
			config:    json.RawMessage(`{`),
			wantError: "invalid usage period reset rule config",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Given malformed data, decoding must fail before any Feature lookup.
			before := string(tt.config)
			err := tt.validate(t.Context(), "namespace", tt.config)
			require.ErrorContains(t, err, tt.wantError)
			require.True(t, models.IsGenericValidationError(err))

			require.Equal(t, before, string(tt.config))
		})
	}
}
