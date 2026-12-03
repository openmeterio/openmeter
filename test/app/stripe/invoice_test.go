package appstripe

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/invopop/gobl/currency"
	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
	"github.com/stripe/stripe-go/v80"
	metricnoop "go.opentelemetry.io/otel/metric/noop"

	"github.com/openmeterio/openmeter/openmeter/app"
	appstripe "github.com/openmeterio/openmeter/openmeter/app/stripe"
	appstripeadapter "github.com/openmeterio/openmeter/openmeter/app/stripe/adapter"
	stripeclient "github.com/openmeterio/openmeter/openmeter/app/stripe/client"
	appstripeservice "github.com/openmeterio/openmeter/openmeter/app/stripe/service"
	"github.com/openmeterio/openmeter/openmeter/billing"
	billingconvert "github.com/openmeterio/openmeter/openmeter/billing/apiconvert"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	chargestestutils "github.com/openmeterio/openmeter/openmeter/billing/charges/testutils"
	creditgrant "github.com/openmeterio/openmeter/openmeter/billing/creditgrant"
	creditgrantservice "github.com/openmeterio/openmeter/openmeter/billing/creditgrant/service"
	billinghttpdriver "github.com/openmeterio/openmeter/openmeter/billing/httpdriver"
	"github.com/openmeterio/openmeter/openmeter/customer"
	enttx "github.com/openmeterio/openmeter/openmeter/ent/tx"
	advancetestutils "github.com/openmeterio/openmeter/openmeter/ledger/advance/testutils"
	ledgerbreakage "github.com/openmeterio/openmeter/openmeter/ledger/breakage"
	ledgerchargeadapter "github.com/openmeterio/openmeter/openmeter/ledger/chargeadapter"
	ledgercollector "github.com/openmeterio/openmeter/openmeter/ledger/collector"
	"github.com/openmeterio/openmeter/openmeter/ledger/creditvoid"
	ledgerresolvers "github.com/openmeterio/openmeter/openmeter/ledger/resolvers"
	ledgertestutils "github.com/openmeterio/openmeter/openmeter/ledger/testutils"
	"github.com/openmeterio/openmeter/openmeter/ledger/transactions"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/secret"
	secretadapter "github.com/openmeterio/openmeter/openmeter/secret/adapter"
	secretservice "github.com/openmeterio/openmeter/openmeter/secret/service"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/openmeter/taxcode"
	taxcodetestutils "github.com/openmeterio/openmeter/openmeter/taxcode/testutils"
	omtestutils "github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
	billingtest "github.com/openmeterio/openmeter/test/billing"
)

type StripeInvoiceTestSuite struct {
	billingtest.BaseSuite

	AppStripeService appstripe.Service
	Fixture          *Fixture
	SecretService    secret.Service
	StripeAppClient  *StripeAppClientMock
	Charges          charges.Service
	CreditGrant      creditgrant.Service
	LedgerResolver   *ledgerresolvers.AccountResolver

	// lastAddedInvoiceLines holds the line params of the most recent AddInvoiceLines call,
	// captured by the echo stub so tests can assert the tax settings sent to Stripe.
	lastAddedInvoiceLines []*stripe.InvoiceItemParams

	// lastUpdatedInvoiceLines holds the line params of the most recent UpdateInvoiceLines call.
	lastUpdatedInvoiceLines []*stripeclient.StripeInvoiceItemWithID

	// syncedStripeLineItems holds the Stripe line items the echo stub handed out for the most
	// recent AddInvoiceLines call, so the re-sync stub can list them back.
	syncedStripeLineItems []*stripe.InvoiceLineItem
}

func TestStripeInvoicing(t *testing.T) {
	suite.Run(t, &StripeInvoiceTestSuite{})
}

func (s *StripeInvoiceTestSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()

	// Secret
	secretAdapter := secretadapter.New()

	secretService, err := secretservice.New(secretservice.Config{
		Adapter: secretAdapter,
	})
	s.Require().NoError(err, "failed to create secret service")

	s.SecretService = secretService

	// Stripe Client
	stripeClient := &StripeClientMock{}
	stripeAppClient := &StripeAppClientMock{}

	s.StripeAppClient = stripeAppClient

	// App Stripe
	appStripeAdapter, err := appstripeadapter.New(appstripeadapter.Config{
		Client:               s.DBClient,
		AppService:           s.AppService,
		CustomerService:      s.CustomerService,
		SecretService:        secretService,
		WebhookSecretService: secretService,
		StripeClientFactory: func(config stripeclient.StripeClientConfig) (stripeclient.StripeClient, error) {
			return stripeClient, nil
		},
		StripeAppClientFactory: func(config stripeclient.StripeAppClientConfig) (stripeclient.StripeAppClient, error) {
			return stripeAppClient, nil
		},
		Logger: slog.Default(),
	})
	s.Require().NoError(err, "failed to create app stripe adapter")

	webhookURLGenerator, err := appstripeservice.NewBaseURLWebhookURLGenerator("http://localhost:8888")
	if err != nil {
		s.Require().NoError(err, "failed to create webhook url generator")
	}

	appStripeService, err := appstripeservice.New(appstripeservice.Config{
		Adapter:             appStripeAdapter,
		AppService:          s.AppService,
		SecretService:       secretService,
		BillingService:      s.BillingService,
		Logger:              slog.Default(),
		Publisher:           eventbus.NewMock(s.T()),
		WebhookURLGenerator: webhookURLGenerator,
	})
	s.Require().NoError(err, "failed to create app stripe service")

	s.AppStripeService = appStripeService

	ledgerDeps, err := ledgertestutils.InitDeps(s.DBClient, slog.Default())
	s.Require().NoError(err, "failed to initialize ledger dependencies")

	s.LedgerResolver = ledgerDeps.ResolversService

	breakageService := ledgerbreakage.NewNoopService()

	advanceService := advancetestutils.NewService(s.T(), ledgerDeps, breakageService)

	collectorService, err := ledgercollector.NewService(ledgercollector.Config{
		Meter:   metricnoop.NewMeterProvider().Meter("test"),
		Logger:  omtestutils.NewDiscardLogger(s.T()),
		Advance: advanceService,
		Ledger:  ledgerDeps.HistoricalLedger,
		Dependencies: transactions.ResolverDependencies{
			AccountService: ledgerDeps.ResolversService,
			AccountCatalog: ledgerDeps.AccountService,
			BalanceQuerier: ledgerDeps.HistoricalLedger,
		},
		Breakage:           breakageService,
		AccountLocker:      ledgerDeps.AccountService,
		TransactionManager: enttx.NewCreator(s.DBClient),
	})
	s.Require().NoError(err)

	creditPurchaseHandler, err := ledgerchargeadapter.NewCreditPurchaseHandler(ledgerchargeadapter.CreditPurchaseHandlerConfig{
		Ledger:             ledgerDeps.HistoricalLedger,
		BalanceQuerier:     ledgerDeps.HistoricalLedger,
		AccountResolver:    ledgerDeps.ResolversService,
		AccountCatalog:     ledgerDeps.AccountService,
		AdvanceService:     advanceService,
		BreakageService:    breakageService,
		TransactionManager: enttx.NewCreator(s.DBClient),
	})
	s.Require().NoError(err)

	chargeStack, err := chargestestutils.NewServices(s.T(), chargestestutils.Config{
		Client:                s.DBClient,
		Logger:                slog.Default(),
		BillingService:        s.BillingService,
		FeatureMeterResolver:  s.FeatureMeterResolver,
		StreamingConnector:    s.MockStreamingConnector,
		TaxCodeService:        s.TaxCodeEnv.Service,
		CustomerService:       s.CustomerService,
		FlatFeeHandler:        ledgerchargeadapter.NewFlatFeeHandler(ledgerDeps.HistoricalLedger, transactions.ResolverDependencies{AccountService: ledgerDeps.ResolversService, AccountCatalog: ledgerDeps.AccountService, BalanceQuerier: ledgerDeps.HistoricalLedger}, collectorService),
		CreditPurchaseHandler: creditPurchaseHandler,
		UsageBasedHandler:     ledgerchargeadapter.NewUsageBasedHandler(ledgerDeps.HistoricalLedger, transactions.ResolverDependencies{AccountService: ledgerDeps.ResolversService, AccountCatalog: ledgerDeps.AccountService, BalanceQuerier: ledgerDeps.HistoricalLedger}, collectorService),
	})
	s.Require().NoError(err, "failed to initialize charges service")
	s.Charges = chargeStack.ChargesService

	creditGrantService, err := creditgrantservice.New(creditgrantservice.Config{
		CreditPurchaseService: chargeStack.CreditPurchaseService,
		ChargesService:        chargeStack.ChargesService,
		BillingService:        s.BillingService,
		CustomerService:       s.CustomerService,
		CreditVoidService:     creditvoid.NewNoopService(),
		TransactionManager:    enttx.NewCreator(s.DBClient),
		CurrencyResolver:      chargeStack.CurrencyResolver,
	})
	s.Require().NoError(err, "failed to initialize credit grant service")
	s.CreditGrant = creditGrantService

	// Fixture
	s.Fixture = NewFixture(s.AppService, s.CustomerService, stripeClient, stripeAppClient)
}

func (s *StripeInvoiceTestSuite) TearDownTest() {
	s.StripeAppClient.Restore()
	s.lastAddedInvoiceLines = nil
	s.lastUpdatedInvoiceLines = nil
	s.syncedStripeLineItems = nil
}

type ubpFeatures struct {
	flatPerUnit     feature.Feature
	flatPerUsage    feature.Feature
	tieredGraduated feature.Feature
	tieredVolume    feature.Feature
	aiFlatPerUnit   feature.Feature
}

