package meteredentitlement_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/openmeterio/openmeter/openmeter/credit"
	credit_postgres_adapter "github.com/openmeterio/openmeter/openmeter/credit/adapter"
	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/engine"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	customeradapter "github.com/openmeterio/openmeter/openmeter/customer/adapter"
	customerservice "github.com/openmeterio/openmeter/openmeter/customer/service"
	enttx "github.com/openmeterio/openmeter/openmeter/ent/tx"
	"github.com/openmeterio/openmeter/openmeter/entitlement"
	entitlement_postgresadapter "github.com/openmeterio/openmeter/openmeter/entitlement/adapter"
	entitlementsubscriptionhook "github.com/openmeterio/openmeter/openmeter/entitlement/hooks/subscription"
	meteredentitlement "github.com/openmeterio/openmeter/openmeter/entitlement/metered"
	"github.com/openmeterio/openmeter/openmeter/meter"
	meteradapter "github.com/openmeterio/openmeter/openmeter/meter/mockadapter"
	productcatalog_postgresadapter "github.com/openmeterio/openmeter/openmeter/productcatalog/adapter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	cachetestutils "github.com/openmeterio/openmeter/openmeter/streaming/cache/testutils"
	streamingtestutils "github.com/openmeterio/openmeter/openmeter/streaming/testutils"
	subjectadapter "github.com/openmeterio/openmeter/openmeter/subject/adapter"
	subjectservice "github.com/openmeterio/openmeter/openmeter/subject/service"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/convert"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// To test late events well add events before and after execution
type inconsistentCreditConnector struct {
	credit.CreditConnector
	AddSimpleEvent func(meterSlug string, value float64, at time.Time, opts ...streamingtestutils.AddOption)
}

func (c *inconsistentCreditConnector) GetBalanceAt(ctx context.Context, ownerID models.NamespacedID, at time.Time) (engine.RunResult, error) {
	relevantTime := at.Add(-time.Minute)

	c.AddSimpleEvent(meterSlug, 5, relevantTime)
	res, err := c.CreditConnector.GetBalanceAt(ctx, ownerID, at)
	c.AddSimpleEvent(meterSlug, 5, relevantTime)

	return res, err
}

func (c *inconsistentCreditConnector) GetBalanceForPeriod(ctx context.Context, ownerID models.NamespacedID, period timeutil.ClosedPeriod) (engine.RunResult, error) {
	relevantTime := period.To.Add(-time.Minute)

	c.AddSimpleEvent(meterSlug, 5, relevantTime)
	res, err := c.CreditConnector.GetBalanceForPeriod(ctx, ownerID, period)
	c.AddSimpleEvent(meterSlug, 5, relevantTime)

	return res, err
}

