package meteredentitlement_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/openmeterio/openmeter/openmeter/credit"
	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	"github.com/openmeterio/openmeter/openmeter/customer"
	enttx "github.com/openmeterio/openmeter/openmeter/ent/tx"
	"github.com/openmeterio/openmeter/openmeter/entitlement"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/convert"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// TestGetEntitlementBalanceWithUnitConfig is the OM-400 acceptance test: with a
// divide-by-1e9 unit_config and a 100-unit grant (a 100 GB quota, authored in
// converted units), a customer who has consumed 99.3 GB of raw bytes is still
// granted access with 0.7 GB remaining, while the meter recorded the raw 99.3e9.
// Rounding belongs to invoicing; balance checks use the precise converted value.
func TestGetEntitlementBalanceWithUnitConfig(t *testing.T) {
	namespace := "ns1"

	// The entitlement carries a unit_config snapshot, so the grant-owner adapter
	// converts metered usage before burndown regardless of the (authoring-only) flag.
	connector, deps := setupConnector(t)
	defer deps.Teardown()

	// divide-by-1e9 converts raw bytes into GB for the entitlement quota.
	unitCfg := &productcatalog.UnitConfig{
		Operation:        productcatalog.UnitConfigOperationDivide,
		ConversionFactor: alpacadecimal.NewFromInt(1_000_000_000),
	}

	feat, err := deps.featureRepo.CreateFeature(t.Context(), feature.CreateFeatureInputs{
		Namespace:           namespace,
		Name:                "feature1",
		Key:                 "feature-1",
		MeterID:             &deps.meterID,
		MeterGroupByFilters: map[string]filter.FilterString{},
	})
	require.NoError(t, err)

	ctx := t.Context()
	startTime := getAnchor(t)

	randName := testutils.NameGenerator.Generate()
	cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

	// given:
	// - a metered entitlement whose limit is authored in converted units (GB),
	//   carrying a divide-by-1e9 unit_config snapshot
	// - a 100-unit grant = a 100 GB quota
	inp := entitlement.CreateEntitlementRepoInputs{
		Namespace:        namespace,
		FeatureID:        feat.ID,
		FeatureKey:       feat.Key,
		UsageAttribution: cust.GetUsageAttribution(),
		MeasureUsageFrom: &startTime,
		EntitlementType:  entitlement.EntitlementTypeMetered,
		IssueAfterReset:  convert.ToPointer(0.0),
		IsSoftLimit:      convert.ToPointer(false),
		UnitConfig:       unitCfg,
		UsagePeriod: lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
			Anchor:   getAnchor(t),
			Interval: timeutil.RecurrencePeriodYear,
		})),
	}
	currentUsagePeriod, err := inp.UsagePeriod.GetValue().GetPeriodAt(startTime)
	require.NoError(t, err)
	inp.CurrentUsagePeriod = &currentUsagePeriod

	ent, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
	require.NoError(t, err)

	_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
		OwnerID:     ent.ID,
		Namespace:   namespace,
		Amount:      100,
		Priority:    1,
		EffectiveAt: startTime,
		ExpiresAt:   lo.ToPtr(startTime.AddDate(1, 0, 0)),
	})
	require.NoError(t, err)

	// when:
	// - the customer has consumed 99.3 GB of raw bytes (99.3e9)
	deps.streamingConnector.AddSimpleEvent(meterSlug, 99_300_000_000, startTime.Add(time.Minute))

	queryTime := startTime.Add(time.Hour)
	entBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: ent.ID}, queryTime)
	require.NoError(t, err)

	// then:
	// - usage and balance are expressed in converted units: 99.3 GB used, 0.7 GB left
	// - access is still granted (balance > 0, no overage)
	assert.InDelta(t, 99.3, entBalance.UsageInPeriod, 1e-6)
	assert.InDelta(t, 0.7, entBalance.Balance, 1e-6)
	assert.Equal(t, 0.0, entBalance.Overage)
}

