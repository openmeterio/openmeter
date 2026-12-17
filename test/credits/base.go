package credits

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/invopop/gobl/currency"
	"github.com/samber/lo"
	"github.com/samber/mo"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage"
	legacylineageadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage/adapter"
	legacylineageservice "github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage/service"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	chargestestutils "github.com/openmeterio/openmeter/openmeter/billing/charges/testutils"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	subscriptionsyncadapter "github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync/adapter"
	subscriptionsynchooks "github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync/hooks"
	subscriptionsyncservice "github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync/service"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	currenciestestutils "github.com/openmeterio/openmeter/openmeter/currencies/testutils"
	"github.com/openmeterio/openmeter/openmeter/customer"
	enttx "github.com/openmeterio/openmeter/openmeter/ent/tx"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	ledgeraccount "github.com/openmeterio/openmeter/openmeter/ledger/account"
	"github.com/openmeterio/openmeter/openmeter/ledger/advance"
	advancetestutils "github.com/openmeterio/openmeter/openmeter/ledger/advance/testutils"
	ledgerbreakage "github.com/openmeterio/openmeter/openmeter/ledger/breakage"
	ledgerbreakageadapter "github.com/openmeterio/openmeter/openmeter/ledger/breakage/adapter"
	ledgerchargeadapter "github.com/openmeterio/openmeter/openmeter/ledger/chargeadapter"
	ledgercollector "github.com/openmeterio/openmeter/openmeter/ledger/collector"
	"github.com/openmeterio/openmeter/openmeter/ledger/creditvoid"
	creditvoidadapter "github.com/openmeterio/openmeter/openmeter/ledger/creditvoid/adapter"
	"github.com/openmeterio/openmeter/openmeter/ledger/customerbalance"
	"github.com/openmeterio/openmeter/openmeter/ledger/fbo"
	fbotestutils "github.com/openmeterio/openmeter/openmeter/ledger/fbo/testutils"
	"github.com/openmeterio/openmeter/openmeter/ledger/recognizer"
	ledgerresolvers "github.com/openmeterio/openmeter/openmeter/ledger/resolvers"
	ledgertestutils "github.com/openmeterio/openmeter/openmeter/ledger/testutils"
	"github.com/openmeterio/openmeter/openmeter/ledger/transactions"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	omtestutils "github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/featuregate"
	"github.com/openmeterio/openmeter/pkg/timeutil"
	billingtest "github.com/openmeterio/openmeter/test/billing"
)

const USD = currencyx.Code(currency.USD)

type BaseSuite struct {
	billingtest.BaseSuite
	billingtest.SubscriptionMixin

	SubscriptionSync *subscriptionsyncservice.Service

	Charges              charges.Service
	FlatFeeSvc           flatfee.Service
	CreditPurchaseSvc    creditpurchase.Service
	UsageBasedSvc        usagebased.Service
	CustomerBalanceSvc   customerbalance.Service
	FBOService           fbo.Service
	Ledger               ledger.Ledger
	BalanceQuerier       ledger.BalanceQuerier
	LedgerAccountService ledgeraccount.Service
	LedgerResolver       *ledgerresolvers.AccountResolver
	AdvanceService       advance.Service
	BreakageService      ledgerbreakage.Service
	CreditVoidService    creditvoid.Service
	FlatFeeHandler       flatfee.Handler
	LineageService       legacylineage.Service
	RevenueRecognizer    recognizer.Service
	CurrencyService      currencies.Service
	CurrencyResolver     currencies.CurrencyResolver
}