func (s *StripeInvoiceTestSuite) TestComplexInvoice() {
	namespace := "ns-ubp-invoicing"
	ctx := context.Background()

	periodStart := lo.Must(time.Parse(time.RFC3339, "2024-09-02T12:13:14Z"))
	periodEnd := lo.Must(time.Parse(time.RFC3339, "2024-09-03T12:13:14Z"))
	clock.FreezeTime(periodStart)
	defer clock.UnFreeze()

	defaultStripeTaxCode := "txcd_10000000"
	overrideStripeTaxCode := "txcd_20000000"

	sandboxApp := s.InstallSandboxApp(s.T(), namespace)

	defaultTaxCodes := s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), namespace, taxcodetestutils.ProvisionDefaultTaxCodesInput{
		InvoicingAppMappings: taxcode.TaxCodeAppMappings{
			{AppType: app.AppTypeStripe, TaxCode: defaultStripeTaxCode},
		},
	})
	overrideTaxCode := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeStripe, overrideStripeTaxCode)

	flatPerUnitMeterID := ulid.Make().String()
	flatPerUsageMeterID := ulid.Make().String()
	tieredGraduatedMeterID := ulid.Make().String()
	tieredVolumeMeterID := ulid.Make().String()
	aiFlatPerUnitMeterID := ulid.Make().String()

	err := s.MeterAdapter.ReplaceMeters(ctx, []meter.Meter{
		{
			ManagedResource: models.ManagedResource{
				ID: flatPerUnitMeterID,
				NamespacedModel: models.NamespacedModel{
					Namespace: namespace,
				},
				ManagedModel: models.ManagedModel{
					CreatedAt: time.Now(),
					UpdatedAt: time.Now(),
				},
				Name: "Meter 1",
			},
			Key:           "flat-per-unit",
			Aggregation:   meter.MeterAggregationSum,
			EventType:     "test",
			ValueProperty: lo.ToPtr("$.value"),
		},
		{
			ManagedResource: models.ManagedResource{
				ID: flatPerUsageMeterID,
				NamespacedModel: models.NamespacedModel{
					Namespace: namespace,
				},
				ManagedModel: models.ManagedModel{
					CreatedAt: time.Now(),
					UpdatedAt: time.Now(),
				},
				Name: "Meter 1",
			},
			Key:           "flat-per-usage",
			Aggregation:   meter.MeterAggregationSum,
			EventType:     "test",
			ValueProperty: lo.ToPtr("$.value"),
		},
		{
			ManagedResource: models.ManagedResource{
				ID: tieredGraduatedMeterID,
				NamespacedModel: models.NamespacedModel{
					Namespace: namespace,
				},
				ManagedModel: models.ManagedModel{
					CreatedAt: time.Now(),
					UpdatedAt: time.Now(),
				},
				Name: "Meter 1",
			},
			Key:           "tiered-graduated",
			Aggregation:   meter.MeterAggregationSum,
			EventType:     "test",
			ValueProperty: lo.ToPtr("$.value"),
		},
		{
			ManagedResource: models.ManagedResource{
				ID: tieredVolumeMeterID,
				NamespacedModel: models.NamespacedModel{
					Namespace: namespace,
				},
				ManagedModel: models.ManagedModel{
					CreatedAt: time.Now(),
					UpdatedAt: time.Now(),
				},
				Name: "Meter 1",
			},
			Key:           "tiered-volume",
			Aggregation:   meter.MeterAggregationSum,
			EventType:     "test",
			ValueProperty: lo.ToPtr("$.value"),
		},
		{
			ManagedResource: models.ManagedResource{
				ID: aiFlatPerUnitMeterID,
				NamespacedModel: models.NamespacedModel{
					Namespace: namespace,
				},
				ManagedModel: models.ManagedModel{
					CreatedAt: time.Now(),
					UpdatedAt: time.Now(),
				},
				Name: "Meter 1",
			},
			Key:           "ai-flat-per-unit",
			Aggregation:   meter.MeterAggregationSum,
			EventType:     "test",
			ValueProperty: lo.ToPtr("$.value"),
		},
	})
	s.Require().NoError(err)

	defer func() {
		err = s.MeterAdapter.ReplaceMeters(ctx, []meter.Meter{})
		s.Require().NoError(err)
	}()

	// Let's initialize the mock streaming connector with data that is out of the period so that we
	// can start with empty values
	for _, slug := range []string{"flat-per-unit", "flat-per-usage", "tiered-graduated", "tiered-volume"} {
		s.MockStreamingConnector.AddSimpleEvent(slug, 0, periodStart.Add(-time.Minute))
	}

	defer s.MockStreamingConnector.Reset()

	// Let's create the features
	// TODO[later]: we need to handle archived features, do we want to issue a warning? Can features be archived when used
	// by a draft invoice?
	features := ubpFeatures{
		flatPerUnit: lo.Must(s.FeatureService.CreateFeature(ctx, feature.CreateFeatureInputs{
			Namespace: namespace,
			Name:      "flat-per-unit",
			Key:       "flat-per-unit",
			MeterID:   lo.ToPtr(flatPerUnitMeterID),
		})),
		flatPerUsage: lo.Must(s.FeatureService.CreateFeature(ctx, feature.CreateFeatureInputs{
			Namespace: namespace,
			Name:      "flat-per-usage",
			Key:       "flat-per-usage",
			MeterID:   lo.ToPtr(flatPerUsageMeterID),
		})),
		tieredGraduated: lo.Must(s.FeatureService.CreateFeature(ctx, feature.CreateFeatureInputs{
			Namespace: namespace,
			Name:      "tiered-graduated",
			Key:       "tiered-graduated",
			MeterID:   lo.ToPtr(tieredGraduatedMeterID),
		})),
		tieredVolume: lo.Must(s.FeatureService.CreateFeature(ctx, feature.CreateFeatureInputs{
			Namespace: namespace,
			Name:      "tiered-volume",
			Key:       "tiered-volume",
			MeterID:   lo.ToPtr(tieredVolumeMeterID),
		})),
		aiFlatPerUnit: lo.Must(s.FeatureService.CreateFeature(ctx, feature.CreateFeatureInputs{
			Namespace: namespace,
			Name:      "ai-flat-per-unit",
			Key:       "ai-flat-per-unit",
			MeterID:   lo.ToPtr(aiFlatPerUnitMeterID),
		})),
	}

	// Given we have a test customer

	customerEntity, err := s.CustomerService.CreateCustomer(ctx, customer.CreateCustomerInput{
		Namespace: namespace,

		CustomerMutate: customer.CustomerMutate{
			Name:         "Test Customer",
			PrimaryEmail: lo.ToPtr("test@test.com"),
			Currency:     lo.ToPtr(currencyx.Code(currency.USD)),
			BillingAddress: &models.Address{
				Country: lo.ToPtr(models.CountryCode("US")),
			},
			UsageAttribution: &customer.CustomerUsageAttribution{
				SubjectKeys: []string{"test"},
			},
		},
	})
	s.NoError(err)
	s.NotNil(customerEntity)
	s.NotEmpty(customerEntity.ID)

	// Given we have a default profile for the namespace
	s.ProvisionBillingProfile(ctx, namespace, sandboxApp.GetID())

	s.Run("create pending invoice items", func() {
		// When we create pending invoice items
		pendingLines, err := s.BillingService.CreatePendingInvoiceLines(ctx,
			billing.CreatePendingInvoiceLinesInput{
				ChangeSource: billing.ChangeSourceAPIRequest,
				Customer:     customerEntity.GetID(),
				Currency:     currencyx.FiatCode(currency.USD),
				Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
					{
						// Covered case: Discount caused by maximum amount
						GatheringLineBase: billing.GatheringLineBase{
							ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
								Name: "UBP - FLAT per unit",
							}),
							ServicePeriod: timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
							InvoiceAt:     periodEnd,
							ManagedBy:     billing.ManuallyManagedLine,
							FeatureKey:    features.flatPerUnit.Key,
							Price: lo.FromPtr(productcatalog.NewPriceFrom(productcatalog.UnitPrice{
								Amount: alpacadecimal.NewFromFloat(100),
								Commitments: productcatalog.Commitments{
									MaximumAmount: lo.ToPtr(alpacadecimal.NewFromFloat(2000)),
								},
							}),
							),
						},
					},
					{
						// Covered case: Very small per unit amount, high quantity, rounding to two decimal places
						GatheringLineBase: billing.GatheringLineBase{
							ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
								Name: "UBP - AI Usecase",
							}),
							ServicePeriod: timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
							InvoiceAt:     periodEnd,
							ManagedBy:     billing.ManuallyManagedLine,
							FeatureKey:    features.aiFlatPerUnit.Key,
							Price: lo.FromPtr(productcatalog.NewPriceFrom(productcatalog.UnitPrice{
								Amount: alpacadecimal.NewFromFloat(0.00000075),
							})),
							TaxConfig: &productcatalog.TaxCodeConfig{
								Behavior:  lo.ToPtr(productcatalog.InclusiveTaxBehavior),
								TaxCodeID: defaultTaxCodes.InvoicingTaxCodeID,
							},
						},
					},
					{
						// Covered case: Flat line represented as UBP item
						GatheringLineBase: billing.GatheringLineBase{
							ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
								Name: "UBP - FLAT per any usage",
							}),
							ServicePeriod: timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
							InvoiceAt:     periodEnd,
							ManagedBy:     billing.ManuallyManagedLine,
							FeatureKey:    features.flatPerUsage.Key,
							Price: lo.FromPtr(productcatalog.NewPriceFrom(productcatalog.FlatPrice{
								Amount:      alpacadecimal.NewFromFloat(100),
								PaymentTerm: productcatalog.InArrearsPaymentTerm,
							})),
							TaxConfig: &productcatalog.TaxCodeConfig{
								Behavior:  lo.ToPtr(productcatalog.ExclusiveTaxBehavior),
								TaxCodeID: overrideTaxCode.ID,
							},
						},
					},
					{
						// Covered case: Multiple lines per item, tier boundary is fractional
						GatheringLineBase: billing.GatheringLineBase{
							ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
								Name: "UBP - Tiered graduated",
							}),
							ServicePeriod: timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
							InvoiceAt:     periodEnd,
							ManagedBy:     billing.ManuallyManagedLine,
							FeatureKey:    features.tieredGraduated.Key,
							Price: lo.FromPtr(productcatalog.NewPriceFrom(productcatalog.TieredPrice{
								Mode: productcatalog.GraduatedTieredPrice,
								Tiers: []productcatalog.PriceTier{
									{
										UpToAmount: lo.ToPtr(alpacadecimal.NewFromFloat(9.5)),
										UnitPrice: &productcatalog.PriceTierUnitPrice{
											Amount: alpacadecimal.NewFromFloat(100),
										},
									},
									{
										UpToAmount: lo.ToPtr(alpacadecimal.NewFromFloat(20)),
										UnitPrice: &productcatalog.PriceTierUnitPrice{
											Amount: alpacadecimal.NewFromFloat(90),
										},
									},
									{
										UnitPrice: &productcatalog.PriceTierUnitPrice{
											Amount: alpacadecimal.NewFromFloat(80),
										},
									},
								},
							})),
						},
					},
					{
						// Covered case: minimum amount charges
						GatheringLineBase: billing.GatheringLineBase{
							ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
								Name: "UBP - Tiered volume",
							}),
							ServicePeriod: timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
							InvoiceAt:     periodEnd,
							ManagedBy:     billing.ManuallyManagedLine,
							FeatureKey:    features.tieredVolume.Key,
							Price: lo.FromPtr(productcatalog.NewPriceFrom(productcatalog.TieredPrice{
								Mode: productcatalog.VolumeTieredPrice,
								Tiers: []productcatalog.PriceTier{
									{
										UpToAmount: lo.ToPtr(alpacadecimal.NewFromFloat(10)),
										UnitPrice: &productcatalog.PriceTierUnitPrice{
											Amount: alpacadecimal.NewFromFloat(100),
										},
									},
									{
										UpToAmount: lo.ToPtr(alpacadecimal.NewFromFloat(20)),
										UnitPrice: &productcatalog.PriceTierUnitPrice{
											Amount: alpacadecimal.NewFromFloat(90),
										},
									},
									{
										UnitPrice: &productcatalog.PriceTierUnitPrice{
											Amount: alpacadecimal.NewFromFloat(80),
										},
									},
								},
								Commitments: productcatalog.Commitments{
									MinimumAmount: lo.ToPtr(alpacadecimal.NewFromFloat(3000)),
								},
							})),
						},
					},
				}),
			},
		)
		s.NoError(err)
		s.Len(pendingLines.Lines, 5)
	})

	clock.FreezeTime(periodEnd.Add(time.Minute))

	var app app.App
	var customerData appstripe.CustomerData
	var invoice billing.StandardInvoice
	var invoicingApp billing.InvoicingApp

	// Setup the app with the customer
	s.Run("setup app, customer and invoice", func() {
		app, err = s.Fixture.setupApp(ctx, namespace)
		s.NoError(err)

		customerData, err = s.Fixture.setupAppCustomerData(ctx, app, customerEntity)
		s.NoError(err)

		// Covered case: most measurements are fractional
		s.MockStreamingConnector.AddSimpleEvent("flat-per-unit", 32.2, periodStart.Add(time.Minute))
		s.MockStreamingConnector.AddSimpleEvent("flat-per-usage", 2, periodStart.Add(time.Minute))
		s.MockStreamingConnector.AddSimpleEvent("tiered-graduated", 35.3, periodStart.Add(time.Minute))
		s.MockStreamingConnector.AddSimpleEvent("tiered-volume", 15.3, periodStart.Add(time.Minute))
		s.MockStreamingConnector.AddSimpleEvent("ai-flat-per-unit", 103000025, periodStart.Add(time.Minute))

		// When we create an invoice
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: customerEntity.GetID(),
			AsOf:     &periodEnd,
		})
		s.NoError(err)
		s.Len(invoices, 1)

		invoice = lo.Must(invoices[0].RemoveCircularReferences())

		// The billing profile uses the sandbox app, so the draft calculation stamped no Stripe
		// codes. Stamp them as a calculation for the Stripe app would.
		stripeCodesByTaxCodeID := map[string]string{
			defaultTaxCodes.InvoicingTaxCodeID: defaultStripeTaxCode,
			overrideTaxCode.ID:                 overrideStripeTaxCode,
		}

		for _, line := range invoice.Lines.OrEmpty() {
			if line.TaxConfig != nil {
				if code, ok := stripeCodesByTaxCodeID[line.TaxConfig.TaxCodeID]; ok {
					line.InvoicingAppTaxCode = lo.ToPtr(code)
				}
			}
		}

		// Create a new invoice for the customer.
		invoicingApp, err = billing.GetApp(app)
		s.NoError(err)
	})

	s.Run("upsert invoice", func() {
		// Mock the stripe client to return the created invoice.
		s.StripeAppClient.
			On("CreateInvoice", stripeclient.CreateInvoiceInput{
				AppID:               app.GetID(),
				CustomerID:          customerEntity.GetID(),
				InvoiceID:           invoice.ID,
				AutomaticTaxEnabled: true,
				CollectionMethod:    billing.CollectionMethodChargeAutomatically,
				StripeCustomerID:    customerData.StripeCustomerID,
				Currency:            "USD",
			}).
			Once().
			Return(&stripe.Invoice{
				ID: "stripe-invoice-id",
				Customer: &stripe.Customer{
					ID: customerData.StripeCustomerID,
				},
				Currency: "USD",
				Lines: &stripe.InvoiceLineItemList{
					Data: []*stripe.InvoiceLineItem{},
				},
			}, nil)

		// TODO: do not share env between tests
		defer s.StripeAppClient.Restore()

		expectedPeriodStartUnix := periodStart.Truncate(streaming.MinimumWindowSizeDuration).Unix()
		expectedPeriodEndUnix := periodEnd.Truncate(streaming.MinimumWindowSizeDuration).Unix()

		getParentOfDetailedLine := func(detailedLine billing.DetailedLine) *billing.StandardLine {
			for _, line := range invoice.Lines.OrEmpty() {
				_, found := lo.Find(line.DetailedLines, func(dl billing.DetailedLine) bool {
					return dl.ID == detailedLine.ID
				})

				if found {
					return line
				}
			}

			return nil
		}

		getLine := func(description string) *billing.DetailedLine {
			for _, lineWithTax := range invoice.GetLeafLinesWithResolvedTaxConfig() {
				line := lineWithTax.DetailedLine
				name := line.Name
				if line.Description != nil {
					name = fmt.Sprintf("%s (%s)", name, *line.Description)
				}

				if name == description {
					return &line
				}
			}

			return nil
		}

		getLineID := func(description string) string {
			line := getLine(description)
			return line.ID
		}

		getDiscountID := func(description string) string {
			r, err := regexp.Compile(`^(.+) \((.+)\)$`)
			s.NoError(err)

			group := r.FindAllStringSubmatch(description, -1)

			id := ""

			line := getLine(group[0][1])
			if line == nil {
				return id
			}

			for _, discount := range line.AmountDiscounts {
				if lo.FromPtr(discount.Description) != "" && group[0][2] == lo.FromPtr(discount.Description) {
					return discount.GetID()
				}
			}

			return id
		}

		expectedInvoiceAddLines := []*stripe.InvoiceItemParams{
			{
				Amount:      lo.ToPtr(int64(7725)),
				Description: lo.ToPtr("UBP - AI Usecase: usage in period (103,000,025 x $0.000001)"),
				Customer:    lo.ToPtr(customerData.StripeCustomerID),

				Period: &stripe.InvoiceItemPeriodParams{
					Start: lo.ToPtr(expectedPeriodStartUnix),
					End:   lo.ToPtr(expectedPeriodEndUnix),
				},
				Metadata: map[string]string{
					"om_line_id":   getLineID("UBP - AI Usecase: usage in period"),
					"om_line_type": "line",
				},
			},
			{
				Amount:      lo.ToPtr(int64(10000)),
				Description: lo.ToPtr("UBP - FLAT per any usage"),
				Customer:    lo.ToPtr(customerData.StripeCustomerID),
				Period: &stripe.InvoiceItemPeriodParams{
					Start: lo.ToPtr(expectedPeriodStartUnix),
					End:   lo.ToPtr(expectedPeriodEndUnix),
				},
				Metadata: map[string]string{
					"om_line_id":   getLineID("UBP - FLAT per any usage"),
					"om_line_type": "line",
				},
			},
			{
				Amount:      lo.ToPtr(int64(322000)),
				Description: lo.ToPtr("UBP - FLAT per unit: usage in period (32.20 x $100)"),
				Customer:    lo.ToPtr(customerData.StripeCustomerID),
				Period: &stripe.InvoiceItemPeriodParams{
					Start: lo.ToPtr(expectedPeriodStartUnix),
					End:   lo.ToPtr(expectedPeriodEndUnix),
				},
				Metadata: map[string]string{
					"om_line_id":   getLineID("UBP - FLAT per unit: usage in period"),
					"om_line_type": "line",
				},
			},
			{
				Amount:      lo.ToPtr(int64(-122000)),
				Description: lo.ToPtr("UBP - FLAT per unit: usage in period (Maximum spend discount for charges over 2000)"),
				Customer:    lo.ToPtr(customerData.StripeCustomerID),
				Period: &stripe.InvoiceItemPeriodParams{
					Start: lo.ToPtr(expectedPeriodStartUnix),
					End:   lo.ToPtr(expectedPeriodEndUnix),
				},
				Metadata: map[string]string{
					"om_line_id":   getDiscountID("UBP - FLAT per unit: usage in period (Maximum spend discount for charges over 2000)"),
					"om_line_type": "discount",
				},
			},
			{
				Amount:      lo.ToPtr(int64(95000)),
				Description: lo.ToPtr("UBP - Tiered graduated: usage price for tier 1 (9.50 x $100)"),
				Customer:    lo.ToPtr(customerData.StripeCustomerID),
				Period: &stripe.InvoiceItemPeriodParams{
					Start: lo.ToPtr(expectedPeriodStartUnix),
					End:   lo.ToPtr(expectedPeriodEndUnix),
				},
				Metadata: map[string]string{
					"om_line_id":   getLineID("UBP - Tiered graduated: usage price for tier 1"),
					"om_line_type": "line",
				},
			},
			{
				Amount:      lo.ToPtr(int64(94500)),
				Description: lo.ToPtr("UBP - Tiered graduated: usage price for tier 2 (10.50 x $90)"),
				Customer:    lo.ToPtr(customerData.StripeCustomerID),
				Period: &stripe.InvoiceItemPeriodParams{
					Start: lo.ToPtr(expectedPeriodStartUnix),
					End:   lo.ToPtr(expectedPeriodEndUnix),
				},
				Metadata: map[string]string{
					"om_line_id":   getLineID("UBP - Tiered graduated: usage price for tier 2"),
					"om_line_type": "line",
				},
			},
			{
				Amount:      lo.ToPtr(int64(122400)),
				Description: lo.ToPtr("UBP - Tiered graduated: usage price for tier 3 (15.30 x $80)"),
				Customer:    lo.ToPtr(customerData.StripeCustomerID),
				Period: &stripe.InvoiceItemPeriodParams{
					Start: lo.ToPtr(expectedPeriodStartUnix),
					End:   lo.ToPtr(expectedPeriodEndUnix),
				},
				Metadata: map[string]string{
					"om_line_id":   getLineID("UBP - Tiered graduated: usage price for tier 3"),
					"om_line_type": "line",
				},
			},
			{
				Amount:      lo.ToPtr(int64(162300)),
				Description: lo.ToPtr("UBP - Tiered volume: minimum spend"),
				Customer:    lo.ToPtr(customerData.StripeCustomerID),
				Period: &stripe.InvoiceItemPeriodParams{
					Start: lo.ToPtr(expectedPeriodStartUnix),
					End:   lo.ToPtr(expectedPeriodEndUnix),
				},
				Metadata: map[string]string{
					"om_line_id":   getLineID("UBP - Tiered volume: minimum spend"),
					"om_line_type": "line",
				},
			},
			{
				Amount:      lo.ToPtr(int64(137700)),
				Description: lo.ToPtr("UBP - Tiered volume: unit price for tier 2 (15.30 x $90)"),
				Customer:    lo.ToPtr(customerData.StripeCustomerID),
				Period: &stripe.InvoiceItemPeriodParams{
					// TODO: check rounding
					Start: lo.ToPtr(expectedPeriodStartUnix),
					End:   lo.ToPtr(expectedPeriodEndUnix),
				},
				Metadata: map[string]string{
					"om_line_id":   getLineID("UBP - Tiered volume: unit price for tier 2"),
					"om_line_type": "line",
				},
			},
		}

		for _, line := range expectedInvoiceAddLines {
			switch lo.FromPtr(line.Description) {
			case "UBP - AI Usecase: usage in period (103,000,025 x $0.000001)":
				line.TaxBehavior = lo.ToPtr(string(stripe.PriceCurrencyOptionsTaxBehaviorInclusive))
				line.TaxCode = lo.ToPtr(defaultStripeTaxCode)
			case "UBP - FLAT per any usage":
				line.TaxBehavior = lo.ToPtr(string(stripe.PriceCurrencyOptionsTaxBehaviorExclusive))
				line.TaxCode = lo.ToPtr(overrideStripeTaxCode)
			}
		}

		lineWithDefaultTax, found := lo.Find(expectedInvoiceAddLines, func(line *stripe.InvoiceItemParams) bool {
			return lo.FromPtr(line.Description) == "UBP - AI Usecase: usage in period (103,000,025 x $0.000001)"
		})
		s.Require().True(found)
		s.Equal(string(stripe.PriceCurrencyOptionsTaxBehaviorInclusive), lo.FromPtr(lineWithDefaultTax.TaxBehavior))
		s.Equal(defaultStripeTaxCode, lo.FromPtr(lineWithDefaultTax.TaxCode))

		lineWithOverrideTax, found := lo.Find(expectedInvoiceAddLines, func(line *stripe.InvoiceItemParams) bool {
			return lo.FromPtr(line.Description) == "UBP - FLAT per any usage"
		})
		s.Require().True(found)
		s.Equal(string(stripe.PriceCurrencyOptionsTaxBehaviorExclusive), lo.FromPtr(lineWithOverrideTax.TaxBehavior))
		s.Equal(overrideStripeTaxCode, lo.FromPtr(lineWithOverrideTax.TaxCode))

		s.StripeAppClient.StableSortInvoiceItemParams(expectedInvoiceAddLines)

		stripeInvoice := &stripe.Invoice{
			ID: "stripe-invoice-id",
			Customer: &stripe.Customer{
				ID: customerData.StripeCustomerID,
			},
			Currency: "USD",
			Lines: &stripe.InvoiceLineItemList{
				Data: lo.Map(expectedInvoiceAddLines, func(line *stripe.InvoiceItemParams, idx int) *stripe.InvoiceLineItem {
					return &stripe.InvoiceLineItem{
						ID:          fmt.Sprintf("il_%d", idx),
						Amount:      *line.Amount,
						Description: *line.Description,
						Period: &stripe.Period{
							Start: *line.Period.Start,
							End:   *line.Period.End,
						},
						Metadata: line.Metadata,
					}
				}),
			},
			StatementDescriptor: invoice.Supplier.Name,
		}

		s.StripeAppClient.
			On("AddInvoiceLines", stripeclient.AddInvoiceLinesInput{
				StripeInvoiceID: "stripe-invoice-id",
				Lines:           expectedInvoiceAddLines,
			}).
			Once().
			Return(lo.Map(
				expectedInvoiceAddLines,
				func(line *stripe.InvoiceItemParams, idx int) stripeclient.StripeInvoiceItemWithLineID {
					return mapInvoiceItemParamsToInvoiceItem(fmt.Sprintf("%d", idx), line)
				},
			), nil)

		// Create the invoice.
		results, err := invoicingApp.UpsertStandardInvoice(ctx, invoice)
		s.NoError(err, "failed to upsert invoice")

		// Assert external ID is set.
		externalId, ok := results.GetExternalID()
		s.True(ok, "external ID is not set")
		s.Equal("stripe-invoice-id", externalId)

		// Assert results.
		// TODO: discount line items are not in the results
		s.Len(results.GetLineExternalIDs(), len(expectedInvoiceAddLines)-1)

		expectedResult := map[string]string{}

		for _, stripeLine := range stripeInvoice.Lines.Data {
			// TODO: currently we don't have a way to match Stripe discount line items
			if stripeLine.Metadata["om_line_type"] == "discount" {
				continue
			}

			expectedResult[stripeLine.Metadata["om_line_id"]] = stripeLine.ID
		}

		s.Equal(expectedResult, results.GetLineExternalIDs())

		// Update the invoice.

		updateInvoice := lo.Must(invoice.Clone())

		// We merge external IDs into the invoice manually to simulate the update.
		// Normally this is done by the state machine.
		err = results.MergeIntoInvoice(&updateInvoice)
		s.NoError(err)

		// Remove a line item.
		lineToRemove := getLine("UBP - FLAT per any usage")
		s.NotNil(lineToRemove, "line ID to remove is not found")

		// Find the stripe line ID to remove.
		var stripeLineIDToRemove string

		for lineID, stripeLineID := range expectedResult {
			if lineID == lineToRemove.ID {
				stripeLineIDToRemove = stripeLineID
			}
		}

		delete(expectedResult, lineToRemove.ID)

		s.NotEmpty(stripeLineIDToRemove, "stripe line ID to remove is empty")

		parentLine := getParentOfDetailedLine(*lineToRemove)
		s.NotNil(parentLine, "parent line is not found")

		ok = updateInvoice.Lines.RemoveByID(parentLine.ID)
		s.True(ok, "failed to remove line item")

		// To simulate the update, we will update the external ID of the invoice.
		// Which will go into update path of the upsert invoice.
		updateInvoice.ExternalIDs.Invoicing = "stripe-invoice-id"

		// We call a list invoice line items first to compare the updated lines to the existing lines.
		// This is used to determine which lines to add, remove or update.
		s.StripeAppClient.
			On("ListInvoiceLineItems", stripeInvoice.ID).
			Once().
			// We return the existing lines before the update.
			Return(stripeInvoice.Lines.Data, nil)

		stripeInvoiceUpdated := &stripe.Invoice{
			ID:       stripeInvoice.ID,
			Customer: stripeInvoice.Customer,
			Currency: stripeInvoice.Currency,
			Lines: &stripe.InvoiceLineItemList{
				Data: lo.Filter(stripeInvoice.Lines.Data, func(line *stripe.InvoiceLineItem, _ int) bool {
					return line.ID != lineToRemove.ID
				}),
			},
			StatementDescriptor: invoice.Supplier.Name,
		}

		s.StripeAppClient.
			On("UpdateInvoice", stripeclient.UpdateInvoiceInput{
				AutomaticTaxEnabled: true,
				StripeInvoiceID:     updateInvoice.ExternalIDs.Invoicing,
			}).
			Once().
			// We return the updated invoice.
			Return(stripeInvoiceUpdated, nil)

		// Mocks to fulfill add, update and remove invoice lines:
		// From existing lines, one is removed and the rest are updated.

		filteredUpdatedLines := lo.FilterMap(stripeInvoice.Lines.Data, func(line *stripe.InvoiceLineItem, idx int) (*stripeclient.StripeInvoiceItemWithID, bool) {
			params := &stripe.InvoiceItemParams{
				Amount:      &line.Amount,
				Description: &line.Description,
				Period: &stripe.InvoiceItemPeriodParams{
					Start: &line.Period.Start,
					End:   &line.Period.End,
				},
				Metadata: line.Metadata,
				// Updates clear the tax code of lines without one
				TaxCode: lo.ToPtr(""),
			}

			switch line.Description {
			case "UBP - AI Usecase: usage in period (103,000,025 x $0.000001)":
				params.TaxBehavior = lo.ToPtr(string(stripe.PriceCurrencyOptionsTaxBehaviorInclusive))
				params.TaxCode = lo.ToPtr(defaultStripeTaxCode)
			case "UBP - FLAT per any usage":
				params.TaxBehavior = lo.ToPtr(string(stripe.PriceCurrencyOptionsTaxBehaviorExclusive))
				params.TaxCode = lo.ToPtr(overrideStripeTaxCode)
			}

			// No changes to the line items.
			return &stripeclient.StripeInvoiceItemWithID{
				ID:                line.ID,
				InvoiceItemParams: params,
			}, line.ID != stripeLineIDToRemove
		})

		s.StripeAppClient.StableSortStripeInvoiceItemWithID(filteredUpdatedLines)

		s.StripeAppClient.
			On("UpdateInvoiceLines", stripeclient.UpdateInvoiceLinesInput{
				StripeInvoiceID: updateInvoice.ExternalIDs.Invoicing,
				Lines:           filteredUpdatedLines,
			}).
			Once().
			Return(lo.Map(filteredUpdatedLines, func(l *stripeclient.StripeInvoiceItemWithID, _ int) *stripe.InvoiceItem {
				return mapInvoiceItemParamsToInvoiceItem(l.ID, l.InvoiceItemParams).InvoiceItem
			}), nil)

		s.StripeAppClient.
			On("RemoveInvoiceLines", stripeclient.RemoveInvoiceLinesInput{
				StripeInvoiceID: updateInvoice.ExternalIDs.Invoicing,
				Lines:           []string{stripeLineIDToRemove},
			}).
			Once().
			Return(nil)

		// TODO: do not share env between tests
		defer s.StripeAppClient.Restore()

		// Update the invoice.
		results, err = invoicingApp.UpsertStandardInvoice(ctx, updateInvoice)
		s.NoError(err, "failed to upsert invoice")

		// Assert results.
		s.Equal(expectedResult, results.GetLineExternalIDs())

		// Assert invoice is created in stripe.
		s.StripeAppClient.AssertExpectations(s.T())
	})

	s.Run("finalize invoice", func() {
		// Mock the stripe client to return the created invoice.
		invoice.ExternalIDs.Invoicing = "stripe-invoice-id"

		// Mock the stripe client for finalize invoice.
		s.StripeAppClient.
			On("FinalizeInvoice", stripeclient.FinalizeInvoiceInput{
				AutoAdvance:     true,
				StripeInvoiceID: invoice.ExternalIDs.Invoicing,
			}).
			Once().
			Return(&stripe.Invoice{
				ID: invoice.ExternalIDs.Invoicing,
				Customer: &stripe.Customer{
					ID: customerData.StripeCustomerID,
				},
				Number:   "INV-123",
				Currency: "USD",
				Lines: &stripe.InvoiceLineItemList{
					Data: []*stripe.InvoiceLineItem{},
				},
				PaymentIntent: &stripe.PaymentIntent{
					ID: "pmi_123",
				},
			}, nil)

		// TODO: do not share env between tests
		defer s.StripeAppClient.Restore()

		// Create the invoice.
		result, err := invoicingApp.FinalizeStandardInvoice(ctx, invoice)
		s.NoError(err, "failed to finalize invoice")

		// Assert the result.
		expectedResult := billing.NewFinalizeStandardInvoiceResult()
		expectedResult.SetInvoiceNumber("INV-123")
		expectedResult.SetPaymentExternalID("pmi_123")

		s.Equal(expectedResult, result)

		// Assert the client is called with the correct arguments.
		s.StripeAppClient.AssertExpectations(s.T())
	})

	s.Run("finalize invoice with stripe tax error", func() {
		// Mock the stripe client to return the created invoice.
		invoice.ExternalIDs.Invoicing = "stripe-invoice-id"

		// We don't use the stripe.Error directly because it's already wrapped in the error returned by the client.
		// We just create it here to give more context to the test.
		stripeErrMock := &stripe.Error{
			Type:          "invalid_request_error",
			Code:          stripe.ErrorCodeCustomerTaxLocationInvalid,
			DocURL:        "https://stripe.com/docs/error-codes/customer-tax-location-invalid",
			Msg:           "When `automatic_tax[enabled]=true`, enough customer location information must be provided to accurately determine tax rates for the customer.",
			RequestLogURL: "https://dashboard.stripe.com/test/logs/req_abcd?t=1746741453",
		}

		// Mock the stripe client for finalize invoice.
		// 1. We return a Stripe Tax error.
		s.StripeAppClient.
			On("FinalizeInvoice", stripeclient.FinalizeInvoiceInput{
				AutoAdvance:     true,
				StripeInvoiceID: invoice.ExternalIDs.Invoicing,
			}).
			Once().
			Return(&stripe.Invoice{}, stripeclient.NewStripeInvoiceCustomerTaxLocationInvalidError(invoice.ExternalIDs.Invoicing, stripeErrMock.Msg))

		// 2. We update the invoice to disable tax calculation.
		s.StripeAppClient.
			On("UpdateInvoice", stripeclient.UpdateInvoiceInput{
				StripeInvoiceID:     invoice.ExternalIDs.Invoicing,
				AutomaticTaxEnabled: false,
			}).
			Once().
			Return(&stripe.Invoice{
				ID: invoice.ExternalIDs.Invoicing,
				Customer: &stripe.Customer{
					ID: customerData.StripeCustomerID,
				},
				Number:   "INV-123",
				Currency: "USD",
				Lines: &stripe.InvoiceLineItemList{
					Data: []*stripe.InvoiceLineItem{},
				},
			}, nil)

		// 3. We finalize the invoice.
		s.StripeAppClient.
			On("FinalizeInvoice", stripeclient.FinalizeInvoiceInput{
				AutoAdvance:     true,
				StripeInvoiceID: invoice.ExternalIDs.Invoicing,
			}).
			Once().
			Return(&stripe.Invoice{
				ID: invoice.ExternalIDs.Invoicing,
				Customer: &stripe.Customer{
					ID: customerData.StripeCustomerID,
				},
				Number:   "INV-123",
				Currency: "USD",
				Lines: &stripe.InvoiceLineItemList{
					Data: []*stripe.InvoiceLineItem{},
				},
				PaymentIntent: &stripe.PaymentIntent{
					ID: "pmi_123",
				},
			}, nil)

		// TODO: do not share env between tests
		defer s.StripeAppClient.Restore()

		// Create the invoice.
		result, err := invoicingApp.FinalizeStandardInvoice(ctx, invoice)
		s.NoError(err, "failed to finalize invoice")

		// Assert the result.
		expectedResult := billing.NewFinalizeStandardInvoiceResult()
		expectedResult.SetInvoiceNumber("INV-123")
		expectedResult.SetPaymentExternalID("pmi_123")

		s.Equal(expectedResult, result)

		// Assert the client is called with the correct arguments.
		s.StripeAppClient.AssertExpectations(s.T())
	})
}

