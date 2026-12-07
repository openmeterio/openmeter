package meteredentitlement_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/openmeterio/openmeter/openmeter/credit"
	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	creditmetrics "github.com/openmeterio/openmeter/openmeter/credit/metrics"
	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	dbbalancesnapshot "github.com/openmeterio/openmeter/openmeter/ent/db/balancesnapshot"
	cachedb "github.com/openmeterio/openmeter/openmeter/ent/db/streamingcache"
	enttx "github.com/openmeterio/openmeter/openmeter/ent/tx"
	"github.com/openmeterio/openmeter/openmeter/entitlement"
	meteredentitlement "github.com/openmeterio/openmeter/openmeter/entitlement/metered"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	cacheadapter "github.com/openmeterio/openmeter/openmeter/streaming/cache/adapter"
	cacheservice "github.com/openmeterio/openmeter/openmeter/streaming/cache/service"
	streamingtestutils "github.com/openmeterio/openmeter/openmeter/streaming/testutils"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/convert"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// We need to find a start time for our tests that is recent enough in our past
func getAnchor(t *testing.T) time.Time {
	t.Helper()
	now := clock.Now().UTC()

	return datetime.NewDateTime(time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)).AddDateNoOverflow(0, -1, 0).Time
}

func TestGetEntitlementBalanceMissingEntitlement(t *testing.T) {
	connector, deps := setupConnector(t)
	defer deps.Teardown()

	id := models.NamespacedID{Namespace: namespace, ID: ulid.Make().String()}
	_, err := connector.GetEntitlementBalance(t.Context(), id, clock.Now())

	var missing *entitlement.NotFoundError
	require.ErrorAs(t, err, &missing)
	require.Equal(t, id, missing.EntitlementID)
}

