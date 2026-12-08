package engine_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/engine"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// Attribute the same events to whichever intervals the engine asks for.
type usageEvent struct {
	at     time.Time
	amount float64
}

func sumUsage(events ...usageEvent) engine.QueryUsageFn {
	return func(_ context.Context, from, to time.Time) (float64, error) {
		var total float64
		for _, event := range events {
			if !event.at.Before(from) && event.at.Before(to) {
				total += event.amount
			}
		}

		return total, nil
	}
}

func TestRunCoincidentGrantRecurrencesAndActivation(t *testing.T) {
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	tomorrow := start.AddDate(0, 0, 1)
	daily := &timeutil.Recurrence{Anchor: start, Interval: timeutil.RecurrencePeriodDaily}

	// Both daily grants are exhausted, with 5 units of overage, before the bonus starts.
	grants := []grant.Grant{
		{ID: "daily-primary", Amount: 30, Priority: 2, EffectiveAt: start, Recurrence: daily},
		{ID: "daily-backup", Amount: 20, Priority: 3, EffectiveAt: start, Recurrence: daily},
		{ID: "bonus", Amount: 10, Priority: 1, EffectiveAt: tomorrow},
	}
	eng := engine.NewEngine(engine.EngineConfig{QueryUsage: sumUsage(
		usageEvent{at: tomorrow.Add(-time.Minute), amount: 55},
		usageEvent{at: tomorrow, amount: 47},
	)})

	newParams := func(until time.Time) engine.RunParams {
		return engine.RunParams{
			Meter:            meter.Meter{Aggregation: meter.MeterAggregationSum},
			Grants:           grants,
			StartingSnapshot: balance.NewStartingSnapshot(grants, start),
			Until:            until,
		}
	}

	end := tomorrow.Add(time.Hour)
	result, err := eng.Run(t.Context(), newParams(end))
	require.NoError(t, err)

	// The bonus and both replenishments cover 5 outstanding + 47 new units.
	// Burn order spends 10 from the bonus, 30 from the primary and 12 from the backup.
	require.Equal(t, balance.Map{"bonus": 0, "daily-primary": 0, "daily-backup": 8}, result.Snapshot.Balances)
	require.Zero(t, result.Snapshot.Overage)
	require.Equal(t, &balance.UsageSnapshot{Usage: 102, TotalGrantUsage: 102}, result.Snapshot.UsageSnapshot)

	// Ending exactly at the boundary emits one opening for both recurrences
	// and the activation. It pays the five carried units before new usage.
	atBoundary, err := eng.Run(t.Context(), newParams(tomorrow))
	require.NoError(t, err)
	segments := atBoundary.History.Segments()
	require.Len(t, segments, 2)
	require.Equal(t, timeutil.ClosedPeriod{From: tomorrow, To: tomorrow}, segments[1].ClosedPeriod)
	require.Zero(t, segments[1].TotalUsage)
	require.Equal(t, 5.0, segments[1].OverageAtStart)
	require.Equal(t, balance.Map{"bonus": 5, "daily-primary": 30, "daily-backup": 20}, atBoundary.Snapshot.Balances)

	replay := newParams(end)
	replay.StartingSnapshot = atBoundary.Snapshot
	resumed, err := eng.Run(t.Context(), replay)
	require.NoError(t, err)
	require.Equal(t, result.Snapshot, resumed.Snapshot)
}