// TestBalanceSnapshotRegimeMismatchRecomputes guards the backfill footgun (human
// review): if a persisted balance snapshot was computed under a different unit_config
// regime than the entitlement's current one, the resume path must NOT reuse it (that
// would mix raw and converted units) — it must recompute from the start of measurement.
// Simulated by persisting a raw-regime (nil unit_config) snapshot with a bogus balance
// for an entitlement that carries a divide-by-1e9 unit_config, then asserting the
// balance query ignores it and returns the correct converted value.
func TestBalanceSnapshotRegimeMismatchRecomputes(t *testing.T) {
	namespace := "ns1"

	connector, deps := setupConnector(t)
	defer deps.Teardown()

	unitCfg := &productcatalog.UnitConfig{
		Operation:        productcatalog.UnitConfigOperationDivide,
		ConversionFactor: alpacadecimal.NewFromInt(1_000_000_000),
	}

	feat, err := deps.featureRepo.CreateFeature(t.Context(), feature.CreateFeatureInputs{
		Namespace:           namespace,
		Name:                "feature1",
		Key:                 "feature-1",
		MeterID:             &deps.meterID,
		MeterGroupByFilters: map[string]filter.FilterString{},
	})
	require.NoError(t, err)

	ctx := t.Context()
	startTime := getAnchor(t)

	randName := testutils.NameGenerator.Generate()
	cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

	// entitlement that converts (divide 1e9), 100-unit grant, 99.3 GB of raw usage
	inp := entitlement.CreateEntitlementRepoInputs{
		Namespace:        namespace,
		FeatureID:        feat.ID,
		FeatureKey:       feat.Key,
		UsageAttribution: cust.GetUsageAttribution(),
		MeasureUsageFrom: &startTime,
		EntitlementType:  entitlement.EntitlementTypeMetered,
		IssueAfterReset:  convert.ToPointer(0.0),
		IsSoftLimit:      convert.ToPointer(false),
		UnitConfig:       unitCfg,
		UsagePeriod: lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
			Anchor:   getAnchor(t),
			Interval: timeutil.RecurrencePeriodYear,
		})),
	}
	currentUsagePeriod, err := inp.UsagePeriod.GetValue().GetPeriodAt(startTime)
	require.NoError(t, err)
	inp.CurrentUsagePeriod = &currentUsagePeriod

	ent, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
	require.NoError(t, err)

	g, err := deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
		OwnerID:     ent.ID,
		Namespace:   namespace,
		Amount:      100,
		Priority:    1,
		EffectiveAt: startTime,
		ExpiresAt:   lo.ToPtr(startTime.AddDate(1, 0, 0)),
	})
	require.NoError(t, err)

	deps.streamingConnector.AddSimpleEvent(meterSlug, 99_300_000_000, startTime.Add(time.Minute))

	// given: a STALE raw-regime snapshot (UnitConfig nil) persisted for this owner with a
	// deliberately wrong balance. It post-dates the usage event, so if it were (wrongly)
	// resumed, no further usage would be deducted and the balance would read ~999.
	staleAt := startTime.Add(30 * time.Minute)
	err = deps.balanceSnapshotService.Save(ctx, models.NamespacedID{Namespace: namespace, ID: ent.ID}, []balance.Snapshot{
		{
			At:            staleAt,
			Balances:      balance.Map{g.ID: 999},
			Overage:       0,
			Usage:         balance.SnapshottedUsage{Usage: 0, Since: startTime},
			UsageSnapshot: &balance.UsageSnapshot{},
			UnitConfig:    nil,
		},
	})
	require.NoError(t, err)

	// when: querying the balance after the stale snapshot
	entBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: ent.ID}, staleAt.Add(time.Hour))
	require.NoError(t, err)

	// then: the regime-mismatched snapshot is ignored and the balance is recomputed in
	// converted units from the start of measurement — 0.7 GB remaining, not the bogus 999.
	assert.InDelta(t, 0.7, entBalance.Balance, 1e-6)
	assert.InDelta(t, 99.3, entBalance.UsageInPeriod, 1e-6)
}