func (s *BaseSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()

	logger := omtestutils.NewLogger(s.T())

	deps, err := ledgertestutils.InitDeps(s.DBClient, logger)
	s.NoError(err)

	s.Ledger = deps.HistoricalLedger
	s.BalanceQuerier = deps.HistoricalLedger
	s.LedgerAccountService = deps.AccountService
	s.LedgerResolver = deps.ResolversService

	lineageAdapter, err := legacylineageadapter.New(legacylineageadapter.Config{
		Client: s.DBClient,
	})
	s.NoError(err)

	lineageService, err := legacylineageservice.New(legacylineageservice.Config{
		Adapter: lineageAdapter,
	})
	s.NoError(err)
	s.LineageService = lineageService

	transactionManager := enttx.NewCreator(s.DBClient)

	breakageAdapter, err := ledgerbreakageadapter.New(ledgerbreakageadapter.Config{
		Client: s.DBClient,
	})
	s.NoError(err)

	breakageService, err := ledgerbreakage.NewService(ledgerbreakage.Config{
		Adapter: breakageAdapter,
		Dependencies: transactions.ResolverDependencies{
			AccountService: deps.ResolversService,
			AccountCatalog: deps.AccountService,
			BalanceQuerier: deps.HistoricalLedger,
		},
	})
	s.NoError(err)
	s.BreakageService = breakageService
	s.AdvanceService = advancetestutils.NewService(s.T(), deps, breakageService)

	creditVoidAdapter, err := creditvoidadapter.New(creditvoidadapter.Config{
		Client: s.DBClient,
	})
	s.NoError(err)

	creditVoidService, err := creditvoid.NewService(creditvoid.Config{
		Adapter: creditVoidAdapter,
		Ledger:  deps.HistoricalLedger,
		Dependencies: transactions.ResolverDependencies{
			AccountService: deps.ResolversService,
			AccountCatalog: deps.AccountService,
			BalanceQuerier: deps.HistoricalLedger,
		},
		Breakage:           breakageService,
		AccountLocker:      deps.AccountService,
		TransactionManager: transactionManager,
	})
	s.NoError(err)
	s.CreditVoidService = creditVoidService

	revenueRecognizer, err := recognizer.NewService(recognizer.Config{
		Ledger: deps.HistoricalLedger,
		Dependencies: transactions.ResolverDependencies{
			AccountService: deps.ResolversService,
			AccountCatalog: deps.AccountService,
			BalanceQuerier: deps.HistoricalLedger,
		},
		Lineage:            lineageService,
		TransactionManager: transactionManager,
	})
	s.NoError(err)
	s.RevenueRecognizer = revenueRecognizer

	collectorService, err := ledgercollector.NewService(ledgercollector.Config{
		Meter:   metricnoop.NewMeterProvider().Meter("test"),
		Logger:  logger,
		Advance: s.AdvanceService,
		Ledger:  deps.HistoricalLedger,
		Dependencies: transactions.ResolverDependencies{
			AccountService: deps.ResolversService,
			AccountCatalog: deps.AccountService,
			BalanceQuerier: deps.HistoricalLedger,
		},
		Breakage:           breakageService,
		AccountLocker:      deps.AccountService,
		TransactionManager: transactionManager,
	})
	s.NoError(err)
	flatFeeHandler := ledgerchargeadapter.NewFlatFeeHandler(
		deps.HistoricalLedger,
		transactions.ResolverDependencies{AccountService: deps.ResolversService, AccountCatalog: deps.AccountService, BalanceQuerier: deps.HistoricalLedger},
		collectorService,
	)
	s.FlatFeeHandler = flatFeeHandler

	creditPurchaseHandler, err := ledgerchargeadapter.NewCreditPurchaseHandler(ledgerchargeadapter.CreditPurchaseHandlerConfig{
		Ledger:             deps.HistoricalLedger,
		BalanceQuerier:     deps.HistoricalLedger,
		AccountResolver:    deps.ResolversService,
		AccountCatalog:     deps.AccountService,
		AdvanceService:     s.AdvanceService,
		BreakageService:    breakageService,
		TransactionManager: transactionManager,
	})
	s.NoError(err)

	stack, err := chargestestutils.NewServices(s.T(), chargestestutils.Config{
		Client:                s.DBClient,
		Logger:                logger,
		BillingService:        s.BillingService,
		FeatureMeterResolver:  s.FeatureMeterResolver,
		StreamingConnector:    s.MockStreamingConnector,
		TaxCodeService:        s.TaxCodeEnv.Service,
		CustomerService:       s.CustomerService,
		FlatFeeHandler:        flatFeeHandler,
		CreditPurchaseHandler: creditPurchaseHandler,
		UsageBasedHandler:     ledgerchargeadapter.NewUsageBasedHandler(deps.HistoricalLedger, transactions.ResolverDependencies{AccountService: deps.ResolversService, AccountCatalog: deps.AccountService, BalanceQuerier: deps.HistoricalLedger}, collectorService),
	})
	s.NoError(err)
	s.Charges = stack.ChargesService
	s.FlatFeeSvc = stack.FlatFeeService
	s.CreditPurchaseSvc = stack.CreditPurchaseService
	s.UsageBasedSvc = stack.UsageBasedService
	s.CurrencyService = stack.CurrencyService
	s.CurrencyResolver = stack.CurrencyResolver

	s.FBOService = fbotestutils.NewService(s.T(), deps, breakageService)
	customerBalanceSvc, err := customerbalance.New(customerbalance.Config{
		AccountResolver:   deps.ResolversService,
		FBO:               s.FBOService,
		ChargesService:    stack.ChargesService,
		UsageBasedService: stack.UsageBasedService,
		Currencies:        stack.CurrencyService,
		Ledger:            deps.HistoricalLedger,
		BalanceQuerier:    deps.HistoricalLedger,
		Breakage:          breakageService,
		CreditVoid:        creditVoidService,
	})
	s.NoError(err)
	s.CustomerBalanceSvc = customerBalanceSvc

	s.SubscriptionMixin.SetupSuite(s.T(), s.GetSubscriptionMixInDependencies())

	subscriptionSyncAdapter, err := subscriptionsyncadapter.New(subscriptionsyncadapter.Config{Client: s.DBClient})
	s.NoError(err)

	subscriptionSyncHook, err := subscriptionsynchooks.New(subscriptionsynchooks.Config{Adapter: subscriptionSyncAdapter, Logger: logger})
	s.NoError(err)
	s.NoError(s.SubscriptionService.RegisterHook(subscriptionSyncHook))

	s.SubscriptionSync, err = subscriptionsyncservice.New(subscriptionsyncservice.Config{
		BillingService:          s.BillingService,
		LegacyBillingLineEngine: s.LegacyBillingLineEngine,
		SplitLineGroupService:   s.SplitLineGroupService,
		ChargesService:          s.Charges,
		Logger:                  logger,
		Tracer:                  tracenoop.NewTracerProvider().Tracer("test"),
		SubscriptionSyncAdapter: subscriptionSyncAdapter,
		SubscriptionService:     s.SubscriptionService,
		FeatureFlags:            subscriptionsyncservice.FeatureFlags{EnableCreditThenInvoice: true},
		FeatureGate: featuregate.NewFeatureGateChecker(featuregate.NewNoop(), featuregate.Flags{
			featuregate.CtxKeyCredits: string(featuregate.CtxKeyCredits),
		}, map[featuregate.FeatureFlag]bool{featuregate.CtxKeyCredits: true}),
	})
	s.NoError(err)
}

func (s *BaseSuite) TearDownTest() {
	s.MockStreamingConnector.Reset()
	clock.UnFreeze()
	clock.ResetTime()
}

type CreateMockChargeIntentInput struct {
	Customer          customer.CustomerID
	Currency          currencyx.Code
	ServicePeriod     timeutil.ClosedPeriod
	Price             *productcatalog.Price
	FeatureKey        string
	Name              string
	SettlementMode    productcatalog.SettlementMode
	ManagedBy         billing.InvoiceLineManagedBy
	UniqueReferenceID string
	ProRating         productcatalog.ProRatingConfig
	TaxConfig         productcatalog.TaxCodeConfig
}

