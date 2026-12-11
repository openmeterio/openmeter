package testutils

import (
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	chargesadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/adapter"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	creditpurchaseadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase/adapter"
	creditpurchaseservice "github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase/service"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	flatfeeadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee/adapter"
	flatfeeservice "github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee/service"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/invoiceupdater"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage"
	lineageadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage/adapter"
	lineageservice "github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage/service"
	metaadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/meta/adapter"
	chargesservice "github.com/openmeterio/openmeter/openmeter/billing/charges/service"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagebasedadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/adapter"
	usagebasedservice "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service"
	usagerating "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating"
	billingfeaturemeterservice "github.com/openmeterio/openmeter/openmeter/billing/featuremeter/service"
	billingratingservice "github.com/openmeterio/openmeter/openmeter/billing/rating/service"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	currencyadapter "github.com/openmeterio/openmeter/openmeter/currencies/adapter"
	"github.com/openmeterio/openmeter/openmeter/currencies/currencyresolver"
	currencyservice "github.com/openmeterio/openmeter/openmeter/currencies/service"
	"github.com/openmeterio/openmeter/openmeter/customer"
	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/openmeter/ledger/recognizer"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/taxcoderesolver"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	subscriptionrepo "github.com/openmeterio/openmeter/openmeter/subscription/repo"
	"github.com/openmeterio/openmeter/openmeter/subscription/validators/itemreference"
	"github.com/openmeterio/openmeter/openmeter/taxcode"
	"github.com/openmeterio/openmeter/pkg/framework/lockr"
)

type Config struct {
	Client *entdb.Client
	Logger *slog.Logger

	BillingService       billing.Service
	FeatureMeterResolver *billingfeaturemeterservice.Resolver
	StreamingConnector   streaming.Connector
	RecognizerService    recognizer.Service
	TaxCodeService       taxcode.Service
	CustomerService      customer.Service
	// SubscriptionService defaults to an empty FakeSubscriptionService, so
	// suites without a real subscription stack keep working.
	SubscriptionService charges.SubscriptionService

	FlatFeeHandler        flatfee.Handler
	CreditPurchaseHandler creditpurchase.Handler
	UsageBasedHandler     usagebased.Handler
	LineageService        legacylineage.Service
}

func (c Config) Validate() error {
	var errs []error

	if c.Client == nil {
		errs = append(errs, fmt.Errorf("client is required"))
	}

	if c.BillingService == nil {
		errs = append(errs, fmt.Errorf("billing service is required"))
	}

	if c.FeatureMeterResolver == nil {
		errs = append(errs, fmt.Errorf("feature meter resolver is required"))
	}

	if c.StreamingConnector == nil {
		errs = append(errs, fmt.Errorf("streaming connector is required"))
	}

	if c.FlatFeeHandler == nil {
		errs = append(errs, fmt.Errorf("flat fee handler is required"))
	}

	if c.CreditPurchaseHandler == nil {
		errs = append(errs, fmt.Errorf("credit purchase handler is required"))
	}

	if c.UsageBasedHandler == nil {
		errs = append(errs, fmt.Errorf("usage based handler is required"))
	}

	if c.TaxCodeService == nil {
		errs = append(errs, fmt.Errorf("tax code service is required"))
	}

	if c.CustomerService == nil {
		errs = append(errs, fmt.Errorf("customer service is required"))
	}

	return errors.Join(errs...)
}

type Services struct {
	UsageRater            *usagerating.TotalsRater
	ChargesService        charges.Service
	UsageBasedService     usagebased.Service
	FlatFeeService        flatfee.Service
	CreditPurchaseService creditpurchase.Service
	CurrencyService       currencies.Service
	CurrencyResolver      currencies.CurrencyResolver
}

