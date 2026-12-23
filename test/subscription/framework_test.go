package subscription_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/openmeterio/openmeter/openmeter/app"
	appadapter "github.com/openmeterio/openmeter/openmeter/app/adapter"
	appsandbox "github.com/openmeterio/openmeter/openmeter/app/sandbox"
	appservice "github.com/openmeterio/openmeter/openmeter/app/service"
	"github.com/openmeterio/openmeter/openmeter/billing"
	billingadapter "github.com/openmeterio/openmeter/openmeter/billing/adapter"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage"
	lineageadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage/adapter"
	lineageservice "github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage/service"
	chargestestutils "github.com/openmeterio/openmeter/openmeter/billing/charges/testutils"
	featuremeterservice "github.com/openmeterio/openmeter/openmeter/billing/featuremeter/service"
	splitlinegrouptestutils "github.com/openmeterio/openmeter/openmeter/billing/invoicing/legacy/splitlinegroup/testutils"
	billinglineengine "github.com/openmeterio/openmeter/openmeter/billing/lineengine"
	billingratingservice "github.com/openmeterio/openmeter/openmeter/billing/rating/service"
	billingsequenceadapter "github.com/openmeterio/openmeter/openmeter/billing/sequence/adapter"
	billingsequenceservice "github.com/openmeterio/openmeter/openmeter/billing/sequence/service"
	billingservice "github.com/openmeterio/openmeter/openmeter/billing/service"
	"github.com/openmeterio/openmeter/openmeter/billing/service/invoicecalc"
	subscriptionsyncadapter "github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync/adapter"
	subscriptionsyncservice "github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync/service"
	enttx "github.com/openmeterio/openmeter/openmeter/ent/tx"
	advancetestutils "github.com/openmeterio/openmeter/openmeter/ledger/advance/testutils"
	ledgerbreakage "github.com/openmeterio/openmeter/openmeter/ledger/breakage"
	ledgerbreakageadapter "github.com/openmeterio/openmeter/openmeter/ledger/breakage/adapter"
	ledgerchargeadapter "github.com/openmeterio/openmeter/openmeter/ledger/chargeadapter"
	ledgercollector "github.com/openmeterio/openmeter/openmeter/ledger/collector"
	"github.com/openmeterio/openmeter/openmeter/ledger/creditvoid"
	creditvoidadapter "github.com/openmeterio/openmeter/openmeter/ledger/creditvoid/adapter"
	"github.com/openmeterio/openmeter/openmeter/ledger/customerbalance"
	fbotestutils "github.com/openmeterio/openmeter/openmeter/ledger/fbo/testutils"
	"github.com/openmeterio/openmeter/openmeter/ledger/recognizer"
	ledgertestutils "github.com/openmeterio/openmeter/openmeter/ledger/testutils"
	"github.com/openmeterio/openmeter/openmeter/ledger/transactions"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/featureresolver"
	pcsubscription "github.com/openmeterio/openmeter/openmeter/productcatalog/subscription"
	pcsubscriptionservice "github.com/openmeterio/openmeter/openmeter/productcatalog/subscription/service"
	subscription "github.com/openmeterio/openmeter/openmeter/subscription"
	subscriptiontestutils "github.com/openmeterio/openmeter/openmeter/subscription/testutils"
	subscriptionworkflow "github.com/openmeterio/openmeter/openmeter/subscription/workflow"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/featuregate"
	"github.com/openmeterio/openmeter/pkg/models"
)

type testDeps struct {
	subscriptiontestutils.SubscriptionDependencies
	pcSubscriptionService       pcsubscription.PlanSubscriptionService
	subscriptionService         subscription.Service
	subscriptionWorkflowService subscriptionworkflow.Service
	subscriptionSyncService     *subscriptionsyncservice.Service
	billingService              billing.Service
	chargesService              charges.Service
	customerBalanceService      customerbalance.Service
	ledgerDeps                  ledgertestutils.Deps
	lineageService              legacylineage.Service
	sandboxApp                  app.App
	cleanup                     func(t *testing.T) // Cleanup function
}

type setupConfig struct {
	enableCharges           bool
	enableCreditThenInvoice bool
}

