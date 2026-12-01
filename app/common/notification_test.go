package common_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/app/common"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/openmeter/notification/v4/definitions"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/pkg/models"
)

type notificationFeatureResolver struct {
	productcatalog.FeatureResolver
	batch func(context.Context, string, ...string) (map[string]*feature.Feature, error)
}

func TestNotificationRuleConfigThresholdNumbers(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		features  string
		wantError bool
	}{
		{
			name:  "ordinary threshold",
			value: "10",
		},
		{
			name:  "largest finite float64",
			value: "1.7976931348623157e308",
		},
		{
			name:      "positive overflow",
			value:     "1e309",
			wantError: true,
		},
		{
			name:      "negative overflow",
			value:     "-1e309",
			wantError: true,
		},
		{
			name:      "overflow fails before feature lookup",
			value:     "1e309",
			features:  `,"features":[{"id":"01G65Z755AFWAKHE12NY0CQ9FH"}]`,
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Given a JSON number accepted by the released schema, without live lookups.
			calls := 0
			resolver := notificationFeatureResolver{batch: func(context.Context, string, ...string) (map[string]*feature.Feature, error) {
				calls++

				return nil, errors.New("unexpected feature lookup")
			}}
			registry, err := common.NewNotificationEventRegistry(testutils.NewDiscardLogger(t), common.NewNotificationRuleConfigValidators(resolver))
			require.NoError(t, err)

			eventType := definitions.EntitlementBalanceThresholdTriggeredV1EventType
			validateSchema, err := registry.RuleConfigSchemaValidator(eventType)
			require.NoError(t, err)

			config := json.RawMessage(fmt.Sprintf(`{"thresholds":[{"type":"usage_value","value":%s}]%s}`, tt.value, tt.features))
			before := string(config)
			require.NoError(t, validateSchema(t.Context(), "namespace", config))

			validate, err := registry.RuleConfigValidator(eventType)
			require.NoError(t, err)

			// When validating a live Rule, its generated type must represent the threshold.
			err = validate(t.Context(), "namespace", config)

			// Then overflow is a validation error, not a Feature lookup or payload rewrite.
			if tt.wantError {
				require.ErrorContains(t, err, "invalid balance threshold rule config")
				require.True(t, models.IsGenericValidationError(err))
			} else {
				require.NoError(t, err)
			}

			require.Zero(t, calls)
			require.Equal(t, before, string(config))
		})
	}
}

func (r notificationFeatureResolver) BatchResolve(ctx context.Context, namespace string, identifiers ...string) (map[string]*feature.Feature, error) {
	return r.batch(ctx, namespace, identifiers...)
}

func TestNotificationRuleConfigValidators(t *testing.T) {
	const featureID = "01G65Z755AFWAKHE12NY0CQ9FH"
	now := time.Now().UTC()
	active := feature.Feature{
		Namespace: "namespace", ID: featureID, Key: "api_calls", Name: "API calls",
		CreatedAt: now, UpdatedAt: now,
	}
	lookupErr := errors.New("database unavailable")

	eventTypes := []struct {
		name      string
		eventType v4.EventType
		config    string
	}{
		{
			name:      "balance threshold",
			eventType: definitions.EntitlementBalanceThresholdTriggeredV1EventType,
			config:    `{"thresholds":[{"type":"usage_value","value":10}]}`,
		},
		{
			name:      "usage period reset",
			eventType: definitions.EntitlementUsagePeriodResetV1EventType,
			config:    `{}`,
		},
	}

	for _, eventType := range eventTypes {
		t.Run(eventType.name, func(t *testing.T) {
			tests := []struct {
				name       string
				features   string
				missing    bool
				lookupErr  error
				wantCalls  int
				wantError  bool
				wantSchema bool
			}{
				{
					name: "omitted filter",
				},
				{
					name:     "empty filter",
					features: `[]`,
				},
				{
					name:      "existing references use a single batch",
					features:  `[{"id":"` + featureID + `"},{"id":"` + featureID + `"}]`,
					wantCalls: 1,
				},
				{
					name:       "keys fail before domain validation",
					features:   `[{"key":"api_calls"}]`,
					wantError:  true,
					wantSchema: true,
				},
				{
					name:      "unavailable feature",
					features:  `[{"id":"` + featureID + `"}]`,
					missing:   true,
					wantCalls: 1,
					wantError: true,
				},
				{
					name:      "lookup failure",
					features:  `[{"id":"` + featureID + `"}]`,
					lookupErr: lookupErr,
					wantCalls: 1,
					wantError: true,
				},
				{
					name:      "lookup canceled",
					features:  `[{"id":"` + featureID + `"}]`,
					lookupErr: context.Canceled,
					wantCalls: 1,
					wantError: true,
				},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					// Given the real application registration and schema for this Event type.
					calls := 0
					resolver := notificationFeatureResolver{batch: func(ctx context.Context, namespace string, identifiers ...string) (map[string]*feature.Feature, error) {
						calls++
						require.Equal(t, t.Context(), ctx)
						require.Equal(t, active.Namespace, namespace)
						require.Equal(t, []string{featureID}, identifiers)

						if tt.missing {
							return nil, nil
						}

						return map[string]*feature.Feature{featureID: &active}, tt.lookupErr
					}}
					bindings := common.NewNotificationRuleConfigValidators(resolver)
					require.Len(t, bindings, 2)

					registry, err := common.NewNotificationEventRegistry(testutils.NewDiscardLogger(t), bindings)
					require.NoError(t, err)

					validate, err := registry.RuleConfigValidator(eventType.eventType)
					require.NoError(t, err)

					var config map[string]json.RawMessage
					require.NoError(t, json.Unmarshal([]byte(eventType.config), &config))

					if tt.features != "" {
						config["features"] = json.RawMessage(tt.features)
					}

					raw, err := json.Marshal(config)
					require.NoError(t, err)

					before := string(raw)
					// When the Registry validates the config, only valid schemas reach the domain.
					err = validate(t.Context(), active.Namespace, raw)

					// Then validation preserves the JSON and operational error causes.
					if tt.wantError {
						require.Error(t, err)
						require.Equal(t, tt.lookupErr == nil, models.IsGenericValidationError(err))
					} else {
						require.NoError(t, err)
					}

					if tt.lookupErr != nil {
						require.ErrorIs(t, err, tt.lookupErr)
					}

					require.Equal(t, tt.wantCalls, calls)
					require.Equal(t, before, string(raw))

					// Historical snapshots must not depend on current Feature availability.
					validateSnapshot, err := registry.RuleConfigSchemaValidator(eventType.eventType)
					require.NoError(t, err)

					err = validateSnapshot(t.Context(), active.Namespace, raw)
					if tt.wantSchema {
						require.Error(t, err)
					} else {
						require.NoError(t, err)
					}

					require.Equal(t, tt.wantCalls, calls)
				})
			}
		})
	}

	for _, eventType := range []v4.EventType{definitions.BillingInvoiceCreatedV1EventType, definitions.BillingInvoiceUpdatedV1EventType} {
		t.Run(eventType.String(), func(t *testing.T) {
			registry, err := common.NewNotificationEventRegistry(testutils.NewDiscardLogger(t), common.NewNotificationRuleConfigValidators(notificationFeatureResolver{}))
			require.NoError(t, err)

			validate, err := registry.RuleConfigValidator(eventType)
			require.NoError(t, err)

			require.NoError(t, validate(t.Context(), "namespace", json.RawMessage(`{}`)))

			require.Error(t, validate(t.Context(), "namespace", json.RawMessage(`{"unknown":true}`)))
		})
	}
}