func TestGetEntitlementBalance(t *testing.T) {
	namespace := "ns1"

	connector, deps := setupConnector(t)
	defer deps.Teardown()

	exampleFeature := feature.CreateFeatureInputs{
		Namespace:           namespace,
		Name:                "feature1",
		Key:                 "feature-1",
		MeterID:             &deps.meterID,
		MeterGroupByFilters: map[string]filter.FilterString{},
	}

	getEntitlement := func(t *testing.T, feature feature.Feature, usageAttribution streaming.CustomerUsageAttribution) entitlement.CreateEntitlementRepoInputs {
		t.Helper()
		input := entitlement.CreateEntitlementRepoInputs{
			Namespace:        namespace,
			FeatureID:        feature.ID,
			FeatureKey:       feature.Key,
			UsageAttribution: usageAttribution,
			MeasureUsageFrom: convert.ToPointer(testutils.GetRFC3339Time(t, "1983-03-01T00:00:00Z")), // old, override in tests
			EntitlementType:  entitlement.EntitlementTypeMetered,
			IssueAfterReset:  convert.ToPointer(0.0),
			IsSoftLimit:      convert.ToPointer(false),
			UsagePeriod: lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
				Anchor:   getAnchor(t),
				Interval: timeutil.RecurrencePeriodYear,
			})),
		}

		currentUsagePeriod, err := input.UsagePeriod.GetValue().GetPeriodAt(time.Now())
		require.NoError(t, err)
		input.CurrentUsagePeriod = &currentUsagePeriod

		return input
	}

	// create feature in db
	feat, err := deps.featureRepo.CreateFeature(t.Context(), exampleFeature)
	require.NoError(t, err)

	_, err = deps.dbClient.Subject.Create().SetNamespace(namespace).SetKey("subject1").Save(t.Context())
	require.NoError(t, err)

	tt := []struct {
		name string
		run  func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies)
	}{
		{
			name: "reads an uncommitted grant on the transaction connection",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				// Given an entitlement with usage and a pool with one connection.
				ctx := t.Context()
				start := getAnchor(t)
				name := testutils.NameGenerator.Generate()
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, name.Key, name.Name)

				input := getEntitlement(t, feat, cust.GetUsageAttribution())
				input.MeasureUsageFrom = &start
				ent, err := deps.entitlementRepo.CreateEntitlement(ctx, input)
				require.NoError(t, err)
				owner := models.NamespacedID{Namespace: namespace, ID: ent.ID}
				deps.streamingConnector.AddSimpleEvent(meterSlug, 3, start.Add(time.Minute))

				pool := deps.pgDriver.DB()
				previousMax := pool.Stats().MaxOpenConnections
				pool.SetMaxOpenConns(1)
				t.Cleanup(func() { pool.SetMaxOpenConns(previousMax) })

				ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()

				// When the caller issues a grant and reads the balance before commit.
				bal, err := transaction.Run(ctx, deps.grantRepo, func(ctx context.Context) (*meteredentitlement.EntitlementBalance, error) {
					_, err := deps.creditConnector.CreateGrant(ctx, owner, credit.CreateGrantInput{
						Amount:      10,
						EffectiveAt: start,
					})
					if err != nil {
						return nil, err
					}

					return connector.GetEntitlementBalance(ctx, owner, start.Add(time.Hour))
				})

				// Then the calculation can see the grant and deduct the usage.
				require.NoError(t, err)
				require.Equal(t, 7.0, bal.Balance)
			},
		},
		{
			name: "Should ignore usage before start of measurement",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				inp.MeasureUsageFrom = &startTime
				// create entitlement in db
				entitlement, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(-time.Minute))

				entBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: entitlement.ID}, startTime.Add(time.Hour))
				require.NoError(t, err)

				assert.Equal(t, 0.0, entBalance.UsageInPeriod)
				assert.Equal(t, 0.0, entBalance.Overage)
			},
		},
		{
			name: "Should return overage if there's no active grant",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				entitlement, err := deps.entitlementRepo.CreateEntitlement(ctx, getEntitlement(t, feat, cust.GetUsageAttribution()))
				require.NoError(t, err)

				queryTime := startTime.Add(time.Hour)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, queryTime.Add(time.Minute))

				entBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: entitlement.ID}, queryTime)
				require.NoError(t, err)

				assert.Equal(t, 100.0, entBalance.UsageInPeriod)
				assert.Equal(t, 100.0, entBalance.Overage)
			},
		},
		{
			name: "Should return overage until very first grant after reset",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()

				startTime := getAnchor(t)

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				inp.MeasureUsageFrom = &startTime
				ent, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				// add dummy usage so meter is found
				deps.streamingConnector.AddSimpleEvent(meterSlug, 0, startTime.Add(-time.Minute))

				// reset (empty) entitlement
				resetTime := startTime.Add(time.Hour * 5)
				_, err = connector.ResetEntitlementUsage(ctx,
					models.NamespacedID{Namespace: namespace, ID: ent.ID},
					meteredentitlement.ResetEntitlementUsageParams{
						At: resetTime,
					},
				)
				require.NoError(t, err)

				// usage on ledger that will be deducted
				deps.streamingConnector.AddSimpleEvent(meterSlug, 600, resetTime.Add(time.Minute))

				// get balance with overage
				queryTime := resetTime.Add(time.Hour)
				entBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: ent.ID}, queryTime)

				require.NoError(t, err)
				assert.Equal(t, 600.0, entBalance.UsageInPeriod)
				assert.Equal(t, 600.0, entBalance.Overage)
				assert.Equal(t, 0.0, entBalance.Balance)
			},
		},
		{
			name: "Should return correct usage and balance",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				inp.MeasureUsageFrom = &startTime
				entitlement, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				queryTime := startTime.Add(time.Hour)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, queryTime.Add(time.Minute))

				// issue grants
				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     entitlement.ID,
					Namespace:   namespace,
					Amount:      1000,
					Priority:    1,
					EffectiveAt: startTime,
					ExpiresAt:   lo.ToPtr(startTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     entitlement.ID,
					Namespace:   namespace,
					Amount:      1000,
					Priority:    1,
					EffectiveAt: queryTime.Add(time.Hour),
					ExpiresAt:   lo.ToPtr(queryTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				entBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: entitlement.ID}, queryTime)
				require.NoError(t, err)

				assert.Equal(t, 100.0, entBalance.UsageInPeriod)
				assert.Equal(t, 900.0, entBalance.Balance)
				assert.Equal(t, 0.0, entBalance.Overage)
			},
		},
		{
			name: "Should save new snapshot when querying period start",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)
				clock.SetTime(startTime)
				defer clock.ResetTime()

				// register usage so meter is found
				deps.streamingConnector.AddSimpleEvent(meterSlug, 1, startTime.AddDate(5, 0, 0))

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				inp.MeasureUsageFrom = &startTime
				inp.UsagePeriod = lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
					Interval: timeutil.RecurrencePeriodDaily, // We use a faster recurrence so it overwrites the grace periods
					Anchor:   inp.UsagePeriod.GetValue().Anchor,
				}))
				entitlement, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				queryTime := startTime.AddDate(0, 0, 9) // falls on period start

				// issue grants
				owner := models.NamespacedID{
					Namespace: namespace,
					ID:        entitlement.ID,
				}

				g1, err := deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:          entitlement.ID,
					Namespace:        namespace,
					Amount:           1000,
					ResetMaxRollover: 1000,
					Priority:         2,
					EffectiveAt:      startTime,
					ExpiresAt:        lo.ToPtr(startTime.AddDate(0, 0, 10)),
				})
				require.NoError(t, err)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 200, g1.EffectiveAt.Add(time.Minute))

				// add a balance snapshot
				err = deps.balanceSnapshotService.Save(
					ctx,
					owner, []balance.Snapshot{
						{
							Usage: balance.SnapshottedUsage{
								Since: startTime,
								Usage: 0,
							},
							UsageSnapshot: &balance.UsageSnapshot{},
							Balances: balance.Map{
								g1.ID: 1000,
							},
							Overage: 0,
							At:      g1.EffectiveAt,
						},
					})
				require.NoError(t, err)

				clock.SetTime(queryTime)

				// get last vaild snapshot
				snap1, err := deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryTime)
				require.NoError(t, err)
				assert.Equal(t, balance.Snapshot{
					Usage: balance.SnapshottedUsage{
						Since: startTime,
						Usage: 0,
					},
					UsageSnapshot: &balance.UsageSnapshot{},
					Balances: balance.Map{
						g1.ID: 1000,
					},
					Overage: 0,
					At:      g1.EffectiveAt,
				}, snap1)

				// A shadow read sees the same usage without advancing the production checkpoint.
				shadowBalance, err := connector.GetEntitlementBalance(credit.WithoutBalanceSnapshotWrites(ctx), owner, queryTime)
				require.NoError(t, err)
				afterShadow, err := deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryTime)
				require.NoError(t, err)
				require.Equal(t, snap1, afterShadow)

				entBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: entitlement.ID}, queryTime)
				require.NoError(t, err)

				require.Equal(t, entBalance, shadowBalance)

				// validate balance calc for good measure
				assert.Equal(t, 0.0, entBalance.UsageInPeriod)
				assert.Equal(t, 800.0, entBalance.Balance)
				assert.Equal(t, 0.0, entBalance.Overage)

				snap2, err := deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryTime)
				require.NoError(t, err)

				// check snapshots
				assert.NotEqual(t, snap1.At, snap2.At)
				assert.Equal(t, balance.Snapshot{
					Usage: balance.SnapshottedUsage{
						Since: queryTime, // querytime is the start of a UsagePeriod, so this snapshot will be at the start of the usage period
						Usage: 0,         // And at a reset time the usage is 0
					},
					UsageSnapshot: &balance.UsageSnapshot{},
					Balances: balance.Map{
						g1.ID: 800,
					},
					Overage: 0,
					At:      queryTime, // querytime is the start of a UsagePeriod, so we create a snapshot
				}, snap2)
			},
		},
		{
			name: "Should save new snapshot at start of current period if period start is closer than graceperiod",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)
				clock.SetTime(startTime)
				defer clock.ResetTime()

				// register usage so meter is found
				deps.streamingConnector.AddSimpleEvent(meterSlug, 1, startTime.AddDate(5, 0, 0))

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				inp.MeasureUsageFrom = &startTime
				inp.UsagePeriod = lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
					Interval: timeutil.RecurrencePeriodDaily, // We use a faster recurrence so it overwrites the grace periods
					Anchor:   inp.UsagePeriod.GetValue().Anchor,
				}))
				entitlement, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				queryTime := startTime.AddDate(0, 0, 9).Add(time.Hour) // queried an after hour period start (which is daily)

				// issue grants
				owner := models.NamespacedID{
					Namespace: namespace,
					ID:        entitlement.ID,
				}

				g1, err := deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:          entitlement.ID,
					Namespace:        namespace,
					Amount:           1000,
					ResetMaxRollover: 1000,
					Priority:         2,
					EffectiveAt:      startTime,
					ExpiresAt:        lo.ToPtr(startTime.AddDate(0, 0, 10)),
				})
				require.NoError(t, err)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 200, g1.EffectiveAt.Add(time.Minute))

				// add a balance snapshot
				err = deps.balanceSnapshotService.Save(
					ctx,
					owner, []balance.Snapshot{
						{
							Usage: balance.SnapshottedUsage{
								Since: startTime,
								Usage: 0,
							},
							UsageSnapshot: &balance.UsageSnapshot{},
							Balances: balance.Map{
								g1.ID: 1000,
							},
							Overage: 0,
							At:      g1.EffectiveAt,
						},
					})
				require.NoError(t, err)

				clock.SetTime(queryTime)

				// get last vaild snapshot
				snap1, err := deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryTime)
				require.NoError(t, err)
				assert.Equal(t, balance.Snapshot{
					Usage: balance.SnapshottedUsage{
						Since: startTime,
						Usage: 0,
					},
					UsageSnapshot: &balance.UsageSnapshot{},
					Balances: balance.Map{
						g1.ID: 1000,
					},
					Overage: 0,
					At:      g1.EffectiveAt,
				}, snap1)

				entBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: entitlement.ID}, queryTime)
				require.NoError(t, err)

				// validate balance calc for good measure
				assert.Equal(t, 0.0, entBalance.UsageInPeriod)
				assert.Equal(t, 800.0, entBalance.Balance)
				assert.Equal(t, 0.0, entBalance.Overage)

				snap2, err := deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryTime)
				require.NoError(t, err)

				// check snapshots
				assert.NotEqual(t, snap1.At, snap2.At)
				assert.Equal(t, balance.Snapshot{
					Usage: balance.SnapshottedUsage{
						Since: startTime.AddDate(0, 0, 9), // will create a snapshot at the start of the usage period
						Usage: 0,                          // And at a reset time the usage is 0
					},
					UsageSnapshot: &balance.UsageSnapshot{},
					Balances: balance.Map{
						g1.ID: 800,
					},
					Overage: 0,
					At:      startTime.AddDate(0, 0, 9), // will create a snapshot at the start of the usage period
				}, snap2)
			},
		},
		{
			name: "Should save new snapshot at last (non-deterministic) history breakpoint before the grace period (even if there are no previous snapshots available)",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)
				clock.SetTime(startTime)
				defer clock.ResetTime()

				// register usage so meter is found
				deps.streamingConnector.AddSimpleEvent(meterSlug, 1, startTime.AddDate(5, 0, 0))

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				// Anchor is now() - 1 months - 1 months
				// But without overflow, example:
				//   now = 2026-01-31
				//   startTime = 2025-12-31
				//   anchor = 2025-11-30

				anchor := inp.UsagePeriod.GetValue().Anchor
				inp.MeasureUsageFrom = &startTime
				inp.UsagePeriod = lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
					Interval: timeutil.RecurrencePeriodMonth, // We use a slower recurrence so grace period will fit inside it
					Anchor:   anchor,
				}))
				entitlement, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				queryTime := datetime.NewDateTime(startTime).AddDateNoOverflow(0, 1, 9).Time // We progress into the next month when querying so we'll have a history breakpoint at reset time

				// issue grants
				owner := models.NamespacedID{
					Namespace: namespace,
					ID:        entitlement.ID,
				}

				g1, err := deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:          entitlement.ID,
					Namespace:        namespace,
					Amount:           1000,
					ResetMaxRollover: 1000,
					Priority:         2,
					EffectiveAt:      startTime,
					ExpiresAt:        lo.ToPtr(datetime.NewDateTime(startTime).AddDateNoOverflow(0, 1, 10).Time), // let's also extend this a month
				})
				require.NoError(t, err)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 200, g1.EffectiveAt.Add(time.Minute))

				// Let's not save a snapshot to simulate a clean-slate scenario

				clock.SetTime(queryTime)

				entBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: entitlement.ID}, queryTime)
				require.NoError(t, err)

				// validate balance calc for good measure
				assert.Equal(t, 0.0, entBalance.UsageInPeriod)
				assert.Equal(t, 800.0, entBalance.Balance)
				assert.Equal(t, 0.0, entBalance.Overage)

				snap, err := deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryTime)
				require.NoError(t, err)

				// check snapshot
				assert.Equal(t, balance.Snapshot{
					Usage: balance.SnapshottedUsage{
						Since: datetime.NewDateTime(anchor).AddDateNoOverflow(0, 2, 0).Time, // Will create a snapshot at the last history breakpoint outside 7 day grace period (which is the last reset time)
						Usage: 0,                                                            // And at a reset time the usage is 0
					},
					UsageSnapshot: &balance.UsageSnapshot{},
					Balances: balance.Map{
						g1.ID: 800,
					},
					Overage: 0,
					At:      datetime.NewDateTime(anchor).AddDateNoOverflow(0, 2, 0).Time, // Will create a snapshot at the last history breakpoint outside 7 day grace period (which is the last reset time)
				}, snap)
			},
		},
		{
			// This behavious is not ideal but would require a longer refactor to change. In a scenario where we're in the first usage period and there either haven't been any grants issued, or they were issued same time as start of measurement, we will only have a single history segment in the result which will result in us not snapshotting.
			// This is not a significant issue as with the next periods we'll have a history breakpoint and start saving snapshots again. This is asserted in the test above [Should save new snapshot at last (non-deterministic) history breakpoint before the grace period (even if there are no previous snapshots available)]
			name: "Will not save a snapshot if there are no previous snapshots and there have been no significant events since start of measurement (i.e. reset / grant issuing)",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)
				clock.SetTime(startTime)
				defer clock.ResetTime()

				// register usage so meter is found
				deps.streamingConnector.AddSimpleEvent(meterSlug, 1, startTime.AddDate(5, 0, 0))

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				inp.MeasureUsageFrom = &startTime
				inp.UsagePeriod = lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
					Interval: timeutil.RecurrencePeriodMonth,
					Anchor:   inp.UsagePeriod.GetValue().Anchor,
				}))
				entitlement, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				queryTime := startTime.AddDate(0, 0, 9) // we'll only have a breakpoint at the usage period boundaries which is starttime, 9 days is longer than grace period (7 days)

				// issue grants
				owner := models.NamespacedID{
					Namespace: namespace,
					ID:        entitlement.ID,
				}

				g1, err := deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:          entitlement.ID,
					Namespace:        namespace,
					Amount:           1000,
					ResetMaxRollover: 1000,
					Priority:         2,
					EffectiveAt:      startTime,
					ExpiresAt:        lo.ToPtr(startTime.AddDate(0, 0, 10)),
				})
				require.NoError(t, err)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 200, g1.EffectiveAt.Add(time.Minute))

				// don't add a balance snapshot (we'll calculate from start of time)

				clock.SetTime(queryTime)

				// get last vaild snapshot, assert there isn't one
				_, err = deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryTime)
				require.ErrorAs(t, err, lo.ToPtr(&balance.NoSavedBalanceForOwnerError{}))

				entBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: entitlement.ID}, queryTime)
				require.NoError(t, err)

				// validate balance calc for good measure
				assert.Equal(t, 200.0, entBalance.UsageInPeriod)
				assert.Equal(t, 800.0, entBalance.Balance)
				assert.Equal(t, 0.0, entBalance.Overage)

				// will not save a snapshot as there were no history breakpoints
				_, err = deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryTime)
				require.ErrorAs(t, err, lo.ToPtr(&balance.NoSavedBalanceForOwnerError{}))
			},
		},
		{
			name: "Should save snapshot with correct usage data for period",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				// TODO: let's revert this once we have fixed the period calculation
				// startTime := getAnchor(t)
				startTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
				clock.SetTime(startTime)
				defer clock.ResetTime()

				// register usage so meter is found
				deps.streamingConnector.AddSimpleEvent(meterSlug, 1, startTime.AddDate(5, 0, 0)) // far in future

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				inp.MeasureUsageFrom = &startTime
				inp.UsagePeriod = lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
					Interval: timeutil.RecurrencePeriodMonth,
					Anchor:   inp.UsagePeriod.GetValue().Anchor,
				}))
				entitlement, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				queryTime := startTime.AddDate(0, 1, 9) // will fall in next usageperiod

				// issue grants
				owner := models.NamespacedID{
					Namespace: namespace,
					ID:        entitlement.ID,
				}

				g1, err := deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:          entitlement.ID,
					Namespace:        namespace,
					Amount:           1000,
					ResetMaxRollover: 1000,
					Priority:         1,
					EffectiveAt:      startTime,
					ExpiresAt:        lo.ToPtr(startTime.AddDate(1, 0, 0)), // far future
				})
				require.NoError(t, err)

				// add a balance snapshot
				err = deps.balanceSnapshotService.Save(
					ctx,
					owner, []balance.Snapshot{
						{
							Usage: balance.SnapshottedUsage{
								Since: startTime,
								Usage: 0,
							},
							UsageSnapshot: &balance.UsageSnapshot{},
							Balances: balance.Map{
								g1.ID: 1000,
							},
							Overage: 0,
							At:      g1.EffectiveAt,
						},
					})
				require.NoError(t, err)

				// register usage for meter & feature in first period
				deps.streamingConnector.AddSimpleEvent(meterSlug, 200, g1.EffectiveAt.Add(time.Minute))

				// register usage for meter & feature in second period
				clock.SetTime(startTime.AddDate(0, 1, 1))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 200, startTime.AddDate(0, 1, 1))

				// We need another event so there's a history breakpoint. Let's create another grant
				g2, err := deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:          entitlement.ID,
					Namespace:        namespace,
					Amount:           1000,
					ResetMaxRollover: 1000,
					Priority:         10,
					EffectiveAt:      startTime.AddDate(0, 1, 2), // After the second round of usage is in
					ExpiresAt:        lo.ToPtr(startTime.AddDate(1, 0, 0)),
				})
				require.NoError(t, err)

				// register usage for meter & feature in second period after grant
				deps.streamingConnector.AddSimpleEvent(meterSlug, 200, startTime.AddDate(0, 1, 3))

				clock.SetTime(queryTime)

				// get last vaild snapshot
				snap1, err := deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryTime)
				require.NoError(t, err)
				// Should be the first and only snapshot we created
				assert.Equal(t, balance.Snapshot{
					Usage: balance.SnapshottedUsage{
						Since: startTime,
						Usage: 0,
					},
					UsageSnapshot: &balance.UsageSnapshot{},
					Balances: balance.Map{
						g1.ID: 1000,
					},
					Overage: 0,
					At:      g1.EffectiveAt,
				}, snap1)

				entBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: entitlement.ID}, queryTime)
				require.NoError(t, err)

				// validate balance calc for good measure
				assert.Equal(t, 400.0, entBalance.UsageInPeriod)
				assert.Equal(t, 1400.0, entBalance.Balance)
				assert.Equal(t, 0.0, entBalance.Overage)

				snap2, err := deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryTime)
				require.NoError(t, err)

				// check snapshots
				assert.NotEqual(t, snap1.At, snap2.At)
				assert.Equal(t, balance.Snapshot{
					Usage: balance.SnapshottedUsage{
						Since: startTime.AddDate(0, 1, 0), // The programmatic reset time
						Usage: 200,                        // Total usage in second period so far
					},
					UsageSnapshot: &balance.UsageSnapshot{
						Usage:           200,
						TotalGrantUsage: 200,
					},
					Balances: balance.Map{
						g1.ID: 600,
						g2.ID: 1000,
					},
					Overage: 0,
					At:      g2.EffectiveAt, // Our period start time
				}, snap2)
			},
		},
		{
			name: "Should not save the same snapshot over and over again",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)
				clock.SetTime(startTime)
				defer clock.ResetTime()

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				inp.MeasureUsageFrom = &startTime
				inp.UsagePeriod = lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
					Interval: timeutil.RecurrencePeriodDaily, // we need a faster recurrence as we wont save snapshots in the current usage period
					Anchor:   inp.UsagePeriod.GetValue().Anchor,
				}))
				entitlement, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				queryTime := startTime.AddDate(0, 0, 10) // longer than grace period for saving snapshots

				// issue grants
				owner := models.NamespacedID{
					Namespace: namespace,
					ID:        entitlement.ID,
				}

				g1, err := deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:          entitlement.ID,
					Namespace:        namespace,
					Amount:           1000,
					ResetMaxRollover: 1000,
					Priority:         2,
					EffectiveAt:      startTime,
					ExpiresAt:        lo.ToPtr(startTime.AddDate(0, 5, 0)),
				})
				require.NoError(t, err)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 200, g1.EffectiveAt.Add(time.Minute*5))

				// add a balance snapshot
				err = deps.balanceSnapshotService.Save(
					ctx,
					owner, []balance.Snapshot{
						{
							UsageSnapshot: &balance.UsageSnapshot{},
							Balances: balance.Map{
								g1.ID: 1000,
							},
							Overage: 0,
							At:      g1.EffectiveAt,
						},
					})
				require.NoError(t, err)

				// get last vaild snapshot
				snap1, err := deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryTime)
				require.NoError(t, err)

				clock.SetTime(queryTime)

				entBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: entitlement.ID}, queryTime)
				require.NoError(t, err)

				// validate balance calc for good measure
				assert.Equal(t, 0.0, entBalance.UsageInPeriod)
				assert.Equal(t, 800.0, entBalance.Balance)
				assert.Equal(t, 0.0, entBalance.Overage)

				snap2, err := deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, queryTime)
				require.NoError(t, err)

				// check snapshots
				assert.NotEqual(t, snap1.At, snap2.At)
				assert.Equal(t, 0.0, snap2.Overage)
				assert.Equal(t, balance.Map{
					g1.ID: 800,
				}, snap2.Balances)

				// run the calc again
				entBalance, err = connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: entitlement.ID}, queryTime)
				require.NoError(t, err)

				// validate balance calc for good measure
				assert.Equal(t, 0.0, entBalance.UsageInPeriod)
				assert.Equal(t, 800.0, entBalance.Balance)
				assert.Equal(t, 0.0, entBalance.Overage)

				// FIXME: we shouldn't check things that the contract is unable to tell us
				snaps, err := deps.dbClient.BalanceSnapshot.
					Query().
					Where(dbbalancesnapshot.OwnerID(entitlement.ID)).
					All(ctx)
				require.NoError(t, err)
				assert.Len(t, snaps, 2) // one for the initial and one we made last time
			},
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			deps.streamingConnector.Reset()

			tc.run(t, connector, deps)
		})
	}
}