func (i *CreateMockChargeIntentInput) Validate() error {
	if i.Price == nil {
		return errors.New("price is required")
	}

	if i.Customer.Namespace == "" {
		return errors.New("customer namespace is required")
	}

	if i.Customer.ID == "" {
		return errors.New("customer id is required")
	}

	if i.Currency == "" {
		return errors.New("currency is required")
	}

	return nil
}

func (s *BaseSuite) CreateMockChargeIntent(input CreateMockChargeIntentInput) charges.ChargeIntent {
	s.T().Helper()
	s.NoError(input.Validate())

	isFlatFee := input.Price.Type() == productcatalog.FlatPriceType
	invoiceAt := input.ServicePeriod.To

	if isFlatFee {
		price, err := input.Price.AsFlat()
		s.NoError(err)

		switch price.PaymentTerm {
		case productcatalog.InAdvancePaymentTerm:
			invoiceAt = input.ServicePeriod.From
		case productcatalog.InArrearsPaymentTerm:
			invoiceAt = input.ServicePeriod.To
		default:
			s.T().Fatalf("invalid payment term: %s", price.PaymentTerm)
		}
	}

	intentMeta := meta.Intent{
		ManagedBy:         input.ManagedBy,
		UniqueReferenceID: lo.EmptyableToPtr(input.UniqueReferenceID),
		CustomerID:        input.Customer.ID,
		Currency:          currenciestestutils.NewFiatCurrency(s.T(), input.Currency),
		TaxConfig:         input.TaxConfig,
	}
	intentMutableFields := meta.IntentMutableFields{
		Name:              input.Name,
		ServicePeriod:     input.ServicePeriod,
		FullServicePeriod: input.ServicePeriod,
		BillingPeriod:     input.ServicePeriod,
	}

	if isFlatFee {
		price, err := input.Price.AsFlat()
		s.NoError(err)

		flatFeeIntent := flatfee.Intent{
			Intent: intentMeta,
			IntentMutableFields: flatfee.IntentMutableFields{
				IntentMutableFields:   intentMutableFields,
				PaymentTerm:           price.PaymentTerm,
				InvoiceAt:             invoiceAt,
				ProRating:             input.ProRating,
				AmountBeforeProration: price.Amount,
			},
			FeatureKey:     lo.EmptyableToPtr(input.FeatureKey),
			SettlementMode: lo.CoalesceOrEmpty(input.SettlementMode, productcatalog.CreditThenInvoiceSettlementMode),
		}

		return charges.NewChargeIntent(flatFeeIntent)
	}

	usageBasedIntent := usagebased.Intent{
		Intent: intentMeta,
		IntentMutableFields: usagebased.IntentMutableFields{
			IntentMutableFields: intentMutableFields,
			Price:               *input.Price,
			InvoiceAt:           invoiceAt,
		},
		FeatureKey:     input.FeatureKey,
		SettlementMode: lo.CoalesceOrEmpty(input.SettlementMode, productcatalog.CreditThenInvoiceSettlementMode),
	}

	return charges.NewChargeIntent(usageBasedIntent)
}

func (s *BaseSuite) CreateLedgerBackedCustomer(ns string, subjectKey string) *customer.Customer {
	s.T().Helper()

	_, err := s.LedgerResolver.EnsureBusinessAccounts(s.T().Context(), ns)
	s.NoError(err)

	cust := s.CreateTestCustomer(ns, subjectKey)
	_, err = s.LedgerResolver.CreateCustomerAccounts(s.T().Context(), cust.GetID())
	s.NoError(err)

	return cust
}

func (s *BaseSuite) CreateCustomCurrency(namespace string, code currencyx.Code) currencies.Currency {
	s.T().Helper()

	currency, err := s.CurrencyService.CreateCurrency(s.T().Context(), currencies.CreateCurrencyInput{
		Namespace: namespace,
		CurrencyDetails: currencyx.CurrencyDetails{
			Code:               code,
			Name:               code.String(),
			Symbol:             code.String(),
			Precision:          2,
			DecimalMark:        ".",
			ThousandsSeparator: ",",
		},
	})
	s.Require().NoError(err)

	return currency
}

// MustCustomerFBOBalance returns customer FBO balance in a currency. Pass mo.None()
// for all cost bases, mo.Some(nil) for the explicit nil-cost-basis route, or
// mo.Some(&costBasis) for one concrete cost-basis route.
func (s *BaseSuite) MustCustomerFBOBalance(customerID customer.CustomerID, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal]) alpacadecimal.Decimal {
	return s.MustCustomerFBOBalanceWithPriority(customerID, code, costBasis, ledger.DefaultCustomerFBOPriority)
}

// MustCustomerFBOBalanceWithPriority returns customer FBO balance in a currency
// filtered by a specific credit priority. Pass mo.None() for all cost bases,
// mo.Some(nil) for the explicit nil-cost-basis route, or mo.Some(&costBasis)
// for one concrete cost-basis route.
func (s *BaseSuite) MustCustomerFBOBalanceWithPriority(customerID customer.CustomerID, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal], priority int) alpacadecimal.Decimal {
	return s.MustCustomerFBOBalanceWithPriorityAsOf(customerID, code, costBasis, priority, nil)
}

func (s *BaseSuite) MustCustomerFBOBalanceAsOf(customerID customer.CustomerID, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal], asOf time.Time) alpacadecimal.Decimal {
	return s.MustCustomerFBOBalanceWithPriorityAsOf(customerID, code, costBasis, ledger.DefaultCustomerFBOPriority, &asOf)
}

