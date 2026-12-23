package common

import (
	"fmt"
	"log/slog"

	"github.com/google/wire"
	otelmetric "go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/openmeterio/openmeter/app/config"
	"github.com/openmeterio/openmeter/openmeter/app"
	"github.com/openmeterio/openmeter/openmeter/billing"
	billingadapter "github.com/openmeterio/openmeter/openmeter/billing/adapter"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagerating "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating"
	chargesworkeradvance "github.com/openmeterio/openmeter/openmeter/billing/charges/worker/advance"
	billingfeaturemeterservice "github.com/openmeterio/openmeter/openmeter/billing/featuremeter/service"
	"github.com/openmeterio/openmeter/openmeter/billing/invoicing/legacy/splitlinegroup"
	splitlinegroupadapter "github.com/openmeterio/openmeter/openmeter/billing/invoicing/legacy/splitlinegroup/adapter"
	splitlinegroupservice "github.com/openmeterio/openmeter/openmeter/billing/invoicing/legacy/splitlinegroup/service"
	billinglineengine "github.com/openmeterio/openmeter/openmeter/billing/lineengine"
	"github.com/openmeterio/openmeter/openmeter/billing/rating"
	billingratingservice "github.com/openmeterio/openmeter/openmeter/billing/rating/service"
	billingsequence "github.com/openmeterio/openmeter/openmeter/billing/sequence"
	billingsequenceadapter "github.com/openmeterio/openmeter/openmeter/billing/sequence/adapter"
	billingsequenceservice "github.com/openmeterio/openmeter/openmeter/billing/sequence/service"
	billingservice "github.com/openmeterio/openmeter/openmeter/billing/service"
	billingappuninstall "github.com/openmeterio/openmeter/openmeter/billing/validators/appuninstall"
	billingcustomer "github.com/openmeterio/openmeter/openmeter/billing/validators/customer"
	billingsubscription "github.com/openmeterio/openmeter/openmeter/billing/validators/subscription"
	billingworkerautoadvance "github.com/openmeterio/openmeter/openmeter/billing/worker/advance"
	billingworkercollect "github.com/openmeterio/openmeter/openmeter/billing/worker/collect"
	"github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync"
	subscriptionsyncadapter "github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync/adapter"
	subscriptionsynchooks "github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync/hooks"
	"github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync/reconciler"
	subscriptionsyncservice "github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync/service"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/customer"
	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	ledgeraccount "github.com/openmeterio/openmeter/openmeter/ledger/account"
	ledgerbreakage "github.com/openmeterio/openmeter/openmeter/ledger/breakage"
	"github.com/openmeterio/openmeter/openmeter/ledger/recognizer"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/openmeter/subscription/validators/itemreference"
	"github.com/openmeterio/openmeter/openmeter/taxcode"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/featuregate"
	"github.com/openmeterio/openmeter/pkg/framework/lockr"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
)

// BillingRegistry bundles the billing and charges services. External callers that need
// billing or charges should depend on BillingRegistry rather than individual services.
type BillingRegistry struct {
	Billing                 billing.Service
	SplitLineGroups         splitlinegroup.Service
	LegacyBillingLineEngine *billinglineengine.Engine
	Sequence                billingsequence.Service
	Charges                 *ChargesRegistry
}

func (r BillingRegistry) ChargesServiceOrNil() charges.Service {
	if r.Charges == nil {
		return nil
	}

	return r.Charges.Service
}

// ChargesRegistry groups all charge-type services.
type ChargesRegistry struct {
	BalanceSnapshot       transaction.Creator
	UsageRater            *usagerating.TotalsRater
	FeatureMeters         *billingfeaturemeterservice.Resolver
	Customers             customer.Service
	Service               charges.Service
	FlatFeeService        flatfee.Service
	UsageBasedService     usagebased.Service
	CreditPurchaseService creditpurchase.Service
	RecognizerService     recognizer.Service
}

// Billing is the Wire provider set for the billing and charges stack.
// Downstream consumers should depend on BillingRegistry.
var Billing = wire.NewSet(
	BillingAdapter,
	NewBillingRatingService,
	NewLedgerBreakageService,
	NewBillingRegistry,
	NewBillingCustomerOverrideService,
)