func (s *StripeInvoiceTestSuite) TestEmptyInvoiceGenerationZeroUsage() {
	// Given we have a test customer and an UBP line without usage priced at 0
	// we can create the invoice and even if there are no detailed lines the validation
	// errors should be empty
	namespace := "ns-empty-invoice-generation"
	ctx := context.Background()
	periodStart := lo.Must(time.Parse(time.RFC3339, "2024-09-02T12:13:14Z"))
	periodEnd := lo.Must(time.Parse(time.RFC3339, "2024-09-03T12:13:14Z"))
	clock.FreezeTime(periodStart)
	defer clock.UnFreeze()

	_ = s.InstallSandboxApp(s.T(), namespace)

	meterSlug := "flat-per-unit"
	flatPerUnitMeterID := ulid.Make().String()

	err := s.MeterAdapter.ReplaceMeters(ctx, []meter.Meter{
		{
			ManagedResource: models.ManagedResource{
				ID: flatPerUnitMeterID,
				NamespacedModel: models.NamespacedModel{
					Namespace: namespace,
				},
				ManagedModel: models.ManagedModel{
					CreatedAt: time.Now(),
					UpdatedAt: time.Now(),
				},
				Name: "Flat per unit",
			},
			Key:           meterSlug,
			Aggregation:   meter.MeterAggregationSum,
			EventType:     "test",
			ValueProperty: lo.ToPtr("$.value"),
		},
	})
	s.NoError(err, "failed to replace meters")

	defer func() {
		err = s.MeterAdapter.ReplaceMeters(ctx, []meter.Meter{})
		s.NoError(err, "failed to replace meters")
	}()

	// Let's initialize the mock streaming connector with data that is out of the period so that we
	// can start with empty values
	s.MockStreamingConnector.AddSimpleEvent(meterSlug, 0, periodStart.Add(-time.Minute))

	defer s.MockStreamingConnector.Reset()

	flatPerUnitFeature := lo.Must(s.FeatureService.CreateFeature(ctx, feature.CreateFeatureInputs{
		Namespace: namespace,
		Name:      "flat-per-unit",
		Key:       "flat-per-unit",
		MeterID:   lo.ToPtr(flatPerUnitMeterID),
	}))

	customerEntity, err := s.CustomerService.CreateCustomer(ctx, customer.CreateCustomerInput{
		Namespace: namespace,

		CustomerMutate: customer.CustomerMutate{
			Name:     "Test Customer",
			Currency: lo.ToPtr(currencyx.Code(currency.USD)),
			UsageAttribution: &customer.CustomerUsageAttribution{
				SubjectKeys: []string{"test"},
			},
		},
	})
	s.NoError(err)
	s.NotNil(customerEntity)
	s.NotEmpty(customerEntity.ID)

	app, err := s.Fixture.setupApp(ctx, namespace)
	s.NoError(err)

	// Given we have a default profile for the namespace
	s.ProvisionBillingProfile(ctx, namespace, app.GetID(), billingtest.WithBillingProfileEditFn(func(profile *billing.CreateProfileInput) {
		// manual advancement for testing the update invoice flow
		profile.WorkflowConfig.Invoicing.AutoAdvance = false
	}))
	s.TaxCodeEnv.ProvisionProviderDefaultTaxCode(s.T(), namespace)

	// Setup the app with the customer

	customerData, err := s.Fixture.setupAppCustomerData(ctx, app, customerEntity)
	s.NoError(err)
	s.NotNil(customerData)

	s.StripeAppClient.
		On("GetCustomer", defaultStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			DefaultPaymentMethod: &stripeclient.StripePaymentMethod{
				ID:    "pm_123",
				Name:  "ACME Inc.",
				Email: "acme@test.com",
				BillingAddress: &models.Address{
					City:       lo.ToPtr("San Francisco"),
					PostalCode: lo.ToPtr("94103"),
					State:      lo.ToPtr("CA"),
					Country:    lo.ToPtr(models.CountryCode("US")),
					Line1:      lo.ToPtr("123 Market St"),
				},
			},
		}, nil)

	defaultProfile, err := s.BillingService.GetDefaultProfile(ctx, billing.GetDefaultProfileInput{
		Namespace: namespace,
	})
	s.NoError(err)
	// The default profile should be the same as the app
	s.Equal(defaultProfile.Apps.Invoicing.GetType(), app.GetType())

	// Given we have pending invoice items without usage
	pendingLines, err := s.BillingService.CreatePendingInvoiceLines(ctx,
		billing.CreatePendingInvoiceLinesInput{
			ChangeSource: billing.ChangeSourceAPIRequest,
			Customer:     customerEntity.GetID(),
			Currency:     currencyx.FiatCode(currency.USD),
			Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
				{
					GatheringLineBase: billing.GatheringLineBase{
						ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
							Name: "UBP - FLAT per unit",
						}),
						ServicePeriod: timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
						InvoiceAt:     periodEnd,
						ManagedBy:     billing.ManuallyManagedLine,
						FeatureKey:    flatPerUnitFeature.Key,
						Price: lo.FromPtr(productcatalog.NewPriceFrom(productcatalog.UnitPrice{
							Amount: alpacadecimal.NewFromFloat(0),
						})),
					},
				},
			}),
		},
	)
	s.NoError(err)
	s.Len(pendingLines.Lines, 1)

	clock.FreezeTime(periodEnd.Add(time.Minute))

	stripeAppCreateInvoiceMock := s.StripeAppClient.
		// See expect for args below: we cannot setup argument expect here
		// because we don't know the invoice ID before the call
		On("CreateInvoice", mock.Anything).
		Return(&stripe.Invoice{
			ID: "stripe-invoice-id",
			Customer: &stripe.Customer{
				ID: customerData.StripeCustomerID,
			},
			Currency: "USD",
			Lines: &stripe.InvoiceLineItemList{
				Data: []*stripe.InvoiceLineItem{},
			},
		}, nil)

	// When we generate the invoice
	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: customerEntity.GetID(),
	})
	s.NoError(err)
	s.Len(invoices, 1)
	invoice := invoices[0]

	// Assert the args of the create invoice call
	// We have to do it after the call because the invoice ID is not known at the time of setting up the mock
	stripeAppCreateInvoiceMock.Arguments.Assert(s.T(), stripeclient.CreateInvoiceInput{
		AppID:               app.GetID(),
		CustomerID:          customerEntity.GetID(),
		InvoiceID:           invoice.ID,
		AutomaticTaxEnabled: true,
		CollectionMethod:    billing.CollectionMethodChargeAutomatically,
		StripeCustomerID:    customerData.StripeCustomerID,
		Currency:            "USD",
	})

	// Then the invoice should have the UBP line with 0 amount
	lines := invoice.Lines.OrEmpty()
	s.Len(lines, 1)
	line := lines[0]
	s.Equal(line.Name, "UBP - FLAT per unit")
	s.Equal(float64(0), lines[0].Totals.Total.InexactFloat64())
	s.Len(invoice.ValidationIssues, 0)

	// Editing the invoice should also work
	s.StripeAppClient.
		On("ListInvoiceLineItems", "stripe-invoice-id").
		Once().
		Return([]*stripe.InvoiceLineItem{}, nil)

	s.StripeAppClient.
		On("UpdateInvoice", stripeclient.UpdateInvoiceInput{
			AutomaticTaxEnabled: true,
			StripeInvoiceID:     invoice.ExternalIDs.Invoicing,
		}).
		Return(&stripe.Invoice{
			ID: "stripe-invoice-id",
			Customer: &stripe.Customer{
				ID: customerData.StripeCustomerID,
			},
			Currency: "USD",
			Lines: &stripe.InvoiceLineItemList{
				Data: []*stripe.InvoiceLineItem{},
			},
		}, nil)

	invoice, err = s.BillingService.UpdateStandardInvoice(ctx, billing.UpdateStandardInvoiceInput{
		Invoice:      invoice.GetInvoiceID(),
		ChangeSource: billing.ChangeSourceAPIRequest,
		EditFn: func(i *billing.StandardInvoice) error {
			i.Supplier.Name = "ACME Inc. (updated)"
			return nil
		},
	})
	s.NoError(err)

	s.Equal("ACME Inc. (updated)", invoice.Supplier.Name)
	s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)
}

