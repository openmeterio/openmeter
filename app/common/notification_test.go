package common_test

import (
	"context"
	"encoding/json"
	"errors"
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