func BillingAdapter(
	logger *slog.Logger,
	db *entdb.Client,
) (billing.Adapter, error) {
	return billingadapter.New(billingadapter.Config{
		Client: db,
		Logger: logger,
	})
}

func NewBillingSequenceService(
	logger *slog.Logger,
	db *entdb.Client,
	metricMeter otelmetric.Meter,
) (billingsequence.Service, error) {
	adapter, err := billingsequenceadapter.New(billingsequenceadapter.Config{
		Client: db,
		Logger: logger.With("subsystem", "billing.sequence"),
	})
	if err != nil {
		return nil, err
	}

	return billingsequenceservice.New(billingsequenceservice.Config{
		Adapter: adapter,
		Meter:   metricMeter,
	})
}

func NewLegacyBillingLineEngine(
	splitLineGroupService splitlinegroup.Service,
	billingRatingService rating.Service,
	featureMeterResolver *billingfeaturemeterservice.Resolver,
	streamingConnector streaming.Connector,
	billingConfig config.BillingConfiguration,
) (*billinglineengine.Engine, error) {
	return billinglineengine.New(billinglineengine.Config{
		SplitLineGroupService:        splitLineGroupService,
		RatingService:                billingRatingService,
		FeatureMeterResolver:         featureMeterResolver,
		StreamingConnector:           streamingConnector,
		MaxParallelQuantitySnapshots: billingConfig.MaxParallelQuantitySnapshots,
	})
}

// newBillingService creates the billing service and registers validators/hooks.
// Downstream consumers should use BillingRegistry.
func newBillingService(
	logger *slog.Logger,
	appService app.Service,
	billingAdapter billing.Adapter,
	legacyBillingLineEngine *billinglineengine.Engine,
	sequenceService billingsequence.Service,
	customerService customer.Service,
	featureMeterResolver *billingfeaturemeterservice.Resolver,
	eventPublisher eventbus.Publisher,
	billingConfig config.BillingConfiguration,
	subscriptionServices SubscriptionServiceWithWorkflow,
	db *entdb.Client,
	fsConfig config.BillingFeatureSwitchesConfiguration,
	tracer trace.Tracer,
	taxCodeService taxcode.Service,
	taxCodeResolver productcatalog.TaxCodeResolver,
) (billing.Service, error) {
	service, err := billingservice.New(billingservice.Config{
		Adapter:                    billingAdapter,
		SequenceService:            sequenceService,
		LegacyBillingLineEngine:    legacyBillingLineEngine,
		AppService:                 appService,
		CustomerService:            customerService,
		TaxCodeService:             taxCodeService,
		TaxCodeResolver:            taxCodeResolver,
		FeatureMeterResolver:       featureMeterResolver,
		Logger:                     logger,
		Publisher:                  eventPublisher,
		AdvancementStrategy:        billingConfig.AdvancementStrategy,
		EnforceInvoiceSanityChecks: billingConfig.EnforceInvoiceSanityChecks,
		FSNamespaceLockdown:        fsConfig.NamespaceLockdown,
	})
	if err != nil {
		return nil, err
	}

	return service, nil
}

