package notification

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/samber/lo"

	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/pkg/models"
)

// BalanceThresholdRuleConfigValidator checks live Feature references after the
// Registry validates the balance threshold configuration's schema.
func BalanceThresholdRuleConfigValidator(resolver productcatalog.FeatureResolver) v4.RuleConfigValidatorFunc {
	return func(ctx context.Context, namespace string, config json.RawMessage) error {
		var rule apiv3models.EntitlementBalanceThresholdTriggeredV1RuleConfig
		if err := json.Unmarshal(config, &rule); err != nil {
			return models.NewGenericValidationError(fmt.Errorf("invalid balance threshold rule config: %w", err))
		}

		features := lo.Map(lo.FromPtr(rule.Features), func(reference apiv3models.FeatureReference, _ int) feature.FeatureReference {
			return feature.FeatureReference{ID: new(reference.Id)}
		})

		return productcatalog.ValidateFeatureReferences(ctx, resolver, namespace, features...)
	}
}

// UsagePeriodResetRuleConfigValidator checks live Feature references after the
// Registry validates the usage period reset configuration's schema.
func UsagePeriodResetRuleConfigValidator(resolver productcatalog.FeatureResolver) v4.RuleConfigValidatorFunc {
	return func(ctx context.Context, namespace string, config json.RawMessage) error {
		var rule apiv3models.EntitlementUsagePeriodResetV1RuleConfig
		if err := json.Unmarshal(config, &rule); err != nil {
			return models.NewGenericValidationError(fmt.Errorf("invalid usage period reset rule config: %w", err))
		}

		features := lo.Map(lo.FromPtr(rule.Features), func(reference apiv3models.FeatureReference, _ int) feature.FeatureReference {
			return feature.FeatureReference{ID: new(reference.Id)}
		})

		return productcatalog.ValidateFeatureReferences(ctx, resolver, namespace, features...)
	}
}