func (s *BaseSuite) MustCustomerFBOBalanceWithPriorityAsOf(customerID customer.CustomerID, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal], priority int, asOf *time.Time) alpacadecimal.Decimal {
	return s.MustCustomerFBOBalanceByRouteAsOf(customerID, ledger.RouteFilter{
		Currency:       currencies.NewCurrencyReference(code),
		CostBasis:      costBasis,
		CreditPriority: lo.ToPtr(priority),
	}, asOf)
}

// MustCustomerFBOBalanceByRouteAsOf applies the supplied route filter to the
// customer FBO balance at an optional historical point.
func (s *BaseSuite) MustCustomerFBOBalanceByRouteAsOf(customerID customer.CustomerID, route ledger.RouteFilter, asOf *time.Time) alpacadecimal.Decimal {
	s.T().Helper()

	customerAccounts, err := s.LedgerResolver.GetCustomerAccounts(s.T().Context(), customerID)
	s.NoError(err)

	query := ledger.BalanceQuery{}
	if asOf != nil {
		query.AsOf = asOf
	}

	balance, err := s.BalanceQuerier.GetAccountBalance(s.T().Context(), customerAccounts.FBOAccount, route, query)
	s.NoError(err)

	return balance
}

func (s *BaseSuite) MustCustomerFBOBalanceForFeatures(customerID customer.CustomerID, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal], features mo.Option[[]string]) alpacadecimal.Decimal {
	return s.MustCustomerFBOBalanceWithPriorityForFeatures(customerID, code, costBasis, ledger.DefaultCustomerFBOPriority, features)
}

func (s *BaseSuite) MustCustomerFBOBalanceWithPriorityForFeatures(customerID customer.CustomerID, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal], priority int, features mo.Option[[]string]) alpacadecimal.Decimal {
	s.T().Helper()

	customerAccounts, err := s.LedgerResolver.GetCustomerAccounts(s.T().Context(), customerID)
	s.NoError(err)

	balance, err := s.BalanceQuerier.GetAccountBalance(s.T().Context(), customerAccounts.FBOAccount, ledger.RouteFilter{
		Currency:       currencies.NewCurrencyReference(code),
		CostBasis:      costBasis,
		CreditPriority: lo.ToPtr(priority),
		Features:       features,
	}, ledger.BalanceQuery{})
	s.NoError(err)

	return balance
}

// MustCustomerReceivableBalance returns customer receivable balance in a currency
// for one authorization state. Pass mo.None() for all cost bases, mo.Some(nil)
// for the explicit nil-cost-basis route, or mo.Some(&costBasis) for one concrete route.
func (s *BaseSuite) MustCustomerReceivableBalance(customerID customer.CustomerID, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal], status ledger.TransactionAuthorizationStatus) alpacadecimal.Decimal {
	s.T().Helper()

	customerAccounts, err := s.LedgerResolver.GetCustomerAccounts(s.T().Context(), customerID)
	s.NoError(err)

	balance, err := s.BalanceQuerier.GetAccountBalance(s.T().Context(), customerAccounts.ReceivableAccount, ledger.RouteFilter{
		Currency:                       currencies.NewCurrencyReference(code),
		CostBasis:                      costBasis,
		TransactionAuthorizationStatus: lo.ToPtr(status),
	}, ledger.BalanceQuery{})
	s.NoError(err)

	return balance
}

// MustCustomerReceivableBalanceForFeatures returns customer receivable balance
// for one authorization state and feature route. It is used by backfill tests
// where aggregate receivable can net to zero while individual feature buckets do not.
func (s *BaseSuite) MustCustomerReceivableBalanceForFeatures(customerID customer.CustomerID, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal], status ledger.TransactionAuthorizationStatus, features mo.Option[[]string]) alpacadecimal.Decimal {
	s.T().Helper()

	customerAccounts, err := s.LedgerResolver.GetCustomerAccounts(s.T().Context(), customerID)
	s.NoError(err)

	balance, err := s.BalanceQuerier.GetAccountBalance(s.T().Context(), customerAccounts.ReceivableAccount, ledger.RouteFilter{
		Currency:                       currencies.NewCurrencyReference(code),
		CostBasis:                      costBasis,
		Features:                       features,
		TransactionAuthorizationStatus: lo.ToPtr(status),
	}, ledger.BalanceQuery{})
	s.NoError(err)

	return balance
}

// MustCustomerReceivableBalanceForTaxCode returns customer receivable balance filtered by
// cost basis, authorization status, and tax code.
func (s *BaseSuite) MustCustomerReceivableBalanceForTaxCode(customerID customer.CustomerID, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal], status ledger.TransactionAuthorizationStatus, taxCode mo.Option[*string]) alpacadecimal.Decimal {
	s.T().Helper()

	customerAccounts, err := s.LedgerResolver.GetCustomerAccounts(s.T().Context(), customerID)
	s.NoError(err)

	balance, err := s.BalanceQuerier.GetAccountBalance(s.T().Context(), customerAccounts.ReceivableAccount, ledger.RouteFilter{
		Currency:                       currencies.NewCurrencyReference(code),
		CostBasis:                      costBasis,
		TaxCode:                        taxCode,
		TransactionAuthorizationStatus: lo.ToPtr(status),
	}, ledger.BalanceQuery{})
	s.NoError(err)

	return balance
}

// MustCustomerAccruedBalanceForTaxCode returns accrued balance filtered by cost basis and tax code.
func (s *BaseSuite) MustCustomerAccruedBalanceForTaxCode(customerID customer.CustomerID, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal], taxCode mo.Option[*string]) alpacadecimal.Decimal {
	s.T().Helper()

	customerAccounts, err := s.LedgerResolver.GetCustomerAccounts(s.T().Context(), customerID)
	s.NoError(err)

	balance, err := s.BalanceQuerier.GetAccountBalance(s.T().Context(), customerAccounts.AccruedAccount, ledger.RouteFilter{
		Currency:  currencies.NewCurrencyReference(code),
		CostBasis: costBasis,
		TaxCode:   taxCode,
	}, ledger.BalanceQuery{})
	s.NoError(err)

	return balance
}

