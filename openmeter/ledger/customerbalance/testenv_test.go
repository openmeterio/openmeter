package customerbalance

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	metricnoop "go.opentelemetry.io/otel/metric/noop"

	"github.com/openmeterio/openmeter/openmeter/app"
	"github.com/openmeterio/openmeter/openmeter/billing"
	charges "github.com/openmeterio/openmeter/openmeter/billing/charges"
	chargeadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/adapter"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	creditpurchaseadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase/adapter"
	creditpurchaseservice "github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase/service"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	flatfeeadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee/adapter"
	flatfeeservice "github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee/service"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/invoiceupdater"
	legacylineageadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage/adapter"
	legacylineageservice "github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage/service"
	chargemeta "github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	metaadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/meta/adapter"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagebasedadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/adapter"
	usagebasedservice "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service"
	usagerating "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	featuremeterservice "github.com/openmeterio/openmeter/openmeter/billing/featuremeter/service"
	billingratingservice "github.com/openmeterio/openmeter/openmeter/billing/rating/service"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	currencyadapter "github.com/openmeterio/openmeter/openmeter/currencies/adapter"
	currencyservice "github.com/openmeterio/openmeter/openmeter/currencies/service"
	currenciestestutils "github.com/openmeterio/openmeter/openmeter/currencies/testutils"
	"github.com/openmeterio/openmeter/openmeter/customer"
	enttx "github.com/openmeterio/openmeter/openmeter/ent/tx"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	advancetestutils "github.com/openmeterio/openmeter/openmeter/ledger/advance/testutils"
	ledgerbreakage "github.com/openmeterio/openmeter/openmeter/ledger/breakage"
	ledgerbreakageadapter "github.com/openmeterio/openmeter/openmeter/ledger/breakage/adapter"
	ledgerchargeadapter "github.com/openmeterio/openmeter/openmeter/ledger/chargeadapter"
	ledgercollector "github.com/openmeterio/openmeter/openmeter/ledger/collector"
	"github.com/openmeterio/openmeter/openmeter/ledger/creditvoid"
	creditvoidadapter "github.com/openmeterio/openmeter/openmeter/ledger/creditvoid/adapter"
	fbotestutils "github.com/openmeterio/openmeter/openmeter/ledger/fbo/testutils"
	ledgertestutils "github.com/openmeterio/openmeter/openmeter/ledger/testutils"
	"github.com/openmeterio/openmeter/openmeter/ledger/transactions"
	"github.com/openmeterio/openmeter/openmeter/meter"
	meteradapter "github.com/openmeterio/openmeter/openmeter/meter/adapter"
	meterservice "github.com/openmeterio/openmeter/openmeter/meter/service"
	"github.com/openmeterio/openmeter/openmeter/namespace"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	pcadapter "github.com/openmeterio/openmeter/openmeter/productcatalog/adapter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	streamingtestutils "github.com/openmeterio/openmeter/openmeter/streaming/testutils"
	subscriptionrepo "github.com/openmeterio/openmeter/openmeter/subscription/repo"
	"github.com/openmeterio/openmeter/openmeter/subscription/validators/itemreference"
	taxcodetestutils "github.com/openmeterio/openmeter/openmeter/taxcode/testutils"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/framework/lockr"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
	"github.com/openmeterio/openmeter/pkg/ref"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

const (
	testFeatureKey = "api_requests"
	testMeterKey   = "api_requests"
)

type staticFeatureReference struct {
	featureMeterRef billingfeaturemeter.FeatureMeterRef
}

var _ billingfeaturemeter.FeatureReferenceGetter = staticFeatureReference{}

func (r staticFeatureReference) GetFeatureMeterRef() *billingfeaturemeter.FeatureMeterRef {
	return &r.featureMeterRef
}

