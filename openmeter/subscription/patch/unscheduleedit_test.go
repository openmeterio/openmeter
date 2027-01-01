package patch_test

import (
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/subscription"
	"github.com/openmeterio/openmeter/openmeter/subscription/patch"
	subscriptiontestutils "github.com/openmeterio/openmeter/openmeter/subscription/testutils"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/datetime"
)

func TestUnscheduleEdit(t *testing.T) {
	now := testutils.GetRFC3339Time(t, "2021-01-01T00:00:01Z")
	clock.SetTime(now)

	t.Run("Patch should be valid", func(t *testing.T) {
		patch := patch.PatchUnscheduleEdit{}
		require.NoError(t, patch.Validate())
	})

	getSpec := func(t *testing.T) *subscription.SubscriptionSpec {
		s, _ := getDefaultSpec(t, now)
		return s
	}

	suite := testsuite[patch.PatchUnscheduleEdit]{
		SystemTime: now,
		TT: []testcase[patch.PatchUnscheduleEdit]{
			{
				Name:  "Should not find phase",
				Patch: patch.PatchUnscheduleEdit{},
				GetSpec: func(t *testing.T) *subscription.SubscriptionSpec {
					s := getSpec(t)
					delete(s.Phases, "test_phase_1")

					return s
				},
				Ctx: subscription.ApplyContext{CurrentTime: now},
				ExpectedError: &subscription.PatchConflictError{
					Msg: "current phase doesn't exist, cannot unschedule edits",
				},
			},
			{
				Name:  "Should unschedule future edits in current phase",
				Patch: patch.PatchUnscheduleEdit{},
				GetSpec: func(t *testing.T) *subscription.SubscriptionSpec {
					s := getSpec(t)

					// Add a future scheduled edit to test_phase_1
					phase := s.Phases["test_phase_1"]
					items := phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey]

					// Create a future version of the item
					futureItem := *items[0]
					items[0].ActiveToOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P2D"))

					futureItem.ActiveFromOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P2D"))
					items = append(items, &futureItem)

					phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey] = items

					return s
				},
				Ctx: subscription.ApplyContext{CurrentTime: now},
				GetExpectedSpec: func(t *testing.T) subscription.SubscriptionSpec {
					s := getSpec(t)
					// The future edit should be removed, leaving only the original item
					require.Len(t, s.Phases["test_phase_1"].ItemsByKey[subscriptiontestutils.ExampleFeatureKey], 1)

					return *s
				},
			},
			{
				Name:  "Should handle phase with no scheduled edits",
				Patch: patch.PatchUnscheduleEdit{},
				GetSpec: func(t *testing.T) *subscription.SubscriptionSpec {
					s := getSpec(t)
					// No modifications needed as default spec has no scheduled edits
					return s
				},
				Ctx: subscription.ApplyContext{CurrentTime: now},
				GetExpectedSpec: func(t *testing.T) subscription.SubscriptionSpec {
					s := getSpec(t)
					// Spec should remain unchanged
					return *s
				},
			},
			{
				Name:  "Should handle multiple scheduled edits",
				Patch: patch.PatchUnscheduleEdit{},
				GetSpec: func(t *testing.T) *subscription.SubscriptionSpec {
					s := getSpec(t)

					// Add multiple future scheduled edits to test_phase_1
					phase := s.Phases["test_phase_1"]
					items := phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey]

					// Create two future versions of the item
					futureItem1 := *items[0]
					futureItem1.ActiveFromOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P2D"))

					futureItem2 := *items[0]
					futureItem2.ActiveFromOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P3D"))

					items = append(items, &futureItem1, &futureItem2)
					phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey] = items

					return s
				},
				Ctx: subscription.ApplyContext{CurrentTime: now},
				GetExpectedSpec: func(t *testing.T) subscription.SubscriptionSpec {
					s := getSpec(t)
					// All future edits should be removed, leaving only the original item
					require.Len(t, s.Phases["test_phase_1"].ItemsByKey[subscriptiontestutils.ExampleFeatureKey], 1)

					return *s
				},
			},
			{
				Name:  "Should handle multiple scheduled edits #2",
				Patch: patch.PatchUnscheduleEdit{},
				GetSpec: func(t *testing.T) *subscription.SubscriptionSpec {
					s := getSpec(t)

					// Add multiple future scheduled edits to test_phase_1
					phase := s.Phases["test_phase_1"]
					items := phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey]

					// Create two future versions of the item
					futureItem1 := *items[0]
					items[0].ActiveToOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P1D"))

					futureItem1.ActiveFromOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P1D"))
					futureItem1.ActiveToOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P3D"))

					futureItem2 := *items[0]
					futureItem2.ActiveFromOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P3D"))
					futureItem2.ActiveToOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P4D"))

					futureItem3 := *items[0]
					futureItem3.ActiveFromOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P4D"))

					items = append(items, &futureItem1, &futureItem2, &futureItem3)
					phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey] = items

					return s
				},
				Ctx: subscription.ApplyContext{CurrentTime: now.AddDate(0, 0, 2)},
				GetExpectedSpec: func(t *testing.T) subscription.SubscriptionSpec {
					s := getSpec(t)

					// Create two future versions of the item
					phase := s.Phases["test_phase_1"]
					items := phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey]
					futureItem1 := *items[0]
					items[0].ActiveToOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P1D"))

					futureItem1.ActiveFromOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P1D"))

					items = append(items, &futureItem1)
					phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey] = items

					// All future edits should be removed, leaving only the original item + the future edit
					require.Len(t, s.Phases["test_phase_1"].ItemsByKey[subscriptiontestutils.ExampleFeatureKey], 2)

					return *s
				},
			},
			{
				// Regression: when no item is active right now (the current
				// version already ended and the next one hasn't started),
				// unscheduling must only drop the future edit. The served
				// history stays, with its scheduled end intact.
				Name:  "Should keep served history when no item is active now",
				Patch: patch.PatchUnscheduleEdit{},
				GetSpec: func(t *testing.T) *subscription.SubscriptionSpec {
					s := getSpec(t)

					phase := s.Phases["test_phase_1"]
					items := phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey]

					// End the current version after 1 day, schedule the next one from day 3.
					// At day 2 no version is active.
					items[0].ActiveToOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P1D"))

					futureItem := *items[0]
					futureItem.ActiveFromOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P3D"))
					futureItem.ActiveToOverrideRelativeToPhaseStart = nil
					items = append(items, &futureItem)

					phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey] = items

					return s
				},
				Ctx: subscription.ApplyContext{CurrentTime: now.AddDate(0, 0, 2)},
				GetExpectedSpec: func(t *testing.T) subscription.SubscriptionSpec {
					s := getSpec(t)

					phase := s.Phases["test_phase_1"]
					items := phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey]
					items[0].ActiveToOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P1D"))

					// The future edit is removed; the ended version stays with its end intact.
					require.Len(t, s.Phases["test_phase_1"].ItemsByKey[subscriptiontestutils.ExampleFeatureKey], 1)

					return *s
				},
			},
		},
	}

	suite.Run(t)
}

