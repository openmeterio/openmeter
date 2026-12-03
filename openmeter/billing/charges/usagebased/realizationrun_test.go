package usagebased

import (
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	chargesmeta "github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func TestRealizationRuns_MapToBillingMeteredQuantity(t *testing.T) {
	periodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name        string
		runs        []StoredRealizationRun
		currentRun  StoredRealizationRun
		priorRunID  *RealizationRunID
		wantLine    float64
		wantPreLine float64
	}{
		{
			name: "first run has no pre-line period quantity",
			currentRun: newRealizationRunForBillingMeteredQuantityTest(
				"current",
				RealizationRunTypePartialInvoice,
				periodStart.Add(24*time.Hour),
				5,
			),
			wantLine:    5,
			wantPreLine: 0,
		},
		{
			name: "uses latest prior persisted cumulative quantity",
			runs: []StoredRealizationRun{
				newRealizationRunForBillingMeteredQuantityTest(
					"run-1",
					RealizationRunTypePartialInvoice,
					periodStart.Add(24*time.Hour),
					5,
				),
				newRealizationRunForBillingMeteredQuantityTest(
					"run-2",
					RealizationRunTypePartialInvoice,
					periodStart.Add(48*time.Hour),
					8,
				),
			},
			currentRun: newRealizationRunForBillingMeteredQuantityTest(
				"current",
				RealizationRunTypeFinalRealization,
				periodStart.Add(72*time.Hour),
				20,
			),
			priorRunID:  lo.ToPtr(RealizationRunID{Namespace: "namespace", ID: "run-2"}),
			wantLine:    12,
			wantPreLine: 8,
		},
		{
			name: "preserves a negative raw line period when cumulative quantity falls",
			runs: []StoredRealizationRun{
				newRealizationRunForBillingMeteredQuantityTest(
					"run-1",
					RealizationRunTypePartialInvoice,
					periodStart.Add(24*time.Hour),
					10,
				),
			},
			currentRun: newRealizationRunForBillingMeteredQuantityTest(
				"current",
				RealizationRunTypeFinalRealization,
				periodStart.Add(48*time.Hour),
				5,
			),
			priorRunID:  lo.ToPtr(RealizationRunID{Namespace: "namespace", ID: "run-1"}),
			wantLine:    -5,
			wantPreLine: 10,
		},
		{
			name: "retains signed cumulative snapshots across a negative first run",
			runs: []StoredRealizationRun{
				newRealizationRunForBillingMeteredQuantityTest(
					"run-1",
					RealizationRunTypePartialInvoice,
					periodStart.Add(24*time.Hour),
					-5,
				),
			},
			currentRun: newRealizationRunForBillingMeteredQuantityTest(
				"current",
				RealizationRunTypeFinalRealization,
				periodStart.Add(48*time.Hour),
				3,
			),
			priorRunID:  lo.ToPtr(RealizationRunID{Namespace: "namespace", ID: "run-1"}),
			wantLine:    8,
			wantPreLine: -5,
		},
		{
			name: "ignores deleted prior runs",
			runs: []StoredRealizationRun{
				func() StoredRealizationRun {
					run := newRealizationRunForBillingMeteredQuantityTest(
						"deleted-run",
						RealizationRunTypePartialInvoice,
						periodStart.Add(48*time.Hour),
						18,
					)
					run.DeletedAt = &periodStart

					return run
				}(),
				newRealizationRunForBillingMeteredQuantityTest(
					"run-1",
					RealizationRunTypePartialInvoice,
					periodStart.Add(24*time.Hour),
					5,
				),
			},
			currentRun: newRealizationRunForBillingMeteredQuantityTest(
				"current",
				RealizationRunTypeFinalRealization,
				periodStart.Add(72*time.Hour),
				20,
			),
			priorRunID:  lo.ToPtr(RealizationRunID{Namespace: "namespace", ID: "run-1"}),
			wantLine:    15,
			wantPreLine: 5,
		},
		{
			name: "ignores invalid unsupported credit note prior runs",
			runs: []StoredRealizationRun{
				newRealizationRunForBillingMeteredQuantityTest(
					"run-1",
					RealizationRunTypePartialInvoice,
					periodStart.Add(24*time.Hour),
					5,
				),
				newRealizationRunForBillingMeteredQuantityTest(
					"invalid-run",
					RealizationRunTypeInvalidDueToUnsupportedCreditNote,
					periodStart.Add(48*time.Hour),
					18,
				),
			},
			currentRun: newRealizationRunForBillingMeteredQuantityTest(
				"current",
				RealizationRunTypeFinalRealization,
				periodStart.Add(72*time.Hour),
				20,
			),
			priorRunID:  lo.ToPtr(RealizationRunID{Namespace: "namespace", ID: "run-1"}),
			wantLine:    15,
			wantPreLine: 5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.currentRun.PriorRunID = tt.priorRunID

			charge := newChargeWithStoredRunsTest(t, timeutil.ClosedPeriod{}, append(tt.runs, tt.currentRun)...)
			currentRun, err := charge.Realizations.GetByID(tt.currentRun.ID.ID)
			require.NoError(t, err)

			billingMeteredQuantity, err := charge.MapToBillingMeteredQuantity(currentRun)
			require.NoError(t, err)
			require.Equal(t, tt.wantLine, billingMeteredQuantity.LinePeriod.InexactFloat64())
			require.Equal(t, tt.wantPreLine, billingMeteredQuantity.PreLinePeriod.InexactFloat64())
		})
	}
}