func TestEntitlementUsageCacheSupportsCheckpointsAndBypassesResets(t *testing.T) {
	// Given an entitlement with ten days of usage and a cache backed by PostgreSQL.
	now := clock.Now().UTC().Truncate(time.Minute)
	clock.FreezeTime(now)
	defer clock.UnFreeze()
	_, deps := setupConnector(t)
	defer deps.Teardown()
	logger := testutils.NewDiscardLogger(t)
	tracer := tracenoop.NewTracerProvider().Tracer("cache-test")
	publisher := eventbus.NewMock(t)
	adapter, err := cacheadapter.New(cacheadapter.Config{Client: deps.dbClient, Logger: logger})
	require.NoError(t, err)
	metricReader := sdkmetric.NewManualReader()
	metricProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader))
	t.Cleanup(func() { require.NoError(t, metricProvider.Shutdown(t.Context())) })
	usageCache, err := cacheservice.New(t.Context(), cacheservice.Config{
		MinimumCachePeriod: 24 * time.Hour,
		RefreshTimeout:     time.Minute,
		RefreshWorkers:     16,
		RefreshQueueSize:   8192,
		Adapter:            adapter,
		Querier:            deps.streamingConnector,
		Logger:             logger,
		Meter:              metricProvider.Meter("cache-test"),
		MinRefreshInterval: time.Hour,
		MaxRefreshInterval: time.Hour,
		VisibilityDelay:    time.Minute,
	})
	require.NoError(t, err)
	defer usageCache.Close()
	trackedCache := &countingUsageCache{Service: usageCache}
	credits := credit.NewCreditConnector(credit.CreditConnectorConfig{
		GrantRepo:              deps.grantRepo,
		BalanceSnapshotService: deps.balanceSnapshotService,
		OwnerConnector:         deps.ownerConnector,
		StreamingConnector:     deps.streamingConnector,
		UsageCache:             trackedCache,
		Logger:                 logger,
		Tracer:                 tracer,
		Publisher:              publisher,
		TransactionManager:     enttx.NewCreator(deps.dbClient),
		Granularity:            time.Minute,
		SnapshotGracePeriod:    datetime.MustParseDuration(t, "P7D"),
	})
	connector := meteredentitlement.NewMeteredEntitlementConnector(deps.streamingConnector, deps.ownerConnector, credits, credits, deps.grantRepo, deps.entitlementRepo, publisher, logger, tracer)
	feat, err := deps.featureRepo.CreateFeature(t.Context(), feature.CreateFeatureInputs{
		Name:      "cache-test",
		Key:       "cache-test",
		MeterID:   &deps.meterID,
		Namespace: namespace,
	})
	require.NoError(t, err)
	cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, "cache-customer", "Cache customer")
	start := now.Add(-10 * 24 * time.Hour)
	period := timeutil.ClosedPeriod{From: start, To: start.AddDate(1, 0, 0)}
	ent, err := deps.entitlementRepo.CreateEntitlement(t.Context(), entitlement.CreateEntitlementRepoInputs{
		Namespace:        namespace,
		FeatureID:        feat.ID,
		FeatureKey:       feat.Key,
		UsageAttribution: cust.GetUsageAttribution(),
		MeasureUsageFrom: &start,
		EntitlementType:  entitlement.EntitlementTypeMetered,
		IssueAfterReset:  lo.ToPtr(0.0),
		IsSoftLimit:      lo.ToPtr(false),
		UnitConfig: &productcatalog.UnitConfig{
			Operation:        productcatalog.UnitConfigOperationMultiply,
			ConversionFactor: alpacadecimal.NewFromInt(2),
		},
		UsagePeriod:        lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{Anchor: start, Interval: timeutil.RecurrencePeriodYear})),
		CurrentUsagePeriod: &period,
	})
	require.NoError(t, err)
	ownerID := models.NamespacedID{Namespace: namespace, ID: ent.ID}
	_, err = credits.CreateGrant(t.Context(), ownerID, credit.CreateGrantInput{Amount: 100, EffectiveAt: start, ResetMaxRollover: 100})
	require.NoError(t, err)
	// Both phases are long enough to cache. The grant boundary is still within
	// the snapshot grace period, so balance reads must calculate both phases.
	boundary := now.Add(-7*24*time.Hour + 30*time.Minute)
	_, err = credits.CreateGrant(t.Context(), ownerID, credit.CreateGrantInput{Amount: 50, EffectiveAt: boundary, ResetMaxRollover: 50})
	require.NoError(t, err)
	// Grant creation and voiding invalidate snapshots without querying the usage cache.
	unusedGrant, err := credits.CreateGrant(t.Context(), ownerID, credit.CreateGrantInput{Amount: 1, EffectiveAt: start})
	require.NoError(t, err)
	err = credits.VoidGrant(t.Context(), models.NamespacedID{Namespace: namespace, ID: unusedGrant.ID}, &start)
	require.NoError(t, err)
	require.Zero(t, trackedCache.calls)
	deps.streamingConnector.AddSimpleEvent(meterSlug, 10, start.Add(time.Hour))
	// Shadow reads before a production read must not create cache entries.
	shadowContext := credit.WithoutBalanceSnapshotWrites(t.Context())
	shadowMiss, err := connector.GetEntitlementBalance(shadowContext, ownerID, now)
	require.NoError(t, err)
	require.Equal(t, 130.0, shadowMiss.Balance)
	cacheCount, err := deps.dbClient.StreamingCache.Query().Count(t.Context())
	require.NoError(t, err)
	require.Zero(t, cacheCount)

	first, err := connector.GetEntitlementBalance(t.Context(), ownerID, now)
	require.NoError(t, err)
	require.Equal(t, 130.0, first.Balance)
	entries, err := deps.dbClient.StreamingCache.Query().Order(entdb.Asc(cachedb.FieldFrom)).All(t.Context())
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, "entitlements/"+ent.ID, entries[0].Identifier)
	require.Equal(t, start, entries[0].From.UTC())
	// The cache stores raw usage; entitlement unit conversion happens once per read.
	require.Equal(t, 10.0, entries[0].Value.InexactFloat64())
	require.Equal(t, boundary, entries[0].CachedEventTimeTo.UTC())
	require.Equal(t, boundary, entries[1].From.UTC())
	initialSnapshot, err := credits.GetLastValidSnapshotAt(t.Context(), ownerID, now)
	require.NoError(t, err)
	require.Equal(t, start, initialSnapshot.At.UTC())
	initialQueries := len(deps.streamingConnector.MeterQueries())

	// A late event has an old event time and a recent stored-at timestamp,
	// as assigned by the sink at flush. Normal and shadow reads must query this event.
	deps.streamingConnector.AddSimpleEvent(meterSlug, 7, start.Add(time.Hour), streamingtestutils.WithStoredAt(now))
	cached, err := connector.GetEntitlementBalance(t.Context(), ownerID, now)
	require.NoError(t, err)
	require.Equal(t, 116.0, cached.Balance)
	require.Len(t, deps.streamingConnector.MeterQueries(), initialQueries+3)
	shadow, err := connector.GetEntitlementBalance(shadowContext, ownerID, now)
	require.NoError(t, err)
	require.Equal(t, cached.Balance, shadow.Balance)
	require.Len(t, deps.streamingConnector.MeterQueries(), initialQueries+6)

	// Shadow reads keep using old entries without scheduling a refresh.
	clock.FreezeTime(now.Add(time.Hour))
	defer clock.UnFreeze()
	beforeExpiredShadow := len(deps.streamingConnector.MeterQueries())
	expiredShadow, err := connector.GetEntitlementBalance(shadowContext, ownerID, now)
	require.NoError(t, err)
	require.Equal(t, 116.0, expiredShadow.Balance)
	require.Len(t, deps.streamingConnector.MeterQueries(), beforeExpiredShadow+3)
	// Queue metrics are recorded synchronously, so this also catches jobs that have not started yet.
	var collected metricdata.ResourceMetrics
	require.NoError(t, metricReader.Collect(t.Context(), &collected))
	for _, scope := range collected.ScopeMetrics {
		for _, instrument := range scope.Metrics {
			require.NotEqual(t, "openmeter.streaming.cache.refresh_queue", instrument.Name)
		}
	}

	for _, entry := range entries {
		unchangedEntry, err := deps.dbClient.StreamingCache.Get(t.Context(), entry.ID)
		require.NoError(t, err)
		require.Equal(t, entry.Version, unchangedEntry.Version)
		require.Equal(t, entry.StoredAtCutoff, unchangedEntry.StoredAtCutoff)
	}

	// The grant boundary is now old enough to save a snapshot. The earlier phase feeds
	// that snapshot, so it must read source usage, including the late event, even when
	// its cached total is incorrect.
	_, err = deps.dbClient.StreamingCache.UpdateOneID(entries[0].ID).
		SetValue(alpacadecimal.NewFromInt(999)).Save(t.Context())
	require.NoError(t, err)
	checkpointAt := now.Add(45 * time.Minute)
	clock.FreezeTime(checkpointAt)
	defer clock.UnFreeze()
	beforeCheckpoint := len(deps.streamingConnector.MeterQueries())
	updated, err := connector.GetEntitlementBalance(t.Context(), ownerID, checkpointAt)
	require.NoError(t, err)
	require.Equal(t, 116.0, updated.Balance)
	checkpointQueries := deps.streamingConnector.MeterQueries()[beforeCheckpoint:]
	require.Len(t, checkpointQueries, 3)
	require.Equal(t, start, checkpointQueries[0].From.UTC())
	require.Equal(t, boundary, checkpointQueries[0].To.UTC())
	require.Nil(t, checkpointQueries[0].FilterStoredAt)

	snapshot, err := credits.GetLastValidSnapshotAt(t.Context(), ownerID, checkpointAt)
	require.NoError(t, err)
	require.Equal(t, boundary, snapshot.At.UTC())
	require.Equal(t, 34.0, snapshot.UsageSnapshot.Usage)

	// Given an incorrect cached total, reset must read source usage without invoking the cache.
	incorrectEntry, err := deps.dbClient.StreamingCache.UpdateOneID(entries[1].ID).
		SetValue(alpacadecimal.NewFromInt(999)).Save(t.Context())
	require.NoError(t, err)
	cacheCallsBeforeReset := trackedCache.calls
	deps.streamingConnector.AddSimpleEvent(meterSlug, 5, boundary.Add(time.Hour), streamingtestutils.WithStoredAt(checkpointAt))
	beforeReset := len(deps.streamingConnector.MeterQueries())
	reset, err := credits.ResetUsageForOwner(t.Context(), ownerID, credit.ResetUsageForOwnerParams{At: checkpointAt})
	require.NoError(t, err)
	require.Equal(t, 106.0, reset.Balance())
	resetQueries := deps.streamingConnector.MeterQueries()[beforeReset:]
	require.Len(t, resetQueries, 1)
	require.Nil(t, resetQueries[0].FilterStoredAt)
	require.Equal(t, boundary, resetQueries[0].From.UTC())
	require.Equal(t, checkpointAt, resetQueries[0].To.UTC())
	require.Equal(t, cacheCallsBeforeReset, trackedCache.calls)
	unchangedEntry, err := deps.dbClient.StreamingCache.Get(t.Context(), incorrectEntry.ID)
	require.NoError(t, err)
	require.Equal(t, 999.0, unchangedEntry.Value.InexactFloat64())
	require.Equal(t, incorrectEntry.Version, unchangedEntry.Version)
	savedReset, err := credits.GetLastValidSnapshotAt(t.Context(), ownerID, checkpointAt)
	require.NoError(t, err)
	require.Equal(t, checkpointAt, savedReset.At.UTC())
	require.Equal(t, 106.0, savedReset.Balance())
}

