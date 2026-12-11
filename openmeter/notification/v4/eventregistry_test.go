package v4_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/models"
)

const testSchema = `{"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object"}`

func testDefinition(name string, version int) v4.EventTypeDefinition {
	return v4.EventTypeDefinition{
		EventType: v4.EventType{
			Name:    name,
			Version: version,
		},
		PayloadJSONSchema: json.RawMessage(testSchema),
	}
}

func TestEventTypeDefinitionValidate(t *testing.T) {
	eventType := v4.EventType{
		Name:    "billing.invoice.created",
		Version: 1,
	}
	replacement := v4.EventType{
		Name:    "billing.invoice.created",
		Version: 2,
	}

	valid := v4.EventTypeDefinition{
		EventType:         eventType,
		PayloadJSONSchema: json.RawMessage(testSchema),
		Rule:              &v4.RuleConfigDefinition{JSONSchema: json.RawMessage(testSchema)},
		DeprecatedBy:      &replacement,
	}

	require.NoError(t, valid.Validate())
	require.True(t, valid.Deprecated())

	type test struct {
		name   string
		modify func(d *v4.EventTypeDefinition)
	}

	tests := []test{
		{
			name: "invalid event type",
			modify: func(d *v4.EventTypeDefinition) {
				d.EventType.Version = 0
			},
		},
		{
			name: "missing payload schema",
			modify: func(d *v4.EventTypeDefinition) {
				d.PayloadJSONSchema = nil
			},
		},
		{
			name: "payload schema is not JSON",
			modify: func(d *v4.EventTypeDefinition) {
				d.PayloadJSONSchema = json.RawMessage(`{`)
			},
		},
		{
			name: "missing rule config schema",
			modify: func(d *v4.EventTypeDefinition) {
				d.Rule = &v4.RuleConfigDefinition{}
			},
		},
		{
			name: "invalid deprecated by",
			modify: func(d *v4.EventTypeDefinition) {
				d.DeprecatedBy = &v4.EventType{
					Name:    "invoice",
					Version: 1,
				}
			},
		},
		{
			name: "deprecated by itself",
			modify: func(d *v4.EventTypeDefinition) {
				d.DeprecatedBy = &eventType
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Each case replaces a field, so a shallow copy leaves valid unchanged.
			def := valid
			tt.modify(&def)

			require.Error(t, def.Validate())
		})
	}
}