// MustCustomerAccruedBalanceForTaxConfig returns accrued balance filtered by
// cost basis, tax code, and tax behavior.
func (s *BaseSuite) MustCustomerAccruedBalanceForTaxConfig(customerID customer.CustomerID, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal], taxCode mo.Option[*string], taxBehavior mo.Option[*ledger.TaxBehavior]) alpacadecimal.Decimal {
	s.T().Helper()

	customerAccounts, err := s.LedgerResolver.GetCustomerAccounts(s.T().Context(), customerID)
	s.NoError(err)

	balance, err := s.BalanceQuerier.GetAccountBalance(s.T().Context(), customerAccounts.AccruedAccount, ledger.RouteFilter{
		Currency:    currencies.NewCurrencyReference(code),
		CostBasis:   costBasis,
		TaxCode:     taxCode,
		TaxBehavior: taxBehavior,
	}, ledger.BalanceQuery{})
	s.NoError(err)

	return balance
}

// MustCustomerAccruedBalance returns customer accrued balance in a currency. Pass
// mo.None() for all cost bases, mo.Some(nil) for the explicit nil-cost-basis route,
// or mo.Some(&costBasis) for one concrete cost-basis route.
func (s *BaseSuite) MustCustomerAccruedBalance(customerID customer.CustomerID, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal]) alpacadecimal.Decimal {
	s.T().Helper()

	customerAccounts, err := s.LedgerResolver.GetCustomerAccounts(s.T().Context(), customerID)
	s.NoError(err)

	balance, err := s.BalanceQuerier.GetAccountBalance(s.T().Context(), customerAccounts.AccruedAccount, ledger.RouteFilter{
		Currency:  currencies.NewCurrencyReference(code),
		CostBasis: costBasis,
	}, ledger.BalanceQuery{})
	s.NoError(err)

	return balance
}

// MustWashBalance returns aggregate wash balance in a currency. Pass mo.None()
// for all cost bases, mo.Some(nil) for the explicit nil-cost-basis route, or
// mo.Some(&costBasis) for one concrete cost-basis route.
func (s *BaseSuite) MustWashBalance(namespace string, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal]) alpacadecimal.Decimal {
	s.T().Helper()

	businessAccounts, err := s.LedgerResolver.GetBusinessAccounts(s.T().Context(), namespace)
	s.NoError(err)

	balance, err := s.BalanceQuerier.GetAccountBalance(s.T().Context(), businessAccounts.WashAccount, ledger.RouteFilter{
		Currency:  currencies.NewCurrencyReference(code),
		CostBasis: costBasis,
	}, ledger.BalanceQuery{})
	s.NoError(err)

	return balance
}

func (s *BaseSuite) MustEarningsBalance(namespace string, code currencyx.Code) alpacadecimal.Decimal {
	return s.MustEarningsBalanceForCostBasis(namespace, code, mo.None[*alpacadecimal.Decimal]())
}

// MustEarningsBalanceForCostBasis returns earnings balance in a currency. Pass
// mo.None() for all cost bases, mo.Some(nil) for the explicit nil-cost-basis route,
// or mo.Some(&costBasis) for one concrete cost-basis route.
func (s *BaseSuite) MustEarningsBalanceForCostBasis(namespace string, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal]) alpacadecimal.Decimal {
	s.T().Helper()

	businessAccounts, err := s.LedgerResolver.GetBusinessAccounts(s.T().Context(), namespace)
	s.NoError(err)

	balance, err := s.BalanceQuerier.GetAccountBalance(s.T().Context(), businessAccounts.EarningsAccount, ledger.RouteFilter{
		Currency:  currencies.NewCurrencyReference(code),
		CostBasis: costBasis,
	}, ledger.BalanceQuery{})
	s.NoError(err)

	return balance
}

func (s *BaseSuite) MustBreakageBalanceAsOf(namespace string, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal], asOf time.Time) alpacadecimal.Decimal {
	s.T().Helper()

	businessAccounts, err := s.LedgerResolver.GetBusinessAccounts(s.T().Context(), namespace)
	s.NoError(err)

	balance, err := s.BalanceQuerier.GetAccountBalance(s.T().Context(), businessAccounts.BreakageAccount, ledger.RouteFilter{
		Currency:  currencies.NewCurrencyReference(code),
		CostBasis: costBasis,
	}, ledger.BalanceQuery{AsOf: &asOf})
	s.NoError(err)

	return balance
}

// MustEarningsBalanceForTaxCode returns earnings balance filtered by both cost basis and tax code.
func (s *BaseSuite) MustEarningsBalanceForTaxCode(namespace string, code currencyx.Code, costBasis mo.Option[*alpacadecimal.Decimal], taxCode mo.Option[*string]) alpacadecimal.Decimal {
	s.T().Helper()

	businessAccounts, err := s.LedgerResolver.GetBusinessAccounts(s.T().Context(), namespace)
	s.NoError(err)

	balance, err := s.BalanceQuerier.GetAccountBalance(s.T().Context(), businessAccounts.EarningsAccount, ledger.RouteFilter{
		Currency:  currencies.NewCurrencyReference(code),
		CostBasis: costBasis,
		TaxCode:   taxCode,
	}, ledger.BalanceQuery{})
	s.NoError(err)

	return balance
}

func (s *BaseSuite) requireCustomerFBOSourceBalanceBuckets(customerID customer.CustomerID, route ledger.RouteFilter, expected map[string]float64) {
	s.T().Helper()

	customerAccounts, err := s.LedgerResolver.GetCustomerAccounts(s.T().Context(), customerID)
	s.Require().NoError(err)

	s.requireSourceBalanceBuckets(customerID.Namespace, customerAccounts.FBOAccount.ID().ID, route, nil, expected)
}