func TestCreditCalculationReusesResolvedOwner(t *testing.T) {
	unitCfg := &productcatalog.UnitConfig{
		Operation:        productcatalog.UnitConfigOperationDivide,
		ConversionFactor: alpacadecimal.NewFromInt(10),
	}
	for _, tc := range []struct {
		name           string
		snapshotUsage  *float64
		snapshotConfig *productcatalog.UnitConfig
	}{
		{name: "missing snapshot"},
		{name: "valid snapshot", snapshotUsage: lo.ToPtr(60.0), snapshotConfig: unitCfg},
		{name: "incompatible snapshot", snapshotUsage: lo.ToPtr(999.0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given converted usage that exhausts a grant, with different snapshot states.
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			at := start.Add(time.Hour)
			clock.FreezeTime(at)
			defer clock.UnFreeze()
			_, deps := setupConnector(t)
			defer deps.Teardown()
			feat, err := deps.featureRepo.CreateFeature(t.Context(), feature.CreateFeatureInputs{
				Namespace: namespace,
				Name:      "owner-reuse",
				Key:       "owner-reuse",
				MeterID:   &deps.meterID,
			})
			require.NoError(t, err)
			cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, "original-customer", "Owner reuse")
			input := entitlement.CreateEntitlementRepoInputs{
				Namespace:        namespace,
				FeatureID:        feat.ID,
				FeatureKey:       feat.Key,
				UsageAttribution: cust.GetUsageAttribution(),
				MeasureUsageFrom: &start,
				EntitlementType:  entitlement.EntitlementTypeMetered,
				IssueAfterReset:  lo.ToPtr(0.0),
				IsSoftLimit:      lo.ToPtr(false),
				UnitConfig:       unitCfg,
				UsagePeriod: lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
					Anchor:   start,
					Interval: timeutil.RecurrencePeriodYear,
				})),
			}
			period, err := input.UsagePeriod.GetValue().GetPeriodAt(start)
			require.NoError(t, err)
			input.CurrentUsagePeriod = &period
			ent, err := deps.entitlementRepo.CreateEntitlement(t.Context(), input)
			require.NoError(t, err)
			ownerID := models.NamespacedID{Namespace: namespace, ID: ent.ID}
			g, err := deps.grantRepo.CreateGrant(t.Context(), grant.RepoCreateInput{
				OwnerID:     ent.ID,
				Namespace:   namespace,
				Amount:      100,
				EffectiveAt: start,
				ExpiresAt:   lo.ToPtr(start.AddDate(1, 0, 0)),
			})
			require.NoError(t, err)
			deps.streamingConnector.AddSimpleEvent(meterSlug, 600, start.Add(time.Minute))
			deps.streamingConnector.AddSimpleEvent(meterSlug, 600, start.Add(40*time.Minute))
			checkpointAt := start.Add(30 * time.Minute)
			if tc.snapshotUsage != nil {
				err = deps.balanceSnapshotService.Save(t.Context(), ownerID, []balance.Snapshot{{
					At:            checkpointAt,
					Balances:      balance.Map{g.ID: 100 - *tc.snapshotUsage},
					Usage:         balance.SnapshottedUsage{Usage: *tc.snapshotUsage, Since: start},
					UsageSnapshot: &balance.UsageSnapshot{Usage: *tc.snapshotUsage, TotalGrantUsage: *tc.snapshotUsage},
					UnitConfig:    tc.snapshotConfig,
				}})
				require.NoError(t, err)
			}

			owners := &trackingCreditOwnerConnector{OwnerConnector: deps.ownerConnector}
			snapshots := &trackingCreditSnapshots{SnapshotService: deps.balanceSnapshotService}
			credits := credit.NewCreditConnector(credit.CreditConnectorConfig{
				GrantRepo:              deps.grantRepo,
				BalanceSnapshotService: snapshots,
				OwnerConnector:         owners,
				StreamingConnector:     deps.streamingConnector,
				UsageCache:             deps.usageCache,
				Logger:                 testutils.NewDiscardLogger(t),
				Tracer:                 tracenoop.NewTracerProvider().Tracer("owner-reuse"),
				Publisher:              eventbus.NewMock(t),
				TransactionManager:     enttx.NewCreator(deps.dbClient),
				Granularity:            time.Minute,
				SnapshotGracePeriod:    datetime.MustParseDuration(t, "P7D"),
			})

			// Standalone snapshot lookup only resolves the owner when a saved snapshot exists.
			snap, err := credits.GetLastValidSnapshotAt(t.Context(), ownerID, at)
			require.NoError(t, err)
			if tc.snapshotConfig != nil {
				require.Equal(t, checkpointAt, snap.At.UTC())
				require.Equal(t, 40.0, snap.Balances[g.ID])
			} else {
				require.Equal(t, start, snap.At.UTC())
				require.Equal(t, 100.0, snap.Balances[g.ID])
			}

			owners.descriptions = 0
			owners.describeErr = errors.New("owner lookup failed")
			snap, err = credits.GetLastValidSnapshotAt(t.Context(), ownerID, at)
			if tc.snapshotUsage == nil {
				require.NoError(t, err)
				require.Zero(t, owners.descriptions)
				require.Equal(t, start, snap.At.UTC())
			} else {
				require.ErrorIs(t, err, owners.describeErr)
				require.Equal(t, 1, owners.descriptions)
				require.Equal(t, checkpointAt, snap.At.UTC(), "owner errors still return the fetched snapshot")
			}

			owners.describeErr = nil
			owners.descriptions = 0
			// Snapshot storage errors propagate before the standalone lookup resolves an owner.
			snapshots.getErr = errors.New("snapshot lookup failed")
			_, err = credits.GetLastValidSnapshotAt(t.Context(), ownerID, at)
			require.ErrorIs(t, err, snapshots.getErr)
			require.Zero(t, owners.descriptions)
			snapshots.getErr = nil

			// When reading a balance, snapshot validation and usage share one resolved owner.
			result, err := credits.GetBalanceAt(t.Context(), ownerID, at)
			require.NoError(t, err)
			require.Equal(t, 1, owners.descriptions)
			require.Equal(t, 0.0, result.Snapshot.Balances[g.ID])
			require.Equal(t, 20.0, result.Snapshot.Overage)
			require.Equal(t, 120.0, result.Snapshot.UsageSnapshot.Usage)
			queries := deps.streamingConnector.MeterQueries()
			require.NotEmpty(t, queries)
			expectedFrom := start
			if tc.snapshotConfig != nil {
				expectedFrom = checkpointAt
			}

			require.Equal(t, expectedFrom, queries[0].From.UTC())
			for _, query := range deps.streamingConnector.MeterQueries() {
				require.Len(t, query.FilterCustomer, 1)
				require.Equal(t, cust.GetUsageAttribution(), query.FilterCustomer[0].GetUsageAttribution())
			}

			// Then a separate request resolves current attribution, including customer key and subjects.
			updated, err := deps.customerService.UpdateCustomer(t.Context(), customer.UpdateCustomerInput{
				CustomerID: customer.CustomerID{Namespace: namespace, ID: cust.ID},
				CustomerMutate: customer.CustomerMutate{
					Key:              lo.ToPtr("updated-customer"),
					Name:             cust.Name,
					UsageAttribution: &customer.CustomerUsageAttribution{SubjectKeys: []string{"updated-subject"}},
				},
			})
			require.NoError(t, err)
			beforeQueries := len(deps.streamingConnector.MeterQueries())
			owners.descriptions = 0
			_, err = credits.GetBalanceAt(t.Context(), ownerID, at)
			require.NoError(t, err)
			require.Equal(t, 1, owners.descriptions)
			newQueries := deps.streamingConnector.MeterQueries()[beforeQueries:]
			require.NotEmpty(t, newQueries)
			for _, query := range newQueries {
				require.Len(t, query.FilterCustomer, 1)
				require.Equal(t, updated.GetUsageAttribution(), query.FilterCustomer[0].GetUsageAttribution())
			}

			// Period history also shares its owner with the starting-balance calculation.
			owners.descriptions = 0
			history, err := credits.GetBalanceForPeriod(t.Context(), ownerID, timeutil.ClosedPeriod{From: checkpointAt, To: at})
			require.NoError(t, err)
			require.Equal(t, 1, owners.descriptions)
			require.Equal(t, result.Snapshot.Overage, history.Snapshot.Overage)
			require.Equal(t, result.Snapshot.Balances, history.Snapshot.Balances)
			require.Equal(t, result.Snapshot.UsageSnapshot, history.Snapshot.UsageSnapshot)

			// Reset validation reuses the owner but retains the locking read and source-only usage.
			owners.descriptions, owners.locks = 0, 0
			reset, err := credits.ResetUsageForOwner(t.Context(), ownerID, credit.ResetUsageForOwnerParams{
				At:              at,
				PreserveOverage: true,
			})
			require.NoError(t, err)
			require.Equal(t, 1, owners.descriptions)
			require.Equal(t, 1, owners.locks)
			require.Equal(t, 20.0, reset.Overage)
			require.Equal(t, unitCfg, reset.UnitConfig)
		})
	}
}

