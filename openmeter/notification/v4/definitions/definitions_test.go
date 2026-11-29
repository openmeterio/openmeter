package definitions_test

import (
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/openmeter/notification/v4/definitions"
)

// Every registered Rule contract needs a generated Go model, even when HTTP
// requests spread its fields instead of referring to it as a nested object.
func TestRuleConfigModels(t *testing.T) {
	const featureID = "01G65Z755AFWAKHE12NY0CQ9FH"
	features := new([]apiv3models.FeatureReference{{Id: featureID}})
	tests := map[v4.EventType]struct {
		config any
		json   string
	}{
		definitions.EntitlementBalanceThresholdTriggeredV1EventType: {
			config: apiv3models.EntitlementBalanceThresholdTriggeredV1RuleConfig{
				Features: features,
				Thresholds: []apiv3models.BillingNotificationBalanceThreshold{
					{Type: apiv3models.BillingNotificationBalanceThresholdTypeUsageValue, Value: 10},
				},
			},
			json: `{"features":[{"id":"` + featureID + `"}],"thresholds":[{"type":"usage_value","value":10}]}`,
		},
		definitions.EntitlementUsagePeriodResetV1EventType: {
			config: apiv3models.EntitlementUsagePeriodResetV1RuleConfig{Features: features},
			json:   `{"features":[{"id":"` + featureID + `"}]}`,
		},
		definitions.BillingInvoiceCreatedV1EventType: {
			config: apiv3models.BillingInvoiceCreatedV1RuleConfig{},
			json:   `{}`,
		},
		definitions.BillingInvoiceUpdatedV1EventType: {
			config: apiv3models.BillingInvoiceUpdatedV1RuleConfig{},
			json:   `{}`,
		},
	}

	registry, err := v4.NewEventRegistry(v4.EventRegistryConfig{
		Logger:      slog.New(slog.DiscardHandler),
		Definitions: definitions.All(),
	})
	require.NoError(t, err)

	for _, definition := range definitions.All() {
		if definition.Rule == nil {
			continue
		}

		t.Run(definition.EventType.String(), func(t *testing.T) {
			// Given every Rule-capable definition, require an explicit generated-model fixture.
			tt, ok := tests[definition.EventType]
			require.True(t, ok, "add the generated Rule-config model to this test")

			// When serialized, config models must not acquire fields from HTTP request envelopes.
			data, err := json.Marshal(tt.config)
			require.NoError(t, err)

			require.JSONEq(t, tt.json, string(data))

			// Then the generated model must satisfy the independently emitted contract schema.
			validate, err := registry.RuleConfigSchemaValidator(definition.EventType)
			require.NoError(t, err)

			require.NoError(t, validate(t.Context(), "namespace", data))
		})
	}
}

// Every generated contract must be accepted by the Event Registry, so an
// invalid schema fails here instead of at startup.
func TestDefinitionsRegister(t *testing.T) {
	defs := definitions.All()
	require.NotEmpty(t, defs)

	registry, err := v4.NewEventRegistry(v4.EventRegistryConfig{
		Logger:      slog.New(slog.DiscardHandler),
		Definitions: defs,
	})
	require.NoError(t, err)
	require.Len(t, registry.EventTypes(nil), len(defs))
}

// definitions.sum records the fingerprint and replacement of every
// definition, so changing one in place shows up in review.
func TestDefinitionsSum(t *testing.T) {
	require.NoError(t, definitions.Verify(),
		"An Event type definition or its deprecation changed. A released definition must not change: add a new version instead. "+
			"If the changed definitions were never released, run: make update-notification-definitions-sum")
}