func TestEventTypeDefinitionEqual(t *testing.T) {
	replacement := v4.EventType{
		Name:    "billing.invoice.created",
		Version: 2,
	}
	def := v4.EventTypeDefinition{
		EventType: v4.EventType{
			Name:    "billing.invoice.created",
			Version: 1,
		},
		PayloadJSONSchema: json.RawMessage(testSchema),
		Rule:              &v4.RuleConfigDefinition{JSONSchema: json.RawMessage(testSchema)},
		DeprecatedBy:      &replacement,
	}

	// A copy that shares no memory is equal.
	sameReplacement := replacement
	same := v4.EventTypeDefinition{
		EventType:         def.EventType,
		PayloadJSONSchema: json.RawMessage(testSchema),
		Rule:              &v4.RuleConfigDefinition{JSONSchema: json.RawMessage(testSchema)},
		DeprecatedBy:      &sameReplacement,
	}
	require.True(t, def.Equal(same))

	// Schemas that differ only in formatting and key order are equal.
	reformatted := def
	reformatted.PayloadJSONSchema = json.RawMessage(`{
		"type": "object",
		"$schema": "https://json-schema.org/draft/2020-12/schema"
	}`)
	reformatted.Rule = &v4.RuleConfigDefinition{JSONSchema: json.RawMessage(`{
		"type": "object",
		"$schema": "https://json-schema.org/draft/2020-12/schema"
	}`)}
	require.True(t, def.Equal(reformatted))

	type test struct {
		name   string
		modify func(d *v4.EventTypeDefinition)
	}

	tests := []test{
		{
			name: "event type",
			modify: func(d *v4.EventTypeDefinition) {
				d.EventType.Version = 3
			},
		},
		{
			name: "payload schema",
			modify: func(d *v4.EventTypeDefinition) {
				d.PayloadJSONSchema = json.RawMessage(`{}`)
			},
		},
		{
			name: "rule removed",
			modify: func(d *v4.EventTypeDefinition) {
				d.Rule = nil
			},
		},
		{
			name: "rule schema",
			modify: func(d *v4.EventTypeDefinition) {
				d.Rule = &v4.RuleConfigDefinition{
					JSONSchema: json.RawMessage(`{}`),
				}
			},
		},
		{
			name: "deprecation removed",
			modify: func(d *v4.EventTypeDefinition) {
				d.DeprecatedBy = nil
			},
		},
		{
			name: "replacement",
			modify: func(d *v4.EventTypeDefinition) {
				d.DeprecatedBy = &v4.EventType{
					Name:    "billing.invoice.created",
					Version: 3,
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Each case replaces a field, so a shallow copy leaves def unchanged.
			other := def
			tt.modify(&other)

			require.False(t, def.Equal(other))
			require.False(t, other.Equal(def))
		})
	}
}

func TestEventTypeDefinitionValidateWith(t *testing.T) {
	def := v4.EventTypeDefinition{
		EventType: v4.EventType{
			Name:    "billing.invoice.created",
			Version: 1,
		},
		PayloadJSONSchema: json.RawMessage(testSchema),
	}

	require.NoError(t, def.ValidateWith(v4.EventTypeDefinition.Validate))

	requireRuleCapable := func(d v4.EventTypeDefinition) error {
		if d.Rule == nil {
			return errors.New("rule config is required")
		}

		return nil
	}

	err := def.ValidateWith(v4.EventTypeDefinition.Validate, requireRuleCapable)
	require.True(t, models.IsGenericValidationError(err), err)
}

func TestEventTypePattern(t *testing.T) {
	created := v4.EventType{
		Name:    "billing.invoice.created",
		Version: 1,
	}
	updated := v4.EventType{
		Name:    "billing.invoice.updated",
		Version: 1,
	}
	createdV2 := v4.EventType{
		Name:    "billing.invoice.created",
		Version: 2,
	}
	billingx := v4.EventType{
		Name:    "billingx.invoice.created",
		Version: 1,
	}
	triggered := v4.EventType{
		Name:    "entitlement.balance_threshold.triggered",
		Version: 1,
	}

	all := []v4.EventType{created, updated, createdV2, billingx, triggered}

	type test struct {
		name    string
		pattern string
		matches []v4.EventType
	}

	tests := []test{
		{
			name:    "v1.billing.invoice.created",
			pattern: "v1.billing.invoice.created",
			matches: []v4.EventType{created},
		},
		{
			name:    "v1.billing.invoice.*",
			pattern: "v1.billing.invoice.*",
			matches: []v4.EventType{created, updated},
		},
		{
			name:    "v1.billing.*",
			pattern: "v1.billing.*",
			matches: []v4.EventType{created, updated},
		},
		{
			name:    "v1.*",
			pattern: "v1.*",
			matches: []v4.EventType{created, updated, billingx, triggered},
		},
		{
			name:    "v2.*",
			pattern: "v2.*",
			matches: []v4.EventType{createdV2},
		},
		{
			name:    "v1.billing.invoice.created.*",
			pattern: "v1.billing.invoice.created.*",
			matches: nil,
		},
		{
			name:    "v3.billing.invoice.created",
			pattern: "v3.billing.invoice.created",
			matches: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := v4.ParseEventTypePattern(tt.pattern)
			require.NoError(t, err)
			require.Equal(t, tt.pattern, p.String())

			var matched []v4.EventType

			for _, et := range all {
				if p.Matches(et) {
					matched = append(matched, et)
				}
			}

			require.Equal(t, tt.matches, matched)
		})
	}

	type invalidTest struct {
		name    string
		invalid string
	}

	invalidCases := []invalidTest{
		{
			name:    "empty",
			invalid: "",
		},
		{
			name:    "*",
			invalid: "*",
		},
		{
			name:    "v1",
			invalid: "v1",
		},
		{
			name:    "v1.",
			invalid: "v1.",
		},
		{
			name:    "v*.billing.invoice.created",
			invalid: "v*.billing.invoice.created",
		},
		{
			name:    "v1.billing",
			invalid: "v1.billing",
		},
		{
			name:    "v1.billing*",
			invalid: "v1.billing*",
		},
		{
			name:    "v1.*.created",
			invalid: "v1.*.created",
		},
		{
			name:    "v1.billing.*.created",
			invalid: "v1.billing.*.created",
		},
		{
			name:    "v1.*.*",
			invalid: "v1.*.*",
		},
		{
			name:    "v1.billing.**",
			invalid: "v1.billing.**",
		},
		{
			name:    "v1.Billing.*",
			invalid: "v1.Billing.*",
		},
		{
			name:    "v1.billing..*",
			invalid: "v1.billing..*",
		},
		{
			name:    "v1..*",
			invalid: "v1..*",
		},
		{
			name:    "!v1.billing.*",
			invalid: "!v1.billing.*",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v4.ParseEventTypePattern(tc.invalid)
			require.True(t, models.IsGenericValidationError(err), "%q: %v", tc.invalid, err)
		})
	}
}

