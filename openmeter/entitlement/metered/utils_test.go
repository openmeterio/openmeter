package meteredentitlement_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/openmeterio/openmeter/openmeter/credit"
	credit_postgres_adapter "github.com/openmeterio/openmeter/openmeter/credit/adapter"
	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	creditmetrics "github.com/openmeterio/openmeter/openmeter/credit/metrics"
	"github.com/openmeterio/openmeter/openmeter/customer"
	customeradapter "github.com/openmeterio/openmeter/openmeter/customer/adapter"
	customerservice "github.com/openmeterio/openmeter/openmeter/customer/service"
	"github.com/openmeterio/openmeter/openmeter/ent/db"
	enttx "github.com/openmeterio/openmeter/openmeter/ent/tx"
	"github.com/openmeterio/openmeter/openmeter/entitlement"
	entitlement_postgresadapter "github.com/openmeterio/openmeter/openmeter/entitlement/adapter"
	entitlementsubscriptionhook "github.com/openmeterio/openmeter/openmeter/entitlement/hooks/subscription"
	meteredentitlement "github.com/openmeterio/openmeter/openmeter/entitlement/metered"
	"github.com/openmeterio/openmeter/openmeter/meter"
	meteradapter "github.com/openmeterio/openmeter/openmeter/meter/mockadapter"
	productcatalog_postgresadapter "github.com/openmeterio/openmeter/openmeter/productcatalog/adapter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	cachetestutils "github.com/openmeterio/openmeter/openmeter/streaming/cache/testutils"
	streamingtestutils "github.com/openmeterio/openmeter/openmeter/streaming/testutils"
	"github.com/openmeterio/openmeter/openmeter/subject"
	subjectadapter "github.com/openmeterio/openmeter/openmeter/subject/adapter"
	subjectservice "github.com/openmeterio/openmeter/openmeter/subject/service"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/framework/entutils/entdriver"
	"github.com/openmeterio/openmeter/pkg/framework/pgdriver"
	"github.com/openmeterio/openmeter/pkg/models"
)

type dependencies struct {
	usageCache             *cachetestutils.Service
	dbClient               *db.Client
	pgDriver               *pgdriver.Driver
	entDriver              *entdriver.EntPostgresDriver
	featureRepo            feature.FeatureRepo
	entitlementRepo        entitlement.EntitlementRepo
	usageResetRepo         meteredentitlement.UsageResetRepo
	grantRepo              grant.Repo
	balanceSnapshotService balance.SnapshotService
	balanceConnector       credit.BalanceConnector
	ownerConnector         grant.OwnerConnector
	streamingConnector     *streamingtestutils.MockStreamingConnector
	creditConnector        credit.CreditConnector
	meterAdapter           *meteradapter.TestAdapter
	meterID                string
	subjectService         subject.Service
	customerService        customer.Service
}

// Teardown cleans up the dependencies
func (d *dependencies) Teardown() {
	d.usageCache.Close()
	d.dbClient.Close()
	d.entDriver.Close()
	d.pgDriver.Close()
}

var (
	namespace = "ns1"
	meterSlug = "meter1"
)

// When migrating in parallel with entgo it causes concurrent writes error
var m sync.Mutex

// builds connector with mock streaming and real PG
func setupConnector(t *testing.T) (meteredentitlement.Connector, *dependencies) {
	t.Helper()
	return setupConnectorWithTelemetry(t, noop.NewTracerProvider().Tracer("test"), nil)
}

func setupConnectorWithTelemetry(t *testing.T, tracer trace.Tracer, snapshotMetrics *creditmetrics.Snapshots) (meteredentitlement.Connector, *dependencies) {
	t.Helper()
	return setupConnectorWithReadProbes(t, tracer, snapshotMetrics, nil)
}