func TestRealizationRuns_MapToBillingMeteredQuantityPreservesRatedUsageDecrease(t *testing.T) {
	// Given a prior run with eight units and a current cumulative snapshot of five.
	periodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	priorRun := newRealizationRunForBillingMeteredQuantityTest(
		"prior", RealizationRunTypePartialInvoice, periodStart.Add(24*time.Hour), 8,
	)
	currentRun := newRealizationRunForBillingMeteredQuantityTest(
		"current", RealizationRunTypeFinalRealization, periodStart.Add(48*time.Hour), 5,
	)
	currentRun.PriorRunID = lo.ToPtr(priorRun.ID)

	// When the persisted snapshots are mapped to invoice quantities.
	charge := newChargeWithStoredRunsTest(t, timeutil.ClosedPeriod{}, priorRun, currentRun)
	quantity, err := charge.MapToBillingMeteredQuantity(charge.Realizations[1])
	require.NoError(t, err)

	// Then the billable interval reflects the same signed decrease as delta rating.
	require.Equal(t, -3.0, quantity.LinePeriod.InexactFloat64())
	require.Equal(t, 8.0, quantity.PreLinePeriod.InexactFloat64())
	require.Equal(t, -3.0, quantity.BillableUsage.Quantity.InexactFloat64())
	require.Equal(t, 8.0, quantity.BillableUsage.PreLinePeriodQuantity.InexactFloat64())
}

func TestRealizationRuns_MapToBillingMeteredQuantityUsesPriorRunLineage(t *testing.T) {
	periodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	runs := []StoredRealizationRun{
		newRealizationRunForBillingMeteredQuantityTest(
			"referenced-run",
			RealizationRunTypePartialInvoice,
			periodStart.Add(24*time.Hour),
			5,
		),
		newRealizationRunForBillingMeteredQuantityTest(
			"later-unreferenced-run",
			RealizationRunTypePartialInvoice,
			periodStart.Add(48*time.Hour),
			8,
		),
	}
	currentRun := newRealizationRunForBillingMeteredQuantityTest(
		"current",
		RealizationRunTypeFinalRealization,
		periodStart.Add(72*time.Hour),
		20,
	)
	currentRun.PriorRunID = lo.ToPtr(runs[0].ID)

	charge := newChargeWithStoredRunsTest(t, timeutil.ClosedPeriod{}, append(runs, currentRun)...)
	billingMeteredQuantity, err := charge.MapToBillingMeteredQuantity(charge.Realizations[2])
	require.NoError(t, err)
	require.Equal(t, 15.0, billingMeteredQuantity.LinePeriod.InexactFloat64())
	require.Equal(t, 5.0, billingMeteredQuantity.PreLinePeriod.InexactFloat64())
}