func TestNewEventRegistry(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)

	v1 := testDefinition("billing.invoice.created", 1)
	v2 := testDefinition("billing.invoice.created", 2)
	v3 := testDefinition("billing.invoice.created", 3)

	t.Run("stores copies of definitions", func(t *testing.T) {
		replacement := v2.EventType

		v1 := testDefinition("billing.invoice.created", 1)
		v1.DeprecatedBy = &replacement
		v1.Rule = &v4.RuleConfigDefinition{JSONSchema: json.RawMessage(testSchema)}

		registry, err := v4.NewEventRegistry(v4.EventRegistryConfig{
			Logger:      logger,
			Definitions: []v4.EventTypeDefinition{v2, v1},
		})
		require.NoError(t, err)

		expected := testDefinition("billing.invoice.created", 1)
		expected.DeprecatedBy = &v2.EventType
		expected.Rule = &v4.RuleConfigDefinition{JSONSchema: json.RawMessage(testSchema)}

		// Changing the inputs after construction must not change the registry.
		v1.PayloadJSONSchema[0] = '['
		v1.Rule.JSONSchema[0] = '['
		replacement.Version = 3

		def, err := registry.EventType(v1.EventType)
		require.NoError(t, err)
		require.Equal(t, expected, def)
	})

	t.Run("returns copies", func(t *testing.T) {
		registry, err := v4.NewEventRegistry(v4.EventRegistryConfig{
			Logger:      logger,
			Definitions: []v4.EventTypeDefinition{v1},
		})
		require.NoError(t, err)

		def, err := registry.EventType(v1.EventType)
		require.NoError(t, err)

		def.PayloadJSONSchema[0] = '['

		def, err = registry.EventType(v1.EventType)
		require.NoError(t, err)
		require.Equal(t, testSchema, string(def.PayloadJSONSchema))
	})

	t.Run("unregistered event type is not found", func(t *testing.T) {
		registry, err := v4.NewEventRegistry(v4.EventRegistryConfig{Logger: logger})
		require.NoError(t, err)

		_, err = registry.EventType(v1.EventType)
		require.True(t, models.IsGenericNotFoundError(err), err)
	})

	deprecatedBy := func(def v4.EventTypeDefinition, by v4.EventType) v4.EventTypeDefinition {
		def.DeprecatedBy = &by

		return def
	}

	ruleProduced := v1
	ruleProduced.Rule = &v4.RuleConfigDefinition{JSONSchema: json.RawMessage(testSchema)}

	acceptAll := func(context.Context, string, json.RawMessage) error { return nil }

	type test struct {
		name   string
		config v4.EventRegistryConfig
	}

	invalid := []test{
		{
			name: "missing logger",
			config: v4.EventRegistryConfig{
				Definitions: []v4.EventTypeDefinition{v1},
			},
		},
		{
			name: "invalid definition",
			config: v4.EventRegistryConfig{
				Logger: logger,
				Definitions: []v4.EventTypeDefinition{{
					EventType: v1.EventType,
				}},
			},
		},
		{
			name: "duplicate event type",
			config: v4.EventRegistryConfig{
				Logger:      logger,
				Definitions: []v4.EventTypeDefinition{v1, v1},
			},
		},
		{
			name: "deprecated by unregistered event type",
			config: v4.EventRegistryConfig{
				Logger:      logger,
				Definitions: []v4.EventTypeDefinition{deprecatedBy(v1, v2.EventType)},
			},
		},
		{
			name: "deprecation cycle",
			config: v4.EventRegistryConfig{
				Logger: logger,
				Definitions: []v4.EventTypeDefinition{
					deprecatedBy(v1, v2.EventType),
					deprecatedBy(v2, v3.EventType),
					deprecatedBy(v3, v2.EventType),
				},
			},
		},
		{
			name: "invalid payload schema",
			config: v4.EventRegistryConfig{
				Logger: logger,
				Definitions: []v4.EventTypeDefinition{
					{
						EventType:         v1.EventType,
						PayloadJSONSchema: json.RawMessage(`{"type": 5}`),
					},
				},
			},
		},
		{
			name: "invalid rule config schema",
			config: v4.EventRegistryConfig{
				Logger: logger,
				Definitions: []v4.EventTypeDefinition{
					{
						EventType:         v1.EventType,
						PayloadJSONSchema: json.RawMessage(testSchema),
						Rule: &v4.RuleConfigDefinition{
							JSONSchema: json.RawMessage(`{"minimum": "1"}`),
						},
					},
				},
			},
		},
		{
			name: "nil rule config validator",
			config: v4.EventRegistryConfig{
				Logger:      logger,
				Definitions: []v4.EventTypeDefinition{ruleProduced},
				RuleConfigValidators: []v4.RuleConfigValidatorBinding{{
					EventType: ruleProduced.EventType,
				}},
			},
		},
		{
			name: "rule config validator of unregistered event type",
			config: v4.EventRegistryConfig{
				Logger:      logger,
				Definitions: []v4.EventTypeDefinition{ruleProduced},
				RuleConfigValidators: []v4.RuleConfigValidatorBinding{
					{
						EventType: v2.EventType,
						Validate:  acceptAll,
					},
				},
			},
		},
		{
			name: "rule config validator of event type without rule",
			config: v4.EventRegistryConfig{
				Logger:      logger,
				Definitions: []v4.EventTypeDefinition{v1},
				RuleConfigValidators: []v4.RuleConfigValidatorBinding{
					{
						EventType: v1.EventType,
						Validate:  acceptAll,
					},
				},
			},
		},
		{
			name: "duplicate rule config validator",
			config: v4.EventRegistryConfig{
				Logger:      logger,
				Definitions: []v4.EventTypeDefinition{ruleProduced},
				RuleConfigValidators: []v4.RuleConfigValidatorBinding{
					{
						EventType: ruleProduced.EventType,
						Validate:  acceptAll,
					},
					{
						EventType: ruleProduced.EventType,
						Validate:  acceptAll,
					},
				},
			},
		},
		{
			name: "external schema reference",
			config: v4.EventRegistryConfig{
				Logger: logger,
				Definitions: []v4.EventTypeDefinition{
					{
						EventType:         v1.EventType,
						PayloadJSONSchema: json.RawMessage(`{"$ref": "other.json"}`),
					},
				},
			},
		},
	}

	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			_, err := v4.NewEventRegistry(tt.config)
			require.True(t, models.IsGenericValidationError(err), err)
		})
	}
}