// NewBillingRegistry assembles the billing and optional charges services.
func NewBillingRegistry(
	logger *slog.Logger,
	appService app.Service,
	billingAdapter billing.Adapter,
	billingRatingService rating.Service,
	customerService customer.Service,
	featureConnector feature.FeatureConnector,
	meterService meter.Service,
	metricMeter otelmetric.Meter,
	streamingConnector streaming.Connector,
	eventPublisher eventbus.Publisher,
	billingConfig config.BillingConfiguration,
	subscriptionServices SubscriptionServiceWithWorkflow,
	itemReferenceValidator itemreference.Validator,
	db *entdb.Client,
	fsConfig config.BillingFeatureSwitchesConfiguration,
	creditsConfig config.CreditsConfiguration,
	rteSourcePublisherWithMetrics RTESourcePublisherWithMetrics,
	tracer trace.Tracer,
	taxCodeService taxcode.Service,
	taxCodeResolver productcatalog.TaxCodeResolver,
	currencyResolver currencies.CurrencyResolver,
	currenciesService currencies.Service,
	locker *lockr.Locker,
	ledgerService ledger.Ledger,
	balanceQuerier ledger.BalanceQuerier,
	accountResolver ledger.AccountResolver,
	accountService ledgeraccount.Service,
	breakageService ledgerbreakage.Service,
	featureGate *featuregate.FeatureGateChecker,
) (BillingRegistry, error) {
	sequenceService, err := NewBillingSequenceService(logger, db, metricMeter)
	if err != nil {
		return BillingRegistry{}, err
	}

	featureMeterResolver, err := billingfeaturemeterservice.New(billingfeaturemeterservice.Config{
		FeatureService: featureConnector,
		MeterService:   meterService,
		Logger:         logger,
	})
	if err != nil {
		return BillingRegistry{}, fmt.Errorf("creating feature meter resolver: %w", err)
	}

	splitLineGroupAdapter, err := splitlinegroupadapter.New(splitlinegroupadapter.Config{
		Client: db,
		Logger: logger.With("subsystem", "billing.legacy.splitlinegroup"),
	})
	if err != nil {
		return BillingRegistry{}, fmt.Errorf("creating split line group adapter: %w", err)
	}

	splitLineGroupService, err := splitlinegroupservice.New(splitlinegroupservice.Config{
		Adapter: splitLineGroupAdapter,
		Logger:  logger.With("subsystem", "billing.legacy.splitlinegroup"),
	})
	if err != nil {
		return BillingRegistry{}, fmt.Errorf("creating split line group service: %w", err)
	}

	legacyBillingLineEngine, err := NewLegacyBillingLineEngine(
		splitLineGroupService,
		billingRatingService,
		featureMeterResolver,
		streamingConnector,
		billingConfig,
	)
	if err != nil {
		return BillingRegistry{}, err
	}

	billingService, err := newBillingService(
		logger,
		appService,
		billingAdapter,
		legacyBillingLineEngine,
		sequenceService,
		customerService,
		featureMeterResolver,
		eventPublisher,
		billingConfig,
		subscriptionServices,
		db,
		fsConfig,
		tracer,
		taxCodeService,
		taxCodeResolver,
	)
	if err != nil {
		return BillingRegistry{}, err
	}

	var chargesRegistry *ChargesRegistry

	if creditsConfig.Enabled {
		chargesRegistry, err = newChargesRegistry(
			metricMeter,
			db,
			logger,
			locker,
			billingService,
			billingRatingService,
			featureMeterResolver,
			streamingConnector,
			ledgerService,
			balanceQuerier,
			accountResolver,
			accountService,
			breakageService,
			taxCodeService,
			taxCodeResolver,
			currencyResolver,
			currenciesService,
			customerService,
			subscriptionServices.Service,
			itemReferenceValidator,
			fsConfig.NamespaceLockdown,
			creditsConfig,
			featureGate,
			rteSourcePublisherWithMetrics,
		)
		if err != nil {
			return BillingRegistry{}, err
		}
	}

	billingRegistry := BillingRegistry{
		Billing:                 billingService,
		SplitLineGroups:         splitLineGroupService,
		LegacyBillingLineEngine: legacyBillingLineEngine,
		Sequence:                sequenceService,
		Charges:                 chargesRegistry,
	}

	// Hook registration
	appUninstallValidator, err := billingappuninstall.NewValidator(billingRegistry.Billing)
	if err != nil {
		return BillingRegistry{}, err
	}

	if err := appService.RegisterHook(billingappuninstall.HookName, appUninstallValidator); err != nil {
		return BillingRegistry{}, fmt.Errorf("registering billing app uninstall validator: %w", err)
	}

	// Customer validate (and sync subscription on delete)
	// To prevent circular dependencies, we create the validator here
	subscriptionSyncAdapter, err := NewBillingSubscriptionSyncAdapter(db)
	if err != nil {
		return BillingRegistry{}, err
	}

	subscriptionSyncService, err := NewBillingSubscriptionSyncService(logger, subscriptionServices, billingRegistry, subscriptionSyncAdapter, tracer, creditsConfig, fsConfig, featureGate)
	if err != nil {
		return BillingRegistry{}, err
	}

	validator, err := billingcustomer.NewValidator(billingRegistry.Billing, subscriptionSyncService, subscriptionServices.Service)
	if err != nil {
		return BillingRegistry{}, err
	}

	customerService.RegisterRequestValidator(validator)

	// Subscription hooks

	syncHook, err := subscriptionsynchooks.New(subscriptionsynchooks.Config{
		Adapter: subscriptionSyncAdapter,
		Logger:  logger,
	})
	if err != nil {
		return BillingRegistry{}, err
	}

	if err := subscriptionServices.Service.RegisterHook(syncHook); err != nil {
		return BillingRegistry{}, fmt.Errorf("registering subscription sync hook: %w", err)
	}

	subscriptionValidator, err := billingsubscription.NewValidator(billingRegistry.Billing)
	if err != nil {
		return BillingRegistry{}, err
	}

	if err = subscriptionServices.Service.RegisterHook(subscriptionValidator); err != nil {
		return BillingRegistry{}, err
	}

	return billingRegistry, nil
}