func TestEntitlementUsageCacheSnapshotAtReadEndUsesSourceUsage(t *testing.T) {
	// A read that ends exactly on a grant recurrence or a usage period reset adds a
	// zero-length final segment, so the snapshot saved at the read end depends on the
	// last phase with usage. That phase must read source usage, not the cache.
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	readAt := start.Add(24 * time.Hour)

	for _, tc := range []struct {
		name            string
		usagePeriod     timeutil.RecurrenceInterval
		grantRecurrence *timeutil.Recurrence
		// The warm read caches the phase while no snapshot can be saved at its end.
		warmAt    time.Time
		warmClock time.Time
		readClock time.Time
		// Where the last snapshot is after the read, and what it must contain.
		snapshotAt time.Time
		assert     func(t *testing.T, snapshot balance.Snapshot)
	}{
		{
			name:            "read ends at a grant recurrence",
			usagePeriod:     timeutil.RecurrencePeriodYear,
			grantRecurrence: &timeutil.Recurrence{Anchor: start, Interval: timeutil.RecurrencePeriodDaily},
			warmAt:          readAt,
			// The recurrence is inside the seven-day grace period, then outside it.
			warmClock:  readAt.Add(6 * 24 * time.Hour),
			readClock:  readAt.Add(8 * 24 * time.Hour),
			snapshotAt: readAt,
			assert: func(t *testing.T, snapshot balance.Snapshot) {
				require.Equal(t, 30.0, snapshot.UsageSnapshot.Usage)
			},
		},
		{
			name:        "read ends at a usage period reset with rollover",
			usagePeriod: timeutil.RecurrencePeriodDaily,
			// A read before the reset caches the phase; the reset itself is eligible at once.
			warmAt:     readAt.Add(-time.Hour),
			warmClock:  readAt,
			readClock:  readAt,
			snapshotAt: readAt,
			assert: func(t *testing.T, snapshot balance.Snapshot) {
				require.Equal(t, 70.0, snapshot.Balance())
			},
		},
		{
			// Nothing follows the phase, so no snapshot can be saved and repeated
			// historical reads keep using the cache.
			name:        "read ends before the grace cutoff without a boundary",
			usagePeriod: timeutil.RecurrencePeriodYear,
			warmAt:      readAt,
			warmClock:   readAt.Add(8 * 24 * time.Hour),
			readClock:   readAt.Add(8 * 24 * time.Hour),
			snapshotAt:  start,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given a 100-unit grant and 30 units of usage in the phase ending at the read end.
			// The grant is created inside the first usage period.
			clock.FreezeTime(start.Add(12 * time.Hour))
			defer clock.UnFreeze()
			_, deps := setupConnector(t)
			defer deps.Teardown()
			logger := testutils.NewDiscardLogger(t)
			tracer := tracenoop.NewTracerProvider().Tracer("cache-test")
			publisher := eventbus.NewMock(t)
			adapter, err := cacheadapter.New(cacheadapter.Config{Client: deps.dbClient, Logger: logger})
			require.NoError(t, err)
			usageCache, err := cacheservice.New(t.Context(), cacheservice.Config{
				MinimumCachePeriod: 4 * time.Hour,
				RefreshTimeout:     time.Minute,
				RefreshWorkers:     1,
				RefreshQueueSize:   1,
				Adapter:            adapter,
				Querier:            deps.streamingConnector,
				Logger:             logger,
				Meter:              metricnoop.NewMeterProvider().Meter("cache-test"),
				// Longer than the test's clock changes, so no refresh becomes due.
				MinRefreshInterval: 30 * 24 * time.Hour,
				MaxRefreshInterval: 30 * 24 * time.Hour,
				VisibilityDelay:    time.Minute,
			})
			require.NoError(t, err)
			defer usageCache.Close()
			credits := credit.NewCreditConnector(credit.CreditConnectorConfig{
				GrantRepo:              deps.grantRepo,
				BalanceSnapshotService: deps.balanceSnapshotService,
				OwnerConnector:         deps.ownerConnector,
				StreamingConnector:     deps.streamingConnector,
				UsageCache:             usageCache,
				Logger:                 logger,
				Tracer:                 tracer,
				Publisher:              publisher,
				TransactionManager:     enttx.NewCreator(deps.dbClient),
				Granularity:            time.Minute,
				SnapshotGracePeriod:    datetime.MustParseDuration(t, "P7D"),
			})
			connector := meteredentitlement.NewMeteredEntitlementConnector(deps.streamingConnector, deps.ownerConnector, credits, credits, deps.grantRepo, deps.entitlementRepo, publisher, logger, tracer)
			feat, err := deps.featureRepo.CreateFeature(t.Context(), feature.CreateFeatureInputs{
				Name:      "cache-read-end",
				Key:       "cache-read-end",
				MeterID:   &deps.meterID,
				Namespace: namespace,
			})
			require.NoError(t, err)
			cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, "cache-read-end-customer", "Cache read end customer")
			input := entitlement.CreateEntitlementRepoInputs{
				Namespace:        namespace,
				FeatureID:        feat.ID,
				FeatureKey:       feat.Key,
				UsageAttribution: cust.GetUsageAttribution(),
				MeasureUsageFrom: &start,
				EntitlementType:  entitlement.EntitlementTypeMetered,
				IssueAfterReset:  lo.ToPtr(0.0),
				IsSoftLimit:      lo.ToPtr(false),
				UsagePeriod: lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
					Anchor:   start,
					Interval: tc.usagePeriod,
				})),
			}
			period, err := input.UsagePeriod.GetValue().GetPeriodAt(start)
			require.NoError(t, err)
			input.CurrentUsagePeriod = &period
			ent, err := deps.entitlementRepo.CreateEntitlement(t.Context(), input)
			require.NoError(t, err)
			ownerID := models.NamespacedID{Namespace: namespace, ID: ent.ID}
			_, err = credits.CreateGrant(t.Context(), ownerID, credit.CreateGrantInput{
				Amount:           100,
				EffectiveAt:      start,
				ResetMaxRollover: 100,
				Recurrence:       tc.grantRecurrence,
			})
			require.NoError(t, err)
			deps.streamingConnector.AddSimpleEvent(meterSlug, 30, start.Add(time.Hour))

			// And a cached total for that phase which is then made incorrect.
			clock.FreezeTime(tc.warmClock)
			_, err = connector.GetEntitlementBalance(t.Context(), ownerID, tc.warmAt)
			require.NoError(t, err)
			entries, err := deps.dbClient.StreamingCache.Query().All(t.Context())
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Equal(t, start, entries[0].From.UTC())
			require.Equal(t, 30.0, entries[0].Value.InexactFloat64())
			_, err = deps.dbClient.StreamingCache.UpdateOneID(entries[0].ID).
				SetValue(alpacadecimal.NewFromInt(10)).Save(t.Context())
			require.NoError(t, err)
			warmSnapshot, err := credits.GetLastValidSnapshotAt(t.Context(), ownerID, readAt)
			require.NoError(t, err)
			require.Equal(t, start, warmSnapshot.At.UTC(), "the warm read must not save a snapshot")

			// When a read ends exactly on the boundary and can save a snapshot there.
			clock.FreezeTime(tc.readClock)
			_, err = connector.GetEntitlementBalance(t.Context(), ownerID, readAt)
			require.NoError(t, err)

			// Then a saved snapshot reflects source usage.
			snapshot, err := credits.GetLastValidSnapshotAt(t.Context(), ownerID, readAt)
			require.NoError(t, err)
			require.Equal(t, tc.snapshotAt, snapshot.At.UTC())

			if tc.assert != nil {
				tc.assert(t, snapshot)
			}
		})
	}
}

func TestEntitlementUsageCacheOverageAcrossPhaseAndReset(t *testing.T) {
	// Given phases longer than the default four-hour minimum cache period. Query
	// past balances with the clock frozen so no background refresh becomes due.
	now := clock.Now().UTC().Truncate(time.Minute)
	clock.FreezeTime(now)
	defer clock.UnFreeze()
	connector, deps := setupConnector(t)
	defer deps.Teardown()
	ctx := t.Context()
	start := now.Add(-8 * 24 * time.Hour)
	warmAt := now.Add(-4 * 24 * time.Hour)
	phaseAt := now.Add(-3 * 24 * time.Hour)
	resetAt := now.Add(-36 * time.Hour)
	beforeReset := resetAt.Add(-time.Hour)

	feat, err := deps.featureRepo.CreateFeature(ctx, feature.CreateFeatureInputs{
		Name:      "cache-overage",
		Key:       "cache-overage",
		MeterID:   &deps.meterID,
		Namespace: namespace,
	})
	require.NoError(t, err)
	cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, "cache-overage", "Cache overage")
	ent, err := deps.entitlementRepo.CreateEntitlement(ctx, entitlement.CreateEntitlementRepoInputs{
		Namespace:          namespace,
		FeatureID:          feat.ID,
		FeatureKey:         feat.Key,
		UsageAttribution:   cust.GetUsageAttribution(),
		MeasureUsageFrom:   &start,
		EntitlementType:    entitlement.EntitlementTypeMetered,
		IssueAfterReset:    lo.ToPtr(0.0),
		IsSoftLimit:        lo.ToPtr(false),
		UsagePeriod:        lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{Anchor: start, Interval: timeutil.RecurrencePeriodYear})),
		CurrentUsagePeriod: &timeutil.ClosedPeriod{From: start, To: start.AddDate(1, 0, 0)},
	})
	require.NoError(t, err)
	ownerID := models.NamespacedID{Namespace: namespace, ID: ent.ID}
	_, err = deps.creditConnector.CreateGrant(ctx, ownerID, credit.CreateGrantInput{Amount: 100, EffectiveAt: start})
	require.NoError(t, err)
	_, err = deps.creditConnector.CreateGrant(ctx, ownerID, credit.CreateGrantInput{
		Amount:           20,
		EffectiveAt:      phaseAt,
		ResetMinRollover: 20,
		ResetMaxRollover: 20,
	})
	require.NoError(t, err)
	deps.streamingConnector.AddSimpleEvent(meterSlug, 130, start.Add(time.Hour))
	// Events exactly at each boundary belong only to the following range.
	deps.streamingConnector.AddSimpleEvent(meterSlug, 15, phaseAt)
	deps.streamingConnector.AddSimpleEvent(meterSlug, 7, resetAt)

	// The first balance check caches the usage and returns 30 units of overage.
	first, err := connector.GetEntitlementBalance(ctx, ownerID, warmAt)
	require.NoError(t, err)
	require.Zero(t, first.Balance)
	require.Equal(t, 30.0, first.Overage)
	require.Equal(t, 130.0, first.UsageInPeriod)
	firstEntry, err := deps.dbClient.StreamingCache.Query().Only(ctx)
	require.NoError(t, err)
	require.Equal(t, start, firstEntry.From.UTC())
	require.Equal(t, warmAt, firstEntry.CachedEventTimeTo.UTC())
	require.Equal(t, 130.0, firstEntry.Value.InexactFloat64())

	// Then a balance check after the grant starts reuses the first phase's cache
	// entry and creates one for the second phase. The credit engine carries overage.
	queryOffset := len(deps.streamingConnector.MeterQueries())
	phaseBalance, err := connector.GetEntitlementBalance(ctx, ownerID, beforeReset)
	require.NoError(t, err)
	require.Zero(t, phaseBalance.Balance)
	require.Equal(t, 25.0, phaseBalance.Overage) // 30 carried + 15 usage - 20 granted
	require.Equal(t, 145.0, phaseBalance.UsageInPeriod)
	requireUsageCacheQueryRanges(t, deps.streamingConnector.MeterQueries()[queryOffset:], usageCacheQueryRanges{
		prefixes: []timeutil.ClosedPeriod{{From: phaseAt, To: beforeReset}},
		tails:    []timeutil.ClosedPeriod{{From: start, To: warmAt}, {From: phaseAt, To: beforeReset}},
	})
	oldEntries, err := deps.dbClient.StreamingCache.Query().Order(entdb.Asc(cachedb.FieldFrom)).All(ctx)
	require.NoError(t, err)
	require.Len(t, oldEntries, 2)
	require.Equal(t, firstEntry.ID, oldEntries[0].ID)
	require.Equal(t, firstEntry.Version, oldEntries[0].Version)
	require.Equal(t, phaseAt, oldEntries[1].From.UTC())
	require.Equal(t, 15.0, oldEntries[1].Value.InexactFloat64())
	checkpoint, err := deps.creditConnector.GetLastValidSnapshotAt(ctx, ownerID, beforeReset)
	require.NoError(t, err)
	require.Equal(t, start, checkpoint.At.UTC(), "the phase boundary must remain inside the snapshot grace period")

	// When resetting, query each phase directly without using its cache entry.
	// The reset grants 20 credits, reducing the 25 units of overage to 5.
	queryOffset = len(deps.streamingConnector.MeterQueries())
	resetBalance, err := connector.ResetEntitlementUsage(ctx, ownerID, meteredentitlement.ResetEntitlementUsageParams{
		At:              resetAt,
		PreserveOverage: lo.ToPtr(true),
	})
	require.NoError(t, err)
	require.Zero(t, resetBalance.Balance)
	require.Zero(t, resetBalance.UsageInPeriod)
	require.Equal(t, 5.0, resetBalance.Overage)
	require.Equal(t, resetAt, resetBalance.StartOfPeriod)
	resetQueries := deps.streamingConnector.MeterQueries()[queryOffset:]
	require.Len(t, resetQueries, 2)
	for _, query := range resetQueries {
		require.Nil(t, query.FilterStoredAt)
	}

	require.Equal(t, start, resetQueries[0].From.UTC())
	require.Equal(t, phaseAt, resetQueries[0].To.UTC())
	require.Equal(t, phaseAt, resetQueries[1].From.UTC())
	require.Equal(t, resetAt, resetQueries[1].To.UTC())
	savedReset, err := deps.creditConnector.GetLastValidSnapshotAt(ctx, ownerID, resetAt)
	require.NoError(t, err)
	require.Equal(t, resetAt, savedReset.At.UTC())
	require.Equal(t, 5.0, savedReset.Overage)
	require.Zero(t, savedReset.UsageSnapshot.Usage)

	// Then usage after the reset gets a separate cache entry starting at resetAt.
	// It stores only the 7 units used in this period; credit adds the carried overage.
	queryOffset = len(deps.streamingConnector.MeterQueries())
	newPeriod, err := connector.GetEntitlementBalance(ctx, ownerID, now)
	require.NoError(t, err)
	require.Zero(t, newPeriod.Balance)
	require.Equal(t, 12.0, newPeriod.Overage) // 5 carried + 7 new-period usage
	require.Equal(t, 7.0, newPeriod.UsageInPeriod)
	require.Equal(t, resetAt, newPeriod.StartOfPeriod)
	newPeriodQueries := deps.streamingConnector.MeterQueries()[queryOffset:]
	cutoff := now.Add(-5 * time.Minute)
	requireUsageCacheQueryRanges(t, newPeriodQueries, usageCacheQueryRanges{
		prefixes: []timeutil.ClosedPeriod{{From: resetAt, To: cutoff}},
		tails:    []timeutil.ClosedPeriod{{From: resetAt, To: cutoff}},
	})
	for _, query := range newPeriodQueries {
		require.False(t, query.From.Before(resetAt), "new-period reads must not query old ranges")
	}

	entries, err := deps.dbClient.StreamingCache.Query().Order(entdb.Asc(cachedb.FieldFrom)).All(ctx)
	require.NoError(t, err)
	require.Len(t, entries, 3)
	require.Equal(t, resetAt, entries[2].From.UTC())
	require.Equal(t, 7.0, entries[2].Value.InexactFloat64())
	for i, oldEntry := range oldEntries {
		require.Equal(t, oldEntry.ID, entries[i].ID)
		require.Equal(t, oldEntry.Version, entries[i].Version)
		require.Equal(t, oldEntry.From, entries[i].From)
		require.Equal(t, oldEntry.CachedEventTimeTo, entries[i].CachedEventTimeTo)
		require.Equal(t, oldEntry.StoredAtCutoff, entries[i].StoredAtCutoff)
		require.Equal(t, oldEntry.Value.InexactFloat64(), entries[i].Value.InexactFloat64())
	}

	// Repeating the balance check reuses only the new period's cache entry.
	queryOffset = len(deps.streamingConnector.MeterQueries())
	warmPeriod, err := connector.GetEntitlementBalance(ctx, ownerID, now)
	require.NoError(t, err)
	require.Equal(t, newPeriod, warmPeriod)
	warmQueries := deps.streamingConnector.MeterQueries()[queryOffset:]
	requireUsageCacheQueryRanges(t, warmQueries, usageCacheQueryRanges{
		tails: []timeutil.ClosedPeriod{{From: resetAt, To: cutoff}},
	})
	for _, query := range warmQueries {
		require.False(t, query.From.Before(resetAt), "warm new-period reads must not reuse old ranges")
	}
}