func (s *StripeInvoiceTestSuite) TestDeletedAppFailsAdvancementButAllowsInvoiceDeletion() {
	ctx := s.T().Context()
	namespace := "ns-deleted-stripe-app"
	now := time.Date(2026, 8, 13, 9, 0, 0, 0, time.UTC)
	clock.FreezeTime(now)
	defer clock.UnFreeze()

	// Given an invoice whose draft was synchronized with Stripe.
	// When the Stripe subtype is missing and its app identity is soft-deleted.
	// Then reads keep working, advancement fails validation, and invoice deletion remains available.
	var stripeApp app.App
	var customerEntity *customer.Customer
	var customerData appstripe.CustomerData
	var invoice billing.StandardInvoice

	s.Run("given a synchronized Stripe invoice", func() {
		var err error
		stripeApp, customerEntity, customerData, err = s.Fixture.setupAppWithCustomer(ctx, namespace)
		s.Require().NoError(err)

		s.ProvisionBillingProfile(ctx, namespace, stripeApp.GetID(), billingtest.WithManualApproval())
		s.TaxCodeEnv.ProvisionProviderDefaultTaxCode(s.T(), namespace)

		s.StripeAppClient.
			On("GetCustomer", customerData.StripeCustomerID).
			Return(stripeclient.StripeCustomer{
				StripeCustomerID: customerData.StripeCustomerID,
				DefaultPaymentMethod: &stripeclient.StripePaymentMethod{
					ID: "pm_deleted_app",
					BillingAddress: &models.Address{
						Country: lo.ToPtr(models.CountryCode("US")),
					},
				},
			}, nil)
		s.StripeAppClient.
			On("CreateInvoice", mock.Anything).
			Return(&stripe.Invoice{
				ID:       "in_deleted_app",
				Customer: &stripe.Customer{ID: customerData.StripeCustomerID},
				Currency: "USD",
				Lines:    &stripe.InvoiceLineItemList{},
			}, nil)
		s.StripeAppClient.
			On("AddInvoiceLines", mock.Anything).
			Return([]stripeclient.StripeInvoiceItemWithLineID{}, nil)

		_, err = s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
			ChangeSource: billing.ChangeSourceAPIRequest,
			Customer:     customerEntity.GetID(),
			Currency:     currencyx.FiatCode(currency.USD),
			Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
				billing.NewFlatFeeGatheringLine(billing.NewFlatFeeLineInput{
					Namespace:     namespace,
					Period:        timeutil.ClosedPeriod{From: now.Add(-2 * time.Hour), To: now.Add(-time.Hour)},
					InvoiceAt:     now.Add(-time.Second),
					ManagedBy:     billing.ManuallyManagedLine,
					Name:          "Test item",
					PerUnitAmount: alpacadecimal.NewFromInt(100),
					Currency:      currencyx.FiatCode(currency.USD),
					PaymentTerm:   productcatalog.InArrearsPaymentTerm,
				}),
			}),
		})
		s.Require().NoError(err)

		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: customerEntity.GetID(),
			AsOf:     lo.ToPtr(now),
		})
		s.Require().NoError(err)
		s.Require().Len(invoices, 1)
		invoice = invoices[0]
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)
	})

	s.Run("when the Stripe subtype is missing and the app is soft-deleted", func() {
		// Simulate the legacy partial uninstall that caused the production failure.
		s.Require().NoError(s.DBClient.AppStripe.DeleteOneID(stripeApp.GetID().ID).Exec(ctx))
		_, err := s.DBClient.App.UpdateOneID(stripeApp.GetID().ID).
			SetDeletedAt(clock.Now()).
			Save(ctx)
		s.Require().NoError(err)
	})

	s.Run("then app and invoice reads retain the Stripe identity", func() {
		resolvedApp, err := s.AppService.GetApp(ctx, stripeApp.GetID())
		s.Require().NoError(err)
		_, ok := resolvedApp.(appstripe.App)
		s.True(ok)
		s.Equal(stripeApp.GetID(), resolvedApp.GetID())
		s.Equal(stripeApp.GetType(), resolvedApp.GetType())
		s.Require().NotNil(resolvedApp.GetAppBase().DeletedAt)
		s.ErrorIs(resolvedApp.ValidateCapabilities(app.CapabilityTypeInvoiceCustomers), app.ErrAppDeleted)

		refetched, err := s.BillingService.GetStandardInvoiceById(ctx, billing.GetStandardInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand:  billing.StandardInvoiceExpandAll,
		})
		s.Require().NoError(err)
		s.Require().NotNil(refetched.Workflow.Apps)
		_, ok = refetched.Workflow.Apps.Tax.(appstripe.App)
		s.True(ok)
		_, ok = refetched.Workflow.Apps.Invoicing.(appstripe.App)
		s.True(ok)
		_, ok = refetched.Workflow.Apps.Payment.(appstripe.App)
		s.True(ok)
		s.Equal(stripeApp.GetID(), refetched.Workflow.Apps.Tax.GetID())
		s.Equal(stripeApp.GetID(), refetched.Workflow.Apps.Invoicing.GetID())
		s.Equal(stripeApp.GetID(), refetched.Workflow.Apps.Payment.GetID())
		// The invoice's lines may reference Tax Codes by ID; resolve them the way the handler
		// would, so the mapping doesn't rely on the lines happening to have no tax code.
		taxCodes, err := billingconvert.ResolveInvoiceTaxCodes(ctx, s.TaxCodeResolver, billingconvert.ResolveInvoiceTaxCodesInput{
			Namespace:     refetched.Namespace,
			Workflows:     []billing.WorkflowConfig{refetched.Workflow.Config},
			StandardLines: refetched.Lines.OrEmpty(),
		})
		s.Require().NoError(err)

		_, err = billinghttpdriver.MapStandardInvoiceToAPI(refetched, taxCodes)
		s.Require().NoError(err)
	})

	s.Run("then advancement records a critical validation issue", func() {
		var err error
		invoice, err = s.BillingService.ApproveInvoice(ctx, invoice.GetInvoiceID())
		s.Require().NoError(err)
		s.Equal(billing.StandardInvoiceStatusIssuingSyncFailed, invoice.Status)

		deletedIssue, found := lo.Find(invoice.ValidationIssues, func(issue billing.ValidationIssue) bool {
			return issue.Code == billing.ErrInvoiceWorkflowAppDeleted.Code
		})
		s.Require().True(found)
		s.Equal(billing.ValidationIssueSeverityCritical, deletedIssue.Severity)

		refetched, err := s.BillingService.GetStandardInvoiceById(ctx, billing.GetStandardInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand:  billing.StandardInvoiceExpandAll,
		})
		s.Require().NoError(err)
		s.Equal(billing.StandardInvoiceStatusIssuingSyncFailed, refetched.Status)
		_, ok := refetched.Workflow.Apps.Invoicing.(appstripe.App)
		s.True(ok)

		candidates, err := s.BillingService.ListStandardInvoicesPendingAdvancement(ctx, billing.ListStandardInvoicesPendingAdvancementInput{
			Namespaces: []string{namespace},
			IDs:        []string{invoice.ID},
			AsOf:       now.Add(time.Hour),
		})
		s.Require().NoError(err)
		s.Empty(candidates)
	})

	s.Run("then invoice deletion skips provider cleanup with a warning", func() {
		var err error
		invoice, err = s.BillingService.DeleteInvoice(ctx, billing.DeleteInvoiceInput{
			Invoice:        invoice.GetInvoiceID(),
			DeletionSource: billing.ChangeSourceAPIRequest,
		})
		s.Require().NoError(err)
		s.Equal(billing.StandardInvoiceStatusDeleted, invoice.Status)

		deleteSkippedIssue, found := lo.Find(invoice.ValidationIssues, func(issue billing.ValidationIssue) bool {
			return issue.Code == billing.WarnInvoiceWorkflowAppDeleteSkipped.Code
		})
		s.Require().True(found)
		s.Equal(billing.ValidationIssueSeverityWarning, deleteSkippedIssue.Severity)
	})
}