type testEnv struct {
	*ledgertestutils.IntegrationEnv

	BreakageService   ledgerbreakage.Service
	CreditVoidService creditvoid.Service
	Currencies        currencies.Service
	Service           *service
	creditPurchase    creditpurchase.Service
	flatFeeService    flatfee.Service
	usageBasedService usagebased.Service
	featureMeters     billingfeaturemeter.FeatureMeters
	streaming         *streamingtestutils.MockStreamingConnector
	taxCodeID         string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	base := ledgertestutils.NewIntegrationEnv(t, "ledger-balance")
	logger := slog.New(slog.DiscardHandler)
	streaming := streamingtestutils.NewMockStreamingConnector(t)

	billingService := mockCustomerOverrideService{
		customer: customer.Customer{
			ManagedResource: models.ManagedResource{
				NamespacedModel: models.NamespacedModel{
					Namespace: base.CustomerID.Namespace,
				},
				ID:   base.CustomerID.ID,
				Name: "Test Customer",
			},
			UsageAttribution: &customer.CustomerUsageAttribution{
				SubjectKeys: []string{"subject-1"},
			},
		},
	}

	publisher := eventbus.NewMock(t)

	namespaceManager, err := namespace.NewManager(namespace.ManagerConfig{
		DefaultNamespace: base.Namespace,
	})
	require.NoError(t, err)

	meterRepo, err := meteradapter.New(meteradapter.Config{
		Client: base.DB,
		Logger: logger,
	})
	require.NoError(t, err)

	meterQueryService := meterservice.New(meterRepo)
	meterManageService := meterservice.NewManage(
		meterRepo,
		publisher,
		namespaceManager,
		nil,
		streaming,
	)

	featureRepo := pcadapter.NewPostgresFeatureRepo(base.DB, logger)
	featureService := feature.NewFeatureConnector(
		featureRepo,
		meterQueryService,
		publisher,
	)
	featureMeterResolver, err := featuremeterservice.New(featuremeterservice.Config{
		FeatureService: featureService,
		MeterService:   meterQueryService,
		Logger:         logger,
	})
	require.NoError(t, err)

	meterEntity, err := meterManageService.CreateMeter(t.Context(), meter.CreateMeterInput{
		Namespace:     base.Namespace,
		Name:          "API Requests Meter",
		Key:           testMeterKey,
		EventType:     "api_request",
		Aggregation:   meter.MeterAggregationSum,
		ValueProperty: lo.ToPtr("$.data.value"),
	})
	require.NoError(t, err)

	featureEntity, err := featureService.CreateFeature(t.Context(), feature.CreateFeatureInputs{
		Namespace: base.Namespace,
		Name:      "API Requests",
		Key:       testFeatureKey,
		MeterID:   lo.ToPtr(meterEntity.ID),
	})
	require.NoError(t, err)

	featureMeters, err := featureMeterResolver.Resolve(
		t.Context(),
		base.Namespace,
		staticFeatureReference{
			featureMeterRef: billingfeaturemeter.FeatureMeterRef{
				IDOrKey:      ref.IDOrKey{Key: testFeatureKey},
				RequireMeter: true,
			},
		},
		staticFeatureReference{
			featureMeterRef: billingfeaturemeter.FeatureMeterRef{
				IDOrKey:      ref.IDOrKey{ID: featureEntity.ID},
				RequireMeter: true,
			},
		},
	)
	require.NoError(t, err)

	taxCodeEnv := taxcodetestutils.NewTestEnvFromClient(t, base.DB, logger)
	defaultTaxCode := taxCodeEnv.CreateTaxCode(t, base.Namespace)

	metaAdapter, err := metaadapter.New(metaadapter.Config{
		Client: base.DB,
		Logger: logger,
	})
	require.NoError(t, err)

	locker, err := lockr.NewLocker(&lockr.LockerConfig{
		Logger: logger,
	})
	require.NoError(t, err)

	lineageAdapter, err := legacylineageadapter.New(legacylineageadapter.Config{
		Client: base.DB,
	})
	require.NoError(t, err)

	lineageService, err := legacylineageservice.New(legacylineageservice.Config{
		Adapter: lineageAdapter,
	})
	require.NoError(t, err)

	breakageAdapter, err := ledgerbreakageadapter.New(ledgerbreakageadapter.Config{
		Client: base.DB,
	})
	require.NoError(t, err)

	breakageService, err := ledgerbreakage.NewService(ledgerbreakage.Config{
		Adapter: breakageAdapter,
		Dependencies: transactions.ResolverDependencies{
			AccountService: base.Deps.ResolversService,
			AccountCatalog: base.Deps.AccountService,
			BalanceQuerier: base.Deps.HistoricalLedger,
		},
	})
	require.NoError(t, err)

	creditVoidAdapter, err := creditvoidadapter.New(creditvoidadapter.Config{
		Client: base.DB,
	})
	require.NoError(t, err)

	creditVoidService, err := creditvoid.NewService(creditvoid.Config{
		Adapter: creditVoidAdapter,
		Ledger:  base.Deps.HistoricalLedger,
		Dependencies: transactions.ResolverDependencies{
			AccountService: base.Deps.ResolversService,
			AccountCatalog: base.Deps.AccountService,
			BalanceQuerier: base.Deps.HistoricalLedger,
		},
		Breakage:           breakageService,
		AccountLocker:      base.Deps.AccountService,
		TransactionManager: enttx.NewCreator(base.DB),
	})
	require.NoError(t, err)

	advanceService := advancetestutils.NewService(t, base.Deps, breakageService)

	collectorService, err := ledgercollector.NewService(ledgercollector.Config{
		Meter:   metricnoop.NewMeterProvider().Meter("test"),
		Logger:  logger,
		Advance: advanceService,
		Ledger:  base.Deps.HistoricalLedger,
		Dependencies: transactions.ResolverDependencies{
			AccountService: base.Deps.ResolversService,
			AccountCatalog: base.Deps.AccountService,
			BalanceQuerier: base.Deps.HistoricalLedger,
		},
		Breakage:           breakageService,
		AccountLocker:      base.Deps.AccountService,
		TransactionManager: enttx.NewCreator(base.DB),
	})
	require.NoError(t, err)

	subscriptionItemReferenceValidator, err := itemreference.NewValidator(subscriptionrepo.NewSubscriptionItemRepo(base.DB))
	require.NoError(t, err)

	usageAdapter, err := usagebasedadapter.New(usagebasedadapter.Config{
		Client:      base.DB,
		Logger:      logger,
		MetaAdapter: metaAdapter,
	})
	require.NoError(t, err)

	flatFeeAdapter, err := flatfeeadapter.New(flatfeeadapter.Config{
		Client:      base.DB,
		Logger:      logger,
		MetaAdapter: metaAdapter,
	})
	require.NoError(t, err)

	currencyAdapter, err := currencyadapter.New(currencyadapter.Config{
		Client: base.DB,
	})
	require.NoError(t, err)

	currencyService, err := currencyservice.New(currencyAdapter)
	require.NoError(t, err)

	ratingService := billingratingservice.New(billingratingservice.Config{UnitConfigEnabled: true})
	flatFeeService, err := flatfeeservice.New(flatfeeservice.Config{
		Adapter: flatFeeAdapter,
		Handler: ledgerchargeadapter.NewFlatFeeHandler(
			base.Deps.HistoricalLedger,
			transactions.ResolverDependencies{
				AccountService: base.Deps.ResolversService,
				AccountCatalog: base.Deps.AccountService,
				BalanceQuerier: base.Deps.HistoricalLedger,
			},
			collectorService,
		),
		Lineage:                lineageService,
		MetaAdapter:            metaAdapter,
		Locker:                 locker,
		FeatureMeterResolver:   featureMeterResolver,
		RatingService:          ratingService,
		Currencies:             currencyService,
		ItemReferenceValidator: subscriptionItemReferenceValidator,
		BillingService:         billingService,
	})
	require.NoError(t, err)

	usageService, err := usagebasedservice.New(usagebasedservice.Config{
		Adapter: usageAdapter,
		Handler: ledgerchargeadapter.NewUsageBasedHandler(
			base.Deps.HistoricalLedger,
			transactions.ResolverDependencies{
				AccountService: base.Deps.ResolversService,
				AccountCatalog: base.Deps.AccountService,
				BalanceQuerier: base.Deps.HistoricalLedger,
			},
			collectorService,
		),
		Lineage:                lineageService,
		Locker:                 locker,
		MetaAdapter:            metaAdapter,
		InvoiceUpdater:         invoiceupdater.NewUnimplementedUpdater(t),
		BillingService:         billingService,
		FeatureMeterResolver:   featureMeterResolver,
		RatingService:          ratingService,
		Currencies:             currencyService,
		StreamingConnector:     streaming,
		ItemReferenceValidator: subscriptionItemReferenceValidator,
	})
	require.NoError(t, err)

	searchAdapter, err := chargeadapter.New(chargeadapter.Config{
		Client: base.DB,
		Logger: logger,
	})
	require.NoError(t, err)

	creditPurchaseAdapter, err := creditpurchaseadapter.New(creditpurchaseadapter.Config{
		Client:      base.DB,
		Logger:      logger,
		MetaAdapter: metaAdapter,
	})
	require.NoError(t, err)

	creditPurchaseHandler, err := ledgerchargeadapter.NewCreditPurchaseHandler(ledgerchargeadapter.CreditPurchaseHandlerConfig{
		Ledger:             base.Deps.HistoricalLedger,
		BalanceQuerier:     base.Deps.HistoricalLedger,
		AccountResolver:    base.Deps.ResolversService,
		AccountCatalog:     base.Deps.AccountService,
		AdvanceService:     advanceService,
		BreakageService:    breakageService,
		TransactionManager: enttx.NewCreator(base.DB),
	})
	require.NoError(t, err)

	creditPurchaseService, err := creditpurchaseservice.New(creditpurchaseservice.Config{
		Adapter:     creditPurchaseAdapter,
		Handler:     creditPurchaseHandler,
		Lineage:     lineageService,
		MetaAdapter: metaAdapter,
		Currencies:  currencyService,
	})
	require.NoError(t, err)

	service, err := New(Config{
		AccountResolver: base.Deps.ResolversService,
		FBO:             fbotestutils.NewService(t, base.Deps, breakageService),
		ChargesService: chargeStore{
			search:                searchAdapter,
			creditPurchaseService: creditPurchaseService,
			flatFeeService:        flatFeeService,
			usageBasedService:     usageService,
		},
		CreditPurchases: creditPurchaseService,
		BalanceSnapshot: enttx.NewReadOnlySnapshotCreator(base.DB),
		UsageRater:      usagerating.NewTotalsRater(streaming, ratingService),
		FeatureMeters:   featureMeterResolver,
		Customers:       billingService,
		Currencies:      currencyService,
		Ledger:          base.Deps.HistoricalLedger,
		BalanceQuerier:  base.Deps.HistoricalLedger,
		Breakage:        breakageService,
		CreditVoid:      creditVoidService,
	})
	require.NoError(t, err)

	env := &testEnv{
		IntegrationEnv:    base,
		BreakageService:   breakageService,
		CreditVoidService: creditVoidService,
		Currencies:        currencyService,
		Service:           service,
		creditPurchase:    creditPurchaseService,
		flatFeeService:    flatFeeService,
		usageBasedService: usageService,
		featureMeters:     featureMeters,
		streaming:         streaming,
		taxCodeID:         defaultTaxCode.ID,
	}

	return env
}