func TestEventRegistryEventTypes(t *testing.T) {
	// Canonical order: version first, numeric, then name.
	all := []v4.EventTypeDefinition{
		testDefinition("app.stripe.disconnected", 1),
		testDefinition("billing.invoice.created", 1),
		testDefinition("billing.invoice.updated", 1),
		testDefinition("entitlement.balance_threshold.triggered", 1),
		testDefinition("billing.invoice.created", 2),
		testDefinition("billing.invoice.created", 10),
	}

	registry, err := v4.NewEventRegistry(v4.EventRegistryConfig{
		Logger:      slog.New(slog.DiscardHandler),
		Definitions: []v4.EventTypeDefinition{all[5], all[3], all[1], all[4], all[0], all[2]},
	})
	require.NoError(t, err)

	pattern := func(s string) *v4.EventTypePattern {
		p, err := v4.ParseEventTypePattern(s)
		require.NoError(t, err)

		return &p
	}

	require.Equal(t, all, registry.EventTypes(nil))
	require.Equal(t, all[1:3], registry.EventTypes(pattern("v1.billing.*")))
	require.Equal(t, all[4:5], registry.EventTypes(pattern("v2.billing.invoice.created")))
	require.Equal(t, []v4.EventTypeDefinition{}, registry.EventTypes(pattern("v3.*")))

	// Returned definitions are copies.
	listed := registry.EventTypes(nil)
	listed[0].PayloadJSONSchema[0] = '['
	require.Equal(t, all, registry.EventTypes(nil))
}