func (s *StripeInvoiceTestSuite) TestSendInvoice() {
	// Given we have a test customer and a billing profile with send_invoice collection method
	// we can create an invoice that will be sent to the customer instead of charged automatically.
	// In this test we should see due date set and collection method set to send_invoice.
	namespace := "ns-send-invoice"
	ctx := context.Background()
	periodStart := lo.Must(time.Parse(time.RFC3339, "2024-09-02T12:13:14Z"))
	periodEnd := lo.Must(time.Parse(time.RFC3339, "2024-09-03T12:13:14Z"))
	clock.FreezeTime(periodStart)
	defer clock.UnFreeze()

	_ = s.InstallSandboxApp(s.T(), namespace)

	// Create a test customer
	customerEntity, err := s.CustomerService.CreateCustomer(ctx, customer.CreateCustomerInput{
		Namespace: namespace,

		CustomerMutate: customer.CustomerMutate{
			Name:     "Test Customer",
			Currency: lo.ToPtr(currencyx.Code(currency.USD)),
			UsageAttribution: &customer.CustomerUsageAttribution{
				SubjectKeys: []string{"test"},
			},
		},
	})
	s.NoError(err)
	s.NotNil(customerEntity)
	s.NotEmpty(customerEntity.ID)

	// Create a test app
	app, err := s.Fixture.setupApp(ctx, namespace)
	s.NoError(err)

	// Given we have a default profile for the namespace
	s.ProvisionBillingProfile(ctx, namespace, app.GetID(), billingtest.WithBillingProfileEditFn(func(profile *billing.CreateProfileInput) {
		// manual advancement for testing the update invoice flow
		profile.WorkflowConfig.Invoicing.AutoAdvance = false
		profile.WorkflowConfig.Payment.CollectionMethod = billing.CollectionMethodSendInvoice
		profile.WorkflowConfig.Invoicing.DueAfter = lo.Must(datetime.ISODurationString("P45D").Parse())
	}))

	// Setup the app with the customer

	customerData, err := s.Fixture.setupAppCustomerData(ctx, app, customerEntity)
	s.NoError(err)
	s.NotNil(customerData)

	// Mock the stripe app client for the get stripe customer call
	s.StripeAppClient.
		On("GetCustomer", defaultStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			DefaultPaymentMethod: &stripeclient.StripePaymentMethod{
				ID:    "pm_123",
				Name:  "ACME Inc.",
				Email: "acme@test.com",
				BillingAddress: &models.Address{
					City:       lo.ToPtr("San Francisco"),
					PostalCode: lo.ToPtr("94103"),
					State:      lo.ToPtr("CA"),
					Country:    lo.ToPtr(models.CountryCode("US")),
					Line1:      lo.ToPtr("123 Market St"),
				},
			},
		}, nil)

	// Get the default profile
	defaultProfile, err := s.BillingService.GetDefaultProfile(ctx, billing.GetDefaultProfileInput{
		Namespace: namespace,
	})
	s.NoError(err)

	// The default profile should be the same as the app
	s.Equal(defaultProfile.Apps.Invoicing.GetType(), app.GetType())

	// Add a pending invoice line with a flat fee
	pendingLines, err := s.BillingService.CreatePendingInvoiceLines(ctx,
		billing.CreatePendingInvoiceLinesInput{
			ChangeSource: billing.ChangeSourceAPIRequest,
			Customer:     customerEntity.GetID(),
			Currency:     currencyx.FiatCode(currency.USD),
			Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
				billing.NewFlatFeeGatheringLine(billing.NewFlatFeeLineInput{
					Period:        timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
					InvoiceAt:     periodStart,
					Name:          "Flat fee",
					PerUnitAmount: alpacadecimal.NewFromFloat(10),
					PaymentTerm:   productcatalog.InAdvancePaymentTerm,
				}),
			}),
		},
	)
	s.NoError(err)
	s.Len(pendingLines.Lines, 1)

	clock.FreezeTime(periodEnd.Add(time.Minute))

	// Mock the stripe app client for the create invoice call
	s.StripeAppClient.
		// See expect for args below: we cannot setup argument expect here
		// because we don't know the invoice ID before the call
		On("CreateInvoice", mock.MatchedBy(func(input stripeclient.CreateInvoiceInput) bool {
			s.Equal(stripeclient.CreateInvoiceInput{
				AppID:               app.GetID(),
				CustomerID:          customerEntity.GetID(),
				InvoiceID:           input.InvoiceID,
				AutomaticTaxEnabled: true,
				CollectionMethod:    billing.CollectionMethodSendInvoice,
				DaysUntilDue:        lo.ToPtr(int64(45)),
				StripeCustomerID:    customerData.StripeCustomerID,
				Currency:            "USD",
			}, input, "expected CreateInvoice input to match")

			return true
		})).
		Return(&stripe.Invoice{
			ID: "stripe-invoice-id",
			Customer: &stripe.Customer{
				ID: customerData.StripeCustomerID,
			},
			Currency: "USD",
			Lines: &stripe.InvoiceLineItemList{
				Data: []*stripe.InvoiceLineItem{},
			},
		}, nil)

	s.StripeAppClient.
		On("AddInvoiceLines", mock.Anything).
		Once().
		// We don't add any lines to the invoice as we don't test for it
		Return([]stripeclient.StripeInvoiceItemWithLineID{}, nil)

	// When we create an invoice
	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: customerEntity.GetID(),
		AsOf:     &periodEnd,
	})
	s.NoError(err)
	s.Len(invoices, 1)

	invoice := lo.Must(invoices[0].RemoveCircularReferences())

	// Create a new invoice for the customer.
	invoicingApp, err := billing.GetApp(app)
	s.NoError(err)

	// Create the invoice.
	_, err = invoicingApp.UpsertStandardInvoice(ctx, invoice)
	s.NoError(err, "failed to create invoice")

	// Assert the client is called with the correct arguments.
	// FIXME: fix this assert, for some reason other tests are bleeding into this test at mock assertion
	// This does not impact the test, the create invoice mock is still called and the assert passes
	// s.StripeAppClient.AssertExpectations(s.T())
}