func (e *testEnv) addUsage(value float64, at time.Time) {
	e.streaming.AddSimpleEvent(testMeterKey, value, at)
}

func (e *testEnv) sp() timeutil.ClosedPeriod {
	return timeutil.ClosedPeriod{
		From: clock.Now().Add(-time.Hour),
		To:   clock.Now().Add(time.Hour),
	}
}

func (e *testEnv) passTimeAfterServicePeriod(t *testing.T, servicePeriod timeutil.ClosedPeriod) {
	t.Helper()

	clock.SetTime(servicePeriod.To.Add(time.Second))
	t.Cleanup(clock.ResetTime)
}

// simply currency based backing (balance doesn't care about most dimensions)
func (e *testEnv) bookFBOBalance(t *testing.T, amount alpacadecimal.Decimal) {
	e.bookFBOBalanceInCurrency(t, amount, e.Currency)
}

func (e *testEnv) bookFBOBalanceInCurrency(t *testing.T, amount alpacadecimal.Decimal, currency currencyx.Code) {
	e.bookFBOBalanceInCurrencyWithFeatures(t, amount, currency, nil)
}

func (e *testEnv) bookFBOBalanceWithFeatures(t *testing.T, amount alpacadecimal.Decimal, features []string) {
	e.bookFBOBalanceInCurrencyWithFeatures(t, amount, e.Currency, features)
}

