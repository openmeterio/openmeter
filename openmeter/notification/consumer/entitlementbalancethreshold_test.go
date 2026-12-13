package consumer

import (
	"context"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1models "github.com/openmeterio/openmeter/api/models"
	"github.com/openmeterio/openmeter/openmeter/entitlement"
	"github.com/openmeterio/openmeter/openmeter/entitlement/snapshot"
	"github.com/openmeterio/openmeter/openmeter/event/models"
	"github.com/openmeterio/openmeter/openmeter/notification"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/subject"
	"github.com/openmeterio/openmeter/pkg/filter"
	pkgmodels "github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
	"github.com/openmeterio/openmeter/pkg/sortx"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func newNumberThreshold(v float64) notification.BalanceThreshold {
	return notification.BalanceThreshold{
		Value: v,
		Type:  apiv1models.NotificationRuleBalanceThresholdValueTypeNumber,
	}
}

func newPercentThreshold(v float64) notification.BalanceThreshold {
	return notification.BalanceThreshold{
		Value: v,
		Type:  apiv1models.NotificationRuleBalanceThresholdValueTypePercent,
	}
}

func newUsageValueThreshold(v float64) notification.BalanceThreshold {
	return notification.BalanceThreshold{
		Value: v,
		Type:  apiv1models.NotificationRuleBalanceThresholdValueTypeUsageValue,
	}
}

func newUsagePercentageThreshold(v float64) notification.BalanceThreshold {
	return notification.BalanceThreshold{
		Value: v,
		Type:  apiv1models.NotificationRuleBalanceThresholdValueTypeUsagePercentage,
	}
}

func newBalanceValueThreshold(v float64) notification.BalanceThreshold {
	return notification.BalanceThreshold{
		Value: v,
		Type:  apiv1models.NotificationRuleBalanceThresholdValueTypeBalanceValue,
	}
}

func Test_GetActiveThresholdsWithHighestPriority(t *testing.T) {
	tests := []struct {
		Name              string
		BalanceThresholds []notification.BalanceThreshold
		EntitlementValue  snapshot.EntitlementValue
		Expected          *activeThresholds
	}{
		// Usage value and percentage thresholds
		{
			Name: "Number values only (deprecated)",
			BalanceThresholds: []notification.BalanceThreshold{
				newNumberThreshold(20),
				newNumberThreshold(10),
				newNumberThreshold(30),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(5.0),
				Usage:                     lo.ToPtr(25.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				Usage:   lo.ToPtr(newNumberThreshold(20)),
				Balance: nil,
			},
		},
		{
			Name: "Usage values only",
			BalanceThresholds: []notification.BalanceThreshold{
				newUsageValueThreshold(20),
				newUsageValueThreshold(10),
				newUsageValueThreshold(30),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(5.0),
				Usage:                     lo.ToPtr(25.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				Usage:   lo.ToPtr(newUsageValueThreshold(20)),
				Balance: nil,
			},
		},
		{
			Name: "Number values only - 100% (deprecated)",
			BalanceThresholds: []notification.BalanceThreshold{
				newNumberThreshold(20),
				newNumberThreshold(10),
				newNumberThreshold(30),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(0.0),
				Usage:                     lo.ToPtr(35.0),
				TotalAvailableGrantAmount: lo.ToPtr(35.0),
			},
			Expected: &activeThresholds{
				Usage:   lo.ToPtr(newNumberThreshold(30)),
				Balance: nil,
			},
		},
		{
			Name: "Usage values only - 100%",
			BalanceThresholds: []notification.BalanceThreshold{
				newUsageValueThreshold(20),
				newUsageValueThreshold(10),
				newUsageValueThreshold(30),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(0.0),
				Usage:                     lo.ToPtr(35.0),
				TotalAvailableGrantAmount: lo.ToPtr(35.0),
			},
			Expected: &activeThresholds{
				Usage:   lo.ToPtr(newUsageValueThreshold(30)),
				Balance: nil,
			},
		},
		{
			Name: "Number values only - 100% with overage (deprecated)",
			BalanceThresholds: []notification.BalanceThreshold{
				newNumberThreshold(20),
				newNumberThreshold(10),
				newNumberThreshold(30),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(0.0),
				Usage:                     lo.ToPtr(35.0),
				Overage:                   lo.ToPtr(10.0),
				TotalAvailableGrantAmount: lo.ToPtr(25.0),
			},
			Expected: &activeThresholds{
				Usage:   lo.ToPtr(newNumberThreshold(30)),
				Balance: nil,
			},
		},
		{
			Name: "Usage values only - 100% with overage",
			BalanceThresholds: []notification.BalanceThreshold{
				newUsageValueThreshold(20),
				newUsageValueThreshold(10),
				newUsageValueThreshold(30),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(0.0),
				Usage:                     lo.ToPtr(35.0),
				Overage:                   lo.ToPtr(10.0),
				TotalAvailableGrantAmount: lo.ToPtr(25.0),
			},
			Expected: &activeThresholds{
				Usage:   lo.ToPtr(newUsageValueThreshold(30)),
				Balance: nil,
			},
		},
		{
			Name: "Percentage values with overage (deprecated)",
			BalanceThresholds: []notification.BalanceThreshold{
				newPercentThreshold(50),
				newPercentThreshold(100),
				newPercentThreshold(110),
				newPercentThreshold(120),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(0.0),
				Usage:                     lo.ToPtr(110.0),
				Overage:                   lo.ToPtr(15.0),
				TotalAvailableGrantAmount: lo.ToPtr(95.0),
			},
			Expected: &activeThresholds{
				// 50% of 95 = 47.5 < 110 usage, active
				// 100% of 95 = 95 < 110 usage, active
				// 110% of 95 = 104.5 < 110 usage, active (highest)
				// 120% of 95 = 114, NOT < 110 usage, not active
				Usage:   lo.ToPtr(newPercentThreshold(110)),
				Balance: nil,
			},
		},
		{
			Name: "Usage percentage with overage",
			BalanceThresholds: []notification.BalanceThreshold{
				newUsagePercentageThreshold(50),
				newUsagePercentageThreshold(100),
				newUsagePercentageThreshold(110),
				newUsagePercentageThreshold(120),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(0.0),
				Usage:                     lo.ToPtr(110.0),
				Overage:                   lo.ToPtr(15.0),
				TotalAvailableGrantAmount: lo.ToPtr(95.0),
			},
			Expected: &activeThresholds{
				// 50% of 95 = 47.5 < 110 usage, active
				// 100% of 95 = 95 < 110 usage, active
				// 110% of 95 = 104.5 < 110 usage, active (highest)
				// 120% of 95 = 114, NOT < 110 usage, not active
				Usage:   lo.ToPtr(newUsagePercentageThreshold(110)),
				Balance: nil,
			},
		},
		{
			Name: "Usage percentage with no balance and usage",
			BalanceThresholds: []notification.BalanceThreshold{
				newUsagePercentageThreshold(50),
				newUsagePercentageThreshold(100),
				newUsagePercentageThreshold(110),
				newUsagePercentageThreshold(120),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(0.0),
				Usage:                     lo.ToPtr(0.0),
				TotalAvailableGrantAmount: lo.ToPtr(100.0),
			},
			Expected: &activeThresholds{
				// 50% of 100 = 50, NOT < 0 usage, not active
				// 100% of 100 = 100, NOT < 0 usage, not active
				// 110% of 100 = 110, NOT < 0 usage, not active
				// 120% of 100 = 120, NOT < 0 usage, not active
				Usage:   nil,
				Balance: nil,
			},
		},
		{
			Name: "Usage percentage with no grants",
			BalanceThresholds: []notification.BalanceThreshold{
				newUsagePercentageThreshold(50),
				newUsagePercentageThreshold(100),
				newUsagePercentageThreshold(110),
				newUsagePercentageThreshold(120),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance: lo.ToPtr(0.0),
				Usage:   lo.ToPtr(100.0),
			},
			Expected: &activeThresholds{
				Usage:   nil,
				Balance: nil,
			},
		},
		{
			Name: "Mixed number and percentage thresholds (deprecated)",
			BalanceThresholds: []notification.BalanceThreshold{
				newNumberThreshold(20),
				newNumberThreshold(10),
				newNumberThreshold(30),
				newPercentThreshold(50),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(14.0),
				Usage:                     lo.ToPtr(16.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				// number 20 < 16 usage = not active
				// number 10 < 16 usage = active (thresholdValue=10)
				// number 30 < 16 usage = not active
				// 50% of 30 = 15 < 16 usage = active (thresholdValue=15, highest)
				Usage:   lo.ToPtr(newPercentThreshold(50)),
				Balance: nil,
			},
		},
		{
			Name: "Mixed number and percentage thresholds",
			BalanceThresholds: []notification.BalanceThreshold{
				newUsageValueThreshold(20),
				newUsageValueThreshold(10),
				newUsageValueThreshold(30),
				newUsagePercentageThreshold(50),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(14.0),
				Usage:                     lo.ToPtr(16.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				// usageValue 20 < 16 usage = not active
				// usageValue 10 < 16 usage = active (thresholdValue=10)
				// usageValue 30 < 16 usage = not active
				// 50% of 30 = 15 < 16 usage = active (thresholdValue=15, highest)
				Usage:   lo.ToPtr(newUsagePercentageThreshold(50)),
				Balance: nil,
			},
		},
		// Usage value and percentage thresholds: edge cases
		{
			Name: "No grants (deprecated)",
			BalanceThresholds: []notification.BalanceThreshold{
				newNumberThreshold(20),
				newPercentThreshold(100),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance: lo.ToPtr(0.0),
				Usage:   lo.ToPtr(0.0),
			},
			Expected: &activeThresholds{
				Usage:   nil,
				Balance: nil,
			},
		},
		{
			Name: "No grants",
			BalanceThresholds: []notification.BalanceThreshold{
				newUsageValueThreshold(20),
				newUsagePercentageThreshold(100),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance: lo.ToPtr(0.0),
				Usage:   lo.ToPtr(0.0),
			},
			Expected: &activeThresholds{
				Usage:   nil,
				Balance: nil,
			},
		},
		{
			Name: "Last threshold",
			BalanceThresholds: []notification.BalanceThreshold{
				newNumberThreshold(20),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(0.0),
				Usage:                     lo.ToPtr(30.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				Usage:   lo.ToPtr(newNumberThreshold(20)),
				Balance: nil,
			},
		},
		{
			Name: "Last threshold (deprecated)",
			BalanceThresholds: []notification.BalanceThreshold{
				newUsageValueThreshold(20),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(0.0),
				Usage:                     lo.ToPtr(30.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				Usage:   lo.ToPtr(newUsageValueThreshold(20)),
				Balance: nil,
			},
		},
		{
			Name: "Same threshold in percentage and number (deprecated)",
			BalanceThresholds: []notification.BalanceThreshold{
				newNumberThreshold(15),
				newPercentThreshold(50),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(14.0),
				Usage:                     lo.ToPtr(16.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				// number 15 < 16 usage = active (thresholdValue=15)
				// 50% of 30 = 15 < 16 usage = active (thresholdValue=15, replaces via <=)
				Usage:   lo.ToPtr(newPercentThreshold(50)),
				Balance: nil,
			},
		},
		{
			Name: "Same threshold in usage percentage and value",
			BalanceThresholds: []notification.BalanceThreshold{
				newUsageValueThreshold(15),
				newUsagePercentageThreshold(50),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(14.0),
				Usage:                     lo.ToPtr(16.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				// usageValue 15 < 16 usage = active (thresholdValue=15)
				// 50% of 30 = 15 < 16 usage = active (thresholdValue=15, replaces via <=)
				Usage:   lo.ToPtr(newUsagePercentageThreshold(50)),
				Balance: nil,
			},
		},
		{
			Name: "Exact threshold match (deprecated)",
			BalanceThresholds: []notification.BalanceThreshold{
				newNumberThreshold(15),
				newPercentThreshold(50),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(15.0),
				Usage:                     lo.ToPtr(15.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				// number 15 < 15 usage = not active (strict <)
				// 50% of 30 = 15 < 15 usage = not active (strict <)
				Usage:   nil,
				Balance: nil,
			},
		},
		{
			Name: "Exact threshold match",
			BalanceThresholds: []notification.BalanceThreshold{
				newUsageValueThreshold(15),
				newPercentThreshold(50),
				newUsagePercentageThreshold(50),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(14.0),
				Usage:                     lo.ToPtr(16.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				// usageValue 15 < 16 usage = active (thresholdValue=15)
				// 50% (deprecated) of 30 = 15 < 16 usage = active (thresholdValue=15, replaces via <=)
				// 50% (usagePercentage) of 30 = 15 < 16 usage = active (thresholdValue=15, replaces via <=)
				Usage:   lo.ToPtr(newUsagePercentageThreshold(50)),
				Balance: nil,
			},
		},
		// Balance value
		{
			Name: "Exact balance threshold",
			BalanceThresholds: []notification.BalanceThreshold{
				newBalanceValueThreshold(20),
				newBalanceValueThreshold(10),
				newBalanceValueThreshold(30),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(15.0),
				Usage:                     lo.ToPtr(15.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				Usage:   nil,
				Balance: lo.ToPtr(newBalanceValueThreshold(20)),
			},
		},
		{
			Name: "Non-zero balance thresholds value",
			BalanceThresholds: []notification.BalanceThreshold{
				newBalanceValueThreshold(20),
				newBalanceValueThreshold(10),
				newBalanceValueThreshold(30),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(25.0),
				Usage:                     lo.ToPtr(0.0),
				TotalAvailableGrantAmount: lo.ToPtr(25.0),
			},
			Expected: &activeThresholds{
				Usage:   nil,
				Balance: lo.ToPtr(newBalanceValueThreshold(30)),
			},
		},
		{
			Name: "Zero balance threshold value",
			BalanceThresholds: []notification.BalanceThreshold{
				newBalanceValueThreshold(20),
				newBalanceValueThreshold(10),
				newBalanceValueThreshold(0),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(0.0),
				Usage:                     lo.ToPtr(30.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				Usage:   nil,
				Balance: lo.ToPtr(newBalanceValueThreshold(0)),
			},
		},
		{
			Name: "Mixed balance and usage value thresholds",
			BalanceThresholds: []notification.BalanceThreshold{
				newBalanceValueThreshold(10),
				newUsageValueThreshold(20),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(5.0),
				Usage:                     lo.ToPtr(25.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				Usage:   lo.ToPtr(newUsageValueThreshold(20)),
				Balance: lo.ToPtr(newBalanceValueThreshold(10)),
			},
		},
		{
			Name: "Mixed balance and usage percentage thresholds",
			BalanceThresholds: []notification.BalanceThreshold{
				newBalanceValueThreshold(10),
				newUsagePercentageThreshold(90),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(5.0),
				Usage:                     lo.ToPtr(95.0),
				TotalAvailableGrantAmount: lo.ToPtr(100.0),
			},
			Expected: &activeThresholds{
				// 90% of 100 = 90 < 95 usage = active
				Usage:   lo.ToPtr(newUsagePercentageThreshold(90)),
				Balance: lo.ToPtr(newBalanceValueThreshold(10)),
			},
		},
		{
			Name: "No balance available",
			BalanceThresholds: []notification.BalanceThreshold{
				newBalanceValueThreshold(10),
				newUsagePercentageThreshold(90),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance: lo.ToPtr(0.0),
				Usage:   lo.ToPtr(0.0),
				Overage: lo.ToPtr(0.0),
			},
			Expected: &activeThresholds{
				Usage:   nil,
				Balance: nil,
			},
		},
		// Edge cases
		{
			Name:              "Empty thresholds list",
			BalanceThresholds: []notification.BalanceThreshold{},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(5.0),
				Usage:                     lo.ToPtr(25.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				Usage:   nil,
				Balance: nil,
			},
		},
		{
			Name: "Exact non-zero balance threshold match is not active",
			BalanceThresholds: []notification.BalanceThreshold{
				newBalanceValueThreshold(15),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(15.0),
				Usage:                     lo.ToPtr(15.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				Usage:   nil,
				Balance: nil,
			},
		},
		{
			Name: "All three threshold kinds mixed",
			BalanceThresholds: []notification.BalanceThreshold{
				newBalanceValueThreshold(10),
				newUsageValueThreshold(20),
				newUsagePercentageThreshold(80),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(5.0),
				Usage:                     lo.ToPtr(25.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
			Expected: &activeThresholds{
				// usageValue 20 < 25 usage = active (thresholdValue=20)
				// 80% of 30 = 24 < 25 usage = active (thresholdValue=24, highest)
				Usage:   lo.ToPtr(newUsagePercentageThreshold(80)),
				Balance: lo.ToPtr(newBalanceValueThreshold(10)),
			},
		},
		{
			Name: "No active thresholds when usage is below all thresholds",
			BalanceThresholds: []notification.BalanceThreshold{
				newUsageValueThreshold(50),
				newUsageValueThreshold(100),
				newUsagePercentageThreshold(90),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(90.0),
				Usage:                     lo.ToPtr(10.0),
				TotalAvailableGrantAmount: lo.ToPtr(100.0),
			},
			Expected: &activeThresholds{
				Usage:   nil,
				Balance: nil,
			},
		},
		{
			Name: "Usage percentage over 100% not active without overage",
			BalanceThresholds: []notification.BalanceThreshold{
				newUsagePercentageThreshold(50),
				newUsagePercentageThreshold(100),
				newUsagePercentageThreshold(150),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(10.0),
				Usage:                     lo.ToPtr(90.0),
				TotalAvailableGrantAmount: lo.ToPtr(100.0),
			},
			Expected: &activeThresholds{
				// 50% of 100 = 50, which is < 90 usage, so active
				// 100% of 100 = 100, which is NOT < 90, so not active
				// 150% of 100 = 150, which is NOT < 90, so not active
				Usage:   lo.ToPtr(newUsagePercentageThreshold(50)),
				Balance: nil,
			},
		},
		{
			Name: "Balance threshold with overage",
			BalanceThresholds: []notification.BalanceThreshold{
				newBalanceValueThreshold(20),
				newBalanceValueThreshold(10),
				newBalanceValueThreshold(5),
			},
			EntitlementValue: snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(0.0),
				Usage:                     lo.ToPtr(30.0),
				Overage:                   lo.ToPtr(10.0),
				TotalAvailableGrantAmount: lo.ToPtr(20.0),
			},
			Expected: &activeThresholds{
				Usage:   nil,
				Balance: lo.ToPtr(newBalanceValueThreshold(5)),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			actual, err := getActiveThresholdsWithHighestPriority(test.BalanceThresholds, test.EntitlementValue)
			assert.NoErrorf(t, err, "must not return an error: %s", err)
			assert.Equalf(t, test.Expected, actual, "must be equal")
		})
	}
}

func Test_GetActiveThresholdsWithHighestPriority_Error(t *testing.T) {
	t.Run("Balance and overage both positive", func(t *testing.T) {
		_, err := getActiveThresholdsWithHighestPriority(
			[]notification.BalanceThreshold{
				newUsageValueThreshold(20),
			},
			snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(10.0),
				Usage:                     lo.ToPtr(25.0),
				Overage:                   lo.ToPtr(5.0),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
		)
		assert.Error(t, err, "must return an error when balance and overage are both positive")
	})

	t.Run("Near absoluteZero boundary - balance and overage at threshold", func(t *testing.T) {
		// absoluteZero is 1e-9; values at exactly 1e-9 should trigger the error
		_, err := getActiveThresholdsWithHighestPriority(
			[]notification.BalanceThreshold{
				newUsageValueThreshold(20),
			},
			snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(1e-9),
				Usage:                     lo.ToPtr(25.0),
				Overage:                   lo.ToPtr(1e-9),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
		)
		// 1e-9 is NOT > 1e-9 (absoluteZero), so this should NOT error
		assert.NoError(t, err, "values at exactly absoluteZero should not trigger the validation error")
	})

	t.Run("Near absoluteZero boundary - balance and overage above threshold", func(t *testing.T) {
		_, err := getActiveThresholdsWithHighestPriority(
			[]notification.BalanceThreshold{
				newUsageValueThreshold(20),
			},
			snapshot.EntitlementValue{
				Balance:                   lo.ToPtr(1e-8),
				Usage:                     lo.ToPtr(25.0),
				Overage:                   lo.ToPtr(1e-8),
				TotalAvailableGrantAmount: lo.ToPtr(30.0),
			},
		)
		assert.Error(t, err, "values above absoluteZero should trigger the validation error")
	})
}

func MustParseISOTime(t *testing.T, str string) time.Time {
	t.Helper()

	dt, err := time.Parse(time.RFC3339, str)
	if err != nil {
		t.Fatalf("failed to parse time: %s", err)
	}

	return dt
}

func Test_BalanceEventDedupHash(t *testing.T) {
	tests := []struct {
		Name      string
		Snapshot  snapshot.SnapshotEvent
		RuleID    string
		Threshold notification.BalanceThreshold

		ExpectedV1 string
		ExpectedV2 string
	}{
		{
			Name: "Legacy balance threshold",
			Snapshot: snapshot.SnapshotEvent{
				Entitlement: entitlement.Entitlement{
					GenericProperties: entitlement.GenericProperties{
						NamespacedModel: pkgmodels.NamespacedModel{
							Namespace: "",
						},
						ManagedModel: pkgmodels.ManagedModel{
							CreatedAt: MustParseISOTime(t, "2025-08-25T15:32:54.417461Z"),
							UpdatedAt: MustParseISOTime(t, "2025-08-25T15:32:54.417461Z"),
							DeletedAt: nil,
						},
						MetadataModel: pkgmodels.MetadataModel{
							Metadata: nil,
						},
						Annotations:     nil,
						ActiveFrom:      lo.ToPtr(MustParseISOTime(t, "2025-08-25T15:32:54.417461Z")),
						ActiveTo:        lo.ToPtr(MustParseISOTime(t, "2025-08-25T15:32:54.417461Z")),
						ID:              "01K3GXRSGHFABJ10SDK83PMSBS",
						FeatureID:       "01K3GXRC9AEDQP27NYXTB42FFJ",
						FeatureKey:      "api_requests_total",
						EntitlementType: entitlement.EntitlementTypeMetered,
						UsagePeriod:     &entitlement.UsagePeriod{},
						CurrentUsagePeriod: &timeutil.ClosedPeriod{
							From: MustParseISOTime(t, "2025-08-25T15:32:00Z"),
							To:   MustParseISOTime(t, "2025-09-25T15:32:00Z"),
						},
						OriginalUsagePeriodAnchor: nil,
					},
					MeasureUsageFrom:        lo.ToPtr(MustParseISOTime(t, "2025-08-25T17:32:00+02:00")),
					IssueAfterReset:         lo.ToPtr(0.0),
					IssueAfterResetPriority: nil,
					IsSoftLimit:             nil,
					LastReset:               lo.ToPtr(MustParseISOTime(t, "2025-08-25T15:32:00Z")),
					PreserveOverageAtReset:  nil,
					Config:                  nil,
				},
				Namespace: models.NamespaceID{
					ID: "test-namespace",
				},
				Subject: subject.Subject{
					Namespace:        "test-namespace",
					Id:               "01K3GXSQMXW2YXNFBV1783K53Q",
					Key:              "test",
					DisplayName:      nil,
					Metadata:         nil,
					StripeCustomerId: nil,
				},
				Feature: feature.Feature{
					Namespace:           "",
					ID:                  "01K3GXRC9AEDQP27NYXTB42FFJ",
					Name:                "API requests total",
					Key:                 "api_requests_total",
					MeterID:             lo.ToPtr("01K3GXRC9AEDQP27NYXTB42FFJ"),
					MeterGroupByFilters: nil,
					Metadata:            nil,
					ArchivedAt:          nil,
					CreatedAt:           MustParseISOTime(t, "2025-08-25T15:32:40.874442Z"),
					UpdatedAt:           MustParseISOTime(t, "2025-08-25T15:32:40.874443Z"),
				},
				Operation:    snapshot.ValueOperationUpdate,
				CalculatedAt: nil,
				Value: lo.ToPtr(snapshot.EntitlementValue{
					Balance:   lo.ToPtr(10.0),
					Config:    nil,
					HasAccess: true,
					Overage:   lo.ToPtr(10.0),
					Usage:     lo.ToPtr(90.0),
				}),
				CurrentUsagePeriod: &timeutil.ClosedPeriod{
					From: MustParseISOTime(t, "2025-08-25T15:32:00Z"),
					To:   MustParseISOTime(t, "2021-09-29T12:00:00Z"),
				},
			},
			RuleID:     "01K3K3JFZ9M36YD287YGAMZX5X",
			Threshold:  newNumberThreshold(10),
			ExpectedV1: "bsnap_v1_b8a36575f7f70393b3b23a032b7acf17202f767f11f061bb17815fd04e7ca24a",
			ExpectedV2: "bsnap_v2_521777eff8de3eb39301c492ff75620e",
		},
		{
			Name: "Balance threshold",
			Snapshot: snapshot.SnapshotEvent{
				Entitlement: entitlement.Entitlement{
					GenericProperties: entitlement.GenericProperties{
						NamespacedModel: pkgmodels.NamespacedModel{
							Namespace: "",
						},
						ManagedModel: pkgmodels.ManagedModel{
							CreatedAt: MustParseISOTime(t, "2025-08-25T15:32:54.417461Z"),
							UpdatedAt: MustParseISOTime(t, "2025-08-25T15:32:54.417461Z"),
							DeletedAt: nil,
						},
						MetadataModel: pkgmodels.MetadataModel{
							Metadata: nil,
						},
						Annotations:     nil,
						ActiveFrom:      lo.ToPtr(MustParseISOTime(t, "2025-08-25T15:32:54.417461Z")),
						ActiveTo:        lo.ToPtr(MustParseISOTime(t, "2025-08-25T15:32:54.417461Z")),
						ID:              "01K3GXRSGHFABJ10SDK83PMSBS",
						FeatureID:       "01K3GXRC9AEDQP27NYXTB42FFJ",
						FeatureKey:      "api_requests_total",
						EntitlementType: entitlement.EntitlementTypeMetered,
						UsagePeriod:     &entitlement.UsagePeriod{},
						CurrentUsagePeriod: &timeutil.ClosedPeriod{
							From: MustParseISOTime(t, "2025-08-25T15:32:00Z"),
							To:   MustParseISOTime(t, "2025-09-25T15:32:00Z"),
						},
						OriginalUsagePeriodAnchor: nil,
					},
					MeasureUsageFrom:        lo.ToPtr(MustParseISOTime(t, "2025-08-25T17:32:00+02:00")),
					IssueAfterReset:         lo.ToPtr(0.0),
					IssueAfterResetPriority: nil,
					IsSoftLimit:             nil,
					LastReset:               lo.ToPtr(MustParseISOTime(t, "2025-08-25T15:32:00Z")),
					PreserveOverageAtReset:  nil,
					Config:                  nil,
				},
				Namespace: models.NamespaceID{
					ID: "test-namespace",
				},
				Subject: subject.Subject{
					Namespace:        "test-namespace",
					Id:               "01K3GXSQMXW2YXNFBV1783K53Q",
					Key:              "test",
					DisplayName:      nil,
					Metadata:         nil,
					StripeCustomerId: nil,
				},
				Feature: feature.Feature{
					Namespace:           "",
					ID:                  "01K3GXRC9AEDQP27NYXTB42FFJ",
					Name:                "API requests total",
					Key:                 "api_requests_total",
					MeterID:             lo.ToPtr("01K3GXRC9AEDQP27NYXTB42FFJ"),
					MeterGroupByFilters: nil,
					Metadata:            nil,
					ArchivedAt:          nil,
					CreatedAt:           MustParseISOTime(t, "2025-08-25T15:32:40.874442Z"),
					UpdatedAt:           MustParseISOTime(t, "2025-08-25T15:32:40.874443Z"),
				},
				Operation:    snapshot.ValueOperationUpdate,
				CalculatedAt: nil,
				Value: lo.ToPtr(snapshot.EntitlementValue{
					Balance:   lo.ToPtr(10.0),
					Config:    nil,
					HasAccess: true,
					Overage:   lo.ToPtr(10.0),
					Usage:     lo.ToPtr(90.0),
				}),
				CurrentUsagePeriod: &timeutil.ClosedPeriod{
					From: MustParseISOTime(t, "2025-08-25T15:32:00Z"),
					To:   MustParseISOTime(t, "2021-09-29T12:00:00Z"),
				},
			},
			RuleID:     "01K3K3JFZ9M36YD287YGAMZX5X",
			Threshold:  newUsageValueThreshold(100.0),
			ExpectedV1: "bsnap_v1_b8a36575f7f70393b3b23a032b7acf17202f767f11f061bb17815fd04e7ca24a",
			ExpectedV2: "bsnap_v2_521777eff8de3eb39301c492ff75620e",
		},
	}

	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			h, err := NewBalanceEventDedupHash(test.Snapshot, test.RuleID, test.Threshold)
			assert.NoErrorf(t, err, "must not return an error: %s", err)

			assert.Equalf(t, test.ExpectedV1, h.V1(), "generated v1 version must be equal")
			assert.Equalf(t, test.ExpectedV2, h.V2(), "generated v2 version must be equal")
		})
	}
}

type eventListRecorder struct {
	notification.Service
	event   notification.Event
	inputs  []notification.ListEventsInput
	created []notification.CreateEventInput
}

func (r *eventListRecorder) ListEvents(_ context.Context, in notification.ListEventsInput) (notification.ListEventsResult, error) {
	r.inputs = append(r.inputs, in)

	return notification.ListEventsResult{Items: []notification.Event{r.event}, TotalCount: 1}, nil
}

func (r *eventListRecorder) CreateEvent(_ context.Context, input notification.CreateEventInput) (*notification.Event, error) {
	r.created = append(r.created, input)

	return &notification.Event{Payload: input.Payload}, nil
}

func TestEntitlementSnapshotEventLookups(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	period := timeutil.ClosedPeriod{From: start, To: start.AddDate(0, 1, 0)}
	event := snapshot.SnapshotEvent{
		Namespace: models.NamespaceID{ID: "namespace"},
		Value: &snapshot.EntitlementValue{
			Balance:                   new(40.0),
			Usage:                     new(60.0),
			TotalAvailableGrantAmount: new(100.0),
		},
	}
	event.Entitlement.CurrentUsagePeriod = &period
	wantInput := notification.ListEventsInput{
		Page:       pagination.NewPage(1, 1),
		Namespaces: []string{event.Namespace.ID},
		CreatedAt:  filter.NewFilterTime(&period.From, &period.To),
		OrderBy:    notification.OrderByCreatedAt,
		Order:      sortx.OrderDesc,
	}

	t.Run("balance compares the latest matching threshold across both hash versions", func(t *testing.T) {
		threshold := newUsageValueThreshold(50)
		var rule notification.Rule
		rule.ID = "rule"
		rule.Config.BalanceThreshold = &notification.BalanceThresholdRuleConfig{Thresholds: []notification.BalanceThreshold{threshold}}

		hash, err := NewBalanceEventDedupHash(event, rule.ID, threshold)
		require.NoError(t, err)

		var latest notification.Event
		latest.Payload.Type = notification.EventTypeBalanceThreshold
		latest.Payload.BalanceThreshold = &notification.BalanceThresholdPayload{
			EntitlementValuePayloadBase: notification.EntitlementValuePayloadBase{Value: apiv1models.EntitlementValue(*event.Value)},
			Threshold:                   threshold,
		}

		recorder := &eventListRecorder{event: latest}
		handler := EntitlementSnapshotHandler{Notification: recorder}
		require.NoError(t, handler.handleRule(t.Context(), event, rule))

		want := wantInput
		want.DeduplicationHashes = []string{hash.V1(), hash.V2()}
		require.Equal(t, []notification.ListEventsInput{want}, recorder.inputs)
		require.Empty(t, recorder.created)
	})

	t.Run("reset skips creation when the rule already has an Event for the entitlement period", func(t *testing.T) {
		var rule notification.Rule
		rule.ID = "rule"

		recorder := &eventListRecorder{}
		handler := EntitlementSnapshotHandler{Notification: recorder}
		require.NoError(t, handler.handleResetRule(t.Context(), event, rule))

		require.Equal(t, []notification.ListEventsInput{{
			Page:                pagination.NewPage(1, 1),
			Namespaces:          []string{event.Namespace.ID},
			Type:                &filter.FilterString{Eq: lo.ToPtr(string(notification.EventTypeEntitlementReset))},
			RuleID:              &filter.FilterULID{FilterString: filter.FilterString{Eq: lo.ToPtr(rule.ID)}},
			DeduplicationHashes: []string{newEntitlementResetDedupeHash(event, rule.ID)},
		}}, recorder.inputs)
		require.Empty(t, recorder.created)
	})
}

func TestBalanceThresholdComparison(t *testing.T) {
	tests := []struct {
		name       string
		previous   notification.BalanceThreshold
		current    notification.BalanceThreshold
		wantCreate bool
	}{
		{
			name:     "legacy number matches canonical usage value",
			previous: newNumberThreshold(50),
			current:  newUsageValueThreshold(50),
		},
		{
			name:     "canonical usage value matches legacy number",
			previous: newUsageValueThreshold(50),
			current:  newNumberThreshold(50),
		},
		{
			name:     "legacy percent matches canonical usage percentage",
			previous: newPercentThreshold(50),
			current:  newUsagePercentageThreshold(50),
		},
		{
			name:     "canonical usage percentage matches legacy percent",
			previous: newUsagePercentageThreshold(50),
			current:  newPercentThreshold(50),
		},
		{
			name:     "canonical threshold remains unchanged",
			previous: newUsageValueThreshold(50),
			current:  newUsageValueThreshold(50),
		},
		{
			name:     "balance threshold remains unchanged",
			previous: newBalanceValueThreshold(500),
			current:  newBalanceValueThreshold(500),
		},
		{
			name:       "changed value creates an event",
			previous:   newNumberThreshold(50),
			current:    newUsageValueThreshold(100),
			wantCreate: true,
		},
		{
			name:       "changed type creates an event",
			previous:   newNumberThreshold(50),
			current:    newUsagePercentageThreshold(50),
			wantCreate: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Given an active threshold and a historical Event in the same usage period.
			start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
			period := timeutil.ClosedPeriod{From: start, To: start.AddDate(0, 1, 0)}
			usagePeriod := entitlement.NewUsagePeriodFromRecurrence(timeutil.Recurrence{
				Anchor: start, Interval: timeutil.RecurrencePeriodMonth,
			})
			snapshotEvent := snapshot.SnapshotEvent{
				Namespace: models.NamespaceID{ID: "namespace"},
				Entitlement: entitlement.Entitlement{
					GenericProperties: entitlement.GenericProperties{
						EntitlementType:           entitlement.EntitlementTypeMetered,
						UsagePeriod:               &usagePeriod,
						CurrentUsagePeriod:        &period,
						OriginalUsagePeriodAnchor: &start,
					},
					MeasureUsageFrom: &start,
					IsSoftLimit:      new(false),
					LastReset:        &start,
				},
				Value: &snapshot.EntitlementValue{
					Balance:                   new(400.0),
					Usage:                     new(600.0),
					TotalAvailableGrantAmount: new(1000.0),
				},
			}
			var rule notification.Rule
			rule.ID = "rule"
			rule.Config.BalanceThreshold = &notification.BalanceThresholdRuleConfig{
				Thresholds: []notification.BalanceThreshold{tt.current},
			}
			var previous notification.Event
			previous.Payload.Type = notification.EventTypeBalanceThreshold
			previous.Payload.BalanceThreshold = &notification.BalanceThresholdPayload{
				EntitlementValuePayloadBase: notification.EntitlementValuePayloadBase{
					Value: apiv1models.EntitlementValue(*snapshotEvent.Value),
				},
				Threshold: tt.previous,
			}
			recorder := &eventListRecorder{event: previous}
			handler := EntitlementSnapshotHandler{Notification: recorder}

			// When comparing the next snapshot with the historical threshold.
			require.NoError(t, handler.handleRule(t.Context(), snapshotEvent, rule))

			// Then only a genuine threshold change produces an Event.
			if tt.wantCreate {
				require.Len(t, recorder.created, 1)

				require.Equal(t, tt.current, recorder.created[0].Payload.BalanceThreshold.Threshold)
			} else {
				require.Empty(t, recorder.created)
			}

			require.Equal(t, tt.previous, previous.Payload.BalanceThreshold.Threshold)
			require.Equal(t, tt.current, rule.Config.BalanceThreshold.Thresholds[0])
		})
	}
}