func (s *BaseSuite) requireCustomerFBOSourceBalanceBucketsAsOf(customerID customer.CustomerID, route ledger.RouteFilter, asOf time.Time, expected map[string]float64) {
	s.T().Helper()

	customerAccounts, err := s.LedgerResolver.GetCustomerAccounts(s.T().Context(), customerID)
	s.Require().NoError(err)

	s.requireSourceBalanceBuckets(customerID.Namespace, customerAccounts.FBOAccount.ID().ID, route, &asOf, expected)
}

func (s *BaseSuite) requireCustomerReceivableSourceSpendBalanceBuckets(customerID customer.CustomerID, route ledger.RouteFilter, expected map[string]float64) {
	s.T().Helper()

	customerAccounts, err := s.LedgerResolver.GetCustomerAccounts(s.T().Context(), customerID)
	s.Require().NoError(err)

	s.requireSourceSpendBalanceBuckets(customerID.Namespace, customerAccounts.ReceivableAccount.ID().ID, route, nil, expected)
}

func (s *BaseSuite) requireCustomerAccruedSourceSpendBalanceBuckets(customerID customer.CustomerID, route ledger.RouteFilter, expected map[string]float64) {
	s.T().Helper()

	customerAccounts, err := s.LedgerResolver.GetCustomerAccounts(s.T().Context(), customerID)
	s.Require().NoError(err)

	s.requireSourceSpendBalanceBuckets(customerID.Namespace, customerAccounts.AccruedAccount.ID().ID, route, nil, expected)
}

func (s *BaseSuite) requireCustomerAccruedSourceSpendBalanceBucketsAsOf(customerID customer.CustomerID, route ledger.RouteFilter, asOf time.Time, expected map[string]float64) {
	s.T().Helper()

	customerAccounts, err := s.LedgerResolver.GetCustomerAccounts(s.T().Context(), customerID)
	s.Require().NoError(err)

	s.requireSourceSpendBalanceBuckets(customerID.Namespace, customerAccounts.AccruedAccount.ID().ID, route, &asOf, expected)
}

func (s *BaseSuite) requireEarningsSourceSpendBalanceBuckets(namespace string, route ledger.RouteFilter, expected map[string]float64) {
	s.T().Helper()

	businessAccounts, err := s.LedgerResolver.GetBusinessAccounts(s.T().Context(), namespace)
	s.Require().NoError(err)

	s.requireSourceSpendBalanceBuckets(namespace, businessAccounts.EarningsAccount.ID().ID, route, nil, expected)
}

func (s *BaseSuite) requireBreakageSourceBalanceBucketsAsOf(namespace string, route ledger.RouteFilter, asOf time.Time, expected map[string]float64) {
	s.T().Helper()

	businessAccounts, err := s.LedgerResolver.GetBusinessAccounts(s.T().Context(), namespace)
	s.Require().NoError(err)

	s.requireSourceBalanceBuckets(namespace, businessAccounts.BreakageAccount.ID().ID, route, &asOf, expected)
}

func (s *BaseSuite) requireSourceSpendBalanceBuckets(namespace string, accountID string, route ledger.RouteFilter, asOf *time.Time, expected map[string]float64) {
	s.T().Helper()

	filters := ledger.Filters{
		AccountID: &accountID,
		Route:     route,
	}
	if asOf != nil {
		filters.AsOf = asOf
	}

	buckets, err := s.BalanceQuerier.GetBalanceBuckets(s.T().Context(), ledger.BalanceBucketQuery{
		Namespace: namespace,
		Filters:   filters,
		GroupBy: []string{
			ledger.BalanceBucketGroupBySourceChargeID,
			ledger.BalanceBucketGroupBySpendChargeID,
		},
	})
	s.Require().NoError(err)

	actual := make(map[string]float64, len(buckets))
	for _, bucket := range buckets {
		if bucket.SettledAmount.IsZero() {
			continue
		}

		actual[sourceSpendChargeBucketKey(
			bucket.GroupByValues[ledger.BalanceBucketGroupBySourceChargeID],
			bucket.GroupByValues[ledger.BalanceBucketGroupBySpendChargeID],
		)] = bucket.SettledAmount.InexactFloat64()
	}

	s.Equal(expected, actual)
}

func (s *BaseSuite) requireSourceBalanceBuckets(namespace string, accountID string, route ledger.RouteFilter, asOf *time.Time, expected map[string]float64) {
	s.T().Helper()

	filters := ledger.Filters{
		AccountID: &accountID,
		Route:     route,
	}
	if asOf != nil {
		filters.AsOf = asOf
	}

	buckets, err := s.BalanceQuerier.GetBalanceBuckets(s.T().Context(), ledger.BalanceBucketQuery{
		Namespace: namespace,
		Filters:   filters,
		GroupBy: []string{
			ledger.BalanceBucketGroupBySourceChargeID,
		},
	})
	s.Require().NoError(err)

	actual := make(map[string]float64, len(buckets))
	for _, bucket := range buckets {
		if bucket.SettledAmount.IsZero() {
			continue
		}

		actual[sourceSpendChargeBucketKey(
			bucket.GroupByValues[ledger.BalanceBucketGroupBySourceChargeID],
			nil,
		)] = bucket.SettledAmount.InexactFloat64()
	}

	s.Equal(expected, actual)
}

func sourceSpendChargeBucketKey(sourceChargeID, spendChargeID *string) string {
	return lo.FromPtrOr(sourceChargeID, "<nil>") + "|" + lo.FromPtrOr(spendChargeID, "<nil>")
}

type LedgerSnapshotInput struct {
	Namespace string
	Customer  customer.CustomerID
	Currency  currencyx.Code
	CostBasis mo.Option[*alpacadecimal.Decimal]
}