func TestEventRegistryValidators(t *testing.T) {
	errDomain := errors.New("domain rejected rule config")

	invoiceCreated := v4.EventType{
		Name:    "billing.invoice.created",
		Version: 1,
	}
	thresholdTriggered := v4.EventType{
		Name:    "entitlement.balance_threshold.triggered",
		Version: 1,
	}

	registry, err := v4.NewEventRegistry(v4.EventRegistryConfig{
		Logger: slog.New(slog.DiscardHandler),
		Definitions: []v4.EventTypeDefinition{
			{
				EventType: invoiceCreated,
				PayloadJSONSchema: json.RawMessage(`{
					"$schema": "https://json-schema.org/draft/2020-12/schema",
					"type": "object",
					"properties": {"invoice_id": {"type": "string"}},
					"required": ["invoice_id"],
					"additionalProperties": false
				}`),
			},
			{
				EventType:         thresholdTriggered,
				PayloadJSONSchema: json.RawMessage(testSchema),
				Rule: &v4.RuleConfigDefinition{JSONSchema: json.RawMessage(`{
					"$schema": "https://json-schema.org/draft/2020-12/schema",
					"type": "object",
					"properties": {"thresholds": {"type": "array", "items": {"type": "number"}, "minItems": 1}},
					"required": ["thresholds"]
				}`)},
			},
		},
		RuleConfigValidators: []v4.RuleConfigValidatorBinding{
			{
				EventType: thresholdTriggered,
				Validate: func(_ context.Context, namespace string, _ json.RawMessage) error {
					if namespace != "default" {
						return errDomain
					}

					return nil
				},
			},
		},
	})
	require.NoError(t, err)

	t.Run("payload", func(t *testing.T) {
		validate, err := registry.PayloadValidator(invoiceCreated)
		require.NoError(t, err)

		require.NoError(t, validate(t.Context(), "default", json.RawMessage(`{"invoice_id": "01J2KNAG7SY9X6V8E5P4D3C2ZF"}`)))

		// Payloads that break the contract are rejected.

		type test struct {
			name    string
			invalid string
		}

		cases := []test{
			{
				name:    "{",
				invalid: `{`,
			},
			{
				name:    "{}",
				invalid: `{}`,
			},
			{
				name:    "[]",
				invalid: `[]`,
			},
			{
				name:    "{\"invoice_id\": \"x\", \"other\": 1}",
				invalid: `{"invoice_id": "x", "other": 1}`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := validate(t.Context(), "default", json.RawMessage(tc.invalid))
				require.True(t, models.IsGenericValidationError(err), tc.invalid)
			})
		}
	})

	t.Run("rule config", func(t *testing.T) {
		validate, err := registry.RuleConfigValidator(thresholdTriggered)
		require.NoError(t, err)

		config := json.RawMessage(`{"thresholds": [80]}`)

		require.NoError(t, validate(t.Context(), "default", config))

		// when the schema rejects the configuration the domain validator is not reached
		err = validate(t.Context(), "other", json.RawMessage(`{"thresholds": []}`))
		require.True(t, models.IsGenericValidationError(err), err)
		require.NotErrorIs(t, err, errDomain)

		// when the schema accepts it the domain validator decides
		require.ErrorIs(t, validate(t.Context(), "other", config), errDomain)

		// Rule snapshots are checked against the schema only.
		validateSchema, err := registry.RuleConfigSchemaValidator(thresholdTriggered)
		require.NoError(t, err)

		require.NoError(t, validateSchema(t.Context(), "other", config))

		err = validateSchema(t.Context(), "other", json.RawMessage(`{"thresholds": []}`))
		require.True(t, models.IsGenericValidationError(err), err)
	})

	t.Run("rule config of system event type", func(t *testing.T) {
		_, err := registry.RuleConfigValidator(invoiceCreated)
		require.True(t, models.IsGenericValidationError(err), err)

		_, err = registry.RuleConfigSchemaValidator(invoiceCreated)
		require.True(t, models.IsGenericValidationError(err), err)
	})

	t.Run("unregistered event type", func(t *testing.T) {
		eventType := v4.EventType{
			Name:    "billing.invoice.created",
			Version: 2,
		}

		_, err := registry.PayloadValidator(eventType)
		require.True(t, models.IsGenericNotFoundError(err), err)

		_, err = registry.RuleConfigValidator(eventType)
		require.True(t, models.IsGenericNotFoundError(err), err)

		_, err = registry.RuleConfigSchemaValidator(eventType)
		require.True(t, models.IsGenericNotFoundError(err), err)
	})
}