type usageCacheQueryRanges struct {
	prefixes []timeutil.ClosedPeriod
	tails    []timeutil.ClosedPeriod
}

// requireUsageCacheQueryRanges checks the ranges used to build entries and fetch
// late events. It ignores unrestricted queries for events after the cached end
// and the fixture's uncached reference queries.
func requireUsageCacheQueryRanges(t *testing.T, queries []streaming.QueryParams, expected usageCacheQueryRanges) {
	t.Helper()
	var actual usageCacheQueryRanges
	for _, query := range queries {
		if query.FilterStoredAt == nil {
			continue
		}

		period := timeutil.ClosedPeriod{From: query.From.UTC(), To: query.To.UTC()}
		if query.FilterStoredAt.Lt != nil {
			actual.prefixes = append(actual.prefixes, period)
		} else {
			require.NotNil(t, query.FilterStoredAt.Gte)
			actual.tails = append(actual.tails, period)
		}
	}

	require.ElementsMatch(t, expected.prefixes, actual.prefixes, "prefix build ranges")
	require.ElementsMatch(t, expected.tails, actual.tails, "cached-prefix late-arrival ranges")
}

func TestGetEntitlementHistory(t *testing.T) {
	namespace := "ns1"

	connector, deps := setupConnector(t)
	defer deps.Teardown()

	exampleFeature := feature.CreateFeatureInputs{
		Namespace:           namespace,
		Name:                "feature1",
		Key:                 "feature1",
		MeterID:             &deps.meterID,
		MeterGroupByFilters: map[string]filter.FilterString{},
	}

	getEntitlement := func(t *testing.T, feature feature.Feature, usageAttribution streaming.CustomerUsageAttribution) entitlement.CreateEntitlementRepoInputs {
		t.Helper()
		input := entitlement.CreateEntitlementRepoInputs{
			Namespace:        namespace,
			FeatureID:        feature.ID,
			FeatureKey:       feature.Key,
			UsageAttribution: usageAttribution,
			MeasureUsageFrom: convert.ToPointer(testutils.GetRFC3339Time(t, "1983-01-05T00:00:00Z")), // old, override in tests
			EntitlementType:  entitlement.EntitlementTypeMetered,
			IssueAfterReset:  convert.ToPointer(0.0),
			IsSoftLimit:      convert.ToPointer(false),
			UsagePeriod: lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
				Anchor:   getAnchor(t),
				Interval: timeutil.RecurrencePeriodYear,
			})),
		}

		currentUsagePeriod, err := input.UsagePeriod.GetValue().GetPeriodAt(time.Now())
		require.NoError(t, err)
		input.CurrentUsagePeriod = &currentUsagePeriod

		return input
	}

	_, _ = deps.dbClient.Subject.Create().SetNamespace(namespace).SetKey("subject1").Save(t.Context())

	// create featute in db
	feat, err := deps.featureRepo.CreateFeature(t.Context(), exampleFeature)
	require.NoError(t, err)

	t.Run("fractional grants keep the same balance across empty windows", func(t *testing.T) {
		ctx := t.Context()
		start := getAnchor(t)
		// Given three grants in one segment and no usage in the requested period.
		deps.streamingConnector.Reset()
		deps.streamingConnector.AddSimpleEvent(meterSlug, 1, start.Add(-time.Hour))
		name := testutils.NameGenerator.Generate()
		customer := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, name.Key, name.Name)
		input := getEntitlement(t, feat, customer.GetUsageAttribution())
		input.MeasureUsageFrom = &start
		ent, err := deps.entitlementRepo.CreateEntitlement(ctx, input)
		require.NoError(t, err)
		owner := models.NamespacedID{Namespace: namespace, ID: ent.ID}
		for _, amount := range []float64{0.1, 0.2, 0.3} {
			_, err := deps.creditConnector.CreateGrant(ctx, owner, credit.CreateGrantInput{Amount: amount, EffectiveAt: start})
			require.NoError(t, err)
		}

		// When reading a week of hourly windows.
		const hours = 7 * 24
		windows, history, err := connector.GetEntitlementBalanceHistory(ctx, owner, meteredentitlement.BalanceHistoryParams{
			From: &start, To: lo.ToPtr(start.Add(hours * time.Hour)), WindowSize: meteredentitlement.WindowSizeHour, WindowTimeZone: *time.UTC,
		})
		require.NoError(t, err)
		require.Len(t, history.Segments(), 1)
		require.Len(t, windows, hours)

		// Then every opening reports exactly the same total, including its rounding.
		first := windows[0].BalanceAtStart
		require.InDelta(t, 0.6, first, 1e-15)
		for _, window := range windows {
			require.Equal(t, first, window.BalanceAtStart)
			require.Zero(t, window.UsageInPeriod)
			require.Zero(t, window.OverageAtStart)
		}
	})

	t.Run("distinct count across 720 populated hours", func(t *testing.T) {
		ctx := t.Context()
		clock.FreezeTime(time.Date(2025, time.February, 1, 0, 0, 0, 0, time.UTC))
		defer clock.UnFreeze()

		// Given one grant and three distinct values across 30 days of hourly usage.
		original, err := deps.meterAdapter.GetMeterByIDOrSlug(ctx, meter.GetMeterInput{Namespace: namespace, IDOrSlug: deps.meterID})
		require.NoError(t, err)
		m := original
		m.Aggregation = meter.MeterAggregationUniqueCount
		require.NoError(t, deps.meterAdapter.ReplaceMeters(ctx, []meter.Meter{m}))
		defer func() { require.NoError(t, deps.meterAdapter.ReplaceMeters(ctx, []meter.Meter{original})) }()
		deps.streamingConnector.Reset()

		start := getAnchor(t)
		name := testutils.NameGenerator.Generate()
		customer := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, name.Key, name.Name)
		input := getEntitlement(t, feat, customer.GetUsageAttribution())
		input.MeasureUsageFrom = &start
		ent, err := deps.entitlementRepo.CreateEntitlement(ctx, input)
		require.NoError(t, err)
		owner := models.NamespacedID{Namespace: namespace, ID: ent.ID}
		_, err = deps.creditConnector.CreateGrant(ctx, owner, credit.CreateGrantInput{Amount: 100, EffectiveAt: start})
		require.NoError(t, err)

		for hour := range 720 {
			deps.streamingConnector.AddSimpleEvent(meterSlug, 123, start.Add(time.Duration(hour)*time.Hour+15*time.Minute))
		}

		for _, minute := range []int{15, 105, 135} {
			deps.streamingConnector.AddSimpleEvent(meterSlug, 4, start.Add(time.Duration(minute)*time.Minute))
		}

		deps.streamingConnector.AddSimpleEvent(meterSlug, 5, start.Add(150*time.Minute))

		// When reading all 720 windows in a single usage period.
		before := len(deps.streamingConnector.MeterQueries())
		windows, history, err := connector.GetEntitlementBalanceHistory(ctx, owner, meteredentitlement.BalanceHistoryParams{
			From: &start, To: lo.ToPtr(start.Add(720 * time.Hour)), WindowSize: meteredentitlement.WindowSizeHour, WindowTimeZone: *time.UTC,
		})
		require.NoError(t, err)
		require.Len(t, history.Segments(), 1)
		require.Len(t, windows, 720)

		// Then we charge each value once, even though it counts toward usage in every hour it occurs.
		require.LessOrEqual(t, len(deps.streamingConnector.MeterQueries())-before, 3)
		firstHours := []struct{ balance, usage float64 }{{100, 2}, {98, 2}, {98, 3}}
		for i, window := range windows {
			balance, usage := 97.0, 1.0
			if i < len(firstHours) {
				balance, usage = firstHours[i].balance, firstHours[i].usage
			}

			require.Equal(t, balance, window.BalanceAtStart, "hour %d", i)
			require.Zero(t, window.OverageAtStart)
			require.Equal(t, usage, window.UsageInPeriod, "hour %d", i)
		}

		t.Run("hourly openings in Kathmandu", func(t *testing.T) {
			zone, err := time.LoadLocation("Asia/Kathmandu")
			require.NoError(t, err)
			from := start.Add(15 * time.Minute)
			to := from.Add(3 * time.Hour)
			windows, _, err := connector.GetEntitlementBalanceHistory(ctx, owner, meteredentitlement.BalanceHistoryParams{
				From: &from, To: &to, WindowSize: meteredentitlement.WindowSizeHour, WindowTimeZone: *zone,
			})
			require.NoError(t, err)
			require.Len(t, windows, 3)
			for i, want := range []struct{ balance, usage float64 }{{100, 2}, {98, 2}, {98, 3}} {
				require.Equal(t, from.Add(time.Duration(i)*time.Hour), windows[i].From.UTC())
				require.Equal(t, want.balance, windows[i].BalanceAtStart)
				require.Equal(t, want.usage, windows[i].UsageInPeriod)
			}
		})

		t.Run("a reset starts a new distinct count", func(t *testing.T) {
			// The hourly value occurs on both sides of this mid-window reset.
			reset := start.Add(360*time.Hour + 10*time.Minute)
			_, err := connector.ResetEntitlementUsage(ctx, owner, meteredentitlement.ResetEntitlementUsageParams{At: reset})
			require.NoError(t, err)
			before := len(deps.streamingConnector.MeterQueries())
			windows, _, err := connector.GetEntitlementBalanceHistory(ctx, owner, meteredentitlement.BalanceHistoryParams{
				From: &start, To: lo.ToPtr(start.Add(363 * time.Hour)), WindowSize: meteredentitlement.WindowSizeHour, WindowTimeZone: *time.UTC,
			})
			require.NoError(t, err)
			require.Len(t, windows, 363)
			var periodStarts []time.Time
			for _, q := range deps.streamingConnector.MeterQueries()[before:] {
				if len(q.UniqueCountAt) > 0 {
					periodStarts = append(periodStarts, q.From.UTC())
				}
			}

			require.ElementsMatch(t, []time.Time{start, reset}, periodStarts)
			require.Equal(t, 97.0, windows[360].BalanceAtStart)
			require.Zero(t, windows[360].OverageAtStart)
			for _, window := range windows[361:] {
				require.Zero(t, window.BalanceAtStart)
				require.Equal(t, 1.0, window.OverageAtStart)
			}
		})
	})

	t.Run("window opening overage", func(t *testing.T) {
		type opening struct{ balance, overage float64 }
		type event struct {
			minute int
			value  float64
		}
		original, err := deps.meterAdapter.GetMeterByIDOrSlug(t.Context(), meter.GetMeterInput{Namespace: namespace, IDOrSlug: deps.meterID})
		require.NoError(t, err)
		defer func() { require.NoError(t, deps.meterAdapter.ReplaceMeters(t.Context(), []meter.Meter{original})) }()
		for _, tc := range []struct {
			name        string
			grantAt     time.Duration
			amount      float64
			aggregation meter.MeterAggregation
			events      []event
			want        []opening
			windowUsage []float64
		}{
			{
				aggregation: meter.MeterAggregationSum,
				name:        "overage accrues within a segment",
				amount:      200,
				events:      []event{{15, 210}, {105, 35}},
				want:        []opening{{200, 0}, {0, 10}, {0, 45}},
				windowUsage: []float64{210, 35, 0},
			},
			{
				aggregation: meter.MeterAggregationSum,
				name:        "grant covers overage on a window boundary",
				grantAt:     time.Hour,
				amount:      100,
				events:      []event{{15, 30}, {105, 10}},
				want:        []opening{{0, 0}, {100, 30}, {60, 0}},
				windowUsage: []float64{30, 10, 0},
			},
			{
				aggregation: meter.MeterAggregationSum,
				name:        "grant covers overage between window boundaries",
				grantAt:     90 * time.Minute,
				amount:      100,
				events:      []event{{15, 30}, {105, 10}},
				want:        []opening{{0, 0}, {0, 30}, {60, 0}},
				windowUsage: []float64{30, 10, 0},
			},
			{
				aggregation: meter.MeterAggregationSum,
				name:        "grant covers overage without new usage",
				grantAt:     90 * time.Minute,
				amount:      100,
				events:      []event{{15, 30}},
				want:        []opening{{0, 0}, {0, 30}, {70, 0}},
				windowUsage: []float64{30, 0, 0},
			},
			{
				name:        "latest reading falls, stays through an empty hour, then reaches zero",
				aggregation: meter.MeterAggregationLatest,
				grantAt:     time.Hour,
				amount:      100,
				events:      []event{{15, 30}, {105, 30}, {135, 10}, {255, 0}},
				want:        []opening{{0, 0}, {100, 30}, {40, 0}, {60, 0}, {60, 0}, {70, 0}},
				windowUsage: []float64{30, 30, 10, 0, 0, 0},
			},
			{
				name:        "distinct values repeat across grant and window boundaries",
				aggregation: meter.MeterAggregationUniqueCount,
				grantAt:     90 * time.Minute,
				amount:      100,
				events:      []event{{15, 4}, {105, 4}, {135, 4}, {150, 5}},
				want:        []opening{{0, 0}, {0, 1}, {99, 0}, {98, 0}, {98, 0}},
				windowUsage: []float64{1, 1, 2, 0, 0},
			},
			{
				name:        "count consumes one unit per event",
				aggregation: meter.MeterAggregationCount,
				grantAt:     time.Hour,
				amount:      100,
				events:      []event{{15, 30}, {105, 30}, {135, 10}},
				want:        []opening{{0, 0}, {100, 1}, {98, 0}, {97, 0}},
				windowUsage: []float64{1, 1, 1, 0},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Given one grant and usage that can exceed the available balance.
				ctx := t.Context()
				m := original
				m.Aggregation = tc.aggregation
				if tc.aggregation == meter.MeterAggregationCount {
					m.ValueProperty = nil
				}

				require.NoError(t, deps.meterAdapter.ReplaceMeters(ctx, []meter.Meter{m}))
				start := getAnchor(t)
				deps.streamingConnector.Reset()
				name := testutils.NameGenerator.Generate()
				customer := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, name.Key, name.Name)
				input := getEntitlement(t, feat, customer.GetUsageAttribution())
				input.MeasureUsageFrom = &start
				ent, err := deps.entitlementRepo.CreateEntitlement(ctx, input)
				require.NoError(t, err)
				owner := models.NamespacedID{Namespace: namespace, ID: ent.ID}
				_, err = deps.creditConnector.CreateGrant(ctx, owner, credit.CreateGrantInput{
					Amount:      tc.amount,
					EffectiveAt: start.Add(tc.grantAt),
				})
				require.NoError(t, err)
				for _, event := range tc.events {
					deps.streamingConnector.AddSimpleEvent(meterSlug, event.value, start.Add(time.Duration(event.minute)*time.Minute))
				}

				// When reading the hourly history, include an empty hour after the last event.
				params := meteredentitlement.BalanceHistoryParams{
					From:           &start,
					To:             lo.ToPtr(start.Add(time.Duration(len(tc.want)) * time.Hour)),
					WindowSize:     meteredentitlement.WindowSizeHour,
					WindowTimeZone: *time.UTC,
				}
				windows, history, err := connector.GetEntitlementBalanceHistory(ctx, owner, params)
				require.NoError(t, err)

				// Then each window reports the opening balance and any overage carried into it.
				require.Len(t, windows, len(tc.want))
				for i, want := range tc.want {
					at := start.Add(time.Duration(i) * time.Hour)
					assert.True(t, at.Equal(windows[i].From))
					assert.Equal(t, tc.windowUsage[i], windows[i].UsageInPeriod)
					assert.Equal(t, want, opening{windows[i].BalanceAtStart, windows[i].OverageAtStart}, "window at hour %d", i)
				}

				if tc.aggregation == meter.MeterAggregationLatest {
					// The engine burns both the pre-grant overage and the new reading.
					point, err := connector.GetEntitlementBalance(ctx, owner, windows[2].From)
					require.NoError(t, err)
					assert.Equal(t, opening{point.Balance, point.Overage}, opening{windows[2].BalanceAtStart, windows[2].OverageAtStart})
				}

				point, err := connector.GetEntitlementBalance(ctx, owner, windows[len(windows)-1].From)
				require.NoError(t, err)
				assert.Equal(t, tc.want[len(tc.want)-1], opening{point.Balance, point.Overage})
				segments := history.Segments()
				require.NotEmpty(t, segments)
				assert.Equal(t, tc.want[len(tc.want)-1].overage, segments[len(segments)-1].Overage)
				if tc.aggregation == meter.MeterAggregationLatest || tc.aggregation == meter.MeterAggregationUniqueCount {
					// Starting the request partway through the grant must preserve the window openings.
					params.From = lo.ToPtr(start.Add(3*time.Hour + 5*time.Minute))
					suffix, burnDown, err := connector.GetEntitlementBalanceHistory(ctx, owner, params)
					require.NoError(t, err)
					require.Len(t, suffix, len(tc.want)-3)
					require.NotEmpty(t, burnDown.Segments())
					assert.True(t, burnDown.Segments()[0].From.Equal(start.Add(3*time.Hour)))
					for i, window := range suffix {
						assert.Equal(t, tc.want[3+i], opening{window.BalanceAtStart, window.OverageAtStart})
					}
				}
			})
		}
	})

	tt := []struct {
		name string
		run  func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies)
	}{
		{
			name: "Should return windowed history",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				inp.MeasureUsageFrom = &startTime
				ent, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				queryTime := startTime.Add(time.Hour * 12)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*2).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*3).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*5).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 1100, startTime.Add(time.Hour*8).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, queryTime.Add(-time.Second))

				// issue grants
				// grant at start
				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     ent.ID,
					Namespace:   namespace,
					Amount:      10000,
					Priority:    1,
					EffectiveAt: startTime,
					ExpiresAt:   lo.ToPtr(startTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				// grant falling on 3h window
				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     ent.ID,
					Namespace:   namespace,
					Amount:      10000,
					Priority:    1,
					EffectiveAt: startTime.Add(time.Hour * 3),
					ExpiresAt:   lo.ToPtr(startTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				// grant between windows
				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     ent.ID,
					Namespace:   namespace,
					Amount:      10000,
					Priority:    1,
					EffectiveAt: startTime.Add(time.Hour * 5).Add(time.Minute * 30),
					ExpiresAt:   lo.ToPtr(startTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				t.Run("Should return correct value for the entire period", func(t *testing.T) {
					windowedHistory, burndownHistory, err := connector.GetEntitlementBalanceHistory(ctx, models.NamespacedID{Namespace: namespace, ID: ent.ID}, meteredentitlement.BalanceHistoryParams{
						From:           &startTime,
						To:             &queryTime,
						WindowTimeZone: *time.UTC,
						WindowSize:     meteredentitlement.WindowSizeHour,
					})
					require.NoError(t, err)

					assert.Len(t, windowedHistory, 12)

					// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Minute))
					assert.Equal(t, 100.0, windowedHistory[0].UsageInPeriod)
					assert.Equal(t, 10000.0, windowedHistory[0].BalanceAtStart)
					assert.Equal(t, 9900.0, windowedHistory[1].BalanceAtStart)
					assert.Zero(t, startTime.Add(time.Hour).Compare(windowedHistory[1].From))
					// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*2).Add(time.Minute))
					assert.Equal(t, 100.0, windowedHistory[2].UsageInPeriod)
					assert.Equal(t, 9900.0, windowedHistory[2].BalanceAtStart)
					// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*3).Add(time.Minute))
					assert.Equal(t, 100.0, windowedHistory[3].UsageInPeriod)
					assert.Equal(t, 19800.0, windowedHistory[3].BalanceAtStart)
					assert.Equal(t, 19700.0, windowedHistory[4].BalanceAtStart)
					// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*5).Add(time.Minute))
					assert.Equal(t, 100.0, windowedHistory[5].UsageInPeriod)
					assert.Equal(t, 19700.0, windowedHistory[5].BalanceAtStart) // even though EffectiveAt: startTime.Add(time.Hour * 5).Add(time.Minute * 30) grant happens here, it is only recognized at the next window
					assert.Equal(t, 29600.0, windowedHistory[6].BalanceAtStart)
					assert.Equal(t, 29600.0, windowedHistory[7].BalanceAtStart)
					// deps.streaming.AddSimpleEvent(meterSlug, 1100, startTime.Add(time.Hour*8).Add(time.Minute))
					assert.Equal(t, 1100.0, windowedHistory[8].UsageInPeriod)
					assert.Equal(t, 29600.0, windowedHistory[8].BalanceAtStart)
					assert.Equal(t, 28500.0, windowedHistory[9].BalanceAtStart)
					// deps.streaming.AddSimpleEvent(meterSlug, 100, queryTime.Add(-time.Second))
					assert.Equal(t, 100.0, windowedHistory[11].UsageInPeriod)
					assert.Equal(t, 28500.0, windowedHistory[11].BalanceAtStart)

					// check returned burndownhistory
					segments := burndownHistory.Segments()
					assert.Len(t, segments, 3)
				})

				t.Run("Should truncate input period to meter window size", func(t *testing.T) {
					windowedHistory, burndownHistory, err := connector.GetEntitlementBalanceHistory(ctx, models.NamespacedID{Namespace: namespace, ID: ent.ID}, meteredentitlement.BalanceHistoryParams{
						From:           lo.ToPtr(startTime.Add(2 * time.Second)),
						To:             lo.ToPtr(queryTime.Add(-2 * time.Second)),
						WindowTimeZone: *time.UTC,
						WindowSize:     meteredentitlement.WindowSizeHour,
					})
					require.NoError(t, err)

					assert.Len(t, windowedHistory, 12)

					// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Minute))
					assert.Equal(t, 100.0, windowedHistory[0].UsageInPeriod)
					assert.Equal(t, 10000.0, windowedHistory[0].BalanceAtStart)
					assert.Equal(t, 9900.0, windowedHistory[1].BalanceAtStart)
					assert.Zero(t, startTime.Add(time.Hour).Compare(windowedHistory[1].From))
					// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*2).Add(time.Minute))
					assert.Equal(t, 100.0, windowedHistory[2].UsageInPeriod)
					assert.Equal(t, 9900.0, windowedHistory[2].BalanceAtStart)
					// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*3).Add(time.Minute))
					assert.Equal(t, 100.0, windowedHistory[3].UsageInPeriod)
					assert.Equal(t, 19800.0, windowedHistory[3].BalanceAtStart)
					assert.Equal(t, 19700.0, windowedHistory[4].BalanceAtStart)
					// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*5).Add(time.Minute))
					assert.Equal(t, 100.0, windowedHistory[5].UsageInPeriod)
					assert.Equal(t, 19700.0, windowedHistory[5].BalanceAtStart) // even though EffectiveAt: startTime.Add(time.Hour * 5).Add(time.Minute * 30) grant happens here, it is only recognized at the next window
					assert.Equal(t, 29600.0, windowedHistory[6].BalanceAtStart)
					assert.Equal(t, 29600.0, windowedHistory[7].BalanceAtStart)
					// deps.streaming.AddSimpleEvent(meterSlug, 1100, startTime.Add(time.Hour*8).Add(time.Minute))
					assert.Equal(t, 1100.0, windowedHistory[8].UsageInPeriod)
					assert.Equal(t, 29600.0, windowedHistory[8].BalanceAtStart)
					assert.Equal(t, 28500.0, windowedHistory[9].BalanceAtStart)
					// deps.streaming.AddSimpleEvent(meterSlug, 100, queryTime.Add(-time.Second))
					assert.Equal(t, 100.0, windowedHistory[11].UsageInPeriod)
					assert.Equal(t, 28500.0, windowedHistory[11].BalanceAtStart)

					// check returned burndownhistory
					segments := burndownHistory.Segments()
					assert.Len(t, segments, 3)
				})

				t.Run("Should return correct value if the queried period doesn't coincide with history breakpoints", func(t *testing.T) {
					windowedHistory, burndownHistory, err := connector.GetEntitlementBalanceHistory(ctx, models.NamespacedID{Namespace: namespace, ID: ent.ID}, meteredentitlement.BalanceHistoryParams{
						From:           lo.ToPtr(startTime.Add(time.Hour)),
						To:             &queryTime,
						WindowTimeZone: *time.UTC,
						WindowSize:     meteredentitlement.WindowSizeHour,
					})
					require.NoError(t, err)

					// check returned burndownhistory
					segments := burndownHistory.Segments()
					assert.Len(t, segments, 3)

					assert.Zero(t, segments[0].From.Compare(startTime.Add(time.Hour)))
					assert.Equal(t, 9900.0, segments[0].BalanceAtStart.Balance())

					// check windowed history
					assert.Len(t, windowedHistory, 11)

					assert.Zero(t, startTime.Add(time.Hour).Compare(windowedHistory[0].From))
					assert.Equal(t, 9900.0, windowedHistory[0].BalanceAtStart)
					// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*2).Add(time.Minute))
					assert.Equal(t, 100.0, windowedHistory[1].UsageInPeriod)
					assert.Equal(t, 9900.0, windowedHistory[1].BalanceAtStart)
					// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*3).Add(time.Minute))
					assert.Equal(t, 100.0, windowedHistory[2].UsageInPeriod)
					assert.Equal(t, 19800.0, windowedHistory[2].BalanceAtStart)
					assert.Equal(t, 19700.0, windowedHistory[3].BalanceAtStart)
					// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*5).Add(time.Minute))
					assert.Equal(t, 100.0, windowedHistory[4].UsageInPeriod)
					assert.Equal(t, 19700.0, windowedHistory[4].BalanceAtStart) // even though EffectiveAt: startTime.Add(time.Hour * 5).Add(time.Minute * 30) grant happens here, it is only recognized at the next window
					assert.Equal(t, 29600.0, windowedHistory[5].BalanceAtStart)
					assert.Equal(t, 29600.0, windowedHistory[6].BalanceAtStart)
					// deps.streaming.AddSimpleEvent(meterSlug, 1100, startTime.Add(time.Hour*8).Add(time.Minute))
					assert.Equal(t, 1100.0, windowedHistory[7].UsageInPeriod)
					assert.Equal(t, 29600.0, windowedHistory[7].BalanceAtStart)
					assert.Equal(t, 28500.0, windowedHistory[8].BalanceAtStart)
					// deps.streaming.AddSimpleEvent(meterSlug, 100, queryTime.Add(-time.Second))
					assert.Equal(t, 100.0, windowedHistory[10].UsageInPeriod)
					assert.Equal(t, 28500.0, windowedHistory[10].BalanceAtStart)
				})
			},
		},
		{
			name: "If start time is not specified we are defaulting to the last reset",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				inp.MeasureUsageFrom = &startTime
				ent, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				// grant at start
				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     ent.ID,
					Namespace:   namespace,
					Amount:      10000,
					Priority:    1,
					EffectiveAt: startTime,
					ExpiresAt:   lo.ToPtr(startTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Minute))

				// let's do a reset
				resetTime := startTime.Add(time.Hour * 2)
				_, err = connector.ResetEntitlementUsage(ctx,
					models.NamespacedID{Namespace: namespace, ID: ent.ID},
					meteredentitlement.ResetEntitlementUsageParams{
						At:           resetTime,
						RetainAnchor: true,
					},
				)
				require.NoError(t, err)

				queryTime := startTime.Add(time.Hour * 12)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*2).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*3).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*5).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 1100, startTime.Add(time.Hour*8).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, queryTime.Add(-time.Second))

				// grant after the reset
				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     ent.ID,
					Namespace:   namespace,
					Amount:      10000,
					Priority:    1,
					EffectiveAt: resetTime,
					ExpiresAt:   lo.ToPtr(startTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				windowedHistory, burndownHistory, err := connector.GetEntitlementBalanceHistory(ctx, models.NamespacedID{Namespace: namespace, ID: ent.ID}, meteredentitlement.BalanceHistoryParams{
					To:             &queryTime,
					WindowTimeZone: *time.UTC,
					WindowSize:     meteredentitlement.WindowSizeHour,
				})
				require.NoError(t, err)

				assert.Len(t, windowedHistory, 10)

				// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*2).Add(time.Minute))
				assert.Equal(t, 100.0, windowedHistory[0].UsageInPeriod)
				assert.Equal(t, 10000.0, windowedHistory[0].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*3).Add(time.Minute))
				assert.Equal(t, 100.0, windowedHistory[1].UsageInPeriod)
				assert.Equal(t, 9900.0, windowedHistory[1].BalanceAtStart)
				assert.Equal(t, 9800.0, windowedHistory[2].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*5).Add(time.Minute))
				assert.Equal(t, 100.0, windowedHistory[3].UsageInPeriod)
				assert.Equal(t, 9800.0, windowedHistory[3].BalanceAtStart) // even though EffectiveAt: startTime.Add(time.Hour * 5).Add(time.Minute * 30) grant happens here, it is only recognized at the next window
				assert.Equal(t, 9700.0, windowedHistory[4].BalanceAtStart)
				assert.Equal(t, 9700.0, windowedHistory[5].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 1100, startTime.Add(time.Hour*8).Add(time.Minute))
				assert.Equal(t, 1100.0, windowedHistory[6].UsageInPeriod)
				assert.Equal(t, 9700.0, windowedHistory[6].BalanceAtStart)
				assert.Equal(t, 8600.0, windowedHistory[7].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 100, queryTime.Add(-time.Second))
				assert.Equal(t, 100.0, windowedHistory[9].UsageInPeriod)
				assert.Equal(t, 8600.0, windowedHistory[9].BalanceAtStart)

				// check returned burndownhistory
				segments := burndownHistory.Segments()
				assert.Len(t, segments, 1)
			},
		},
		{
			name: "If start time is not specified we are defaulting to NEXT WINDOW after start of measurement if there were no manual resets",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				inp.MeasureUsageFrom = &startTime
				ent, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				// grant at start
				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     ent.ID,
					Namespace:   namespace,
					Amount:      10000,
					Priority:    1,
					EffectiveAt: startTime,
					ExpiresAt:   lo.ToPtr(startTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				// grant again later
				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     ent.ID,
					Namespace:   namespace,
					Amount:      10000,
					Priority:    1,
					EffectiveAt: startTime.Add(time.Hour * 2),
					ExpiresAt:   lo.ToPtr(startTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Minute))

				queryTime := startTime.Add(time.Hour * 12)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*2).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*3).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*5).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 1100, startTime.Add(time.Hour*8).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, queryTime.Add(-time.Second))

				windowedHistory, burndownHistory, err := connector.GetEntitlementBalanceHistory(ctx, models.NamespacedID{Namespace: namespace, ID: ent.ID}, meteredentitlement.BalanceHistoryParams{
					To:             &queryTime,
					WindowTimeZone: *time.UTC,
					WindowSize:     meteredentitlement.WindowSizeHour,
				})
				require.NoError(t, err)

				assert.Len(t, windowedHistory, 12)

				// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Minute))
				assert.Equal(t, 100.0, windowedHistory[0].UsageInPeriod)
				assert.Equal(t, 10000.0, windowedHistory[0].BalanceAtStart)
				assert.Equal(t, 0.0, windowedHistory[1].UsageInPeriod)
				assert.Equal(t, 9900.0, windowedHistory[1].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*2).Add(time.Minute))
				assert.Equal(t, 100.0, windowedHistory[2].UsageInPeriod)
				assert.Equal(t, 19900.0, windowedHistory[2].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*3).Add(time.Minute))
				assert.Equal(t, 100.0, windowedHistory[3].UsageInPeriod)
				assert.Equal(t, 19800.0, windowedHistory[3].BalanceAtStart)
				assert.Equal(t, 19700.0, windowedHistory[4].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*5).Add(time.Minute))
				assert.Equal(t, 100.0, windowedHistory[5].UsageInPeriod)
				assert.Equal(t, 19700.0, windowedHistory[5].BalanceAtStart)
				assert.Equal(t, 19600.0, windowedHistory[6].BalanceAtStart)
				assert.Equal(t, 19600.0, windowedHistory[7].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 1100, startTime.Add(time.Hour*8).Add(time.Minute))
				assert.Equal(t, 1100.0, windowedHistory[8].UsageInPeriod)
				assert.Equal(t, 19600.0, windowedHistory[8].BalanceAtStart)
				assert.Equal(t, 18500.0, windowedHistory[9].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 100, queryTime.Add(-time.Second))
				assert.Equal(t, 100.0, windowedHistory[11].UsageInPeriod)
				assert.Equal(t, 18500.0, windowedHistory[11].BalanceAtStart)

				// check returned burndownhistory
				segments := burndownHistory.Segments()
				assert.Len(t, segments, 2)
			},
		},
		{
			name: "If start time is not specified we are defaulting to NEXT WINDOWED after start of measurement if there were no manual resets and measurement starts not at a window boundary",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				startOfMeasurement := startTime.Add(time.Minute * 29)
				inp.MeasureUsageFrom = lo.ToPtr(startOfMeasurement)
				ent, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				// grant at start
				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     ent.ID,
					Namespace:   namespace,
					Amount:      10000,
					Priority:    1,
					EffectiveAt: startOfMeasurement,
					ExpiresAt:   lo.ToPtr(startTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				// grant again later
				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     ent.ID,
					Namespace:   namespace,
					Amount:      10000,
					Priority:    1,
					EffectiveAt: startTime.Add(time.Hour * 2),
					ExpiresAt:   lo.ToPtr(startTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startOfMeasurement.Add(time.Minute))

				queryTime := startTime.Add(time.Hour * 12)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*2).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*3).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*5).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 1100, startTime.Add(time.Hour*8).Add(time.Minute))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, queryTime.Add(-time.Second))

				windowedHistory, burndownHistory, err := connector.GetEntitlementBalanceHistory(ctx, models.NamespacedID{Namespace: namespace, ID: ent.ID}, meteredentitlement.BalanceHistoryParams{
					To:             &queryTime,
					WindowTimeZone: *time.UTC,
					WindowSize:     meteredentitlement.WindowSizeHour,
				})
				require.NoError(t, err)

				assert.Len(t, windowedHistory, 11)

				// deps.streaming.AddSimpleEvent(meterSlug, 100, startOfMeasurement.Add(time.Minute))
				assert.Equal(t, startTime.Add(time.Hour), windowedHistory[0].From.UTC())
				assert.Equal(t, 0.0, windowedHistory[0].UsageInPeriod)
				assert.Equal(t, 9900.0, windowedHistory[0].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*2).Add(time.Minute))
				assert.Equal(t, startTime.Add(time.Hour*2), windowedHistory[1].From.UTC())
				assert.Equal(t, 100.0, windowedHistory[1].UsageInPeriod)
				assert.Equal(t, 19900.0, windowedHistory[1].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*3).Add(time.Minute))
				assert.Equal(t, 100.0, windowedHistory[2].UsageInPeriod)
				assert.Equal(t, 19800.0, windowedHistory[2].BalanceAtStart)
				assert.Equal(t, 19700.0, windowedHistory[3].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*5).Add(time.Minute))
				assert.Equal(t, 100.0, windowedHistory[4].UsageInPeriod)
				assert.Equal(t, 19700.0, windowedHistory[4].BalanceAtStart)
				assert.Equal(t, 19600.0, windowedHistory[5].BalanceAtStart)
				assert.Equal(t, 19600.0, windowedHistory[6].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 1100, startTime.Add(time.Hour*8).Add(time.Minute))
				assert.Equal(t, 1100.0, windowedHistory[7].UsageInPeriod)
				assert.Equal(t, 19600.0, windowedHistory[7].BalanceAtStart)
				assert.Equal(t, 18500.0, windowedHistory[8].BalanceAtStart)
				// deps.streaming.AddSimpleEvent(meterSlug, 100, queryTime.Add(-time.Second))
				assert.Equal(t, 100.0, windowedHistory[10].UsageInPeriod)
				assert.Equal(t, 18500.0, windowedHistory[10].BalanceAtStart)

				// check returned burndownhistory
				segments := burndownHistory.Segments()
				assert.Len(t, segments, 2)
			},
		},
		{
			name: "Should return history if WINDOWSIZE and entitlements events dont align",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)

				randName := testutils.NameGenerator.Generate()

				// create customer and subject
				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				// create entitlement in db
				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				inp.MeasureUsageFrom = &startTime
				ent, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				// We'll query with WINDOWSIZE_DAY, so lets use 12h precision for the different events

				// grant at start
				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     ent.ID,
					Namespace:   namespace,
					Amount:      10000,
					Priority:    1,
					EffectiveAt: startTime,
					ExpiresAt:   lo.ToPtr(startTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				// register usage for meter & feature
				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour))

				// let's do a reset
				resetTime := startTime.Add(time.Hour * 12)
				_, err = connector.ResetEntitlementUsage(ctx,
					models.NamespacedID{Namespace: namespace, ID: ent.ID},
					meteredentitlement.ResetEntitlementUsageParams{
						At:           resetTime,
						RetainAnchor: true,
					},
				)
				require.NoError(t, err)

				queryTime := startTime.AddDate(0, 0, 2)

				// This event arrives after the reset cached the old period's usage.
				deps.streamingConnector.AddSimpleEvent(meterSlug, 500, startTime.Add(time.Hour*11), streamingtestutils.WithStoredAt(clock.Now()))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 300, startTime.Add(time.Hour*18))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 1100, startTime.Add(time.Hour*25))

				// grant after the reset
				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     ent.ID,
					Namespace:   namespace,
					Amount:      7000,
					Priority:    1,
					EffectiveAt: resetTime,
					ExpiresAt:   lo.ToPtr(startTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				windowedHistory, burndownHistory, err := connector.GetEntitlementBalanceHistory(ctx, models.NamespacedID{Namespace: namespace, ID: ent.ID}, meteredentitlement.BalanceHistoryParams{
					To:             &queryTime,
					From:           lo.ToPtr(startTime),
					WindowTimeZone: *time.UTC,
					WindowSize:     meteredentitlement.WindowSizeDay,
				})
				require.NoError(t, err)

				// check returned burndownhistory
				segments := burndownHistory.Segments()
				require.Len(t, segments, 3)
				assert.True(t, segments[0].TerminationReasons.UsageReset)
				assert.True(t, segments[1].TerminationReasons.Rollover)
				assert.Equal(t, resetTime, segments[1].From)
				assert.Equal(t, resetTime, segments[1].To)
				assert.False(t, segments[2].TerminationReasons.Rollover)

				assert.Len(t, windowedHistory, 2)

				// First Day
				assert.Equal(t, 900.0, windowedHistory[0].UsageInPeriod)
				assert.Equal(t, 10000.0, windowedHistory[0].BalanceAtStart)
				// Second Day
				assert.Equal(t, 1100.0, windowedHistory[1].UsageInPeriod)
				assert.Equal(t, 6700.0, windowedHistory[1].BalanceAtStart)
			},
		},
		{
			name: "Should align windows to the requested time zone",
			run: func(t *testing.T, connector meteredentitlement.Connector, deps *dependencies) {
				ctx := t.Context()
				startTime := getAnchor(t)

				randName := testutils.NameGenerator.Generate()

				cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

				inp := getEntitlement(t, feat, cust.GetUsageAttribution())
				inp.MeasureUsageFrom = &startTime
				ent, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
				require.NoError(t, err)

				_, err = deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
					OwnerID:     ent.ID,
					Namespace:   namespace,
					Amount:      10000,
					Priority:    1,
					EffectiveAt: startTime,
					ExpiresAt:   lo.ToPtr(startTime.AddDate(0, 0, 3)),
				})
				require.NoError(t, err)

				// given the range is given in UTC while windows are requested in a UTC+9 zone
				// without DST, so local midnights fall at 15:00 UTC
				tokyo, err := time.LoadLocation("Asia/Tokyo")
				require.NoError(t, err)

				deps.streamingConnector.AddSimpleEvent(meterSlug, 100, startTime.Add(time.Hour*16))
				deps.streamingConnector.AddSimpleEvent(meterSlug, 300, startTime.Add(time.Hour*40))

				queryTime := startTime.AddDate(0, 0, 2)

				// when querying daily windows in that zone
				windowedHistory, _, err := connector.GetEntitlementBalanceHistory(ctx, models.NamespacedID{Namespace: namespace, ID: ent.ID}, meteredentitlement.BalanceHistoryParams{
					From:           &startTime,
					To:             &queryTime,
					WindowTimeZone: *tokyo,
					WindowSize:     meteredentitlement.WindowSizeDay,
				})
				require.NoError(t, err)

				// then windows start at local midnight and the local day before measurement began is dropped
				require.Len(t, windowedHistory, 2)
				assert.True(t, startTime.Add(time.Hour*15).Equal(windowedHistory[0].From))
				assert.True(t, startTime.Add(time.Hour*39).Equal(windowedHistory[0].To))
				assert.Equal(t, 100.0, windowedHistory[0].UsageInPeriod)
				assert.Equal(t, 10000.0, windowedHistory[0].BalanceAtStart)
				assert.True(t, startTime.Add(time.Hour*39).Equal(windowedHistory[1].From))
				assert.Equal(t, 300.0, windowedHistory[1].UsageInPeriod)
				assert.Equal(t, 9900.0, windowedHistory[1].BalanceAtStart)
			},
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			deps.streamingConnector.Reset()
			tc.run(t, connector, deps)
		})
	}
}