type LedgerSnapshot struct {
	FBO                  alpacadecimal.Decimal
	OpenReceivable       alpacadecimal.Decimal
	AuthorizedReceivable alpacadecimal.Decimal
	Accrued              alpacadecimal.Decimal
	Wash                 alpacadecimal.Decimal
	Earnings             alpacadecimal.Decimal
}

func (s *BaseSuite) CreateLedgerSnapshot(input LedgerSnapshotInput) LedgerSnapshot {
	s.T().Helper()

	return LedgerSnapshot{
		FBO:                  s.MustCustomerFBOBalance(input.Customer, input.Currency, input.CostBasis),
		OpenReceivable:       s.MustCustomerReceivableBalance(input.Customer, input.Currency, input.CostBasis, ledger.TransactionAuthorizationStatusOpen),
		AuthorizedReceivable: s.MustCustomerReceivableBalance(input.Customer, input.Currency, input.CostBasis, ledger.TransactionAuthorizationStatusAuthorized),
		Accrued:              s.MustCustomerAccruedBalance(input.Customer, input.Currency, input.CostBasis),
		Wash:                 s.MustWashBalance(input.Namespace, input.Currency, input.CostBasis),
		Earnings:             s.MustEarningsBalance(input.Namespace, input.Currency),
	}
}

func (s *BaseSuite) AssertLedgerSnapshotUnchanged(input LedgerSnapshotInput, expected LedgerSnapshot) {
	s.T().Helper()

	s.AssertLedgerSnapshotEqual(expected, s.CreateLedgerSnapshot(input))
}

func (s *BaseSuite) AssertLedgerSnapshotEqual(expected, actual LedgerSnapshot) {
	s.T().Helper()

	s.AssertDecimalEqual(expected.FBO, actual.FBO, "FBO balance")
	s.AssertDecimalEqual(expected.OpenReceivable, actual.OpenReceivable, "open receivable balance")
	s.AssertDecimalEqual(expected.AuthorizedReceivable, actual.AuthorizedReceivable, "authorized receivable balance")
	s.AssertDecimalEqual(expected.Accrued, actual.Accrued, "accrued balance")
	s.AssertDecimalEqual(expected.Wash, actual.Wash, "wash balance")
	s.AssertDecimalEqual(expected.Earnings, actual.Earnings, "earnings balance")
}

func (s *BaseSuite) MustRecognizeRevenue(customerID customer.CustomerID, code currencyx.Code, amount alpacadecimal.Decimal) {
	s.T().Helper()

	result, err := s.RevenueRecognizer.RecognizeEarnings(s.T().Context(), recognizer.RecognizeEarningsInput{
		CustomerID: customerID,
		At:         clock.Now(),
		Currency:   currenciestestutils.NewFiatCurrency(s.T(), code),
	})
	s.NoError(err)
	s.True(result.RecognizedAmount.Equal(amount), "recognized=%s expected=%s", result.RecognizedAmount, amount)
}

func (s *BaseSuite) MustGetChargeByID(chargeID meta.ChargeID) charges.Charge {
	s.T().Helper()

	charge, err := s.Charges.GetByID(s.T().Context(), charges.GetByIDInput{
		ChargeID: chargeID,
		Expands:  meta.Expands{meta.ExpandRealizations},
	})
	s.NoError(err)

	return charge
}

func (s *BaseSuite) RequireChargeStatus(chargeID meta.ChargeID, status any) charges.Charge {
	s.T().Helper()

	charge := s.MustGetChargeByID(chargeID)

	var actualStatus string
	switch charge.Type() {
	case meta.ChargeTypeUsageBased:
		usageBasedCharge, err := charge.UsageBasedAccessor()
		s.NoError(err)
		actualStatus = string(usageBasedCharge.GetStatus())
	case meta.ChargeTypeFlatFee:
		flatFeeCharge, err := charge.AsFlatFeeCharge()
		s.NoError(err)
		actualStatus = string(flatFeeCharge.Status)
	case meta.ChargeTypeCreditPurchase:
		creditPurchaseCharge, err := charge.AsCreditPurchaseCharge()
		s.NoError(err)
		actualStatus = string(creditPurchaseCharge.Status)
	default:
		s.FailNowf("unsupported charge type", "charge type %s is not supported", charge.Type())
	}

	s.Equal(fmt.Sprint(status), actualStatus)

	return charge
}

func (s *BaseSuite) RequireUsageBasedChargeStatus(chargeID meta.ChargeID, status usagebased.Status) usagebased.Charge {
	s.T().Helper()

	charge, err := s.RequireChargeStatus(chargeID, status).AsUsageBasedCharge()
	s.NoError(err)

	return charge
}

func (s *BaseSuite) RequireCreditThenInvoiceChargeStatus(chargeID meta.ChargeID, status usagebased.Status) usagebased.CreditThenInvoiceCharge {
	s.T().Helper()

	charge, err := s.RequireUsageBasedChargeStatus(chargeID, status).AsCreditThenInvoice()
	s.NoError(err)

	return charge
}

func (s *BaseSuite) RequireCreditsOnlyChargeStatus(chargeID meta.ChargeID, status usagebased.Status) usagebased.CreditsOnlyCharge {
	s.T().Helper()

	charge, err := s.RequireUsageBasedChargeStatus(chargeID, status).AsCreditsOnly()
	s.NoError(err)

	return charge
}

func (s *BaseSuite) RequireFlatFeeChargeStatus(chargeID meta.ChargeID, status flatfee.Status) flatfee.Charge {
	s.T().Helper()

	charge, err := s.RequireChargeStatus(chargeID, status).AsFlatFeeCharge()
	s.NoError(err)

	return charge
}