func (e *testEnv) bookFBOBalanceInCurrencyWithFeatures(t *testing.T, amount alpacadecimal.Decimal, currency currencyx.Code, features []string) {
	e.bookFBOBalanceInCurrencyReferenceWithFeatures(t, amount, e.currencyReference(currency), features)
}

func (e *testEnv) bookFBOBalanceInCurrencyReferenceWithFeatures(t *testing.T, amount alpacadecimal.Decimal, currency currencies.CurrencyReference, features []string) {
	t.Helper()

	inputs, err := transactions.ResolveTransactions(
		t.Context(),
		transactions.ResolverDependencies{
			AccountService: e.Deps.ResolversService,
			AccountCatalog: e.Deps.AccountService,
			BalanceQuerier: e.Deps.HistoricalLedger,
		},
		transactions.ResolutionScope{
			CustomerID: e.CustomerID,
			Namespace:  e.Namespace,
		},
		transactions.IssueCustomerReceivableTemplate{
			At:       e.Now(),
			Amount:   amount,
			Currency: currency,
			Filters:  ledger.CreditFilters{Version: ledger.CreditFiltersVersion1, Features: features},
		},
	)
	require.NoError(t, err)

	_, err = e.Deps.HistoricalLedger.CommitGroup(t.Context(), transactions.GroupInputs(e.Namespace, nil, inputs...))
	require.NoError(t, err)
}

func (e *testEnv) fundOpenReceivable(t *testing.T, amount alpacadecimal.Decimal) {
	e.fundOpenReceivableInCurrency(t, amount, e.Currency)
}

