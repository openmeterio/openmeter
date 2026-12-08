package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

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

	result, err := eng.Run(t.Context(), engine.RunParams{
		Meter:            meter.Meter{Aggregation: meter.MeterAggregationSum},
		Grants:           grants,
		StartingSnapshot: balance.NewStartingSnapshot(grants, start),
		Until:            tomorrow.Add(time.Hour),
	})
	require.NoError(t, err)

	// The bonus and both replenishments cover 5 outstanding + 47 new units.
	// Burn order spends 10 from the bonus, 30 from the primary and 12 from the backup.
	require.Equal(t, balance.Map{"bonus": 0, "daily-primary": 0, "daily-backup": 8}, result.Snapshot.Balances)
	require.Zero(t, result.Snapshot.Overage)
	require.Equal(t, &balance.UsageSnapshot{Usage: 102, TotalGrantUsage: 102}, result.Snapshot.UsageSnapshot)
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

	grants := []grant.Grant{{
		ID: "daily", Amount: 30, EffectiveAt: start,
		Recurrence: &timeutil.Recurrence{Anchor: start, Interval: timeutil.RecurrencePeriodDaily},
	}}
	eng := engine.NewEngine(engine.EngineConfig{QueryUsage: sumUsage(
		usageEvent{at: recursAt.Add(-time.Minute), amount: 31},
		usageEvent{at: recursAt, amount: 2},
	)})
	input := engine.RunParams{
		Meter:            meter.Meter{Aggregation: meter.MeterAggregationSum},
		Grants:           grants,
		StartingSnapshot: balance.NewStartingSnapshot(grants, start),
		Until:            end,
	}

	// The replenished 30 covers one unit of old overage and two units of new usage.
	full, err := eng.Run(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, 27.0, full.Snapshot.Balances["daily"])

	input.Until = recursAt
	atRecurrence, err := eng.Run(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, 29.0, atRecurrence.Snapshot.Balances["daily"])
	require.Zero(t, atRecurrence.Snapshot.Overage)

	// The returned snapshot already paid the overage. Resuming at its timestamp
	// must leave exactly the same balance as replaying straight through.
	input.StartingSnapshot = atRecurrence.Snapshot
	input.Until = end
	resumed, err := eng.Run(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, full.Snapshot, resumed.Snapshot)
}
