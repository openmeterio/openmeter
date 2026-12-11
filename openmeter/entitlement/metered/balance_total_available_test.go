package meteredentitlement_test

import (
	"context"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/credit"
	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	"github.com/openmeterio/openmeter/openmeter/ent/db"
	db_balancesnapshot "github.com/openmeterio/openmeter/openmeter/ent/db/balancesnapshot"
	"github.com/openmeterio/openmeter/openmeter/entitlement"
	meteredentitlement "github.com/openmeterio/openmeter/openmeter/entitlement/metered"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/pkg/convert"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func TestGetEntitlementBalanceTotalAvailableGrantAmountAfterSnapshot(t *testing.T) {
	connector, deps := setupConnector(t)
	defer deps.Teardown()

	ctx := t.Context()
	periodStart := getAnchor(t)
	snapshotAt := periodStart.Add(time.Hour)
	queryAt := snapshotAt.Add(time.Hour)

	feat, err := deps.featureRepo.CreateFeature(ctx, feature.CreateFeatureInputs{
		Namespace:           namespace,
		Name:                "feature1",
		Key:                 "feature-1",
		MeterID:             &deps.meterID,
		MeterGroupByFilters: map[string]filter.FilterString{},
	})
	require.NoError(t, err)

	randName := testutils.NameGenerator.Generate()
	cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

	usagePeriod := entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
		Anchor:   periodStart,
		Interval: timeutil.RecurrencePeriodYear,
	})
	currentUsagePeriod, err := usagePeriod.GetValue().GetPeriodAt(queryAt)
	require.NoError(t, err)

	ent, err := deps.entitlementRepo.CreateEntitlement(ctx, entitlement.CreateEntitlementRepoInputs{
		Namespace:          namespace,
		FeatureID:          feat.ID,
		FeatureKey:         feat.Key,
		UsageAttribution:   cust.GetUsageAttribution(),
		MeasureUsageFrom:   &periodStart,
		EntitlementType:    entitlement.EntitlementTypeMetered,
		IssueAfterReset:    convert.ToPointer(0.0),
		IsSoftLimit:        convert.ToPointer(false),
		UsagePeriod:        &usagePeriod,
		CurrentUsagePeriod: &currentUsagePeriod,
	})
	require.NoError(t, err)

	g, err := deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
		OwnerID:     ent.ID,
		Namespace:   namespace,
		Amount:      1000,
		Priority:    1,
		EffectiveAt: periodStart,
		ExpiresAt:   lo.ToPtr(periodStart.AddDate(1, 0, 0)),
	})
	require.NoError(t, err)

	// Given 200 units of usage before the mid-period snapshot.
	deps.streamingConnector.AddSimpleEvent(meterSlug, 200, periodStart.Add(time.Minute))

	owner := models.NamespacedID{Namespace: namespace, ID: ent.ID}
	var entitlementReads, grantReads balanceQueryCounter
	deps.dbClient.Entitlement.Intercept(&entitlementReads)
	deps.dbClient.Grant.Intercept(&grantReads)

	readBalance := func(at time.Time) *meteredentitlement.EntitlementBalance {
		t.Helper()
		entitlementReadsBefore, grantReadsBefore := entitlementReads.count, grantReads.count
		result, err := connector.GetEntitlementBalance(ctx, owner, at)
		require.NoError(t, err)
		require.Equal(t, 1, entitlementReads.count-entitlementReadsBefore, "fetch the entitlement definition once")
		require.Equal(t, 1, grantReads.count-grantReadsBefore, "fetch the grants for the chosen opening once")

		return result
	}

	// Calculate the same balance before and after saving the snapshot.
	afterOpening := snapshotAt.Add(time.Minute)
	cold := readBalance(afterOpening)
	require.Equal(t, 200.0, cold.UsageInPeriod)
	require.Equal(t, 800.0, cold.Balance)

	require.NoError(t, deps.balanceSnapshotService.Save(ctx, owner, []balance.Snapshot{{
		At:       snapshotAt,
		Balances: balance.Map{g.ID: 800},
		Usage: balance.SnapshottedUsage{
			Since: periodStart,
			Usage: 200,
		},
		UsageSnapshot: &balance.UsageSnapshot{
			Usage:           200,
			TotalGrantUsage: 200,
		},
	}}))
	require.Equal(t, cold, readBalance(afterOpening))

	// Usage arriving after the snapshot must reduce its remaining grant balance.
	deps.streamingConnector.AddSimpleEvent(meterSlug, 100, afterOpening)
	queriesBefore := len(deps.streamingConnector.MeterQueries())
	resumed := readBalance(queryAt.Add(-time.Second))
	require.Equal(t, 300.0, resumed.UsageInPeriod)
	require.Equal(t, 700.0, resumed.Balance)
	require.Equal(t, map[string]float64{g.ID: 700}, resumed.GrantBalances)
	require.Zero(t, resumed.Overage)
	require.Equal(t, 1000.0, resumed.TotalAvailableGrantAmount)
	require.True(t, resumed.StartOfPeriod.Equal(periodStart))

	// The resumed read starts at the snapshot and rounds its end up to the minute.
	queries := deps.streamingConnector.MeterQueries()[queriesBefore:]
	require.NotEmpty(t, queries)
	require.True(t, queries[0].From.Equal(snapshotAt))
	require.True(t, queries[len(queries)-1].To.Equal(queryAt))

	t.Run("reset commits after the entitlement is read", func(t *testing.T) {
		// Given a reset that commits its new schedule and opening immediately
		// after the reader has loaded the old schedule from PostgreSQL.
		resetAt := queryAt.Add(-time.Minute)
		resetStarted := false
		deps.dbClient.Entitlement.Intercept(db.InterceptFunc(func(next db.Querier) db.Querier {
			return db.QuerierFunc(func(readCtx context.Context, q db.Query) (db.Value, error) {
				value, err := next.Query(readCtx, q)
				if err != nil || resetStarted {
					return value, err
				}

				resetStarted = true
				_, err = deps.creditConnector.ResetUsageForOwner(t.Context(), owner, credit.ResetUsageForOwnerParams{At: resetAt})

				return value, err
			})
		}))

		// When the in-flight calculation finishes, its opening and period still
		// describe the pre-reset balance (700 remaining, 300 used).
		inFlight, err := connector.GetEntitlementBalance(ctx, owner, queryAt)
		require.NoError(t, err)
		require.True(t, resetStarted)
		require.Equal(t, resumed, inFlight)

		// Then a subsequent read observes both the committed reset and the new opening.
		afterReset, err := connector.GetEntitlementBalance(ctx, owner, queryAt)
		require.NoError(t, err)
		require.True(t, afterReset.StartOfPeriod.Equal(resetAt))
		require.Zero(t, afterReset.UsageInPeriod)
	})
}