// NewServices constructs the charges stack from external dependencies and handlers.
func NewServices(t testing.TB, config Config) (*Services, error) {
	t.Helper()

	if config.RecognizerService == nil {
		config.RecognizerService = recognizer.NoopService{}
	}

	if config.SubscriptionService == nil {
		config.SubscriptionService = &FakeSubscriptionService{}
	}

	if err := config.Validate(); err != nil {
		return nil, err
	}

	logger := config.Logger
	if logger == nil {
		logger = slog.Default()
	}

	metaAdapter, err := metaadapter.New(metaadapter.Config{
		Client: config.Client,
		Logger: logger,
	})
	if err != nil {
		return nil, fmt.Errorf("creating meta adapter: %w", err)
	}

	currencyAdapter, err := currencyadapter.New(currencyadapter.Config{
		Client: config.Client,
	})
	if err != nil {
		return nil, fmt.Errorf("creating currency adapter: %w", err)
	}

	currencyService, err := currencyservice.New(currencyAdapter)
	if err != nil {
		return nil, fmt.Errorf("creating currency service: %w", err)
	}

	locker, err := lockr.NewLocker(&lockr.LockerConfig{
		Logger: logger,
	})
	if err != nil {
		return nil, fmt.Errorf("creating locker: %w", err)
	}

	lineageService := config.LineageService
	if lineageService == nil {
		lineageAdapter, err := lineageadapter.New(lineageadapter.Config{
			Client: config.Client,
		})
		if err != nil {
			return nil, fmt.Errorf("creating lineage adapter: %w", err)
		}

		lineageService, err = lineageservice.New(lineageservice.Config{
			Adapter: lineageAdapter,
		})
		if err != nil {
			return nil, fmt.Errorf("creating lineage service: %w", err)
		}
	}

	subscriptionItemReferenceValidator, err := itemreference.NewValidator(subscriptionrepo.NewSubscriptionItemRepo(config.Client))
	if err != nil {
		return nil, fmt.Errorf("creating subscription item reference validator: %w", err)
	}

	flatFeeAdapter, err := flatfeeadapter.New(flatfeeadapter.Config{
		Client:      config.Client,
		Logger:      logger,
		MetaAdapter: metaAdapter,
	})
	if err != nil {
		return nil, fmt.Errorf("creating flat fee adapter: %w", err)
	}

	ratingService := billingratingservice.New(billingratingservice.Config{UnitConfigEnabled: true})
	flatFeeService, err := flatfeeservice.New(flatfeeservice.Config{
		Adapter:                flatFeeAdapter,
		Handler:                config.FlatFeeHandler,
		Lineage:                lineageService,
		MetaAdapter:            metaAdapter,
		Locker:                 locker,
		FeatureMeterResolver:   config.FeatureMeterResolver,
		RatingService:          ratingService,
		Currencies:             currencyService,
		ItemReferenceValidator: subscriptionItemReferenceValidator,
		BillingService:         config.BillingService,
	})
	if err != nil {
		return nil, fmt.Errorf("creating flat fee service: %w", err)
	}

	if err := config.BillingService.RegisterLineEngine(flatFeeService.GetLineEngine()); err != nil {
		return nil, fmt.Errorf("registering flat fee line engine: %w", err)
	}

	usageBasedAdapter, err := usagebasedadapter.New(usagebasedadapter.Config{
		Client:      config.Client,
		Logger:      logger,
		MetaAdapter: metaAdapter,
	})
	if err != nil {
		return nil, fmt.Errorf("creating usage based adapter: %w", err)
	}

	invoiceUpdater, err := invoiceupdater.New(invoiceupdater.Config{
		BillingService: config.BillingService,
		Logger:         logger,
	})
	if err != nil {
		return nil, fmt.Errorf("creating invoice updater: %w", err)
	}

	usageBasedService, err := usagebasedservice.New(usagebasedservice.Config{
		Adapter:                usageBasedAdapter,
		Handler:                config.UsageBasedHandler,
		Lineage:                lineageService,
		Locker:                 locker,
		MetaAdapter:            metaAdapter,
		InvoiceUpdater:         invoiceUpdater,
		BillingService:         config.BillingService,
		FeatureMeterResolver:   config.FeatureMeterResolver,
		RatingService:          ratingService,
		Currencies:             currencyService,
		StreamingConnector:     config.StreamingConnector,
		ItemReferenceValidator: subscriptionItemReferenceValidator,
	})
	if err != nil {
		return nil, fmt.Errorf("creating usage based service: %w", err)
	}

	if err := config.BillingService.RegisterLineEngine(usageBasedService.GetLineEngine()); err != nil {
		return nil, fmt.Errorf("registering usage based line engine: %w", err)
	}

	creditPurchaseAdapter, err := creditpurchaseadapter.New(creditpurchaseadapter.Config{
		Client:      config.Client,
		Logger:      logger,
		MetaAdapter: metaAdapter,
	})
	if err != nil {
		return nil, fmt.Errorf("creating credit purchase adapter: %w", err)
	}

	creditPurchaseService, err := creditpurchaseservice.New(creditpurchaseservice.Config{
		Adapter:     creditPurchaseAdapter,
		Handler:     config.CreditPurchaseHandler,
		Lineage:     lineageService,
		MetaAdapter: metaAdapter,
		Currencies:  currencyService,
	})
	if err != nil {
		return nil, fmt.Errorf("creating credit purchase service: %w", err)
	}

	if err := config.BillingService.RegisterLineEngine(creditPurchaseService.GetLineEngine()); err != nil {
		return nil, fmt.Errorf("registering credit purchase line engine: %w", err)
	}

	if err := config.BillingService.RegisterCreateLineRouter(NewChargesEnabledLineRouter(t)); err != nil {
		return nil, fmt.Errorf("registering charges create line router: %w", err)
	}

	rootAdapter, err := chargesadapter.New(chargesadapter.Config{
		Client: config.Client,
		Logger: logger,
	})
	if err != nil {
		return nil, fmt.Errorf("creating charges adapter: %w", err)
	}

	currencyResolver, err := currencyresolver.New(currencyService)
	if err != nil {
		return nil, fmt.Errorf("creating currency resolver: %w", err)
	}

	taxCodeResolver, err := taxcoderesolver.New(config.TaxCodeService)
	if err != nil {
		return nil, fmt.Errorf("creating tax code resolver: %w", err)
	}

	chargesService, err := chargesservice.New(chargesservice.Config{
		Logger:                logger,
		Adapter:               rootAdapter,
		FeatureMeterResolver:  config.FeatureMeterResolver,
		MetaAdapter:           metaAdapter,
		FlatFeeService:        flatFeeService,
		CreditPurchaseService: creditPurchaseService,
		UsageBasedService:     usageBasedService,
		RecognizerService:     config.RecognizerService,
		BillingService:        config.BillingService,
		TaxCodeService:        config.TaxCodeService,
		TaxCodeResolver:       taxCodeResolver,
		CurrencyResolver:      currencyResolver,
		CustomerService:       config.CustomerService,
		SubscriptionService:   config.SubscriptionService,
	})
	if err != nil {
		return nil, fmt.Errorf("creating charges service: %w", err)
	}

	return &Services{
		UsageRater:            usagerating.NewTotalsRater(config.StreamingConnector, ratingService),
		ChargesService:        chargesService,
		UsageBasedService:     usageBasedService,
		FlatFeeService:        flatFeeService,
		CreditPurchaseService: creditPurchaseService,
		CurrencyService:       currencyService,
		CurrencyResolver:      currencyResolver,
	}, nil
}