func TestRealizationRuns_MapToBillingMeteredQuantityUsesZeroForFirstRun(t *testing.T) {
	periodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	runs := []StoredRealizationRun{
		newRealizationRunForBillingMeteredQuantityTest(
			"unrelated-run",
			RealizationRunTypePartialInvoice,
			periodStart.Add(24*time.Hour),
			5,
		),
	}
	currentRun := newRealizationRunForBillingMeteredQuantityTest(
		"current",
		RealizationRunTypeFinalRealization,
		periodStart.Add(48*time.Hour),
		20,
	)
	charge := newChargeWithStoredRunsTest(t, timeutil.ClosedPeriod{}, append(runs, currentRun)...)
	billingMeteredQuantity, err := charge.MapToBillingMeteredQuantity(charge.Realizations[1])
	require.NoError(t, err)
	require.Equal(t, 20.0, billingMeteredQuantity.LinePeriod.InexactFloat64())
	require.Equal(t, 0.0, billingMeteredQuantity.PreLinePeriod.InexactFloat64())
}

func TestRealizationRuns_MapToBillingMeteredQuantityRejectsMissingPriorRun(t *testing.T) {
	periodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	currentRun := newRealizationRunForBillingMeteredQuantityTest(
		"current",
		RealizationRunTypeFinalRealization,
		periodStart.Add(48*time.Hour),
		20,
	)
	currentRun.PriorRunID = lo.ToPtr(RealizationRunID{Namespace: "namespace", ID: "missing-run"})

	charge := newChargeWithStoredRunsTest(t, timeutil.ClosedPeriod{}, currentRun)
	_, err := charge.MapToBillingMeteredQuantity(charge.Realizations[0])
	require.ErrorContains(t, err, "resolve prior realization run missing-run")
}

func TestRealizationRunType_IsVoidedBillingHistory(t *testing.T) {
	require.False(t, RealizationRunTypeFinalRealization.IsVoidedBillingHistory())
	require.False(t, RealizationRunTypePartialInvoice.IsVoidedBillingHistory())
	require.True(t, RealizationRunTypeInvalidDueToUnsupportedCreditNote.IsVoidedBillingHistory())
}

func TestRealizationRun_InvalidUnsupportedCreditNoteKeepsInitialType(t *testing.T) {
	run := newRealizationRunForBillingMeteredQuantityTest(
		"invalid-run",
		RealizationRunTypeFinalRealization,
		time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
		10,
	)
	run.Type = RealizationRunTypeInvalidDueToUnsupportedCreditNote

	records, err := run.Records(productcatalog.CreditThenInvoiceSettlementMode)
	require.NoError(t, err)

	require.NoError(t, run.Validate())
	require.NoError(t, records.Run.Validate())
	require.Equal(t, RealizationRunTypeFinalRealization, run.InitialType)
	require.True(t, records.Run.IsVoidedBillingHistory())
}