func (e *testEnv) fundOpenReceivableInCurrency(t *testing.T, amount alpacadecimal.Decimal, currency currencyx.Code) {
	e.fundOpenReceivableInCurrencyWithFeatures(t, amount, currency, nil)
}

func (e *testEnv) fundOpenReceivableWithFeatures(t *testing.T, amount alpacadecimal.Decimal, features []string) {
	e.fundOpenReceivableInCurrencyWithFeatures(t, amount, e.Currency, features)
}

func (e *testEnv) fundOpenReceivableInCurrencyWithFeatures(t *testing.T, amount alpacadecimal.Decimal, currency currencyx.Code, features []string) {
	e.fundOpenReceivableInCurrencyReferenceWithFeatures(t, amount, e.currencyReference(currency), features)
}

func (e *testEnv) fundOpenReceivableInCurrencyReferenceWithFeatures(t *testing.T, amount alpacadecimal.Decimal, currency currencies.CurrencyReference, features []string) {
	t.Helper()

	inputs, err := transactions.ResolveTransactions(
		t.Context(),
		transactions.ResolverDependencies{
			AccountService: e.Deps.ResolversService,
			AccountCatalog: e.Deps.AccountService,
			BalanceQuerier: e.Deps.HistoricalLedger,
		},
		transactions.ResolutionScope{
			CustomerID: e.CustomerID,
			Namespace:  e.Namespace,
		},
		transactions.AuthorizeCustomerReceivablePaymentTemplate{
			At:       e.Now(),
			Amount:   amount,
			Currency: currency,
			Filters:  ledger.CreditFilters{Version: ledger.CreditFiltersVersion1, Features: features},
		},
		transactions.SettleCustomerReceivableFromPaymentTemplate{
			At:       e.Now(),
			Amount:   amount,
			Currency: currency,
			Filters:  ledger.CreditFilters{Version: ledger.CreditFiltersVersion1, Features: features},
		},
	)
	require.NoError(t, err)

	_, err = e.Deps.HistoricalLedger.CommitGroup(t.Context(), transactions.GroupInputs(e.Namespace, nil, inputs...))
	require.NoError(t, err)
}

func (e *testEnv) currencyReference(code currencyx.Code) currencies.CurrencyReference {
	if code == e.Currency {
		return e.CurrencyReference()
	}

	return currencies.NewCurrencyReference(code)
}

func (e *testEnv) createUsageBasedCharge(t *testing.T, unitPrice alpacadecimal.Decimal, settlementMode productcatalog.SettlementMode, servicePeriod timeutil.ClosedPeriod) usagebased.Charge {
	return e.createUsageBasedChargeInCurrency(t, unitPrice, settlementMode, servicePeriod, e.Currency)
}

func (e *testEnv) createUsageBasedChargeInCurrency(t *testing.T, unitPrice alpacadecimal.Decimal, settlementMode productcatalog.SettlementMode, servicePeriod timeutil.ClosedPeriod, currency currencyx.Code) usagebased.Charge {
	t.Helper()

	createdCharges, err := e.usageBasedService.Create(t.Context(), usagebased.CreateInput{
		Namespace: e.Namespace,
		Intents: usagebased.NewCreateIntents(
			usagebased.Intent{
				Intent: chargemeta.Intent{
					ManagedBy:  billing.SystemManagedLine,
					CustomerID: e.CustomerID.ID,
					Currency:   currenciestestutils.NewFiatCurrency(t, currency),
					TaxConfig: productcatalog.TaxCodeConfig{
						TaxCodeID: e.taxCodeID,
					},
				},
				IntentMutableFields: usagebased.IntentMutableFields{
					IntentMutableFields: chargemeta.IntentMutableFields{
						Name:              "API Requests",
						ServicePeriod:     servicePeriod,
						FullServicePeriod: servicePeriod,
						BillingPeriod:     servicePeriod,
					},
					InvoiceAt: e.Now().Add(-time.Minute),
					Price:     *productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: unitPrice}),
				},
				FeatureKey:     testFeatureKey,
				SettlementMode: settlementMode,
			},
		),
	})
	require.NoError(t, err)
	require.Len(t, createdCharges, 1)

	return createdCharges[0].Charge
}

func (e *testEnv) createFlatFeeCharge(t *testing.T, amount alpacadecimal.Decimal, settlementMode productcatalog.SettlementMode, servicePeriod timeutil.ClosedPeriod, featureKeys ...string) flatfee.Charge {
	return e.createFlatFeeChargeInCurrency(t, amount, settlementMode, servicePeriod, e.Currency, featureKeys...)
}

