package usagebasedtestutils

import (
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
)

// StoredRun joins a communicated usage with its recognized revenue into the
// stored form of the run, so tests can assert on a run as a whole.
//
// It also checks the invariants every communicated usage must hold: it includes
// at least one recognized revenue record, those records point back at it, and
// its total equals the sum of their totals.
func StoredRun(t testing.TB, charge usagebased.Charge, run usagebased.RealizationRun) usagebased.StoredRealizationRun {
	t.Helper()

	runBase := run.GetBase()

	revenues, err := charge.RecognizedRevenuesFor(run)
	require.NoError(t, err, "realization run %s must include recognized revenue", runBase.ID.ID)

	for _, revenue := range revenues {
		revenueBase := revenue.GetBase()

		require.Equal(t, run.SettlementMode(), revenue.SettlementMode(), "recognized revenue %s settlement mode", revenueBase.ID.ID)
		require.NotNil(t, revenueBase.CommunicatedUsageID, "recognized revenue %s must reference its communicated usage", revenueBase.ID.ID)
		require.Equal(t, runBase.ID, *revenueBase.CommunicatedUsageID, "recognized revenue %s communicated usage", revenueBase.ID.ID)
	}

	revenueTotal := totals.Sum(lo.Map(revenues, func(revenue usagebased.RecognizedRevenue, _ int) totals.Totals {
		return revenue.GetBase().Totals.Totals
	})...)
	require.True(t, runBase.Totals.Total.Equal(revenueTotal.Total),
		"realization run %s total %s must equal its recognized revenue total %s", runBase.ID.ID, runBase.Totals.Total, revenueTotal.Total)

	stored, err := usagebased.NewStoredRealizationRun(run, revenues)
	require.NoError(t, err)

	return stored
}

// StoredRuns joins every run of the charge, in charge.Realizations order.
func StoredRuns(t testing.TB, charge usagebased.Charge) []usagebased.StoredRealizationRun {
	t.Helper()

	if len(charge.Realizations) == 0 {
		return nil
	}

	return lo.Map(charge.Realizations, func(run usagebased.RealizationRun, _ int) usagebased.StoredRealizationRun {
		return StoredRun(t, charge, run)
	})
}

// CurrentStoredRun joins the charge's current run.
func CurrentStoredRun(t testing.TB, charge usagebased.Charge) usagebased.StoredRealizationRun {
	t.Helper()

	run, err := charge.GetCurrentRealizationRun()
	require.NoError(t, err)

	return StoredRun(t, charge, run)
}

// SetStoredRuns replaces the charge's runs with the records of the given stored
// runs, split by the charge's settlement mode.
func SetStoredRuns(t testing.TB, charge *usagebased.Charge, storedRuns ...usagebased.StoredRealizationRun) {
	t.Helper()

	charge.Realizations = nil
	charge.RevenueRecognitions = nil

	for _, storedRun := range storedRuns {
		records, err := storedRun.Records(charge.Intent.GetSettlementMode())
		require.NoError(t, err)

		charge.Realizations = append(charge.Realizations, records.Run)
		charge.RevenueRecognitions = append(charge.RevenueRecognitions, records.RecognizedRevenue)
	}
}