func TestRealizationRuns_SumSkipsVoidedBillingHistory(t *testing.T) {
	periodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	deletedAt := periodStart.Add(time.Hour)

	deletedRun := newRealizationRunForBillingMeteredQuantityTest(
		"deleted-run",
		RealizationRunTypePartialInvoice,
		periodStart.Add(24*time.Hour),
		100,
	)
	deletedRun.DeletedAt = &deletedAt

	invalidRun := newRealizationRunForBillingMeteredQuantityTest(
		"invalid-run",
		RealizationRunTypeInvalidDueToUnsupportedCreditNote,
		periodStart.Add(48*time.Hour),
		100,
	)

	effectiveRun := newRealizationRunForBillingMeteredQuantityTest(
		"effective-run",
		RealizationRunTypeFinalRealization,
		periodStart.Add(72*time.Hour),
		7,
	)

	runs := newChargeWithStoredRunsTest(t, timeutil.ClosedPeriod{}, deletedRun, invalidRun, effectiveRun).Realizations
	require.Equal(t, float64(7), runs.Sum().Total.InexactFloat64())
}

func TestRealizationRuns_Latest(t *testing.T) {
	periodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("empty", func(t *testing.T) {
		_, ok := RealizationRuns{}.Latest()

		require.False(t, ok)
	})

	t.Run("latest service period end", func(t *testing.T) {
		run, ok := newChargeWithStoredRunsTest(t, timeutil.ClosedPeriod{},
			newRealizationRunForBillingMeteredQuantityTest(
				"run-1",
				RealizationRunTypePartialInvoice,
				periodStart.Add(24*time.Hour),
				1,
			),
			newRealizationRunForBillingMeteredQuantityTest(
				"run-2",
				RealizationRunTypePartialInvoice,
				periodStart.Add(48*time.Hour),
				1,
			),
		).Realizations.Latest()

		require.True(t, ok)
		require.Equal(t, "run-2", run.GetBase().ID.ID)
	})

	t.Run("latest created at wins same service period end", func(t *testing.T) {
		periodEnd := periodStart.Add(24 * time.Hour)
		older := newRealizationRunForBillingMeteredQuantityTest(
			"older",
			RealizationRunTypePartialInvoice,
			periodEnd,
			1,
		)
		newer := newRealizationRunForBillingMeteredQuantityTest(
			"newer",
			RealizationRunTypePartialInvoice,
			periodEnd,
			1,
		)
		newer.CreatedAt = older.CreatedAt.Add(time.Hour)

		run, ok := newChargeWithStoredRunsTest(t, timeutil.ClosedPeriod{}, newer, older).Realizations.Latest()

		require.True(t, ok)
		require.Equal(t, "newer", run.GetBase().ID.ID)
	})
}

func TestRealizationRuns_GetByLineID(t *testing.T) {
	lineID := "line-1"
	otherLineID := "line-2"

	runs := newChargeWithStoredRunsTest(t, timeutil.ClosedPeriod{},
		StoredRealizationRun{
			RealizationRunRow: RealizationRunRow{
				ID:     RealizationRunID{Namespace: "namespace", ID: "run-1"},
				LineID: &otherLineID,
			},
		},
		StoredRealizationRun{
			RealizationRunRow: RealizationRunRow{
				ID:     RealizationRunID{Namespace: "namespace", ID: "run-2"},
				LineID: &lineID,
			},
		},
	).Realizations

	run, err := runs.GetByLineID(lineID)
	require.NoError(t, err)
	require.Equal(t, "run-2", run.GetBase().ID.ID)

	_, err = runs.GetByLineID("missing-line")
	require.ErrorContains(t, err, "realization run not found")
}