func TestRunOverageAcrossTwoResets(t *testing.T) {
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	firstReset := start.AddDate(0, 0, 1)
	secondReset := start.AddDate(0, 0, 2)

	grants := []grant.Grant{{
		ID: "allowance", EffectiveAt: start, Amount: 10,
		ResetMinRollover: 10, ResetMaxRollover: 10,
	}}
	eng := engine.NewEngine(engine.EngineConfig{QueryUsage: sumUsage(
		usageEvent{at: start, amount: 24},
		usageEvent{at: firstReset, amount: 3},
		usageEvent{at: secondReset, amount: 2},
	)})

	for _, tc := range []struct {
		name          string
		preserve      bool
		wantBurn      [3]float64
		wantRemaining float64
	}{
		// 14 overage enters the second period. Its allowance covers 10, leaving
		// 4 + 3 to carry forward. The final allowance therefore covers 7 + 2.
		{name: "preserve", preserve: true, wantBurn: [3]float64{10, 10, 9}, wantRemaining: 1},
		{name: "discard", preserve: false, wantBurn: [3]float64{10, 3, 2}, wantRemaining: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := eng.Run(t.Context(), engine.RunParams{
				Meter:            meter.Meter{Aggregation: meter.MeterAggregationSum},
				Grants:           grants,
				StartingSnapshot: balance.NewStartingSnapshot(grants, start),
				Resets:           timeutil.NewSimpleTimeline([]time.Time{firstReset, secondReset}),
				ResetBehavior:    grant.ResetBehavior{PreserveOverage: tc.preserve},
				Until:            secondReset.Add(time.Hour),
			})
			require.NoError(t, err)

			// Carried overage consumes grants in the new period. Only new events count as metered usage.
			periods := result.History.ChunkByResets()
			require.Len(t, periods, 3)
			for i, wantUsage := range []float64{24, 3, 2} {
				require.Equal(t, wantUsage, periods[i].TotalUsageInHistory(), "period %d metered usage", i+1)
				require.Equal(t, tc.wantBurn[i], periods[i].TotalGrantUsage().InexactFloat64(), "period %d grant usage", i+1)
			}

			require.Equal(t, &balance.UsageSnapshot{Usage: 2, TotalGrantUsage: tc.wantBurn[2]}, result.Snapshot.UsageSnapshot)
			require.Equal(t, tc.wantRemaining, result.Snapshot.Balances["allowance"])
			require.Zero(t, result.Snapshot.Overage)
		})
	}
}

func TestRunCanRetryFromSameOpeningAfterUsageReadFails(t *testing.T) {
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	change := start.Add(time.Hour)
	grants := []grant.Grant{
		{ID: "base", EffectiveAt: start.Add(-time.Hour), Amount: 50, Priority: 2},
		{ID: "bonus", EffectiveAt: change, Amount: 10, Priority: 1},
	}
	input := engine.RunParams{
		Meter:            meter.Meter{Aggregation: meter.MeterAggregationSum},
		Grants:           grants,
		StartingSnapshot: balance.NewStartingSnapshot(grants, start),
		Until:            change.Add(time.Hour),
	}

	usage := sumUsage(usageEvent{at: start, amount: 20}, usageEvent{at: change, amount: 7})
	unavailable := errors.New("meter unavailable")
	meterOffline := true
	eng := engine.NewEngine(engine.EngineConfig{
		QueryUsage: func(ctx context.Context, from, to time.Time) (float64, error) {
			if meterOffline && to.After(change) {
				return 0, unavailable
			}

			return usage(ctx, from, to)
		},
	})

	// The earlier usage is readable, but the meter cannot answer for the full replay.
	_, err := eng.Run(t.Context(), input)
	require.ErrorIs(t, err, unavailable)

	// A retry with the caller's original opening charges each event exactly once.
	meterOffline = false
	result, err := eng.Run(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, balance.Map{"base": 30, "bonus": 3}, result.Snapshot.Balances)
	require.Equal(t, &balance.UsageSnapshot{Usage: 27, TotalGrantUsage: 27}, result.Snapshot.UsageSnapshot)
}

func TestRunResumeAtRecurrenceWithOutstandingOverage(t *testing.T) {
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	recursAt := start.AddDate(0, 0, 1)
	end := recursAt.Add(time.Hour)

	newParams := func(until time.Time) engine.RunParams {
		grants := []grant.Grant{{
			ID: "daily", Amount: 30, EffectiveAt: start,
			Recurrence: &timeutil.Recurrence{Anchor: start, Interval: timeutil.RecurrencePeriodDaily},
		}}

		return engine.RunParams{
			Meter:            meter.Meter{Aggregation: meter.MeterAggregationSum},
			Grants:           grants,
			StartingSnapshot: balance.NewStartingSnapshot(grants, start),
			Until:            until,
		}
	}

	eng := engine.NewEngine(engine.EngineConfig{QueryUsage: sumUsage(
		usageEvent{at: recursAt.Add(-time.Minute), amount: 31},
		usageEvent{at: recursAt, amount: 2},
	)})

	atRecurrence, err := eng.Run(t.Context(), newParams(recursAt))
	require.NoError(t, err)
	require.Equal(t, 29.0, atRecurrence.Snapshot.Balances["daily"])
	require.Zero(t, atRecurrence.Snapshot.Overage)

	// The replenished 30 covers one unit of old overage and two units of new usage.
	full, err := eng.Run(t.Context(), newParams(end))
	require.NoError(t, err)
	require.Equal(t, 27.0, full.Snapshot.Balances["daily"])

	resume := newParams(end)
	resume.StartingSnapshot = atRecurrence.Snapshot.Clone()

	resumed, err := eng.Run(t.Context(), resume)
	require.NoError(t, err)
	require.Equal(t, full.Snapshot, resumed.Snapshot)
}