// countingUsageCache detects calls even when the cache would immediately pass through.
type countingUsageCache struct {
	cache.Service
	calls int
}

func (c *countingUsageCache) QueryMeter(ctx context.Context, input cache.QueryMeterInput) ([]meter.MeterQueryRow, error) {
	c.calls++
	return c.Service.QueryMeter(ctx, input)
}

func TestBalanceSnapshotEligibilitySkipsDatabaseWork(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		aggregation           meter.MeterAggregation
		extraGrantAfter       *time.Duration
		shadow                bool
		expectedSnapshotAfter *time.Duration
		writeOutcome          creditmetrics.WriteOutcome
	}{
		{
			name:            "latest aggregation",
			writeOutcome:    creditmetrics.WriteOutcomeUnsupported,
			aggregation:     meter.MeterAggregationLatest,
			extraGrantAfter: lo.ToPtr(24 * time.Hour),
		},
		{
			name:         "only the starting checkpoint",
			writeOutcome: creditmetrics.WriteOutcomeNoBreakpoint,
			aggregation:  meter.MeterAggregationSum,
		},
		{
			name:            "breakpoint after cutoff",
			writeOutcome:    creditmetrics.WriteOutcomeAfterCutoff,
			aggregation:     meter.MeterAggregationSum,
			extraGrantAfter: lo.ToPtr(9 * 24 * time.Hour),
		},
		{
			name:                  "breakpoint exactly at cutoff",
			writeOutcome:          creditmetrics.WriteOutcomeSaved,
			aggregation:           meter.MeterAggregationSum,
			extraGrantAfter:       lo.ToPtr(3 * 24 * time.Hour),
			expectedSnapshotAfter: lo.ToPtr(3 * 24 * time.Hour),
		},
		{
			name:            "shadow read with eligible breakpoint",
			writeOutcome:    creditmetrics.WriteOutcomeReadOnly,
			aggregation:     meter.MeterAggregationSum,
			extraGrantAfter: lo.ToPtr(24 * time.Hour),
			shadow:          true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given a real entitlement whose grant timing controls the available history breakpoints.
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			at := start.Add(10 * 24 * time.Hour)
			clock.FreezeTime(at)
			defer clock.UnFreeze()
			_, deps := setupConnector(t)
			defer deps.Teardown()
			met, err := deps.meterAdapter.GetMeterByIDOrSlug(t.Context(), meter.GetMeterInput{Namespace: namespace, IDOrSlug: deps.meterID})
			require.NoError(t, err)
			met.Aggregation = tc.aggregation
			require.NoError(t, deps.meterAdapter.ReplaceMeters(t.Context(), []meter.Meter{met}))
			feat, err := deps.featureRepo.CreateFeature(t.Context(), feature.CreateFeatureInputs{
				Namespace: namespace,
				Name:      "snapshot-eligibility",
				Key:       "snapshot-eligibility",
				MeterID:   &deps.meterID,
			})
			require.NoError(t, err)
			cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, "snapshot-customer", "Snapshot customer")
			input := entitlement.CreateEntitlementRepoInputs{
				Namespace:        namespace,
				FeatureID:        feat.ID,
				FeatureKey:       feat.Key,
				UsageAttribution: cust.GetUsageAttribution(),
				MeasureUsageFrom: &start,
				EntitlementType:  entitlement.EntitlementTypeMetered,
				IssueAfterReset:  lo.ToPtr(0.0),
				IsSoftLimit:      lo.ToPtr(false),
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
			grantTimes := []time.Time{start}
			if tc.extraGrantAfter != nil {
				grantTimes = append(grantTimes, start.Add(*tc.extraGrantAfter))
			}

			for _, grantAt := range grantTimes {
				_, err := deps.grantRepo.CreateGrant(t.Context(), grant.RepoCreateInput{
					OwnerID:     ent.ID,
					Namespace:   namespace,
					Amount:      100,
					EffectiveAt: grantAt,
					ExpiresAt:   lo.ToPtr(start.AddDate(1, 0, 0)),
				})
				require.NoError(t, err)
			}

			deps.streamingConnector.AddSimpleEvent(meterSlug, 20, start.Add(2*24*time.Hour))
			deps.streamingConnector.AddSimpleEvent(meterSlug, 30, start.Add(9*24*time.Hour+time.Minute))
			owners := &trackingCreditOwnerConnector{OwnerConnector: deps.ownerConnector}
			snapshots := &trackingCreditSnapshots{SnapshotService: deps.balanceSnapshotService}
			grants := &trackingSnapshotGrantRepo{Repo: deps.grantRepo}
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			snapshotMetrics, err := creditmetrics.NewSnapshots(provider.Meter("test"))
			require.NoError(t, err)
			credits := credit.NewCreditConnector(credit.CreditConnectorConfig{
				SnapshotMetrics:        snapshotMetrics,
				GrantRepo:              grants,
				BalanceSnapshotService: snapshots,
				OwnerConnector:         owners,
				StreamingConnector:     deps.streamingConnector,
				UsageCache:             deps.usageCache,
				Logger:                 testutils.NewDiscardLogger(t),
				Tracer:                 tracenoop.NewTracerProvider().Tracer("snapshot-eligibility"),
				Publisher:              eventbus.NewMock(t),
				TransactionManager:     enttx.NewCreator(deps.dbClient),
				Granularity:            time.Minute,
				SnapshotGracePeriod:    datetime.MustParseDuration(t, "P7D"),
			})

			// When calculating the same balance with and without checkpoint writes.
			baseline, err := credits.GetBalanceAt(credit.WithoutBalanceSnapshotWrites(t.Context()), ownerID, at)
			require.NoError(t, err)
			require.Zero(t, owners.periodLookups, "shadow reads use the already loaded entitlement periods")
			require.Zero(t, owners.locks)
			require.Zero(t, grants.transactions)
			require.Zero(t, snapshots.writes)
			ctx := t.Context()
			if tc.shadow {
				ctx = credit.WithoutBalanceSnapshotWrites(ctx)
			}

			result, err := credits.GetBalanceAt(ctx, ownerID, at)
			require.NoError(t, err)

			// Then eligibility changes only snapshot database work, not the calculated balance.
			require.Equal(t, baseline.Snapshot, result.Snapshot)
			expectedWrites := map[creditmetrics.WriteOutcome]int64{creditmetrics.WriteOutcomeReadOnly: 1}
			expectedWrites[tc.writeOutcome]++
			require.Equal(t, expectedWrites, snapshotWriteCounts(t, reader, ownerID, creditmetrics.WriteTriggerBalance))
			require.Zero(t, owners.periodLookups, "checkpoint eligibility uses the already loaded entitlement periods")
			if tc.extraGrantAfter == nil {
				require.Len(t, result.History.Segments(), 1)
			} else {
				require.GreaterOrEqual(t, len(result.History.Segments()), 2)
			}

			saved, err := deps.balanceSnapshotService.GetLatestValidAt(t.Context(), ownerID, at)
			if tc.expectedSnapshotAfter == nil {
				require.ErrorAs(t, err, new(*balance.NoSavedBalanceForOwnerError))
				require.Zero(t, grants.transactions)
				require.Zero(t, owners.locks)
				require.Zero(t, snapshots.writes)
			} else {
				require.NoError(t, err)
				require.True(t, start.Add(*tc.expectedSnapshotAfter).Equal(saved.At))
				require.Equal(t, 1, grants.transactions)
				require.Equal(t, 1, owners.locks)
				require.Equal(t, 1, snapshots.writes)

				resumed, err := credits.GetBalanceAt(credit.WithoutBalanceSnapshotWrites(t.Context()), ownerID, at)
				require.NoError(t, err)
				// Snapshot persistence can change the time location without changing the instant.
				result.Snapshot.Usage.Since = result.Snapshot.Usage.Since.UTC()
				resumed.Snapshot.Usage.Since = resumed.Snapshot.Usage.Since.UTC()
				require.Equal(t, result.Snapshot, resumed.Snapshot)

				t.Run("reset save counted after outer commit", func(t *testing.T) {
					// Given a reset nested inside a caller-owned transaction.
					reset := func(ctx context.Context) error {
						_, err := credits.ResetUsageForOwner(ctx, ownerID, credit.ResetUsageForOwnerParams{At: at})
						assert.Empty(t, snapshotWriteCounts(t, reader, ownerID, creditmetrics.WriteTriggerReset))

						return err
					}

					// When the caller rolls back, the previous snapshot stays current.
					manager := enttx.NewCreator(deps.dbClient)
					rollback := errors.New("roll back reset")
					err := transaction.RunWithNoValue(t.Context(), manager, func(ctx context.Context) error {
						if err := reset(ctx); err != nil {
							return err
						}

						return rollback
					})
					require.ErrorIs(t, err, rollback)
					require.Empty(t, snapshotWriteCounts(t, reader, ownerID, creditmetrics.WriteTriggerReset))
					afterRollback, err := snapshots.GetLatestValidAt(t.Context(), ownerID, at)
					require.NoError(t, err)
					require.True(t, saved.At.Equal(afterRollback.At))

					// Then a committed reset advances the snapshot and the counter together.
					require.NoError(t, transaction.RunWithNoValue(t.Context(), manager, reset))
					require.Equal(t, map[creditmetrics.WriteOutcome]int64{creditmetrics.WriteOutcomeSaved: 1},
						snapshotWriteCounts(t, reader, ownerID, creditmetrics.WriteTriggerReset))
					afterCommit, err := snapshots.GetLatestValidAt(t.Context(), ownerID, at)
					require.NoError(t, err)
					require.True(t, at.Equal(afterCommit.At))
				})
			}
		})
	}
}