func (e *testEnv) createFlatFeeChargeInCurrency(t *testing.T, amount alpacadecimal.Decimal, settlementMode productcatalog.SettlementMode, servicePeriod timeutil.ClosedPeriod, currency currencyx.Code, featureKeys ...string) flatfee.Charge {
	t.Helper()

	require.LessOrEqual(t, len(featureKeys), 1)

	featureKey := ""
	if len(featureKeys) == 1 {
		featureKey = featureKeys[0]
	}

	createdCharges, err := e.flatFeeService.Create(t.Context(), flatfee.CreateInput{
		Namespace: e.Namespace,
		Intents: []flatfee.Intent{
			{
				Intent: chargemeta.Intent{
					ManagedBy:  billing.SystemManagedLine,
					CustomerID: e.CustomerID.ID,
					Currency:   currenciestestutils.NewFiatCurrency(t, currency),
					TaxConfig: productcatalog.TaxCodeConfig{
						TaxCodeID: e.taxCodeID,
					},
				},
				IntentMutableFields: flatfee.IntentMutableFields{
					IntentMutableFields: chargemeta.IntentMutableFields{
						Name:              "Platform Fee",
						ServicePeriod:     servicePeriod,
						FullServicePeriod: servicePeriod,
						BillingPeriod:     servicePeriod,
					},
					InvoiceAt:             e.Now().Add(-time.Minute),
					PaymentTerm:           productcatalog.InAdvancePaymentTerm,
					AmountBeforeProration: amount,
				},
				FeatureKey:     lo.EmptyableToPtr(featureKey),
				SettlementMode: settlementMode,
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, createdCharges, 1)

	return createdCharges[0].Charge
}

func (e *testEnv) advanceFlatFeeCharge(t *testing.T, charge flatfee.Charge) flatfee.Charge {
	t.Helper()

	chargeCustomerID := customer.CustomerID{
		Namespace: charge.Namespace,
		ID:        charge.Intent.GetCustomerID(),
	}
	require.Equal(t, e.CustomerID, chargeCustomerID, "charge scope differs from test env scope")

	_, err := e.Deps.ResolversService.GetCustomerAccounts(t.Context(), chargeCustomerID)
	require.NoError(t, err, "customer accounts should exist for charge scope before advance")

	latestCharges, err := e.flatFeeService.GetByIDs(t.Context(), flatfee.GetByIDsInput{
		Namespace: charge.Namespace,
		IDs:       []string{charge.ID},
		Expands:   chargemeta.Expands{chargemeta.ExpandRealizations},
	})
	require.NoError(t, err)
	require.Len(t, latestCharges, 1)
	require.Equal(t, e.CustomerID.ID, latestCharges[0].Intent.GetCustomerID(), "persisted charge customer differs from test env customer")
	require.Equal(t, e.Namespace, latestCharges[0].Namespace, "persisted charge namespace differs from test env namespace")

	advancedCharge, err := e.flatFeeService.AdvanceCharge(t.Context(), flatfee.AdvanceChargeInput{
		ChargeID: charge.GetChargeID(),
	})
	require.NoError(t, err)
	require.NotNil(t, advancedCharge.Charge)

	return *advancedCharge.Charge
}

func (e *testEnv) createPendingInvoiceCreditGrant(t *testing.T, amount alpacadecimal.Decimal, currency currencyx.Code, features ...string) creditpurchase.Charge {
	t.Helper()

	return e.createCreditPurchase(t, amount, currency, nil, creditpurchase.FeatureFilters(features), creditpurchase.NewInvoiceSettlement())
}

func (e *testEnv) createPromotionalCreditGrant(t *testing.T, amount alpacadecimal.Decimal, currency currencyx.Code, effectiveAt *time.Time, features ...string) creditpurchase.Charge {
	t.Helper()

	return e.createCreditPurchase(t, amount, currency, effectiveAt, creditpurchase.FeatureFilters(features), creditpurchase.NewSettlement(creditpurchase.PromotionalSettlement{}))
}

func (e *testEnv) markCreditPurchaseDeleted(t *testing.T, charge creditpurchase.Charge) {
	t.Helper()

	_, err := e.DB.ChargeCreditPurchase.UpdateOneID(charge.ID).
		SetStatus(chargemeta.ChargeStatusDeleted).
		SetStatusDetailed(creditpurchase.StatusDeleted).
		Save(t.Context())
	require.NoError(t, err)
}

func (e *testEnv) createCreditPurchase(
	t *testing.T,
	amount alpacadecimal.Decimal,
	currency currencyx.Code,
	effectiveAt *time.Time,
	features creditpurchase.FeatureFilters,
	settlement creditpurchase.Settlement,
) creditpurchase.Charge {
	t.Helper()

	periodAt := clock.Now()
	if effectiveAt != nil {
		periodAt = *effectiveAt
	}

	servicePeriod := timeutil.ClosedPeriod{
		From: periodAt,
		To:   periodAt,
	}
	var costBasis creditpurchase.CostBasis
	if settlement.Type() != creditpurchase.SettlementTypePromotional {
		costBasis = creditpurchase.NewCostBasis(creditpurchase.FiatCostBasis{
			Rate: alpacadecimal.NewFromInt(1),
		})
	}

	result, err := e.creditPurchase.Create(t.Context(), creditpurchase.CreateInput{
		Namespace: e.Namespace,
		Intent: creditpurchase.Intent{
			Intent: chargemeta.Intent{
				ManagedBy:  billing.SubscriptionManagedLine,
				CustomerID: e.CustomerID.ID,
				Currency:   currenciestestutils.NewFiatCurrency(t, currency),
				TaxConfig: productcatalog.TaxCodeConfig{
					TaxCodeID: e.taxCodeID,
				},
			},
			IntentMutableFields: creditpurchase.IntentMutableFields{
				IntentMutableFields: chargemeta.IntentMutableFields{
					Name:              "Funding",
					ServicePeriod:     servicePeriod,
					BillingPeriod:     servicePeriod,
					FullServicePeriod: servicePeriod,
				},
				CreditAmount: amount,
				EffectiveAt:  effectiveAt,
				Filters:      ledger.CreditFilters{Version: ledger.CreditFiltersVersion1, Features: features},
				Settlement:   settlement,
			},
			CostBasis: costBasis,
		},
	})
	require.NoError(t, err)

	return result.Charge
}

type chargeStore struct {
	search                charges.ChargesSearchAdapter
	creditPurchaseService creditpurchase.Service
	flatFeeService        flatfee.Service
	usageBasedService     usagebased.Service
}

func (l chargeStore) GetByIDs(ctx context.Context, input charges.GetByIDsInput) (charges.Charges, error) {
	searchResult, err := l.search.GetByIDs(ctx, input)
	if err != nil {
		return nil, err
	}

	flatFeeIDs := make([]string, 0, len(searchResult))
	creditPurchaseIDs := make([]string, 0, len(searchResult))
	usageBasedIDs := make([]string, 0, len(searchResult))
	for _, item := range searchResult {
		switch item.Type {
		case chargemeta.ChargeTypeCreditPurchase:
			creditPurchaseIDs = append(creditPurchaseIDs, item.ID.ID)
		case chargemeta.ChargeTypeFlatFee:
			flatFeeIDs = append(flatFeeIDs, item.ID.ID)
		case chargemeta.ChargeTypeUsageBased:
			usageBasedIDs = append(usageBasedIDs, item.ID.ID)
		}
	}

	flatFeeCharges, err := l.flatFeeService.GetByIDs(ctx, flatfee.GetByIDsInput{
		Namespace: input.Namespace,
		IDs:       flatFeeIDs,
		Expands:   input.Expands,
	})
	if err != nil {
		return nil, err
	}

	creditPurchaseCharges, err := l.creditPurchaseService.GetByIDs(ctx, creditpurchase.GetByIDsInput{
		Namespace: input.Namespace,
		IDs:       creditPurchaseIDs,
		Expands:   input.Expands,
	})
	if err != nil {
		return nil, err
	}

	usageBasedCharges, err := l.usageBasedService.GetByIDs(ctx, usagebased.GetByIDsInput{
		Namespace: input.Namespace,
		IDs:       usageBasedIDs,
		Expands:   input.Expands,
	})
	if err != nil {
		return nil, err
	}

	chargesByID := make(map[string]charges.Charge, len(flatFeeCharges)+len(creditPurchaseCharges)+len(usageBasedCharges))
	for _, charge := range creditPurchaseCharges {
		chargesByID[charge.ID] = charges.NewCharge(charge)
	}

	for _, charge := range flatFeeCharges {
		chargesByID[charge.ID] = charges.NewCharge(charge)
	}

	for _, charge := range usageBasedCharges {
		chargesByID[charge.ID] = charges.NewCharge(charge)
	}

	items := make(charges.Charges, 0, len(searchResult))
	for _, item := range searchResult {
		charge, ok := chargesByID[item.ID.ID]
		if !ok {
			continue
		}

		items = append(items, charge)
	}

	return items, nil
}

func (l chargeStore) ListCharges(ctx context.Context, input charges.ListChargesInput) (pagination.Result[charges.Charge], error) {
	searchResult, err := l.search.ListCharges(ctx, input)
	if err != nil {
		return pagination.Result[charges.Charge]{}, err
	}

	flatFeeIDs := make([]string, 0, len(searchResult.Items))
	creditPurchaseIDs := make([]string, 0, len(searchResult.Items))
	usageBasedIDs := make([]string, 0, len(searchResult.Items))
	for _, item := range searchResult.Items {
		switch item.Type {
		case chargemeta.ChargeTypeCreditPurchase:
			creditPurchaseIDs = append(creditPurchaseIDs, item.ID.ID)
		case chargemeta.ChargeTypeFlatFee:
			flatFeeIDs = append(flatFeeIDs, item.ID.ID)
		case chargemeta.ChargeTypeUsageBased:
			usageBasedIDs = append(usageBasedIDs, item.ID.ID)
		}
	}

	flatFeeCharges, err := l.flatFeeService.GetByIDs(ctx, flatfee.GetByIDsInput{
		Namespace: input.Namespace,
		IDs:       flatFeeIDs,
		Expands:   input.Expands,
	})
	if err != nil {
		return pagination.Result[charges.Charge]{}, err
	}

	creditPurchaseCharges, err := l.creditPurchaseService.GetByIDs(ctx, creditpurchase.GetByIDsInput{
		Namespace: input.Namespace,
		IDs:       creditPurchaseIDs,
		Expands:   input.Expands,
	})
	if err != nil {
		return pagination.Result[charges.Charge]{}, err
	}

	usageBasedCharges, err := l.usageBasedService.GetByIDs(ctx, usagebased.GetByIDsInput{
		Namespace: input.Namespace,
		IDs:       usageBasedIDs,
		Expands:   input.Expands,
	})
	if err != nil {
		return pagination.Result[charges.Charge]{}, err
	}

	chargesByID := make(map[string]charges.Charge, len(flatFeeCharges)+len(creditPurchaseCharges)+len(usageBasedCharges))
	for _, charge := range creditPurchaseCharges {
		chargesByID[charge.ID] = charges.NewCharge(charge)
	}

	for _, charge := range flatFeeCharges {
		chargesByID[charge.ID] = charges.NewCharge(charge)
	}

	for _, charge := range usageBasedCharges {
		chargesByID[charge.ID] = charges.NewCharge(charge)
	}

	items := make([]charges.Charge, 0, len(chargesByID))
	for _, item := range searchResult.Items {
		charge, ok := chargesByID[item.ID.ID]
		if !ok {
			continue
		}

		items = append(items, charge)
	}

	return pagination.Result[charges.Charge]{
		Page:       searchResult.Page,
		TotalCount: searchResult.TotalCount,
		Items:      items,
	}, nil
}

type mockCustomerOverrideService struct {
	billing.Service

	customer customer.Customer
}

func (s mockCustomerOverrideService) GetCustomer(context.Context, customer.GetCustomerInput) (*customer.Customer, error) {
	return &s.customer, nil
}

func (s mockCustomerOverrideService) SetCustomerBillingProfile(context.Context, billing.SetCustomerBillingProfileInput) (billing.CustomerBillingProfile, error) {
	return billing.CustomerBillingProfile{}, nil
}

func (s mockCustomerOverrideService) ClearCustomerBillingProfile(context.Context, billing.ClearCustomerBillingProfileInput) error {
	return nil
}

func (s mockCustomerOverrideService) GetCustomerBillingProfile(context.Context, billing.GetCustomerBillingProfileInput) (billing.CustomerBillingProfile, error) {
	return billing.CustomerBillingProfile{
		Customer: &s.customer,
	}, nil
}

func (s mockCustomerOverrideService) GetCustomerApp(context.Context, billing.GetCustomerAppInput) (app.App, error) {
	return nil, nil
}

func (s mockCustomerOverrideService) ListCustomerBillingProfiles(context.Context, billing.ListCustomerBillingProfilesInput) (billing.ListCustomerBillingProfilesResult, error) {
	return billing.ListCustomerBillingProfilesResult{}, nil
}

func (s mockCustomerOverrideService) SetGatheringLineSubscriptionReferenceByChargeID(context.Context, billing.SetLineSubscriptionReferenceByChargeIDInput) error {
	return nil
}

func (s mockCustomerOverrideService) SetStandardLineSubscriptionReferenceByChargeID(context.Context, billing.SetLineSubscriptionReferenceByChargeIDInput) error {
	return nil
}