// syncDraftToStripe collects the given flat-fee line into a draft and lets the invoice state
// machine sync it to Stripe once, returning the synced invoice. The clock must already be past
// period.To, because collection only picks up lines whose invoice time has passed.
func (s *StripeInvoiceTestSuite) syncDraftToStripe(ctx context.Context, cust *customer.Customer, period timeutil.ClosedPeriod, taxConfig *productcatalog.TaxCodeConfig, name string) billing.StandardInvoice {
	s.T().Helper()

	line := billing.NewFlatFeeGatheringLine(billing.NewFlatFeeLineInput{
		Namespace:     cust.Namespace,
		Period:        period,
		InvoiceAt:     period.To,
		ManagedBy:     billing.ManuallyManagedLine,
		Name:          name,
		PerUnitAmount: alpacadecimal.NewFromInt(100),
		Currency:      currencyx.FiatCode(currency.USD),
		PaymentTerm:   productcatalog.InArrearsPaymentTerm,
	})
	line.TaxConfig = taxConfig

	_, err := s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     cust.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines:        billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{line}),
	})
	s.Require().NoError(err)

	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
	})
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)

	return invoices[0]
}

// stubDraftSyncUpsert stubs the Stripe calls a draft sync and a draft re-sync make, capturing
// the added line params so tests can assert the tax settings sent to Stripe.
func (s *StripeInvoiceTestSuite) stubDraftSyncUpsert(stripeInvoiceID string) {
	s.T().Helper()

	s.StripeAppClient.
		On("CreateInvoice", mock.Anything).
		Once().
		Return(&stripe.Invoice{
			ID:       stripeInvoiceID,
			Customer: &stripe.Customer{ID: defaultStripeCustomerID},
			Currency: "USD",
			Lines:    &stripe.InvoiceLineItemList{Data: []*stripe.InvoiceLineItem{}},
		}, nil)

	s.StripeAppClient.
		On("UpdateInvoice", mock.Anything).
		Once().
		Return(&stripe.Invoice{
			ID:       stripeInvoiceID,
			Customer: &stripe.Customer{ID: defaultStripeCustomerID},
			Currency: "USD",
			Lines:    &stripe.InvoiceLineItemList{Data: []*stripe.InvoiceLineItem{}},
		}, nil)

	s.StripeAppClient.
		On("ListInvoiceLineItems", stripeInvoiceID).
		Once().
		Return([]*stripe.InvoiceLineItem{}, nil)

	// The stub answers with one Stripe invoice item and line per added param, so the synced
	// lines get external IDs a later sync can update.
	var addInvoiceLines *mock.Call
	addInvoiceLines = s.StripeAppClient.
		On("AddInvoiceLines", mock.Anything).
		Once().
		Run(func(args mock.Arguments) {
			input := args.Get(0).(stripeclient.AddInvoiceLinesInput)

			s.lastAddedInvoiceLines = input.Lines
			s.syncedStripeLineItems = lo.Map(input.Lines, func(_ *stripe.InvoiceItemParams, idx int) *stripe.InvoiceLineItem {
				return &stripe.InvoiceLineItem{
					ID:          fmt.Sprintf("il_%d", idx+1),
					InvoiceItem: &stripe.InvoiceItem{ID: fmt.Sprintf("ii_%d", idx+1)},
				}
			})

			addInvoiceLines.ReturnArguments = mock.Arguments{
				lo.Map(input.Lines, func(line *stripe.InvoiceItemParams, idx int) stripeclient.StripeInvoiceItemWithLineID {
					return stripeclient.StripeInvoiceItemWithLineID{
						InvoiceItem: &stripe.InvoiceItem{ID: fmt.Sprintf("ii_%d", idx+1), Metadata: line.Metadata},
						LineID:      fmt.Sprintf("il_%d", idx+1),
					}
				}),
				nil,
			}
		})
}

// assertSentTaxCode requires the captured line to carry the given Stripe tax code, empty
// meaning no tax code at all.
func (s *StripeInvoiceTestSuite) assertSentTaxCode(taxCode string) {
	s.T().Helper()

	s.Require().Len(s.lastAddedInvoiceLines, 1)

	if taxCode == "" {
		s.Nil(s.lastAddedInvoiceLines[0].TaxCode, "no tax code should be sent to Stripe")
		return
	}

	s.Require().NotNil(s.lastAddedInvoiceLines[0].TaxCode)
	s.Equal(taxCode, lo.FromPtr(s.lastAddedInvoiceLines[0].TaxCode))
}

// assertSentTaxBehavior requires the captured line to carry the given Stripe tax behavior.
func (s *StripeInvoiceTestSuite) assertSentTaxBehavior(behavior string) {
	s.T().Helper()

	s.Require().Len(s.lastAddedInvoiceLines, 1)
	s.Require().NotNil(s.lastAddedInvoiceLines[0].TaxBehavior)
	s.Equal(behavior, lo.FromPtr(s.lastAddedInvoiceLines[0].TaxBehavior))
}

// stubLineResync stubs the Stripe calls an update of an already synced invoice makes and
// captures the updated line params, so tests can assert what was sent to Stripe. The stubbed
// Stripe invoice lists the lines stubDraftSyncUpsert handed out.
func (s *StripeInvoiceTestSuite) stubLineResync(stripeInvoiceID string) {
	s.T().Helper()

	// Drop the first sync's stubs, whose create-only calls were never made, and forget its
	// calls so assertions only see the re-sync.
	s.StripeAppClient.Restore()
	s.StripeAppClient.Calls = nil
	s.lastUpdatedInvoiceLines = nil

	s.StripeAppClient.
		On("GetCustomer", defaultStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			DefaultPaymentMethod: &stripeclient.StripePaymentMethod{
				ID: "pm_taxcode_test",
				BillingAddress: &models.Address{
					Country: lo.ToPtr(models.CountryCode("US")),
				},
			},
		}, nil)

	s.StripeAppClient.
		On("UpdateInvoice", mock.Anything).
		Once().
		Return(&stripe.Invoice{
			ID:       stripeInvoiceID,
			Customer: &stripe.Customer{ID: defaultStripeCustomerID},
			Currency: "USD",
			Lines:    &stripe.InvoiceLineItemList{Data: []*stripe.InvoiceLineItem{}},
		}, nil)
	s.StripeAppClient.
		On("ListInvoiceLineItems", stripeInvoiceID).
		Once().
		Return(s.syncedStripeLineItems, nil)
	s.StripeAppClient.
		On("UpdateInvoiceLines", mock.Anything).
		Once().
		Run(func(args mock.Arguments) {
			s.lastUpdatedInvoiceLines = args.Get(0).(stripeclient.UpdateInvoiceLinesInput).Lines
		}).
		Return([]*stripe.InvoiceItem{}, nil)
}