// After unscheduling leaves an ended version as the last one, a follow-up
// add or remove must not extend that version over the gap.
func TestUnscheduleEditFollowUpKeepsEndedVersion(t *testing.T) {
	now := testutils.GetRFC3339Time(t, "2021-01-01T00:00:01Z")
	clock.SetTime(now)
	ctx := subscription.ApplyContext{CurrentTime: now.AddDate(0, 0, 2)}

	setup := func(t *testing.T) *subscription.SubscriptionSpec {
		s, _ := getDefaultSpec(t, now)
		phase := s.Phases["test_phase_1"]
		items := phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey]
		items[0].ActiveToOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P1D"))
		futureItem := *items[0]
		futureItem.ActiveFromOverrideRelativeToPhaseStart = lo.ToPtr(datetime.MustParseDuration(t, "P3D"))
		futureItem.ActiveToOverrideRelativeToPhaseStart = nil
		phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey] = append(items, &futureItem)
		require.NoError(t, patch.PatchUnscheduleEdit{}.ApplyTo(s, ctx))
		require.Len(t, phase.ItemsByKey[subscriptiontestutils.ExampleFeatureKey], 1)
		return s
	}

	t.Run("re-adding does not extend the ended version", func(t *testing.T) {
		s := setup(t)
		items := s.Phases["test_phase_1"].ItemsByKey[subscriptiontestutils.ExampleFeatureKey]
		newItem := *items[0]
		newItem.ActiveFromOverrideRelativeToPhaseStart = nil
		newItem.ActiveToOverrideRelativeToPhaseStart = nil
		err := patch.PatchAddItem{
			PhaseKey:    "test_phase_1",
			ItemKey:     subscriptiontestutils.ExampleFeatureKey,
			CreateInput: newItem,
		}.ApplyTo(s, ctx)
		require.NoError(t, err)
		items = s.Phases["test_phase_1"].ItemsByKey[subscriptiontestutils.ExampleFeatureKey]
		require.Len(t, items, 2)
		require.True(t, items[0].ActiveToOverrideRelativeToPhaseStart.Equal(lo.ToPtr(datetime.MustParseDuration(t, "P1D"))))
	})

	t.Run("removing rejects instead of extending the ended version", func(t *testing.T) {
		s := setup(t)
		err := patch.PatchRemoveItem{
			PhaseKey: "test_phase_1",
			ItemKey:  subscriptiontestutils.ExampleFeatureKey,
		}.ApplyTo(s, ctx)
		require.Error(t, err)
		items := s.Phases["test_phase_1"].ItemsByKey[subscriptiontestutils.ExampleFeatureKey]
		require.True(t, items[0].ActiveToOverrideRelativeToPhaseStart.Equal(lo.ToPtr(datetime.MustParseDuration(t, "P1D"))))
	})
}
