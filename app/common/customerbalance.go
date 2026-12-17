package common

import (
	"github.com/google/wire"

	"github.com/openmeterio/openmeter/app/config"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	ledgerbreakage "github.com/openmeterio/openmeter/openmeter/ledger/breakage"
	"github.com/openmeterio/openmeter/openmeter/ledger/creditvoid"
	"github.com/openmeterio/openmeter/openmeter/ledger/customerbalance"
	"github.com/openmeterio/openmeter/openmeter/ledger/fbo"
	"github.com/openmeterio/openmeter/openmeter/rte/shadow"
)

var CustomerBalance = wire.NewSet(
	NewLedgerFBOService,
	NewCustomerBalanceService,
	NewCustomerBalanceFacadeWithRTEReplay,
)

func NewCustomerBalanceService(
	creditsConfig config.CreditsConfiguration,
	historicalLedger ledger.Ledger,
	balanceQuerier ledger.BalanceQuerier,
	accountResolver ledger.AccountResolver,
	fboService fbo.Service,
	billingRegistry BillingRegistry,
	currencyService currencies.Service,
	breakageService ledgerbreakage.Service,
	creditVoidService creditvoid.Service,
) (customerbalance.Service, error) {
	if !creditsConfig.Enabled {
		return customerbalance.NewNoopService(), nil
	}

	return customerbalance.New(customerbalance.Config{
		AccountResolver: accountResolver,
		FBO:             fboService,
		ChargesService:  billingRegistry.Charges.Service,
		CreditPurchases: billingRegistry.Charges.CreditPurchaseService,
		BalanceSnapshot: billingRegistry.Charges.BalanceSnapshot,
		UsageRater:      billingRegistry.Charges.UsageRater,
		FeatureMeters:   billingRegistry.Charges.FeatureMeters,
		Customers:       billingRegistry.Charges.Customers,
		Currencies:      currencyService,
		Ledger:          historicalLedger,
		BalanceQuerier:  balanceQuerier,
		Breakage:        breakageService,
		CreditVoid:      creditVoidService,
	})
}

func NewCustomerBalanceFacade(service customerbalance.Service) (*customerbalance.Facade, error) {
	return customerbalance.NewFacade(service)
}

// NewCustomerBalanceFacadeWithRTEReplay records sampled credit reads for the RTE worker to replay.
func NewCustomerBalanceFacadeWithRTEReplay(service customerbalance.Service, credits config.CreditsConfiguration, recorder *shadow.Recorder) (*customerbalance.Facade, error) {
	if credits.Enabled && recorder != nil {
		service = shadow.ObserveCreditReads(service, recorder)
	}

	return customerbalance.NewFacade(service)
}