// stripeItemAmount is the amount an update sent to one Stripe invoice line item.
type stripeItemAmount struct {
	StripeItemID string
	Amount       int64
}

// sentStripeItemAmounts returns the amount the most recent UpdateInvoiceLines call sent to each
// Stripe line item. An item addressed twice shows up twice.
func (s *StripeInvoiceTestSuite) sentStripeItemAmounts() []stripeItemAmount {
	return lo.Map(s.lastUpdatedInvoiceLines, func(item *stripeclient.StripeInvoiceItemWithID, _ int) stripeItemAmount {
		return stripeItemAmount{
			StripeItemID: item.ID,
			Amount:       lo.FromPtr(item.Amount),
		}
	})
}

// A draft re-sync sends the Tax Code's current Stripe mapping: every draft calculation stamps
// the line with the mapping, so a mapping changed while the invoice is in draft reaches Stripe
// on the next edit of the draft.
func (s *StripeInvoiceTestSuite) TestDraftResyncSendsCurrentTaxCodeMapping() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("stripe-taxcode-remap")
	period := timeutil.ClosedPeriod{
		From: lo.Must(time.Parse(time.RFC3339, "2024-09-02T12:13:14Z")),
		To:   lo.Must(time.Parse(time.RFC3339, "2024-09-03T12:13:14Z")),
	}

	clock.FreezeTime(period.To.Add(time.Minute))
	defer clock.UnFreeze()

	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), namespace, taxcodetestutils.ProvisionDefaultTaxCodesInput{
		InvoicingAppMappings: taxcode.TaxCodeAppMappings{
			{AppType: app.AppTypeStripe, TaxCode: "txcd_10000000"},
		},
	})
	invoicingTaxCode := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeStripe, "txcd_10000000")

	cust := s.CreateTestCustomer(namespace, "test")
	stripeApp, err := s.Fixture.setupApp(ctx, namespace)
	s.Require().NoError(err)
	_, err = s.Fixture.setupAppCustomerData(ctx, stripeApp, cust)
	s.Require().NoError(err)

	s.ProvisionBillingProfile(ctx, namespace, stripeApp.GetID(), billingtest.WithManualApproval())

	s.StripeAppClient.
		On("GetCustomer", defaultStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			DefaultPaymentMethod: &stripeclient.StripePaymentMethod{
				ID: "pm_taxcode_test",
				BillingAddress: &models.Address{
					Country: lo.ToPtr(models.CountryCode("US")),
				},
			},
		}, nil)

	// given: a draft whose line references the tax code, synced to Stripe
	s.stubDraftSyncUpsert("in_taxcode_remap")
	defer s.StripeAppClient.Restore()

	invoice := s.syncDraftToStripe(ctx, cust, period, &productcatalog.TaxCodeConfig{
		Behavior:  lo.ToPtr(productcatalog.ExclusiveTaxBehavior),
		TaxCodeID: invoicingTaxCode.ID,
	}, "Remapped fee")

	s.Equal("in_taxcode_remap", invoice.ExternalIDs.Invoicing)
	s.assertSentTaxCode("txcd_10000000")
	s.assertSentTaxBehavior(string(stripe.PriceCurrencyOptionsTaxBehaviorExclusive))

	// when: the tax code is remapped to another Stripe code and the draft is edited
	_, err = s.TaxCodeEnv.Service.UpdateTaxCode(ctx, taxcode.UpdateTaxCodeInput{
		NamespacedID: invoicingTaxCode.NamespacedID,
		Name:         invoicingTaxCode.Name,
		AppMappings: taxcode.TaxCodeAppMappings{
			{AppType: app.AppTypeStripe, TaxCode: "txcd_20000000"},
		},
		// The test drives the update directly, not through the API, so the immutability
		// guard doesn't apply.
		AllowAppMappingOverride: true,
	})
	s.Require().NoError(err)

	s.stubLineResync("in_taxcode_remap")

	_, err = s.BillingService.UpdateStandardInvoice(ctx, billing.UpdateStandardInvoiceInput{
		Invoice:      invoice.GetInvoiceID(),
		ChangeSource: billing.ChangeSourceAPIRequest,
		EditFn: func(i *billing.StandardInvoice) error {
			i.Supplier.Name = "ACME Inc. (updated)"
			return nil
		},
	})
	s.Require().NoError(err)

	// then: the re-sync updates the existing Stripe line with the tax code's new mapping
	s.StripeAppClient.AssertNotCalled(s.T(), "AddInvoiceLines", mock.Anything)
	s.Require().Len(s.lastUpdatedInvoiceLines, 1)
	s.Equal("il_1", s.lastUpdatedInvoiceLines[0].ID)
	s.Equal("txcd_20000000", lo.FromPtr(s.lastUpdatedInvoiceLines[0].TaxCode))
}

// Stripe keeps the old tax code of an invoice item when an update leaves it out. When a draft
// line moves to a Tax Code without a Stripe mapping, the re-sync has to clear the code the item
// was created with, so Stripe falls back to its own default.
func (s *StripeInvoiceTestSuite) TestDraftResyncClearsTaxCodeWhenTheBilledCodeBecomesEmpty() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("stripe-taxcode-clear")
	period := timeutil.ClosedPeriod{
		From: lo.Must(time.Parse(time.RFC3339, "2024-09-02T12:13:14Z")),
		To:   lo.Must(time.Parse(time.RFC3339, "2024-09-03T12:13:14Z")),
	}

	clock.FreezeTime(period.To.Add(time.Minute))
	defer clock.UnFreeze()

	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), namespace)
	mappedTaxCode := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeStripe, "txcd_10000000")
	providerDefault := s.TaxCodeEnv.ProvisionProviderDefaultTaxCode(s.T(), namespace)

	cust := s.CreateTestCustomer(namespace, "test")
	stripeApp, err := s.Fixture.setupApp(ctx, namespace)
	s.Require().NoError(err)
	_, err = s.Fixture.setupAppCustomerData(ctx, stripeApp, cust)
	s.Require().NoError(err)

	s.ProvisionBillingProfile(ctx, namespace, stripeApp.GetID(), billingtest.WithManualApproval())

	s.StripeAppClient.
		On("GetCustomer", defaultStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			DefaultPaymentMethod: &stripeclient.StripePaymentMethod{
				ID: "pm_taxcode_test",
				BillingAddress: &models.Address{
					Country: lo.ToPtr(models.CountryCode("US")),
				},
			},
		}, nil)

	// given: a draft whose line references a Tax Code mapped to a Stripe code, synced to Stripe
	s.stubDraftSyncUpsert("in_taxcode_clear")
	defer s.StripeAppClient.Restore()

	invoice := s.syncDraftToStripe(ctx, cust, period, &productcatalog.TaxCodeConfig{
		Behavior:  lo.ToPtr(productcatalog.ExclusiveTaxBehavior),
		TaxCodeID: mappedTaxCode.ID,
	}, "Cleared tax fee")

	s.Equal("in_taxcode_clear", invoice.ExternalIDs.Invoicing)
	s.assertSentTaxCode("txcd_10000000")

	// when: the draft line moves to the provider default Tax Code, which has no Stripe mapping
	s.stubLineResync("in_taxcode_clear")

	_, err = s.BillingService.UpdateStandardInvoice(ctx, billing.UpdateStandardInvoiceInput{
		Invoice:      invoice.GetInvoiceID(),
		ChangeSource: billing.ChangeSourceAPIRequest,
		EditFn: func(i *billing.StandardInvoice) error {
			for _, line := range i.Lines.OrEmpty() {
				line.TaxConfig = &productcatalog.TaxCodeConfig{
					Behavior:  line.TaxConfig.Behavior,
					TaxCodeID: providerDefault.ID,
				}
			}

			return nil
		},
	})
	s.Require().NoError(err)

	// then: the line is stamped as "provider default"
	refetched, err := s.BillingService.GetStandardInvoiceById(ctx, billing.GetStandardInvoiceByIdInput{
		Invoice: invoice.GetInvoiceID(),
		Expand:  billing.StandardInvoiceExpandAll,
	})
	s.Require().NoError(err)
	s.Require().Len(refetched.Lines.OrEmpty(), 1)
	s.Require().NotNil(refetched.Lines.OrEmpty()[0].InvoicingAppTaxCode)
	s.Equal("", *refetched.Lines.OrEmpty()[0].InvoicingAppTaxCode)

	// then: the existing Stripe line is updated, not removed and added again
	s.StripeAppClient.AssertNotCalled(s.T(), "AddInvoiceLines", mock.Anything)
	s.StripeAppClient.AssertNotCalled(s.T(), "RemoveInvoiceLines", mock.Anything)

	// then: the update sends an empty tax code, which clears the one Stripe still has
	s.Require().Len(s.lastUpdatedInvoiceLines, 1)
	s.Equal("il_1", s.lastUpdatedInvoiceLines[0].ID)
	s.Require().NotNil(s.lastUpdatedInvoiceLines[0].TaxCode)
	s.Equal("", *s.lastUpdatedInvoiceLines[0].TaxCode)
}

// An issued invoice keeps the tax code it was billed with: the line was stamped when the draft
// was last calculated, and nothing recalculates it after the invoice leaves draft, so a
// mapping changed afterwards neither reaches Stripe nor changes what the line reads.
func (s *StripeInvoiceTestSuite) TestIssuedInvoiceKeepsBilledTaxCode() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("stripe-taxcode-issued")
	period := timeutil.ClosedPeriod{
		From: lo.Must(time.Parse(time.RFC3339, "2024-09-02T12:13:14Z")),
		To:   lo.Must(time.Parse(time.RFC3339, "2024-09-03T12:13:14Z")),
	}

	clock.FreezeTime(period.To.Add(time.Minute))
	defer clock.UnFreeze()

	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), namespace, taxcodetestutils.ProvisionDefaultTaxCodesInput{
		InvoicingAppMappings: taxcode.TaxCodeAppMappings{
			{AppType: app.AppTypeStripe, TaxCode: "txcd_10000000"},
		},
	})
	invoicingTaxCode := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeStripe, "txcd_10000000")

	cust := s.CreateTestCustomer(namespace, "test")
	stripeApp, err := s.Fixture.setupApp(ctx, namespace)
	s.Require().NoError(err)
	_, err = s.Fixture.setupAppCustomerData(ctx, stripeApp, cust)
	s.Require().NoError(err)

	s.ProvisionBillingProfile(ctx, namespace, stripeApp.GetID(), billingtest.WithManualApproval())

	s.StripeAppClient.
		On("GetCustomer", defaultStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			DefaultPaymentMethod: &stripeclient.StripePaymentMethod{
				ID: "pm_taxcode_test",
				BillingAddress: &models.Address{
					Country: lo.ToPtr(models.CountryCode("US")),
				},
			},
		}, nil)

	// given: a draft synced to Stripe with the tax code's mapping
	s.stubDraftSyncUpsert("in_taxcode_issued")
	defer s.StripeAppClient.Restore()

	invoice := s.syncDraftToStripe(ctx, cust, period, &productcatalog.TaxCodeConfig{
		Behavior:  lo.ToPtr(productcatalog.ExclusiveTaxBehavior),
		TaxCodeID: invoicingTaxCode.ID,
	}, "Issued fee")

	s.assertSentTaxCode("txcd_10000000")

	// when: the tax code is remapped and the invoice is approved
	_, err = s.TaxCodeEnv.Service.UpdateTaxCode(ctx, taxcode.UpdateTaxCodeInput{
		NamespacedID: invoicingTaxCode.NamespacedID,
		Name:         invoicingTaxCode.Name,
		AppMappings: taxcode.TaxCodeAppMappings{
			{AppType: app.AppTypeStripe, TaxCode: "txcd_20000000"},
		},
		// The test drives the update directly, not through the API, so the immutability
		// guard doesn't apply.
		AllowAppMappingOverride: true,
	})
	s.Require().NoError(err)

	s.stubLineResync("in_taxcode_issued")
	s.StripeAppClient.
		On("FinalizeInvoice", mock.Anything).
		Once().
		Return(&stripe.Invoice{
			ID:       "in_taxcode_issued",
			Customer: &stripe.Customer{ID: defaultStripeCustomerID},
			Number:   "INV-ISSUED",
			Currency: "USD",
			Lines:    &stripe.InvoiceLineItemList{Data: []*stripe.InvoiceLineItem{}},
		}, nil)

	issued, err := s.BillingService.ApproveInvoice(ctx, invoice.GetInvoiceID())
	s.Require().NoError(err)
	s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, issued.Status)

	// then: the issuing sync still sends the code the draft was billed with
	s.Require().Len(s.lastUpdatedInvoiceLines, 1)
	s.Equal("txcd_10000000", lo.FromPtr(s.lastUpdatedInvoiceLines[0].TaxCode))

	// then: the stored line still carries the billed code, not the new mapping
	refetched, err := s.BillingService.GetStandardInvoiceById(ctx, billing.GetStandardInvoiceByIdInput{
		Invoice: invoice.GetInvoiceID(),
		Expand:  billing.StandardInvoiceExpandAll,
	})
	s.Require().NoError(err)
	s.Require().Len(refetched.Lines.OrEmpty(), 1)
	s.Equal("txcd_10000000", lo.FromPtr(refetched.Lines.OrEmpty()[0].InvoicingAppTaxCode))
	s.Equal("txcd_10000000", refetched.Lines.OrEmpty()[0].BilledTaxCode())
}