func TestCharge_BisectRealizationRunsByTimestamp(t *testing.T) {
	periodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	servicePeriod := timeutil.ClosedPeriod{
		From: periodStart,
		To:   periodStart.Add(96 * time.Hour),
	}
	at := periodStart.Add(36 * time.Hour)

	deletedAt := periodStart.Add(time.Hour)
	runs := []StoredRealizationRun{
		func() StoredRealizationRun {
			run := newRealizationRunForBillingMeteredQuantityTest(
				"deleted-run",
				RealizationRunTypePartialInvoice,
				periodStart.Add(96*time.Hour),
				1,
			)
			run.DeletedAt = &deletedAt

			return run
		}(),
		newRealizationRunForBillingMeteredQuantityTest(
			"after-run",
			RealizationRunTypePartialInvoice,
			periodStart.Add(72*time.Hour),
			1,
		),
		newRealizationRunForBillingMeteredQuantityTest(
			"before-run",
			RealizationRunTypePartialInvoice,
			periodStart.Add(24*time.Hour),
			1,
		),
		newRealizationRunForBillingMeteredQuantityTest(
			"containing-run",
			RealizationRunTypePartialInvoice,
			periodStart.Add(48*time.Hour),
			1,
		),
	}
	charge := newChargeWithStoredRunsTest(t, servicePeriod, runs...)

	before, containingOrAfter, err := charge.BisectRealizationRunsByTimestamp(at)
	require.NoError(t, err)

	require.Equal(t, []string{"before-run"}, lo.Map(before, func(run RealizationRun, _ int) string {
		return run.GetBase().ID.ID
	}))
	require.Equal(t, []string{"containing-run", "after-run"}, lo.Map(containingOrAfter, func(run RealizationRun, _ int) string {
		return run.GetBase().ID.ID
	}))

	before, containingOrAfter, err = charge.BisectRealizationRunsByTimestamp(periodStart.Add(48 * time.Hour))
	require.NoError(t, err)

	require.Equal(t, []string{"before-run", "containing-run"}, lo.Map(before, func(run RealizationRun, _ int) string {
		return run.GetBase().ID.ID
	}))
	require.Equal(t, []string{"after-run"}, lo.Map(containingOrAfter, func(run RealizationRun, _ int) string {
		return run.GetBase().ID.ID
	}))
}

func TestCharge_ServicePeriodForUsesPriorRunLineage(t *testing.T) {
	periodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	intentPeriod := timeutil.ClosedPeriod{
		From: periodStart,
		To:   periodStart.Add(96 * time.Hour),
	}
	priorRun := newRealizationRunForBillingMeteredQuantityTest(
		"prior-run",
		RealizationRunTypePartialInvoice,
		periodStart.Add(24*time.Hour),
		5,
	)
	currentRun := newRealizationRunForBillingMeteredQuantityTest(
		"current-run",
		RealizationRunTypeFinalRealization,
		periodStart.Add(72*time.Hour),
		20,
	)
	currentRun.PriorRunID = lo.ToPtr(priorRun.ID)
	charge := newChargeWithStoredRunsTest(t, intentPeriod, priorRun, currentRun)

	period, err := charge.ServicePeriodFor(charge.Realizations[1])
	require.NoError(t, err)
	require.Equal(t, priorRun.ServicePeriodTo, period.From)
	require.Equal(t, currentRun.ServicePeriodTo, period.To)
}

func TestCharge_ServicePeriodForFirstRunUsesIntentStart(t *testing.T) {
	periodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	intentPeriod := timeutil.ClosedPeriod{
		From: periodStart,
		To:   periodStart.Add(48 * time.Hour),
	}
	currentRun := newRealizationRunForBillingMeteredQuantityTest(
		"current-run",
		RealizationRunTypeFinalRealization,
		periodStart.Add(24*time.Hour),
		20,
	)
	charge := newChargeWithStoredRunsTest(t, intentPeriod, currentRun)

	period, err := charge.ServicePeriodFor(charge.Realizations[0])
	require.NoError(t, err)
	require.Equal(t, intentPeriod.From, period.From)
	require.Equal(t, currentRun.ServicePeriodTo, period.To)
}

func newChargeWithStoredRunsTest(t testing.TB, servicePeriod timeutil.ClosedPeriod, storedRuns ...StoredRealizationRun) Charge {
	t.Helper()

	charge := Charge{
		ChargeBase: ChargeBase{
			Intent: Intent{
				IntentMutableFields: IntentMutableFields{
					IntentMutableFields: chargesmeta.IntentMutableFields{
						ServicePeriod: servicePeriod,
					},
				},
				SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
			}.AsOverridableIntent(),
		},
	}

	for _, storedRun := range storedRuns {
		records, err := storedRun.Records(charge.Intent.GetSettlementMode())
		require.NoError(t, err)

		charge.Realizations = append(charge.Realizations, records.Run)
		charge.RevenueRecognitions = append(charge.RevenueRecognitions, records.RecognizedRevenue)
	}

	return charge
}