func setup(t *testing.T, config setupConfig) testDeps {
	t.Helper()

	// Let's build the dependencies
	dbDeps := subscriptiontestutils.SetupDBDeps(t)
	require.NotNil(t, dbDeps)

	publisher := eventbus.NewMock(t)

	deps := subscriptiontestutils.NewService(t, dbDeps)

	featureResolver, err := featureresolver.New(deps.FeatureConnector)
	require.NoError(t, err)

	pcSubsService, err := pcsubscriptionservice.New(pcsubscriptionservice.Config{
		WorkflowService:     deps.WorkflowService,
		SubscriptionService: deps.SubscriptionService,
		PlanService:         deps.PlanService,
		FeatureResolver:     featureResolver,
		CurrencyResolver:    deps.CurrencyResolver,
		TaxCodeResolver:     deps.TaxCodeResolver,
		Logger:              testutils.NewLogger(t),
		CustomerService:     deps.CustomerService,
	})
	require.NoError(t, err)

	// App
	appAdapter, err := appadapter.New(appadapter.Config{
		Client: deps.DBDeps.DBClient,
	})
	require.NoError(t, err)

	appService, err := appservice.New(appservice.Config{
		Adapter:   appAdapter,
		Publisher: publisher,
	})
	require.NoError(t, err)

	billingAdapter, err := billingadapter.New(billingadapter.Config{
		Client: deps.DBDeps.DBClient,
		Logger: slog.Default(),
	})
	require.NoError(t, err)

	billingSequenceAdapter, err := billingsequenceadapter.New(billingsequenceadapter.Config{
		Client: deps.DBDeps.DBClient,
		Logger: slog.Default(),
	})
	require.NoError(t, err)

	billingSequenceService, err := billingsequenceservice.New(billingsequenceservice.Config{
		Adapter: billingSequenceAdapter,
		Meter:   metricnoop.NewMeterProvider().Meter("test"),
	})
	require.NoError(t, err)

	billingRatingService := billingratingservice.New(billingratingservice.Config{UnitConfigEnabled: true})
	featureMeterResolver, err := featuremeterservice.New(featuremeterservice.Config{
		FeatureService: deps.FeatureConnector,
		MeterService:   deps.MeterService,
		Logger:         slog.Default(),
	})
	require.NoError(t, err)

	splitLineGroupService := splitlinegrouptestutils.NewTestEnv(t, deps.DBDeps.DBClient, slog.Default())

	legacyBillingLineEngine, err := billinglineengine.New(billinglineengine.Config{
		SplitLineGroupService:        splitLineGroupService,
		RatingService:                billingRatingService,
		FeatureMeterResolver:         featureMeterResolver,
		StreamingConnector:           deps.MockStreamingConnector,
		MaxParallelQuantitySnapshots: 2,
	})
	require.NoError(t, err)

	billingService, err := billingservice.New(billingservice.Config{
		Adapter:                 billingAdapter,
		SequenceService:         billingSequenceService,
		LegacyBillingLineEngine: legacyBillingLineEngine,
		CustomerService:         deps.CustomerService,
		AppService:              appService,
		Logger:                  slog.Default(),
		FeatureMeterResolver:    featureMeterResolver,
		Publisher:               publisher,
		AdvancementStrategy:     billing.ForegroundAdvancementStrategy,
		TaxCodeService:          deps.TaxCodeEnv.Service,
		TaxCodeResolver:         deps.TaxCodeResolver,
	})
	require.NoError(t, err)

	invoiceCalculator := invoicecalc.NewMockableCalculator(t, billingService.InvoiceCalculator())

	billingService = billingService.WithInvoiceCalculator(invoiceCalculator)

	var chargesService charges.Service
	var customerBalanceService customerbalance.Service
	var ledgerDeps ledgertestutils.Deps

	var lineageService legacylineage.Service

	if config.enableCharges {
		logger := testutils.NewLogger(t)
		ledgerDeps, err = ledgertestutils.InitDeps(deps.DBDeps.DBClient, logger)
		require.NoError(t, err)

		resolverDeps := transactions.ResolverDependencies{
			AccountService: ledgerDeps.ResolversService,
			AccountCatalog: ledgerDeps.AccountService,
			BalanceQuerier: ledgerDeps.HistoricalLedger,
		}
		transactionManager := enttx.NewCreator(deps.DBDeps.DBClient)
		lineageAdapter, err := lineageadapter.New(lineageadapter.Config{Client: deps.DBDeps.DBClient})
		require.NoError(t, err)

		lineageService, err = lineageservice.New(lineageservice.Config{Adapter: lineageAdapter})
		require.NoError(t, err)

		breakageAdapter, err := ledgerbreakageadapter.New(ledgerbreakageadapter.Config{Client: deps.DBDeps.DBClient})
		require.NoError(t, err)

		breakageService, err := ledgerbreakage.NewService(ledgerbreakage.Config{
			Adapter:      breakageAdapter,
			Dependencies: resolverDeps,
		})
		require.NoError(t, err)

		advanceService := advancetestutils.NewService(t, ledgerDeps, breakageService)

		collector, err := ledgercollector.NewService(ledgercollector.Config{
			Meter:              metricnoop.NewMeterProvider().Meter("test"),
			Logger:             logger,
			Advance:            advanceService,
			Ledger:             ledgerDeps.HistoricalLedger,
			Dependencies:       resolverDeps,
			Breakage:           breakageService,
			AccountLocker:      ledgerDeps.AccountService,
			TransactionManager: transactionManager,
		})
		require.NoError(t, err)

		revenueRecognizer, err := recognizer.NewService(recognizer.Config{
			Ledger:             ledgerDeps.HistoricalLedger,
			Dependencies:       resolverDeps,
			Lineage:            lineageService,
			TransactionManager: transactionManager,
		})
		require.NoError(t, err)

		creditPurchaseHandler, err := ledgerchargeadapter.NewCreditPurchaseHandler(ledgerchargeadapter.CreditPurchaseHandlerConfig{
			Ledger:             ledgerDeps.HistoricalLedger,
			BalanceQuerier:     ledgerDeps.HistoricalLedger,
			AccountResolver:    ledgerDeps.ResolversService,
			AccountCatalog:     ledgerDeps.AccountService,
			AdvanceService:     advanceService,
			BreakageService:    breakageService,
			TransactionManager: transactionManager,
		})
		require.NoError(t, err)

		stack, err := chargestestutils.NewServices(t, chargestestutils.Config{
			Client:                deps.DBDeps.DBClient,
			Logger:                slog.Default(),
			BillingService:        billingService,
			FeatureMeterResolver:  featureMeterResolver,
			CustomerService:       deps.CustomerService,
			StreamingConnector:    deps.MockStreamingConnector,
			TaxCodeService:        deps.TaxCodeEnv.Service,
			FlatFeeHandler:        ledgerchargeadapter.NewFlatFeeHandler(ledgerDeps.HistoricalLedger, resolverDeps, collector),
			CreditPurchaseHandler: creditPurchaseHandler,
			UsageBasedHandler:     ledgerchargeadapter.NewUsageBasedHandler(ledgerDeps.HistoricalLedger, resolverDeps, collector),
			LineageService:        lineageService,
			RecognizerService:     revenueRecognizer,
			SubscriptionService:   deps.SubscriptionService,
		})
		require.NoError(t, err)

		chargesService = stack.ChargesService

		creditVoidAdapter, err := creditvoidadapter.New(creditvoidadapter.Config{Client: deps.DBDeps.DBClient})
		require.NoError(t, err)
		creditVoidService, err := creditvoid.NewService(creditvoid.Config{
			Adapter:            creditVoidAdapter,
			Ledger:             ledgerDeps.HistoricalLedger,
			Dependencies:       resolverDeps,
			Breakage:           breakageService,
			AccountLocker:      ledgerDeps.AccountService,
			TransactionManager: transactionManager,
		})
		require.NoError(t, err)
		customerBalanceService, err = customerbalance.New(customerbalance.Config{
			AccountResolver: ledgerDeps.ResolversService,
			FBO:             fbotestutils.NewService(t, ledgerDeps, breakageService),
			ChargesService:  stack.ChargesService,
			CreditPurchases: stack.CreditPurchaseService,
			BalanceSnapshot: enttx.NewReadOnlySnapshotCreator(deps.DBDeps.DBClient),
			UsageRater:      stack.UsageRater,
			Customers:       deps.CustomerService,
			FeatureMeters:   featureMeterResolver,
			Currencies:      stack.CurrencyService,
			Ledger:          ledgerDeps.HistoricalLedger,
			BalanceQuerier:  ledgerDeps.HistoricalLedger,
			Breakage:        breakageService,
			CreditVoid:      creditVoidService,
		})
		require.NoError(t, err)
	}

	subscriptionSyncAdapter, err := subscriptionsyncadapter.New(subscriptionsyncadapter.Config{
		Client: deps.DBDeps.DBClient,
	})
	require.NoError(t, err)

	subscriptionSyncService, err := subscriptionsyncservice.New(subscriptionsyncservice.Config{
		BillingService:          billingService,
		LegacyBillingLineEngine: legacyBillingLineEngine,
		SplitLineGroupService:   splitLineGroupService,
		ChargesService:          chargesService,
		Logger:                  slog.Default(),
		Tracer:                  noop.NewTracerProvider().Tracer("test"),
		SubscriptionSyncAdapter: subscriptionSyncAdapter,
		SubscriptionService:     deps.SubscriptionService,
		FeatureFlags: subscriptionsyncservice.FeatureFlags{
			EnableFlatFeeInAdvanceProrating: true,
			EnableFlatFeeInArrearsProrating: true,
			EnableCreditThenInvoice:         config.enableCreditThenInvoice,
		},
		FeatureGate: featuregate.NewFeatureGateChecker(
			featuregate.NewNoop(),
			featuregate.Flags{
				featuregate.CtxKeyCredits: string(featuregate.CtxKeyCredits),
			},
			map[featuregate.FeatureFlag]bool{featuregate.CtxKeyCredits: true},
		),
	})
	require.NoError(t, err)

	// OpenMeter sandbox (registration as side-effect)
	_, err = appsandbox.NewMockableFactory(t, appsandbox.Config{
		AppService:      appService,
		SequenceService: billingSequenceService,
	})
	require.NoError(t, err)

	ctx := context.Background()
	_, err = appService.CreateApp(ctx,
		app.CreateAppInput{
			Name:        "Test Sandbox",
			Description: "Test Sandbox app",
			Type:        app.AppTypeSandbox,
			Namespace:   "test-namespace",
		})

	require.NoError(t, err)

	// Create sandbox app
	sandboxAppBase, err := appService.CreateApp(ctx,
		app.CreateAppInput{
			Name:        "Sandbox",
			Description: "Sandbox app",
			Type:        app.AppTypeSandbox,
			Namespace:   "test-namespace",
		})

	require.NoError(t, err)

	sandboxApp, err := appService.GetApp(ctx, app.GetAppInput{
		Namespace: "test-namespace",
		ID:        sandboxAppBase.ID,
	})
	require.NoError(t, err)

	return testDeps{
		SubscriptionDependencies:    deps,
		pcSubscriptionService:       pcSubsService,
		subscriptionService:         deps.SubscriptionService,
		subscriptionWorkflowService: deps.WorkflowService,
		cleanup:                     dbDeps.Cleanup,
		subscriptionSyncService:     subscriptionSyncService,
		billingService:              billingService,
		chargesService:              chargesService,
		customerBalanceService:      customerBalanceService,
		ledgerDeps:                  ledgerDeps,
		lineageService:              lineageService,
		sandboxApp:                  sandboxApp,
	}
}