func NewBillingCustomerOverrideService(billingRegistry BillingRegistry) billing.CustomerBillingProfileService {
	return billingRegistry.Billing
}

func NewBillingRatingService(unitConfig config.UnitConfigConfiguration) rating.Service {
	return billingratingservice.New(billingratingservice.Config{
		UnitConfigEnabled: unitConfig.Enabled,
	})
}

func NewBillingAutoAdvancer(logger *slog.Logger, billingRegistry BillingRegistry) (*billingworkerautoadvance.AutoAdvancer, error) {
	return billingworkerautoadvance.NewAdvancer(billingworkerautoadvance.Config{
		BillingService: billingRegistry.Billing,
		Logger:         logger,
	})
}

func NewChargesAutoAdvancer(logger *slog.Logger, billingRegistry BillingRegistry) (*chargesworkeradvance.AutoAdvancer, error) {
	chargesService := billingRegistry.ChargesServiceOrNil()
	if chargesService == nil {
		return nil, nil
	}

	return chargesworkeradvance.NewAdvancer(chargesworkeradvance.Config{
		ChargesService: chargesService,
		Logger:         logger,
	})
}

func NewBillingCollector(logger *slog.Logger, billingRegistry BillingRegistry, fs config.BillingFeatureSwitchesConfiguration) (*billingworkercollect.InvoiceCollector, error) {
	return billingworkercollect.NewInvoiceCollector(billingworkercollect.Config{
		GatheringInvoiceService: billingRegistry.Billing,
		BillingService:          billingRegistry.Billing,
		Logger:                  logger,
		LockedNamespaces:        fs.NamespaceLockdown,
		MaxLinesPerInvoice:      fs.MaxLinesPerCollectedInvoice,
	})
}

func NewBillingSubscriptionReconciler(logger *slog.Logger, subscriptionSync *subscriptionsyncservice.Service) (*reconciler.Reconciler, error) {
	return reconciler.NewReconciler(reconciler.ReconcilerConfig{
		SubscriptionSync: subscriptionSync,
		Logger:           logger,
	})
}

func NewBillingSubscriptionSyncAdapter(db *entdb.Client) (subscriptionsync.Adapter, error) {
	return subscriptionsyncadapter.New(subscriptionsyncadapter.Config{
		Client: db,
	})
}

func NewBillingSubscriptionSyncService(logger *slog.Logger, subsServices SubscriptionServiceWithWorkflow, billingRegistry BillingRegistry, subscriptionSyncAdapter subscriptionsync.Adapter, tracer trace.Tracer, creditsConfig config.CreditsConfiguration, billingFsConfig config.BillingFeatureSwitchesConfiguration, featureGate *featuregate.FeatureGateChecker) (*subscriptionsyncservice.Service, error) {
	return subscriptionsyncservice.New(subscriptionsyncservice.Config{
		SubscriptionService:     subsServices.Service,
		BillingService:          billingRegistry.Billing,
		SplitLineGroupService:   billingRegistry.SplitLineGroups,
		LegacyBillingLineEngine: billingRegistry.LegacyBillingLineEngine,
		ChargesService:          billingRegistry.ChargesServiceOrNil(),
		SubscriptionSyncAdapter: subscriptionSyncAdapter,
		FeatureFlags: subscriptionsyncservice.FeatureFlags{
			EnableCreditThenInvoice:     creditsConfig.EnableCreditThenInvoice,
			MaxLinesPerCollectedInvoice: billingFsConfig.MaxLinesPerCollectedInvoice,
		},
		ForceAsyncInvoicePendingLines: billingFsConfig.SubscriptionSyncForceAsyncAdvance,
		Logger:                        logger,
		Tracer:                        tracer,
		FeatureGate:                   featureGate,
	})
}