func TestRealizationRuns_PriorRunIDForNextRunUsesCreatedOrderAndSkipsVoidedHistory(t *testing.T) {
	periodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	deletedAt := periodStart.Add(time.Hour)

	validRun := newRealizationRunForBillingMeteredQuantityTest(
		"valid-run",
		RealizationRunTypePartialInvoice,
		periodStart.Add(24*time.Hour),
		5,
	)
	newerValidRun := newRealizationRunForBillingMeteredQuantityTest(
		"newer-valid-run",
		RealizationRunTypePartialInvoice,
		periodStart.Add(12*time.Hour),
		3,
	)
	newerValidRun.CreatedAt = periodStart.Add(96 * time.Hour)
	invalidRun := newRealizationRunForBillingMeteredQuantityTest(
		"invalid-run",
		RealizationRunTypeInvalidDueToUnsupportedCreditNote,
		periodStart.Add(48*time.Hour),
		8,
	)
	deletedRun := newRealizationRunForBillingMeteredQuantityTest(
		"deleted-run",
		RealizationRunTypePartialInvoice,
		periodStart.Add(72*time.Hour),
		10,
	)
	deletedRun.DeletedAt = &deletedAt

	priorRunID := newChargeWithStoredRunsTest(t, timeutil.ClosedPeriod{}, validRun, newerValidRun, invalidRun, deletedRun).Realizations.PriorRunIDForNextRun()
	require.Equal(t, &newerValidRun.ID, (*RealizationRunID)(priorRunID))
	require.Nil(t, (RealizationRuns{}).PriorRunIDForNextRun())
}

func TestRealizationRuns_PriorRunIDForNextRunUsesIDToBreakCreatedAtTie(t *testing.T) {
	createdAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	firstRun := newRealizationRunForBillingMeteredQuantityTest(
		"01-first-run",
		RealizationRunTypePartialInvoice,
		createdAt.Add(24*time.Hour),
		5,
	)
	firstRun.CreatedAt = createdAt
	secondRun := newRealizationRunForBillingMeteredQuantityTest(
		"02-second-run",
		RealizationRunTypePartialInvoice,
		createdAt.Add(48*time.Hour),
		10,
	)
	secondRun.CreatedAt = createdAt

	priorRunID := newChargeWithStoredRunsTest(t, timeutil.ClosedPeriod{}, secondRun, firstRun).Realizations.PriorRunIDForNextRun()
	require.Equal(t, &secondRun.ID, (*RealizationRunID)(priorRunID))
}

func newRealizationRunForBillingMeteredQuantityTest(id string, typ RealizationRunType, servicePeriodTo time.Time, meteredQuantity int64) StoredRealizationRun {
	return StoredRealizationRun{
		RealizationRunRow: RealizationRunRow{
			ID: RealizationRunID{
				Namespace: "namespace",
				ID:        id,
			},
			ManagedModel: models.ManagedModel{
				CreatedAt: servicePeriodTo.Add(-time.Hour),
				UpdatedAt: servicePeriodTo.Add(-time.Hour),
			},
			FeatureID:       "feature-1",
			Type:            typ,
			InitialType:     typ,
			StoredAtLT:      servicePeriodTo,
			ServicePeriodTo: servicePeriodTo,
			MeteredQuantity: alpacadecimal.NewFromInt(meteredQuantity),
			Totals: totals.DeltaTotals{
				Amount: alpacadecimal.NewFromInt(meteredQuantity),
				Total:  alpacadecimal.NewFromInt(meteredQuantity),
			},
		},
	}
}