type balanceQueryCounter struct {
	count int
}

func (c *balanceQueryCounter) Intercept(next db.Querier) db.Querier {
	return db.QuerierFunc(func(ctx context.Context, query db.Query) (db.Value, error) {
		c.count++
		return next.Query(ctx, query)
	})
}

func TestBalanceSnapshotPersistenceRequiresUsageSnapshot(t *testing.T) {
	_, deps := setupConnector(t)
	defer deps.Teardown()

	err := deps.balanceSnapshotService.Save(t.Context(), models.NamespacedID{
		Namespace: namespace,
		ID:        "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	}, []balance.Snapshot{{
		At:       getAnchor(t),
		Balances: balance.Map{"grant-1": 800},
	}})
	require.ErrorContains(t, err, "cannot save incomplete balance snapshot")
}

func TestBalanceSnapshotSelectionDuringUsageSnapshotMigration(t *testing.T) {
	_, deps := setupConnector(t)
	defer deps.Teardown()

	ctx := t.Context()
	periodStart := getAnchor(t)
	completeSnapshotAt := periodStart.Add(time.Hour)
	legacySnapshotAt := completeSnapshotAt.Add(time.Hour)
	owner := createBalanceSnapshotOwner(t, deps, periodStart)
	completeSnapshot := balance.Snapshot{
		At:       completeSnapshotAt,
		Balances: balance.Map{"grant-1": 800},
		Usage: balance.SnapshottedUsage{
			Since: periodStart,
			Usage: 200,
		},
		UsageSnapshot: &balance.UsageSnapshot{
			Usage:           200,
			TotalGrantUsage: 200,
		},
	}

	err := deps.balanceSnapshotService.Save(ctx, owner, []balance.Snapshot{completeSnapshot})
	require.NoError(t, err)

	_, err = deps.dbClient.BalanceSnapshot.Create().
		SetNamespace(owner.Namespace).
		SetOwnerID(owner.ID).
		SetAt(legacySnapshotAt).
		SetBalance(700).
		SetGrantBalances(balance.Map{"grant-1": 700}).
		SetOverage(0).
		SetUsage(&balance.SnapshottedUsage{
			Since: periodStart,
			Usage: 300,
		}).
		Save(ctx)
	require.NoError(t, err)

	selectedSnapshot, err := deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, legacySnapshotAt)
	require.NoError(t, err)
	require.Equal(t, completeSnapshot, selectedSnapshot)

	_, err = deps.dbClient.BalanceSnapshot.Delete().
		Where(
			db_balancesnapshot.Namespace(owner.Namespace),
			db_balancesnapshot.OwnerID(owner.ID),
			db_balancesnapshot.UsageSnapshotNotNil(),
		).
		Exec(ctx)
	require.NoError(t, err)

	_, err = deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, legacySnapshotAt)
	var noSavedSnapshot *balance.NoSavedBalanceForOwnerError
	require.ErrorAs(t, err, &noSavedSnapshot)
}

