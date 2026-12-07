package v4_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/models"
)

type ruleConfigValidatorRegistry struct {
	v4.EventRegistryService

	lookup func(v4.EventType) (v4.RuleConfigValidatorFunc, error)
}

func (r ruleConfigValidatorRegistry) RuleConfigValidator(eventType v4.EventType) (v4.RuleConfigValidatorFunc, error) {
	return r.lookup(eventType)
}

func TestValidateRuleConfig(t *testing.T) {
	type test struct {
		name             string
		lookupError      error
		validationError  error
		missingValidator bool
	}

	cases := []test{
		{
			name: "Accepted",
		},
		{
			name:        "RegistryFailure",
			lookupError: errors.New("registry unavailable"),
		},
		{
			name:             "OptionalValidator",
			missingValidator: true,
		},
		{
			name:            "DomainValidation",
			validationError: models.NewGenericValidationError(errors.New("feature unavailable")),
		},
		{
			name:            "DomainLookupFailure",
			validationError: errors.New("failed to look up feature"),
		},
		{
			name:            "Canceled",
			validationError: context.Canceled,
		},
		{
			name:            "DeadlineExceeded",
			validationError: context.DeadlineExceeded,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Given a domain callback, its context and configuration must survive the factory boundary.
			ctx := t.Context()
			eventType := v4.EventType{
				Name:    "entitlement.balance_threshold.triggered",
				Version: 1,
			}
			config := json.RawMessage(`{"features":[]}`)
			lookups, validations := 0, 0
			registry := ruleConfigValidatorRegistry{
				lookup: func(actual v4.EventType) (v4.RuleConfigValidatorFunc, error) {
					lookups++
					require.Equal(t, eventType, actual)

					if tc.lookupError != nil || tc.missingValidator {
						return nil, tc.lookupError
					}

					return func(actualCtx context.Context, namespace string, actualConfig json.RawMessage) error {
						validations++
						require.Equal(t, ctx, actualCtx)
						require.Equal(t, "ns-test", namespace)
						require.Equal(t, config, actualConfig)

						actualConfig[0] = '['

						return tc.validationError
					}, nil
				},
			}

			// When validation executes, the callback may mutate only its own copy.
			validate := v4.ValidateRuleConfig(ctx, registry, eventType, "ns-test")
			err := validate(config)

			// Then wrapped errors retain their identity and the caller's JSON is unchanged.
			require.Equal(t, 1, lookups)
			require.Equal(t, json.RawMessage(`{"features":[]}`), config)

			switch {
			case tc.lookupError != nil:
				require.Zero(t, validations)
				require.ErrorIs(t, err, tc.lookupError)
				require.ErrorContains(t, err, "failed to resolve rule configuration validator")
			case tc.missingValidator:
				require.Zero(t, validations)
				require.NoError(t, err)
			case tc.validationError != nil:
				require.Equal(t, 1, validations)
				require.ErrorIs(t, err, tc.validationError)
			default:
				require.Equal(t, 1, validations)
				require.NoError(t, err)
			}

			expected := errors.Join(tc.lookupError, tc.validationError)
			require.Equal(t, models.IsGenericValidationError(expected), models.IsGenericValidationError(err))
		})
	}
}