func MinimalCreateProfileInputTemplate(appID app.AppID) billing.CreateProfileInput {
	return billing.CreateProfileInput{
		Name:      "Awesome Profile",
		Default:   true,
		Namespace: "test-namespace",

		WorkflowConfig: billing.WorkflowConfig{
			Collection: billing.CollectionConfig{
				Alignment: billing.AlignmentKindSubscription,
				// We set the interval to 0 so that the invoice is collected immediately, testcases
				// validating the collection logic can set a different interval
				Interval: lo.Must(datetime.ISODurationString("PT0S").Parse()),
			},
			Invoicing: billing.InvoicingConfig{
				AutoAdvance:                  true,
				DraftPeriod:                  lo.Must(datetime.ISODurationString("P1D").Parse()),
				DueAfter:                     lo.Must(datetime.ISODurationString("P1W").Parse()),
				SubscriptionEndProrationMode: billing.SubscriptionEndProrationModeBillActualPeriod,
			},
			Payment: billing.PaymentConfig{
				CollectionMethod: billing.CollectionMethodChargeAutomatically,
			},
			Tax: billing.WorkflowTaxConfig{
				Enabled:  true,
				Enforced: false,
			},
		},

		Supplier: billing.SupplierContact{
			Name: "Awesome Supplier",
			Address: models.Address{
				Country: lo.ToPtr(models.CountryCode("US")),
			},
		},

		Apps: billing.CreateProfileAppsInput{
			Invoicing: appID,
			Payment:   appID,
			Tax:       appID,
		},
	}
}