type CreateCreditPurchaseIntentInput struct {
	Customer      customer.CustomerID
	Currency      currencyx.Code
	Amount        alpacadecimal.Decimal
	EffectiveAt   *time.Time
	ExpiresAt     *time.Time
	Priority      *int
	ServicePeriod timeutil.ClosedPeriod
	Settlement    creditpurchase.Settlement
	CostBasis     creditpurchase.CostBasis
	Filters       ledger.CreditFilters
	TaxConfig     productcatalog.TaxCodeConfig
}

func newFiatCreditPurchaseCostBasis(rate alpacadecimal.Decimal) creditpurchase.CostBasis {
	return creditpurchase.NewCostBasis(creditpurchase.FiatCostBasis{
		Rate: rate,
	})
}

func (i CreateCreditPurchaseIntentInput) Validate() error {
	if err := i.Customer.Validate(); err != nil {
		return fmt.Errorf("customer: %w", err)
	}

	if i.Currency == "" {
		return errors.New("currency is required")
	}

	if !i.Amount.IsPositive() {
		return errors.New("amount must be positive")
	}

	if err := i.ServicePeriod.Validate(); err != nil {
		return fmt.Errorf("service period: %w", err)
	}

	if err := i.Settlement.Validate(); err != nil {
		return fmt.Errorf("settlement: %w", err)
	}

	return nil
}

func (s *BaseSuite) CreateCreditPurchaseIntent(input CreateCreditPurchaseIntentInput) charges.ChargeIntent {
	s.T().Helper()
	s.NoError(input.Validate())

	return charges.NewChargeIntent(creditpurchase.Intent{
		Intent: meta.Intent{
			ManagedBy:  billing.ManuallyManagedLine,
			CustomerID: input.Customer.ID,
			Currency:   currenciestestutils.NewFiatCurrency(s.T(), input.Currency),
			TaxConfig:  input.TaxConfig,
		},
		IntentMutableFields: creditpurchase.IntentMutableFields{
			IntentMutableFields: meta.IntentMutableFields{
				Name:              "Credit Purchase",
				ServicePeriod:     input.ServicePeriod,
				BillingPeriod:     input.ServicePeriod,
				FullServicePeriod: input.ServicePeriod,
			},
			CreditAmount: input.Amount,
			EffectiveAt:  input.EffectiveAt,
			ExpiresAt:    input.ExpiresAt,
			Priority:     input.Priority,
			Settlement:   input.Settlement,
			Filters:      input.Filters,
		},
		CostBasis: input.CostBasis,
	})
}

type CreatePromotionalCreditFundingInput struct {
	Namespace string
	Customer  customer.CustomerID
	Amount    alpacadecimal.Decimal
	At        time.Time
	ExpiresAt *time.Time
	CostBasis alpacadecimal.Decimal
	Priority  *int
	Filters   ledger.CreditFilters
	TaxConfig productcatalog.TaxCodeConfig
}

type CreatePromotionalCreditFundingResult struct {
	Charge         creditpurchase.Charge
	OpenReceivable alpacadecimal.Decimal
}

func (s *BaseSuite) CreatePromotionalCreditFunding(ctx context.Context, input CreatePromotionalCreditFundingInput) CreatePromotionalCreditFundingResult {
	s.T().Helper()

	res, err := s.Charges.Create(ctx, charges.CreateInput{
		Namespace: input.Namespace,
		Intents: charges.NewCreateChargeIntents(
			s.CreateCreditPurchaseIntent(CreateCreditPurchaseIntentInput{
				Customer:      input.Customer,
				Currency:      USD,
				Amount:        input.Amount,
				ExpiresAt:     input.ExpiresAt,
				Priority:      input.Priority,
				ServicePeriod: timeutil.ClosedPeriod{From: input.At, To: input.At},
				Settlement:    creditpurchase.NewSettlement(creditpurchase.PromotionalSettlement{}),
				Filters:       input.Filters,
				TaxConfig:     input.TaxConfig,
			}),
		),
		ChangeSource: billing.ChangeSourceSystem,
	})
	s.NoError(err)
	s.Len(res, 1)
	s.Equal(meta.ChargeTypeCreditPurchase, res[0].Type())

	charge, err := res[0].AsCreditPurchaseCharge()
	s.NoError(err)

	costBasis := mo.Some(&input.CostBasis)
	if input.Priority != nil {
		if input.ExpiresAt != nil {
			s.True(s.MustCustomerFBOBalanceWithPriorityAsOf(input.Customer, USD, costBasis, *input.Priority, &input.At).Equal(input.Amount))
		} else {
			s.True(s.MustCustomerFBOBalanceWithPriority(input.Customer, USD, costBasis, *input.Priority).Equal(input.Amount))
		}
	} else {
		if input.ExpiresAt != nil {
			s.True(s.MustCustomerFBOBalanceAsOf(input.Customer, USD, costBasis, input.At).Equal(input.Amount))
		} else {
			s.True(s.MustCustomerFBOBalance(input.Customer, USD, costBasis).Equal(input.Amount))
		}
	}

	return CreatePromotionalCreditFundingResult{
		Charge:         charge,
		OpenReceivable: s.MustCustomerReceivableBalance(input.Customer, USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen),
	}
}

// MustRefundCharge deletes a charge through the real refund-as-credits patch flow.
func (s *BaseSuite) MustRefundCharge(ctx context.Context, customerID customer.CustomerID, chargeID meta.ChargeID) {
	s.T().Helper()

	err := s.Charges.ApplyPatches(ctx, charges.ApplyPatchesInput{
		CustomerID: customerID,
		PatchesByChargeID: map[string]charges.Patch{
			chargeID.ID: lo.Must(meta.NewPatchDelete(meta.NewPatchDeleteInput{
				ChangeSource: billing.ChangeSourceSystem,
				Policy:       meta.RefundAsCreditsDeletePolicy,
			})),
		},
	})
	s.NoError(err)
}