func TestRunResumeFromResetWhenGrantBecomesActive(t *testing.T) {
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	resetAt := start.AddDate(0, 0, 1)
	end := resetAt.Add(time.Hour)

	// Five units of overage carry across the reset. A one-time grant of 10
	// becomes active at the reset, and two units of usage belong to the new period.
	eng := engine.NewEngine(engine.EngineConfig{QueryUsage: sumUsage(
		usageEvent{at: resetAt.Add(-time.Minute), amount: 35},
		usageEvent{at: resetAt, amount: 2},
	)})
	newParams := func(until time.Time) engine.RunParams {
		grants := []grant.Grant{
			{ID: "base", EffectiveAt: start, Amount: 30, Priority: 2},
			{ID: "bonus", EffectiveAt: resetAt, Amount: 10, Priority: 1},
		}

		return engine.RunParams{
			Meter:            meter.Meter{Aggregation: meter.MeterAggregationSum},
			Grants:           grants,
			StartingSnapshot: balance.NewStartingSnapshot(grants, start),
			ResetBehavior:    grant.ResetBehavior{PreserveOverage: true},
			Until:            until,
		}
	}

	fullRun := newParams(end)
	fullRun.Resets = timeutil.NewSimpleTimeline([]time.Time{resetAt})
	full, err := eng.Run(t.Context(), fullRun)
	require.NoError(t, err)
	require.Equal(t, balance.Map{"base": 0, "bonus": 3}, full.Snapshot.Balances)

	toReset := newParams(resetAt)
	toReset.Resets = timeutil.NewSimpleTimeline([]time.Time{resetAt})
	atReset, err := eng.Run(t.Context(), toReset)
	require.NoError(t, err)
	require.Equal(t, balance.Map{"base": 0, "bonus": 5}, atReset.Snapshot.Balances)
	require.Zero(t, atReset.Snapshot.Overage)

	// The snapshot already includes the reset and the grant. Only the two
	// units of new usage remain to be deducted from the five left in the grant.
	resume := newParams(end)
	resume.StartingSnapshot = atReset.Snapshot.Clone()
	resumed, err := eng.Run(t.Context(), resume)
	require.NoError(t, err)
	require.Equal(t, full.Snapshot, resumed.Snapshot)
}