func TestGetEntitlementBalanceConsistency(t *testing.T) {
	getEntitlement := func(t *testing.T, feature feature.Feature, usageAttribution streaming.CustomerUsageAttribution) entitlement.CreateEntitlementRepoInputs {
		t.Helper()
		input := entitlement.CreateEntitlementRepoInputs{
			Namespace:        namespace,
			FeatureID:        feature.ID,
			FeatureKey:       feature.Key,
			UsageAttribution: usageAttribution,
			MeasureUsageFrom: convert.ToPointer(testutils.GetRFC3339Time(t, "1024-03-01T00:00:00Z")), // old, override in tests
			EntitlementType:  entitlement.EntitlementTypeMetered,
			IssueAfterReset:  convert.ToPointer(0.0),
			IsSoftLimit:      convert.ToPointer(false),
			UsagePeriod: lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
				Anchor: getAnchor(t),
				// Yearly interval is used which helps adjust to the correct period
				Interval: timeutil.RecurrencePeriodYear,
			})),
		}

		currentUsagePeriod, err := input.UsagePeriod.GetValue().GetPeriodAt(clock.Now())
		assert.NoError(t, err)
		input.CurrentUsagePeriod = &currentUsagePeriod

		return input
	}

	setupMockedConnector := func(t *testing.T) (meteredentitlement.Connector, *dependencies) {
		testLogger := testutils.NewLogger(t)
		tracer := noop.NewTracerProvider().Tracer("test")

		localMeterID := ulid.Make().String()
		testMeters := []meter.Meter{{
			Key: meterSlug,
			ManagedResource: models.ManagedResource{
				NamespacedModel: models.NamespacedModel{
					Namespace: namespace,
				},
				ID:   localMeterID,
				Name: "managed-resource-1",
				ManagedModel: models.ManagedModel{
					CreatedAt: testutils.GetRFC3339Time(t, "2024-01-01T00:00:00Z"),
					UpdatedAt: testutils.GetRFC3339Time(t, "2024-01-01T00:00:00Z"),
				},
			},
			Aggregation: meter.MeterAggregationSum,
			// These will be ignored in tests
			EventType:     "test",
			ValueProperty: convert.ToPointer("$.value"),
		}}

		streamingConnector := streamingtestutils.NewMockStreamingConnector(t)
		meterAdapter, err := meteradapter.New(testMeters)
		if err != nil {
			t.Fatalf("failed to create meter adapter: %v", err)
		}

		// create isolated pg db for tests
		testdb := testutils.InitPostgresDB(t, testutils.PostgresDBStateEntMigrated)
		dbClient := testdb.EntDriver.Client()
		pgDriver := testdb.PGDriver
		entDriver := testdb.EntDriver

		featureRepo := productcatalog_postgresadapter.NewPostgresFeatureRepo(dbClient, testLogger)
		entitlementRepo := entitlement_postgresadapter.NewPostgresEntitlementRepo(dbClient)
		usageResetRepo := entitlement_postgresadapter.NewPostgresUsageResetRepo(dbClient)
		grantRepo := credit_postgres_adapter.NewPostgresGrantRepo(dbClient)
		balanceSnapshotRepo := credit_postgres_adapter.NewPostgresBalanceSnapshotRepo(dbClient)

		m.Lock()
		defer m.Unlock()
		// migrate db via ent schema upsert
		// Create meters in PG so FK constraints on features are satisfied.
		require.NoError(t, meterAdapter.SetDBClient(dbClient))
		require.NoError(t, meterAdapter.ReplaceMeters(context.Background(), testMeters))

		mockPublisher := eventbus.NewMock(t)

		subjectRepo, err := subjectadapter.New(dbClient)
		require.NoError(t, err)

		subjectService, err := subjectservice.New(subjectRepo)
		require.NoError(t, err)

		customerAdapter, err := customeradapter.New(customeradapter.Config{
			Client: dbClient,
			Logger: testLogger,
		})
		require.NoError(t, err)

		customerService, err := customerservice.New(customerservice.Config{
			Adapter:   customerAdapter,
			Publisher: mockPublisher,
		})
		require.NoError(t, err)

		// build adapters
		ownerConnector := meteredentitlement.NewEntitlementGrantOwnerAdapter(
			featureRepo,
			entitlementRepo,
			usageResetRepo,
			meterAdapter,
			customerService,
			testLogger,
			tracer,
		)

		balanceSnapshotService := balance.NewSnapshotService(balance.SnapshotServiceConfig{
			Repo: balanceSnapshotRepo,
		})

		transactionManager := enttx.NewCreator(dbClient)

		usageCache := cachetestutils.NewService(t, cachetestutils.ServiceConfig{Client: dbClient, Querier: streamingConnector, Logger: testLogger})

		creditConnector := credit.NewCreditConnector(
			credit.CreditConnectorConfig{
				GrantRepo:              grantRepo,
				BalanceSnapshotService: balanceSnapshotService,
				OwnerConnector:         ownerConnector,
				StreamingConnector:     streamingConnector,
				UsageCache:             usageCache,
				Logger:                 testLogger,
				Tracer:                 tracer,
				Granularity:            time.Minute,
				Publisher:              mockPublisher,
				SnapshotGracePeriod:    datetime.MustParseDuration(t, "P1W"),
				TransactionManager:     transactionManager,
			},
		)

		inconsistentCreditConnector := &inconsistentCreditConnector{
			CreditConnector: creditConnector,
			AddSimpleEvent:  streamingConnector.AddSimpleEvent,
		}

		connector := meteredentitlement.NewMeteredEntitlementConnector(
			streamingConnector,
			ownerConnector,
			inconsistentCreditConnector,
			inconsistentCreditConnector,
			grantRepo,
			entitlementRepo,
			mockPublisher,
			testLogger,
			tracer,
		)

		connector.RegisterHooks(
			meteredentitlement.ConvertHook(entitlementsubscriptionhook.NewEntitlementSubscriptionHook(entitlementsubscriptionhook.EntitlementSubscriptionHookConfig{})),
		)

		return connector, &dependencies{
			usageCache:             usageCache,
			dbClient:               dbClient,
			pgDriver:               pgDriver,
			entDriver:              entDriver,
			featureRepo:            featureRepo,
			entitlementRepo:        entitlementRepo,
			usageResetRepo:         usageResetRepo,
			grantRepo:              grantRepo,
			balanceSnapshotService: balanceSnapshotService,
			balanceConnector:       inconsistentCreditConnector,
			ownerConnector:         ownerConnector,
			streamingConnector:     streamingConnector,
			creditConnector:        inconsistentCreditConnector,
			meterAdapter:           meterAdapter,
			meterID:                localMeterID,
			subjectService:         subjectService,
			customerService:        customerService,
		}
	}

	t.Run("Should return consistent balance and usage values if there are late events", func(t *testing.T) {
		connector, deps := setupMockedConnector(t)
		defer deps.Teardown()

		exampleFeature := feature.CreateFeatureInputs{
			Namespace:           namespace,
			Name:                "feature1",
			Key:                 "feature-1",
			MeterID:             &deps.meterID,
			MeterGroupByFilters: map[string]filter.FilterString{},
		}

		ctx := context.Background()
		startTime := getAnchor(t)
		clock.SetTime(startTime)
		defer clock.ResetTime()

		// create featute in db
		feature, err := deps.featureRepo.CreateFeature(ctx, exampleFeature)
		assert.NoError(t, err)

		randName := testutils.NameGenerator.Generate()

		// create customer and subject
		cust := createCustomerAndSubject(t, deps.subjectService, deps.customerService, namespace, randName.Key, randName.Name)

		// create entitlement in db
		inp := getEntitlement(t, feature, cust.GetUsageAttribution())
		inp.MeasureUsageFrom = &startTime

		// ensure subject exists for SubjectKey used in entitlement
		_, _ = deps.dbClient.Subject.Create().SetNamespace(namespace).SetKey("subject1").Save(ctx)

		inp.UsagePeriod = lo.ToPtr(entitlement.NewUsagePeriodInputFromRecurrence(timeutil.Recurrence{
			Anchor:   inp.UsagePeriod.GetValue().Anchor,
			Interval: timeutil.RecurrencePeriodMonth,
		}))

		entitlement, err := deps.entitlementRepo.CreateEntitlement(ctx, inp)
		assert.NoError(t, err)

		queryTime := startTime.AddDate(0, 0, 10) // longer than grace period for saving snapshots

		g1, err := deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{
			OwnerID:          entitlement.ID,
			Namespace:        namespace,
			Amount:           1000,
			ResetMaxRollover: 1000,
			Priority:         2,
			EffectiveAt:      startTime,
			ExpiresAt:        lo.ToPtr(startTime.AddDate(0, 5, 0)),
		})
		assert.NoError(t, err)

		// register usage for meter & feature
		deps.streamingConnector.AddSimpleEvent(meterSlug, 200, g1.EffectiveAt.Add(time.Minute*5))

		clock.SetTime(queryTime)

		entBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: entitlement.ID}, queryTime)
		assert.NoError(t, err)

		// Let's validate that balance usage and overage adds up to the grant amount
		assert.Equal(t, g1.Amount, entBalance.UsageInPeriod+entBalance.Balance-entBalance.Overage)

		// The long period must build a real cache entry, not only exercise passthrough.
		entries, err := deps.dbClient.StreamingCache.Query().All(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, entries)
		beforeWarmRead := len(deps.streamingConnector.MeterQueries())

		// A second balance check reuses the entries while newly arriving events
		// remain in the live tail. The fixture compares each total to the source.
		warmBalance, err := connector.GetEntitlementBalance(ctx, models.NamespacedID{Namespace: namespace, ID: entitlement.ID}, queryTime)
		require.NoError(t, err)
		require.Equal(t, g1.Amount, warmBalance.UsageInPeriod+warmBalance.Balance-warmBalance.Overage)
		warmQueries := deps.streamingConnector.MeterQueries()[beforeWarmRead:]
		require.True(t, slices.ContainsFunc(warmQueries, func(params streaming.QueryParams) bool {
			return params.FilterStoredAt != nil && params.FilterStoredAt.Gte != nil
		}))
		require.False(t, slices.ContainsFunc(warmQueries, func(params streaming.QueryParams) bool {
			return params.FilterStoredAt != nil && params.FilterStoredAt.Lt != nil
		}))
		for _, entry := range entries {
			unchanged, err := deps.dbClient.StreamingCache.Get(ctx, entry.ID)
			require.NoError(t, err)
			require.Equal(t, entry.Version, unchanged.Version)
		}
	})
}