func TestBalanceSnapshotVersionsAreIndependent(t *testing.T) {
	_, deps := setupConnector(t)
	defer deps.Teardown()

	ctx := t.Context()
	periodStart := getAnchor(t)
	snapshotAt := periodStart.Add(time.Hour)
	queryAt := snapshotAt.Add(time.Hour)
	owner := createBalanceSnapshotOwner(t, deps, periodStart)
	snapshotA := balance.Snapshot{
		At:       snapshotAt,
		Balances: balance.Map{"grant-1": 800},
		Usage: balance.SnapshottedUsage{
			Since: periodStart,
			Usage: 200,
		},
		UsageSnapshot: &balance.UsageSnapshot{
			Usage:           200,
			TotalGrantUsage: 200,
		},
	}
	snapshotB := balance.Snapshot{
		At:       snapshotAt.Add(10 * time.Minute),
		Balances: balance.Map{"grant-1": 700},
		Usage: balance.SnapshottedUsage{
			Since: periodStart,
			Usage: 300,
		},
		UsageSnapshot: &balance.UsageSnapshot{
			Usage:           300,
			TotalGrantUsage: 300,
		},
	}
	snapshotC := balance.Snapshot{
		At:       snapshotAt.Add(20 * time.Minute),
		Balances: balance.Map{"grant-1": 600},
		Usage: balance.SnapshottedUsage{
			Since: periodStart,
			Usage: 400,
		},
		UsageSnapshot: &balance.UsageSnapshot{
			Usage:           400,
			TotalGrantUsage: 400,
		},
	}

	err := deps.balanceSnapshotService.Save(ctx, owner, []balance.Snapshot{snapshotA, snapshotB, snapshotC})
	require.NoError(t, err)

	_, err = deps.dbClient.BalanceSnapshot.Delete().
		Where(
			db_balancesnapshot.Namespace(owner.Namespace),
			db_balancesnapshot.OwnerID(owner.ID),
			db_balancesnapshot.AtEQ(snapshotB.At),
		).
		Exec(ctx)
	require.NoError(t, err)

	selectedSnapshot, err := deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryAt)
	require.NoError(t, err)
	require.Equal(t, snapshotC, selectedSnapshot)

	_, err = deps.dbClient.BalanceSnapshot.Delete().
		Where(
			db_balancesnapshot.Namespace(owner.Namespace),
			db_balancesnapshot.OwnerID(owner.ID),
			db_balancesnapshot.AtEQ(snapshotA.At),
		).
		Exec(ctx)
	require.NoError(t, err)

	selectedSnapshot, err = deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryAt)
	require.NoError(t, err)
	require.Equal(t, snapshotC, selectedSnapshot)

	err = deps.balanceSnapshotService.Save(ctx, owner, []balance.Snapshot{snapshotB})
	require.NoError(t, err)

	selectedSnapshot, err = deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryAt)
	require.NoError(t, err)
	require.Equal(t, snapshotC, selectedSnapshot)
}

func createBalanceSnapshotOwner(t *testing.T, deps *dependencies, at time.Time) models.NamespacedID {
	ctx := t.Context()
	featureName := testutils.NameGenerator.Generate()
	feat, err := deps.featureRepo.CreateFeature(ctx, feature.CreateFeatureInputs{
		Namespace:           namespace,
		Name:                featureName.Name,
		Key:                 featureName.Key,
		MeterID:             &deps.meterID,
		MeterGroupByFilters: map[string]filter.FilterString{},
	})
	require.NoError(t, err)

	customerName := testutils.NameGenerator.Generate()
	cust := createCustomerAndSubject(
		t,
		deps.subjectService,
		deps.customerService,
		namespace,
		customerName.Key,
		customerName.Name,
	)
	usagePeriod := entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
		Anchor:   at,
		Interval: timeutil.RecurrencePeriodYear,
	})
	currentUsagePeriod, err := usagePeriod.GetValue().GetPeriodAt(at)
	require.NoError(t, err)

	ent, err := deps.entitlementRepo.CreateEntitlement(ctx, entitlement.CreateEntitlementRepoInputs{
		Namespace:          namespace,
		FeatureID:          feat.ID,
		FeatureKey:         feat.Key,
		UsageAttribution:   cust.GetUsageAttribution(),
		MeasureUsageFrom:   &at,
		EntitlementType:    entitlement.EntitlementTypeMetered,
		IssueAfterReset:    convert.ToPointer(0.0),
		IsSoftLimit:        convert.ToPointer(false),
		UsagePeriod:        &usagePeriod,
		CurrentUsagePeriod: &currentUsagePeriod,
	})
	require.NoError(t, err)

	return models.NamespacedID{
		Namespace: namespace,
		ID:        ent.ID,
	}
}