func TestRunResumeFromRolloverBeforeGrantRecurrence(t *testing.T) {
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	resetAt := start.AddDate(0, 0, 1)
	end := resetAt.Add(time.Hour)
	eng := engine.NewEngine(engine.EngineConfig{QueryUsage: sumUsage(
		usageEvent{at: start, amount: 5},
		usageEvent{at: resetAt, amount: 2},
	)})
	newParams := func() engine.RunParams {
		grants := []grant.Grant{{
			ID: "daily", Amount: 30, EffectiveAt: start,
			Recurrence: &timeutil.Recurrence{Anchor: start, Interval: timeutil.RecurrencePeriodDaily},
		}}

		return engine.RunParams{
			Meter:            meter.Meter{Aggregation: meter.MeterAggregationSum},
			Grants:           grants,
			StartingSnapshot: balance.NewStartingSnapshot(grants, start),
			Until:            end,
		}
	}

	full := newParams()
	full.Resets = timeutil.NewSimpleTimeline([]time.Time{resetAt})
	result, err := eng.Run(t.Context(), full)
	require.NoError(t, err)
	require.Equal(t, 28.0, result.Snapshot.Balance())

	// At the same timestamp, the rollover opens with zero and the next
	// usage segment opens with the replenished 30. Both must resume correctly.
	rollover := slices.IndexFunc(result.History.Segments(), func(seg engine.GrantBurnDownHistorySegment) bool {
		return seg.TerminationReasons.Rollover
	})
	require.NotEqual(t, -1, rollover)
	resume := func(t *testing.T, opening balance.Snapshot) {
		t.Helper()
		params := newParams()
		params.StartingSnapshot = opening
		resumed, err := eng.Run(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, result.Snapshot, resumed.Snapshot)
	}

	t.Run("rollover opening still needs the recurrence", func(t *testing.T) {
		opening, err := result.History.GetSnapshotAtStartOfSegment(rollover)
		require.NoError(t, err)
		require.Equal(t, resetAt, opening.At)
		require.Zero(t, opening.Balance())
		require.Equal(t, lo.ToPtr(false), opening.GrantChangesAppliedAtSnapshotTime)
		resume(t, opening)

		// Old snapshots omit the marker and still apply opening changes.
		opening.GrantChangesAppliedAtSnapshotTime = nil
		resume(t, opening)
	})

	t.Run("usage opening includes the recurrence", func(t *testing.T) {
		opening, err := result.History.GetSnapshotAtStartOfSegment(rollover + 1)
		require.NoError(t, err)
		require.Equal(t, resetAt, opening.At)
		require.Equal(t, 30.0, opening.Balance())
		require.Equal(t, lo.ToPtr(true), opening.GrantChangesAppliedAtSnapshotTime)
		resume(t, opening)
	})
}

func TestRunBalanceAtGrantEffectiveAt(t *testing.T) {
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	effectiveAt := start.Add(time.Hour)

	balanceAtActivation := func(t *testing.T, events ...usageEvent) balance.Snapshot {
		t.Helper()

		grants := []grant.Grant{{ID: "bonus", EffectiveAt: effectiveAt, Amount: 50}}
		eng := engine.NewEngine(engine.EngineConfig{QueryUsage: sumUsage(events...)})
		result, err := eng.Run(t.Context(), engine.RunParams{
			Meter:            meter.Meter{Aggregation: meter.MeterAggregationSum},
			Grants:           grants,
			StartingSnapshot: balance.NewStartingSnapshot(grants, start),
			Until:            effectiveAt,
		})
		require.NoError(t, err)

		return result.Snapshot
	}

	t.Run("grant is available before usage stamped at the same instant", func(t *testing.T) {
		snapshot := balanceAtActivation(t, usageEvent{at: effectiveAt, amount: 2})

		require.Zero(t, snapshot.UsageSnapshot.Usage)
		require.Equal(t, balance.Map{"bonus": 50}, snapshot.Balances)
	})

	t.Run("grant immediately pays existing overage", func(t *testing.T) {
		snapshot := balanceAtActivation(t, usageEvent{at: effectiveAt.Add(-time.Minute), amount: 30})

		require.Equal(t, 30.0, snapshot.UsageSnapshot.Usage)
		require.Equal(t, balance.Map{"bonus": 20}, snapshot.Balances)
		require.Zero(t, snapshot.Overage)
	})
}

func TestRunBalanceAtGrantExpiry(t *testing.T) {
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	expiresAt := start.Add(time.Hour)
	eng := engine.NewEngine(engine.EngineConfig{QueryUsage: sumUsage(
		usageEvent{at: start, amount: 50},
	)})

	balanceAt := func(at time.Time) float64 {
		t.Helper()

		grants := []grant.Grant{{ID: "grant", Amount: 100, EffectiveAt: start, ExpiresAt: &expiresAt}}
		result, err := eng.Run(t.Context(), engine.RunParams{
			Meter:            meter.Meter{Aggregation: meter.MeterAggregationSum},
			Grants:           grants,
			StartingSnapshot: balance.NewStartingSnapshot(grants, start),
			Until:            at,
		})
		require.NoError(t, err)

		return result.Snapshot.Balance()
	}

	require.Equal(t, 50.0, balanceAt(expiresAt.Add(-time.Minute)))
	require.Zero(t, balanceAt(expiresAt))
}