func setupConnectorWithReadProbes(t *testing.T, tracer trace.Tracer, snapshotMetrics *creditmetrics.Snapshots, probe *balanceReadProbe) (meteredentitlement.Connector, *dependencies) {
	t.Helper()
	testLogger := testutils.NewLogger(t)
	streamingConnector := streamingtestutils.NewMockStreamingConnector(t)
	testMeterID := ulid.Make().String()
	testMeters := []meter.Meter{{
		ManagedResource: models.ManagedResource{
			ID: testMeterID,
			NamespacedModel: models.NamespacedModel{
				Namespace: namespace,
			},
			ManagedModel: models.ManagedModel{
				CreatedAt: time.Now(),
				UpdatedAt: time.Now(),
			},
			Name: "Meter 1",
		},
		Key:         meterSlug,
		Aggregation: meter.MeterAggregationSum,
		// These will be ignored in tests
		EventType:     "test",
		ValueProperty: lo.ToPtr("$.value"),
	}}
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
	var entitlementRepo entitlement.EntitlementRepo = entitlement_postgresadapter.NewPostgresEntitlementRepo(dbClient)
	usageResetRepo := entitlement_postgresadapter.NewPostgresUsageResetRepo(dbClient)
	grantRepo := credit_postgres_adapter.NewPostgresGrantRepo(dbClient)
	balanceSnapshotRepo := credit_postgres_adapter.NewPostgresBalanceSnapshotRepo(dbClient)

	m.Lock()
	defer m.Unlock()
	// migrate db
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

	if probe != nil {
		entitlementRepo = &observedEntitlementRepo{entitlementRepo, probe}
		grantRepo = &observedGrantRepo{grantRepo, probe}
	}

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

	transactionManager := enttx.NewCreator(dbClient)

	snapshotService := balance.NewSnapshotService(balance.SnapshotServiceConfig{
		Repo: balanceSnapshotRepo,
	})

	if probe != nil {
		snapshotService = &observedSnapshots{snapshotService, probe}
	}

	usageCache := cachetestutils.NewService(t, cachetestutils.ServiceConfig{Client: dbClient, Querier: streamingConnector, Logger: testLogger})

	creditConnector := credit.NewCreditConnector(
		credit.CreditConnectorConfig{
			SnapshotMetrics:        snapshotMetrics,
			GrantRepo:              grantRepo,
			BalanceSnapshotService: snapshotService,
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

	connector := meteredentitlement.NewMeteredEntitlementConnector(
		streamingConnector,
		ownerConnector,
		creditConnector,
		creditConnector,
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
		balanceSnapshotService: snapshotService,
		balanceConnector:       creditConnector,
		ownerConnector:         ownerConnector,
		streamingConnector:     streamingConnector,
		creditConnector:        creditConnector,
		meterAdapter:           meterAdapter,
		meterID:                testMeterID,
		subjectService:         subjectService,
		customerService:        customerService,
	}
}

func assertUsagePeriodInputsEquals(t *testing.T, expected, actual *entitlement.UsagePeriodInput) {
	t.Helper()
	assert.NotNil(t, expected, "expected is nil")
	assert.NotNil(t, actual, "actual is nil")
	assert.Equal(t, expected.GetValue().Interval, actual.GetValue().Interval, "periods do not match")
	assert.Equal(t, expected.GetValue().Anchor.UTC().Format(time.RFC3339), actual.GetValue().Anchor.UTC().Format(time.RFC3339), "anchors do not match")
}

func createCustomerAndSubject(t *testing.T, subjectService subject.Service, customerService customer.Service, ns, key, name string) *customer.Customer {
	t.Helper()

	_, err := subjectService.Create(t.Context(), subject.CreateInput{
		Namespace: ns,
		Key:       key,
	})
	require.NoError(t, err)

	cust, err := customerService.CreateCustomer(t.Context(), customer.CreateCustomerInput{
		Namespace: ns,
		CustomerMutate: customer.CustomerMutate{
			Key:  lo.ToPtr(key),
			Name: name,
			UsageAttribution: &customer.CustomerUsageAttribution{
				SubjectKeys: []string{key},
			},
		},
	})
	require.NoError(t, err)

	return cust
}