func TestEventRegistryRuleConfigSchemaValidator(t *testing.T) {
	ruleType := v4.EventType{
		Name:    "entitlement.balance_threshold.triggered",
		Version: 1,
	}
	systemType := v4.EventType{
		Name:    "billing.invoice.created",
		Version: 1,
	}

	type test struct {
		name            string
		eventType       v4.EventType
		config          json.RawMessage
		lookupError     bool
		validationError bool
	}

	tests := []test{
		{
			name:      "valid snapshot ignores runtime state",
			eventType: ruleType,
			config:    json.RawMessage(`{"threshold":10}`),
		},
		{
			name:            "invalid schema",
			eventType:       ruleType,
			config:          json.RawMessage(`{"threshold":"ten"}`),
			validationError: true,
		},
		{
			name:            "invalid JSON",
			eventType:       ruleType,
			config:          json.RawMessage(`{`),
			validationError: true,
		},
		{
			name:        "system event",
			eventType:   systemType,
			lookupError: true,
		},
		{
			name: "unknown event",
			eventType: v4.EventType{
				Name:    "unknown.created",
				Version: 1,
			},
			lookupError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Given a Rule whose current domain state no longer accepts its configuration.
			calls := 0
			definition := testDefinition(ruleType.Name, ruleType.Version)
			definition.Rule = &v4.RuleConfigDefinition{
				JSONSchema: json.RawMessage(`{"type":"object","required":["threshold"],"properties":{"threshold":{"type":"integer"}}}`),
			}
			registry, err := v4.NewEventRegistry(v4.EventRegistryConfig{
				Logger:      slog.New(slog.DiscardHandler),
				Definitions: []v4.EventTypeDefinition{definition, testDefinition(systemType.Name, systemType.Version)},
				RuleConfigValidators: []v4.RuleConfigValidatorBinding{
					{
						EventType: ruleType,
						Validate: func(context.Context, string, json.RawMessage) error {
							calls++

							return errors.New("domain state changed")
						},
					},
				},
			})
			require.NoError(t, err)

			// When validating a historical snapshot, only its registered schema applies.
			validate, err := registry.RuleConfigSchemaValidator(tt.eventType)
			if tt.lookupError {
				require.Error(t, err)
				require.Nil(t, validate)

				return
			}

			require.NoError(t, err)
			require.NotNil(t, validate)

			err = validate(t.Context(), "test-namespace", tt.config)

			// Then malformed snapshots fail without consulting current domain state.
			if tt.validationError {
				require.True(t, models.IsGenericValidationError(err))
			} else {
				require.NoError(t, err)
			}

			require.Zero(t, calls)
		})
	}
}