type trackingCreditOwnerConnector struct {
	grant.OwnerConnector
	descriptions  int
	locks         int
	describeErr   error
	periodLookups []time.Time
}

func (c *trackingCreditOwnerConnector) DescribeOwner(ctx context.Context, id models.NamespacedID) (grant.Owner, error) {
	c.descriptions++
	if c.describeErr != nil {
		return grant.Owner{}, c.describeErr
	}

	return c.OwnerConnector.DescribeOwner(ctx, id)
}

func (c *trackingCreditOwnerConnector) LockOwnerForTx(ctx context.Context, id models.NamespacedID, wait bool) error {
	c.locks++
	return c.OwnerConnector.LockOwnerForTx(ctx, id, wait)
}

func (c *trackingCreditOwnerConnector) GetUsagePeriodStartAt(ctx context.Context, id models.NamespacedID, at time.Time) (time.Time, error) {
	c.periodLookups = append(c.periodLookups, at)
	return c.OwnerConnector.GetUsagePeriodStartAt(ctx, id, at)
}

type trackingCreditSnapshots struct {
	balance.SnapshotService
	getErr error
	writes int
}

func (s *trackingCreditSnapshots) GetLatestValidAt(ctx context.Context, owner models.NamespacedID, at time.Time) (balance.Snapshot, error) {
	if s.getErr != nil {
		return balance.Snapshot{}, s.getErr
	}

	return s.SnapshotService.GetLatestValidAt(ctx, owner, at)
}

func (s *trackingCreditSnapshots) Save(ctx context.Context, owner models.NamespacedID, snapshots []balance.Snapshot) error {
	s.writes++
	return s.SnapshotService.Save(ctx, owner, snapshots)
}