func snapshotWriteCounts(t *testing.T, reader *sdkmetric.ManualReader, owner models.NamespacedID, trigger creditmetrics.WriteTrigger) map[creditmetrics.WriteOutcome]int64 {
	t.Helper()

	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &collected))
	counts := make(map[creditmetrics.WriteOutcome]int64)
	for _, scope := range collected.ScopeMetrics {
		for _, instrument := range scope.Metrics {
			if instrument.Name != "openmeter.credit.snapshot.writes" {
				continue
			}

			sum, ok := instrument.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, point := range sum.DataPoints {
				id, ok := point.Attributes.Value("entitlement_id")
				require.True(t, ok)
				require.Equal(t, owner.ID, id.AsString())
				ns, ok := point.Attributes.Value("owner_namespace")
				require.True(t, ok)
				require.Equal(t, owner.Namespace, ns.AsString())
				pointTrigger, _ := point.Attributes.Value("trigger")
				if pointTrigger.AsString() == string(trigger) {
					outcome, _ := point.Attributes.Value("outcome")
					counts[creditmetrics.WriteOutcome(outcome.AsString())] += point.Value
				}
			}
		}
	}

	return counts
}

type trackingSnapshotGrantRepo struct {
	grant.Repo
	transactions int
}

func (r *trackingSnapshotGrantRepo) Tx(ctx context.Context) (context.Context, transaction.Driver, error) {
	r.transactions++
	return r.Repo.Tx(ctx)
}