// A line referencing a soft-deleted Tax Code still sends the deleted code's Stripe mapping:
// the resolver includes deleted codes, and issued history must keep resolving.
func (s *StripeInvoiceTestSuite) TestDraftSyncSendsSoftDeletedTaxCodeMapping() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("stripe-taxcode-soft-deleted")
	period := timeutil.ClosedPeriod{
		From: lo.Must(time.Parse(time.RFC3339, "2024-09-02T12:13:14Z")),
		To:   lo.Must(time.Parse(time.RFC3339, "2024-09-03T12:13:14Z")),
	}

	clock.FreezeTime(period.From)
	defer clock.UnFreeze()

	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), namespace)
	taxCode := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeStripe, "txcd_30000000")

	cust := s.CreateTestCustomer(namespace, "test")
	stripeApp, err := s.Fixture.setupApp(ctx, namespace)
	s.Require().NoError(err)
	_, err = s.Fixture.setupAppCustomerData(ctx, stripeApp, cust)
	s.Require().NoError(err)

	s.ProvisionBillingProfile(ctx, namespace, stripeApp.GetID(), billingtest.WithManualApproval())

	s.StripeAppClient.
		On("GetCustomer", defaultStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			DefaultPaymentMethod: &stripeclient.StripePaymentMethod{
				ID: "pm_taxcode_test",
				BillingAddress: &models.Address{
					Country: lo.ToPtr(models.CountryCode("US")),
				},
			},
		}, nil)

	// given: a pending line referencing the tax code, created before the code gets deleted
	line := billing.NewFlatFeeGatheringLine(billing.NewFlatFeeLineInput{
		Namespace:     namespace,
		Period:        period,
		InvoiceAt:     period.To,
		ManagedBy:     billing.ManuallyManagedLine,
		Name:          "Soft deleted tax fee",
		PerUnitAmount: alpacadecimal.NewFromInt(100),
		Currency:      currencyx.FiatCode(currency.USD),
		PaymentTerm:   productcatalog.InArrearsPaymentTerm,
	})
	line.TaxConfig = &productcatalog.TaxCodeConfig{
		Behavior:  lo.ToPtr(productcatalog.InclusiveTaxBehavior),
		TaxCodeID: taxCode.ID,
	}

	_, err = s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     cust.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines:        billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{line}),
	})
	s.Require().NoError(err)

	// when: the referenced tax code is soft-deleted and the draft gets collected
	s.Require().NoError(s.TaxCodeEnv.Service.DeleteTaxCode(ctx, taxcode.DeleteTaxCodeInput{NamespacedID: taxCode.NamespacedID}))

	clock.FreezeTime(period.To.Add(time.Minute))

	s.stubDraftSyncUpsert("in_taxcode_soft_deleted")
	defer s.StripeAppClient.Restore()

	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
	})
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)

	// then: the sync sends the deleted tax code's Stripe mapping
	s.assertSentTaxCode("txcd_30000000")
	s.assertSentTaxBehavior(string(stripe.PriceCurrencyOptionsTaxBehaviorInclusive))
	s.Equal("in_taxcode_soft_deleted", invoices[0].ExternalIDs.Invoicing)
}

// A line on the provider default Tax Code, which carries no Stripe mapping, sends no tax code:
// Stripe falls back to its own default.
func (s *StripeInvoiceTestSuite) TestProviderDefaultTaxCodeSendsNoTaxCode() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("stripe-taxcode-provider-default")
	period := timeutil.ClosedPeriod{
		From: lo.Must(time.Parse(time.RFC3339, "2024-09-02T12:13:14Z")),
		To:   lo.Must(time.Parse(time.RFC3339, "2024-09-03T12:13:14Z")),
	}

	clock.FreezeTime(period.To.Add(time.Minute))
	defer clock.UnFreeze()

	providerDefault := s.TaxCodeEnv.ProvisionProviderDefaultTaxCode(s.T(), namespace)

	cust := s.CreateTestCustomer(namespace, "test")
	stripeApp, err := s.Fixture.setupApp(ctx, namespace)
	s.Require().NoError(err)
	_, err = s.Fixture.setupAppCustomerData(ctx, stripeApp, cust)
	s.Require().NoError(err)

	s.ProvisionBillingProfile(ctx, namespace, stripeApp.GetID(), billingtest.WithManualApproval())

	s.StripeAppClient.
		On("GetCustomer", defaultStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			DefaultPaymentMethod: &stripeclient.StripePaymentMethod{
				ID: "pm_taxcode_test",
				BillingAddress: &models.Address{
					Country: lo.ToPtr(models.CountryCode("US")),
				},
			},
		}, nil)

	// given: a line on the provider default Tax Code
	s.stubDraftSyncUpsert("in_taxcode_provider_default")
	defer s.StripeAppClient.Restore()

	// when: the line is collected into a draft and synced to Stripe
	invoice := s.syncDraftToStripe(ctx, cust, period, &productcatalog.TaxCodeConfig{
		Behavior:  lo.ToPtr(productcatalog.InclusiveTaxBehavior),
		TaxCodeID: providerDefault.ID,
	}, "Provider default tax fee")

	// then: Stripe gets no tax code, only the tax behavior
	s.assertSentTaxCode("")
	s.assertSentTaxBehavior(string(stripe.PriceCurrencyOptionsTaxBehaviorInclusive))
	s.Equal("in_taxcode_provider_default", invoice.ExternalIDs.Invoicing)
}

// A discount is a Stripe invoice item of its own, next to the item of the line it belongs to.
// Every sync has to keep the discount on that item: once the discount is stored under the line's
// item, the next sync sends the negative amount to the line's item and deletes the discount's.
// Two syncs in a row hit this when nothing recalculates the invoice in between, like the issuing
// sync after the draft sync, or an issuing sync that is retried.
func (s *StripeInvoiceTestSuite) TestResyncKeepsDiscountOnItsOwnStripeItem() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("stripe-discount-resync")
	period := timeutil.ClosedPeriod{
		From: lo.Must(time.Parse(time.RFC3339, "2024-09-02T12:13:14Z")),
		To:   lo.Must(time.Parse(time.RFC3339, "2024-09-03T12:13:14Z")),
	}

	clock.FreezeTime(period.To.Add(time.Minute))
	defer clock.UnFreeze()

	cust := s.CreateTestCustomer(namespace, "test")
	stripeApp, err := s.Fixture.setupApp(ctx, namespace)
	s.Require().NoError(err)
	_, err = s.Fixture.setupAppCustomerData(ctx, stripeApp, cust)
	s.Require().NoError(err)

	s.ProvisionBillingProfile(ctx, namespace, stripeApp.GetID(), billingtest.WithManualApproval())

	s.StripeAppClient.
		On("GetCustomer", defaultStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			DefaultPaymentMethod: &stripeclient.StripePaymentMethod{
				ID: "pm_discount_test",
				BillingAddress: &models.Address{
					Country: lo.ToPtr(models.CountryCode("US")),
				},
			},
		}, nil)

	// given: a draft with a 20% discounted line of 100 USD, synced to Stripe
	s.stubDraftSyncUpsert("in_discount_resync")
	defer s.StripeAppClient.Restore()

	_, err = s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     cust.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
			billing.NewFlatFeeGatheringLine(billing.NewFlatFeeLineInput{
				Namespace:     namespace,
				Period:        period,
				InvoiceAt:     period.To,
				ManagedBy:     billing.ManuallyManagedLine,
				Name:          "Discounted fee",
				PerUnitAmount: alpacadecimal.NewFromInt(100),
				Currency:      currencyx.FiatCode(currency.USD),
				PaymentTerm:   productcatalog.InArrearsPaymentTerm,
				RateCardDiscounts: billing.Discounts{
					Percentage: &billing.PercentageDiscount{
						PercentageDiscount: productcatalog.PercentageDiscount{
							Percentage: models.NewPercentage(20),
						},
					},
				},
			}),
		}),
	})
	s.Require().NoError(err)

	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
	})
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)

	invoice := invoices[0]

	s.Require().Len(invoice.Lines.OrEmpty(), 1)
	s.Require().Len(invoice.Lines.OrEmpty()[0].DetailedLines, 1)
	s.Require().Len(invoice.Lines.OrEmpty()[0].DetailedLines[0].AmountDiscounts, 1)

	stripeLineItemID := invoice.Lines.OrEmpty()[0].DetailedLines[0].ExternalIDs.Invoicing
	stripeDiscountItemID := invoice.Lines.OrEmpty()[0].DetailedLines[0].AmountDiscounts[0].ExternalIDs.Invoicing

	s.Require().NotEmpty(stripeLineItemID)
	s.Require().NotEmpty(stripeDiscountItemID)
	s.Require().NotEqual(stripeLineItemID, stripeDiscountItemID)

	expectedSentAmounts := []stripeItemAmount{
		{
			StripeItemID: stripeLineItemID,
			Amount:       10000,
		},
		{
			StripeItemID: stripeDiscountItemID,
			Amount:       -2000,
		},
	}

	invoicingApp, err := billing.GetApp(stripeApp)
	s.Require().NoError(err)

	// when: the invoice is synced to Stripe a second time
	s.stubLineResync("in_discount_resync")

	results, err := invoicingApp.UpsertStandardInvoice(ctx, invoice)
	s.Require().NoError(err)

	// then: the line and the discount are updated on their own Stripe items
	s.ElementsMatch(expectedSentAmounts, s.sentStripeItemAmounts())

	// then: the discount still points at its own Stripe item once the result is merged, which
	// is what the invoice state machine stores after every sync
	s.Require().NoError(results.MergeIntoInvoice(&invoice))
	s.Equal(stripeDiscountItemID, invoice.Lines.OrEmpty()[0].DetailedLines[0].AmountDiscounts[0].ExternalIDs.Invoicing)

	// when: the invoice is synced to Stripe a third time
	s.stubLineResync("in_discount_resync")

	// Stubbed so that a wrongly removed item fails the assertions below instead of panicking
	// in the mock.
	s.StripeAppClient.
		On("RemoveInvoiceLines", mock.Anything).
		Maybe().
		Return(nil)

	_, err = invoicingApp.UpsertStandardInvoice(ctx, invoice)
	s.Require().NoError(err)

	// then: both are still updated on their own Stripe items and no item is added or removed
	s.ElementsMatch(expectedSentAmounts, s.sentStripeItemAmounts())
	s.StripeAppClient.AssertNotCalled(s.T(), "AddInvoiceLines", mock.Anything)
	s.StripeAppClient.AssertNotCalled(s.T(), "RemoveInvoiceLines", mock.Anything)
}

func mapInvoiceItemParamsToInvoiceItem(id string, i *stripe.InvoiceItemParams) stripeclient.StripeInvoiceItemWithLineID {
	return stripeclient.StripeInvoiceItemWithLineID{
		LineID: fmt.Sprintf("il_%s", id),
		InvoiceItem: &stripe.InvoiceItem{
			ID:          fmt.Sprintf("ii_%s", id),
			Amount:      *i.Amount,
			Quantity:    lo.FromPtr(i.Quantity),
			Description: *i.Description,
			Currency:    stripe.Currency(lo.FromPtr(i.Currency)),

			Period: &stripe.Period{
				Start: *i.Period.Start,
				End:   *i.Period.End,
			},
			Metadata: i.Metadata,
		},
	}
}
