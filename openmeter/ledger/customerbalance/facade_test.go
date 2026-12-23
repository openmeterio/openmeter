package customerbalance

import (
	"context"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagerating "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	currenciestestutils "github.com/openmeterio/openmeter/openmeter/currencies/testutils"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/transactions"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
)

func TestFacadeGetBalancesWithExplicitCurrencies(t *testing.T) {
	env := newTestEnv(t)

	env.bookFBOBalanceInCurrency(t, alpacadecimal.NewFromInt(100), "USD")
	env.fundOpenReceivableInCurrency(t, alpacadecimal.NewFromInt(100), "USD")
	env.bookFBOBalanceInCurrency(t, alpacadecimal.NewFromInt(200), "EUR")
	env.fundOpenReceivableInCurrency(t, alpacadecimal.NewFromInt(200), "EUR")
	env.createFlatFeeChargeInCurrency(t, alpacadecimal.NewFromInt(30), productcatalog.CreditOnlySettlementMode, env.sp(), "USD")
	env.createFlatFeeChargeInCurrency(t, alpacadecimal.NewFromInt(70), productcatalog.CreditOnlySettlementMode, env.sp(), "EUR")

	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	balances, err := facade.GetBalances(t.Context(), GetBalancesInput{
		CustomerID: env.CustomerID,
		Currencies: CurrencyFilter{
			Codes: []currencyx.Code{"USD", "EUR"},
		},
	})
	require.NoError(t, err)
	require.Len(t, balances, 2)

	require.Equal(t, currencyx.Code("USD"), balances[0].Currency)
	require.True(t, balances[0].Balance.Booked().Equal(alpacadecimal.NewFromInt(100)))
	require.True(t, balances[0].Balance.Live().Equal(alpacadecimal.NewFromInt(70)))

	require.Equal(t, currencyx.Code("EUR"), balances[1].Currency)
	require.True(t, balances[1].Balance.Booked().Equal(alpacadecimal.NewFromInt(200)))
	require.True(t, balances[1].Balance.Live().Equal(alpacadecimal.NewFromInt(130)))
}

func TestFacadeGetBalancesHistoricalLiveBalanceIsZero(t *testing.T) {
	env := newTestEnv(t)

	env.bookFBOBalance(t, alpacadecimal.NewFromInt(100))
	env.fundOpenReceivable(t, alpacadecimal.NewFromInt(100))
	env.createFlatFeeCharge(t, alpacadecimal.NewFromInt(30), productcatalog.CreditOnlySettlementMode, env.sp())

	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	// given:
	// - the current balance includes an open charge impact
	currentBalances, err := facade.GetBalances(t.Context(), GetBalancesInput{
		CustomerID: env.CustomerID,
		Currencies: CurrencyFilter{Codes: []currencyx.Code{env.Currency}},
	})
	require.NoError(t, err)
	require.Len(t, currentBalances, 1)
	require.Equal(t, float64(70), currentBalances[0].Balance.Live().InexactFloat64())

	// when:
	// - the same balance is queried with an explicit historical cutoff
	asOf := clock.Now()
	historicalBalances, err := facade.GetBalances(t.Context(), GetBalancesInput{
		CustomerID: env.CustomerID,
		Currencies: CurrencyFilter{Codes: []currencyx.Code{env.Currency}},
		AsOf:       &asOf,
	})
	require.NoError(t, err)
	require.Len(t, historicalBalances, 1)

	// then:
	// - booked is calculated at the cutoff, but live is not calculated
	require.Equal(t, float64(100), historicalBalances[0].Balance.Booked().InexactFloat64())
	require.Equal(t, float64(0), historicalBalances[0].Balance.Live().InexactFloat64())
}

func TestFacadeGetBalancesWithDiscoveredCurrencies(t *testing.T) {
	env := newTestEnv(t)

	env.bookFBOBalanceInCurrency(t, alpacadecimal.NewFromInt(100), "USD")
	env.fundOpenReceivableInCurrency(t, alpacadecimal.NewFromInt(100), "USD")
	env.bookFBOBalanceInCurrency(t, alpacadecimal.NewFromInt(200), "EUR")
	env.fundOpenReceivableInCurrency(t, alpacadecimal.NewFromInt(200), "EUR")
	env.createFlatFeeChargeInCurrency(t, alpacadecimal.NewFromInt(30), productcatalog.CreditOnlySettlementMode, env.sp(), "USD")
	env.createFlatFeeChargeInCurrency(t, alpacadecimal.NewFromInt(70), productcatalog.CreditOnlySettlementMode, env.sp(), "EUR")
	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	balances, err := facade.GetBalances(t.Context(), GetBalancesInput{
		CustomerID: env.CustomerID,
	})
	require.NoError(t, err)
	require.Len(t, balances, 2)

	var usdCount, eurCount int
	for _, balance := range balances {
		switch balance.Currency {
		case "USD":
			usdCount++
			require.True(t, balance.Balance.Booked().Equal(alpacadecimal.NewFromInt(100)))
			require.True(t, balance.Balance.Live().Equal(alpacadecimal.NewFromInt(70)))
		case "EUR":
			eurCount++
			require.True(t, balance.Balance.Booked().Equal(alpacadecimal.NewFromInt(200)))
			require.True(t, balance.Balance.Live().Equal(alpacadecimal.NewFromInt(130)))
		}
	}

	require.Equal(t, 1, usdCount)
	require.Equal(t, 1, eurCount)
}

func TestFacadeGetBalancesDoesNotDiscoverCreditThenInvoiceOverageAsBalance(t *testing.T) {
	env := newTestEnv(t)
	env.createFlatFeeCharge(t, alpacadecimal.NewFromInt(30), productcatalog.CreditThenInvoiceSettlementMode, env.sp())

	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	// given:
	// - credit_then_invoice usage has no prepaid credit or pending grant
	// when:
	// - balances are listed without a currency filter
	balances, err := facade.GetBalances(t.Context(), GetBalancesInput{
		CustomerID: env.CustomerID,
	})
	require.NoError(t, err)

	// then:
	// - invoice overage is not exposed as a credit balance
	require.Empty(t, balances)
}

func TestFacadeGetBalancesDiscoversPendingGrantCurrencies(t *testing.T) {
	env := newTestEnv(t)
	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	env.createPendingInvoiceCreditGrant(t, alpacadecimal.NewFromInt(40), currencyx.Code("EUR"))

	balances, err := facade.GetBalances(t.Context(), GetBalancesInput{
		CustomerID: env.CustomerID,
	})
	require.NoError(t, err)
	require.Len(t, balances, 1)

	require.Equal(t, currencyx.Code("EUR"), balances[0].Currency)
	require.True(t, balances[0].Balance.Booked().Equal(alpacadecimal.Zero))
	require.True(t, balances[0].Balance.Live().Equal(alpacadecimal.Zero))
	require.True(t, balances[0].Balance.Pending().Equal(alpacadecimal.NewFromInt(40)))
}

func TestFacadeGetBalancesWithInvalidExplicitCurrency(t *testing.T) {
	env := newTestEnv(t)

	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	_, err = facade.GetBalances(t.Context(), GetBalancesInput{
		CustomerID: env.CustomerID,
		Currencies: CurrencyFilter{
			Codes: []currencyx.Code{"X"},
		},
	})
	require.Error(t, err)
	require.ErrorContains(t, err, "X")
	require.ErrorContains(t, err, "not supported by ledger")
}

func TestFacadeGetBalancesWithCatalogCustomCurrencyWithoutCustomerState(t *testing.T) {
	env := newTestEnv(t)
	customCurrency, err := env.Currencies.CreateCurrency(t.Context(), currenciestestutils.NewCreateCurrencyInput(
		env.Namespace,
		"CUSTOM",
		"Custom credits",
		"C",
	))
	require.NoError(t, err)

	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	// given:
	// - CUSTOM exists in the namespace catalog but the customer has no state in it
	// when:
	// - the balance is explicitly requested by code
	balances, err := facade.GetBalances(t.Context(), GetBalancesInput{
		CustomerID: env.CustomerID,
		Currencies: CurrencyFilter{Codes: []currencyx.Code{"CUSTOM"}},
	})
	require.NoError(t, err)
	require.Len(t, balances, 1)

	// then:
	// - the zero row carries the catalog's immutable custom-currency identity
	require.Equal(t, currencyx.Code("CUSTOM"), balances[0].Currency)
	require.NotNil(t, balances[0].CustomCurrencyID)
	require.Equal(t, customCurrency.ID, *balances[0].CustomCurrencyID)
	require.Equal(t, float64(0), balances[0].Balance.Booked().InexactFloat64())
	require.Equal(t, float64(0), balances[0].Balance.Live().InexactFloat64())
	require.Equal(t, float64(0), balances[0].Balance.Pending().InexactFloat64())
}

func TestFacadeGetBalancesRejectsUnknownCustomCurrency(t *testing.T) {
	env := newTestEnv(t)
	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	// given:
	// - MISSING is syntactically valid but has neither a catalog definition nor
	//   historical customer state
	// when:
	// - the balance is explicitly requested by code
	_, err = facade.GetBalances(t.Context(), GetBalancesInput{
		CustomerID: env.CustomerID,
		Currencies: CurrencyFilter{Codes: []currencyx.Code{"MISSING"}},
	})

	// then:
	// - the filter is rejected instead of fabricating an identity-less zero row
	require.Error(t, err)
	require.True(t, models.IsGenericValidationError(err))
	require.ErrorContains(t, err, `custom currency "MISSING" is not defined`)
}

func TestFacadeGetBalancesExplicitCurrencyRatesOnlyMatchingUsageOnce(t *testing.T) {
	env := newTestEnv(t)
	env.addUsage(30, clock.Now().Add(-30*time.Minute))
	env.createUsageBasedChargeInCurrency(t, alpacadecimal.NewFromInt(1), productcatalog.CreditOnlySettlementMode, env.sp(), "EUR")
	env.createUsageBasedChargeInCurrency(t, alpacadecimal.NewFromInt(2), productcatalog.CreditOnlySettlementMode, env.sp(), "GBP")

	spy := &countingUsageBasedTotalsService{delegate: env.Service.UsageRater}
	env.Service.UsageRater = spy
	t.Cleanup(func() {
		env.Service.UsageRater = spy.delegate
	})

	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	// given:
	// - one matching and one unrelated live usage-based charge
	// when:
	// - EUR is explicitly requested
	balances, err := facade.GetBalances(t.Context(), GetBalancesInput{
		CustomerID: env.CustomerID,
		Currencies: CurrencyFilter{Codes: []currencyx.Code{"EUR"}},
	})
	require.NoError(t, err)
	require.Len(t, balances, 1)

	// then:
	// - discovery does not rate either charge, and balance calculation rates the
	//   matching charge exactly once
	require.Equal(t, 1, spy.calls)
	require.Equal(t, currencyx.Code("EUR"), balances[0].Currency)
	require.Equal(t, float64(-30), balances[0].Balance.Live().InexactFloat64())
}

func TestFacadeGetBalancesSharesChargeReadsAcrossCurrencies(t *testing.T) {
	env := newTestEnv(t)
	period := env.sp()
	eur := env.createUsageBasedChargeInCurrency(t, alpacadecimal.NewFromInt(1), productcatalog.CreditOnlySettlementMode, period, "EUR")
	env.createUsageBasedChargeInCurrency(t, alpacadecimal.NewFromInt(2), productcatalog.CreditOnlySettlementMode, period, "GBP")
	rater := &countingUsageBasedTotalsService{delegate: env.Service.UsageRater}
	store := &countingChargeLists{chargesService: env.Service.ChargesService, creditPurchaseLister: env.Service.CreditPurchases}
	env.Service.CreditPurchases = store
	env.Service.UsageRater = rater
	env.Service.ChargesService = store
	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	// Each read discovers both currencies from charges. New usage between reads
	// must be included even though the same facade serves both requests.
	request := GetBalancesInput{CustomerID: env.CustomerID}
	for n := 1; n <= 2; n++ {
		env.addUsage(30, period.From.Add(15*time.Minute))
		balances, err := facade.GetBalances(t.Context(), request)
		require.NoError(t, err)

		live := make(map[currencyx.Code]float64)
		for _, balance := range balances {
			live[balance.Currency] = balance.Balance.Live().InexactFloat64()
		}

		require.Equal(t, map[currencyx.Code]float64{"EUR": -30 * float64(n), "GBP": -60 * float64(n)}, live)

		// Compare the projected exposure to billing's charge-by-ID calculation.
		billed, err := env.usageBasedService.GetCurrentTotals(t.Context(), usagebased.GetCurrentTotalsInput{ChargeID: eur.GetChargeID()})
		require.NoError(t, err)
		require.Equal(t, -billed.DueTotals.Total.InexactFloat64(), live["EUR"])

		require.Equal(t, n, rater.calls)
		require.Equal(t, n, rater.reused)
		require.False(t, rater.heldTransaction, "usage queries must run after releasing the ledger snapshot")
		require.Equal(t, n, store.liveCalls)
		require.Equal(t, n, store.grantCalls)
	}
}

func TestBalanceMeasuresDifferentServicePeriodsSeparately(t *testing.T) {
	// Given two prices for the same feature but different start times.
	env := newTestEnv(t)
	period := env.sp()
	shorter := period
	shorter.From = period.From.Add(30 * time.Minute)
	env.createUsageBasedCharge(t, alpacadecimal.NewFromInt(1), productcatalog.CreditOnlySettlementMode, period)
	env.createUsageBasedCharge(t, alpacadecimal.NewFromInt(2), productcatalog.CreditOnlySettlementMode, shorter)
	env.addUsage(10, period.From.Add(15*time.Minute))
	env.addUsage(5, shorter.From.Add(15*time.Minute))

	rater := &countingUsageBasedTotalsService{delegate: env.Service.UsageRater}
	env.Service.UsageRater = rater

	// Both quantities use the same cutoff, but only the later events are in both periods.
	balance, err := env.Service.GetBalance(t.Context(), GetBalanceServiceInput{
		CustomerID: env.CustomerID,
		Currency:   currencies.NewCurrencyReference(env.Currency),
	})
	require.NoError(t, err)
	require.Equal(t, -25.0, balance.Live().InexactFloat64())
	require.Len(t, rater.cutoffs, 2)
	require.Equal(t, rater.cutoffs[0], rater.cutoffs[1])
}

type countingChargeLists struct {
	chargesService
	creditPurchaseLister
	liveCalls  int
	grantCalls int
}

func (s *countingChargeLists) List(ctx context.Context, input creditpurchase.ListChargesInput) (pagination.Result[creditpurchase.Charge], error) {
	s.grantCalls++

	return s.creditPurchaseLister.List(ctx, input)
}

func (s *countingChargeLists) ListCharges(ctx context.Context, input charges.ListChargesInput) (pagination.Result[charges.Charge], error) {
	s.liveCalls++

	return s.chargesService.ListCharges(ctx, input)
}

func TestFacadeGetBalancesNoopPreservesExplicitFiatZeroRows(t *testing.T) {
	facade, err := NewFacade(NewNoopService())
	require.NoError(t, err)

	balances, err := facade.GetBalances(t.Context(), GetBalancesInput{
		CustomerID: customer.CustomerID{Namespace: "ns", ID: "customer-id"},
		Currencies: CurrencyFilter{Codes: []currencyx.Code{"USD", "USD", "CUSTOM"}},
	})
	require.NoError(t, err)
	require.Len(t, balances, 1)
	require.Equal(t, currencyx.Code("USD"), balances[0].Currency)
	require.Nil(t, balances[0].CustomCurrencyID)
	require.Equal(t, float64(0), balances[0].Balance.Booked().InexactFloat64())
}

type countingUsageBasedTotalsService struct {
	delegate        usageRater
	reused          int
	cutoffs         []time.Time
	heldTransaction bool
	calls           int
}

func (s *countingUsageBasedTotalsService) GetTotalsForQuantity(input usagerating.GetTotalsForQuantityInput) (usagerating.GetTotalsForUsageResult, error) {
	s.reused++
	return s.delegate.GetTotalsForQuantity(input)
}

func (s *countingUsageBasedTotalsService) GetTotalsForUsage(ctx context.Context, input usagerating.GetTotalsForUsageInput) (usagerating.GetTotalsForUsageResult, error) {
	s.calls++
	s.cutoffs = append(s.cutoffs, input.StoredAtLT)
	if _, err := transaction.GetDriverFromContext(ctx); err == nil {
		s.heldTransaction = true
	}

	return s.delegate.GetTotalsForUsage(ctx, input)
}

type countingAccountResolver struct {
	ledger.AccountResolver
	calls int
}

func (r *countingAccountResolver) GetCustomerAccounts(ctx context.Context, id customer.CustomerID) (ledger.CustomerAccounts, error) {
	r.calls++
	return r.AccountResolver.GetCustomerAccounts(ctx, id)
}

func TestFacadeGetBalancesKeepsCustomCurrencyIdentitiesSeparate(t *testing.T) {
	env := newTestEnv(t)
	alpha := currenciestestutils.NewCustomCurrency(t, "CUSTOM", 2)
	beta := currenciestestutils.NewCustomCurrency(t, "CUSTOM", 2)
	current, err := env.Currencies.CreateCurrency(t.Context(), currenciestestutils.NewCreateCurrencyInput(
		env.Namespace,
		"CUSTOM",
		"Current custom credits",
		"C",
	))
	require.NoError(t, err)

	// given:
	// - two historical managed currencies reuse one display code
	// - the catalog contains a third, current identity with no customer state
	// - each has its own booked customer balance
	env.bookFBOBalanceInCurrencyReferenceWithFeatures(t, alpacadecimal.NewFromInt(40), alpha.Reference(), nil)
	env.fundOpenReceivableInCurrencyReferenceWithFeatures(t, alpacadecimal.NewFromInt(40), alpha.Reference(), nil)
	env.bookFBOBalanceInCurrencyReferenceWithFeatures(t, alpacadecimal.NewFromInt(60), beta.Reference(), nil)
	env.fundOpenReceivableInCurrencyReferenceWithFeatures(t, alpacadecimal.NewFromInt(60), beta.Reference(), nil)

	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	resolver := &countingAccountResolver{AccountResolver: env.Service.AccountResolver}
	env.Service.AccountResolver = resolver

	// when:
	// - balances are filtered by their shared code
	balances, err := facade.GetBalances(t.Context(), GetBalancesInput{
		CustomerID: env.CustomerID,
		Currencies: CurrencyFilter{
			Codes: []currencyx.Code{"CUSTOM"},
		},
	})
	require.NoError(t, err)
	require.Len(t, balances, 3)
	require.Equal(t, 1, resolver.calls)

	// then:
	// - each immutable custom-currency ID has an independent balance row
	bookedByID := make(map[string]float64, len(balances))
	for _, balance := range balances {
		reference := balance.CurrencyReference()
		require.Equal(t, currencyx.Code("CUSTOM"), balance.Currency)
		require.NotNil(t, reference.CustomCurrencyID)
		bookedByID[*reference.CustomCurrencyID] = balance.Balance.Booked().InexactFloat64()
	}

	require.Equal(t, map[string]float64{
		alpha.ID:   40,
		beta.ID:    60,
		current.ID: 0,
	}, bookedByID)
}

func TestFacadeGetBalancesHistoricalDiscoveryUsesBookedAt(t *testing.T) {
	env := newTestEnv(t)
	alpha := currenciestestutils.NewCustomCurrency(t, "CUSTOM", 2)
	beta := currenciestestutils.NewCustomCurrency(t, "CUSTOM", 2)
	firstBookedAt := time.Date(2026, 4, 10, 9, 0, 0, 0, time.UTC)
	secondBookedAt := firstBookedAt.Add(time.Hour)

	clock.FreezeTime(firstBookedAt)
	defer clock.UnFreeze()
	env.bookFBOBalanceInCurrencyReferenceWithFeatures(t, alpacadecimal.NewFromInt(40), alpha.Reference(), nil)
	env.fundOpenReceivableInCurrencyReferenceWithFeatures(t, alpacadecimal.NewFromInt(40), alpha.Reference(), nil)

	clock.FreezeTime(secondBookedAt)
	env.bookFBOBalanceInCurrencyReferenceWithFeatures(t, alpacadecimal.NewFromInt(60), beta.Reference(), nil)
	env.fundOpenReceivableInCurrencyReferenceWithFeatures(t, alpacadecimal.NewFromInt(60), beta.Reference(), nil)

	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	// given:
	// - two managed currencies reuse one code, but the second identity is first
	//   booked after the requested historical cutoff
	// when:
	// - balances are listed without an explicit currency filter as of the first booking
	balances, err := facade.GetBalances(t.Context(), GetBalancesInput{
		CustomerID: env.CustomerID,
		AsOf:       &firstBookedAt,
	})
	require.NoError(t, err)
	require.Len(t, balances, 1)

	// then:
	// - only the identity with ledger activity at the cutoff is discoverable
	require.NotNil(t, balances[0].CustomCurrencyID)
	require.Equal(t, alpha.ID, *balances[0].CustomCurrencyID)
	require.Equal(t, float64(40), balances[0].Balance.Booked().InexactFloat64())
}

func TestFacadeGetBalanceAfterTransactionCursor(t *testing.T) {
	env := newTestEnv(t)
	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	firstBookedAt := time.Date(2026, 4, 10, 9, 0, 0, 0, time.UTC)
	secondBookedAt := firstBookedAt.Add(time.Minute)

	clock.SetTime(firstBookedAt)
	defer clock.ResetTime()
	env.bookFBOBalance(t, alpacadecimal.NewFromInt(100))
	env.fundOpenReceivable(t, alpacadecimal.NewFromInt(100))

	pagedBeforeSecondIssue, err := env.Deps.HistoricalLedger.ListTransactions(t.Context(), ledger.ListTransactionsInput{
		Namespace: env.Namespace,
		Limit:     10,
		EntryFilter: ledger.TransactionEntryFilter{
			AccountIDs: []string{env.CustomerAccounts.ReceivableAccount.ID().ID},
			Currency:   &env.Currency,
		},
		ReturnOnlyMatchingEntries: true,
	})
	require.NoError(t, err)
	require.Len(t, pagedBeforeSecondIssue.Items, 3)

	cursorAfterFunding := pagedBeforeSecondIssue.Items[0].Cursor()

	clock.SetTime(secondBookedAt)
	env.bookFBOBalance(t, alpacadecimal.NewFromInt(20))
	env.fundOpenReceivable(t, alpacadecimal.NewFromInt(20))

	balanceAfterOlderTx, err := facade.GetBalance(t.Context(), GetBalanceInput{
		CustomerID: env.CustomerID,
		Currency:   env.Currency,
		After:      &cursorAfterFunding,
	})
	require.NoError(t, err)
	require.True(t, balanceAfterOlderTx.Equal(alpacadecimal.NewFromInt(100)), "balance after older tx: %s", balanceAfterOlderTx)

	currentBalance, err := facade.GetBalance(t.Context(), GetBalanceInput{
		CustomerID: env.CustomerID,
		Currency:   env.Currency,
	})
	require.NoError(t, err)
	require.True(t, currentBalance.Equal(alpacadecimal.NewFromInt(120)))
}

func TestFacadeGetBalanceAsOfIncludesBreakageExpiry(t *testing.T) {
	env := newTestEnv(t)
	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	issuedAt := time.Date(2026, 4, 10, 9, 0, 0, 0, time.UTC)
	expiresAt := issuedAt.Add(time.Hour)
	beforeExpiry := expiresAt.Add(-time.Nanosecond)

	clock.FreezeTime(issuedAt)
	defer clock.UnFreeze()
	defer clock.ResetTime()

	amount := alpacadecimal.NewFromInt(100)
	env.bookFBOBalance(t, amount)
	env.fundOpenReceivable(t, amount)

	fbo := env.FBOSubAccount(t, ledger.DefaultCustomerFBOPriority)
	breakage := env.BreakageSubAccountWithCostBasis(t, nil)

	inputs, err := transactions.ResolveTransactions(
		t.Context(),
		transactions.ResolverDependencies{
			AccountService: env.Deps.ResolversService,
			AccountCatalog: env.Deps.AccountService,
			BalanceQuerier: env.Deps.HistoricalLedger,
		},
		transactions.ResolutionScope{
			CustomerID: env.CustomerID,
			Namespace:  env.Namespace,
		},
		transactions.PlanCustomerFBOBreakageTemplate{
			At:              expiresAt,
			Amount:          amount,
			FBOAddress:      fbo.Address(),
			BreakageAddress: breakage.Address(),
		},
	)
	require.NoError(t, err)

	_, err = env.Deps.HistoricalLedger.CommitGroup(t.Context(), transactions.GroupInputs(env.Namespace, nil, inputs...))
	require.NoError(t, err)

	balanceBeforeExpiry, err := facade.GetBalance(t.Context(), GetBalanceInput{
		CustomerID: env.CustomerID,
		Currency:   env.Currency,
		AsOf:       &beforeExpiry,
	})
	require.NoError(t, err)
	require.True(t, balanceBeforeExpiry.Equal(amount), "balance before expiry: %s", balanceBeforeExpiry)

	balanceAtExpiry, err := facade.GetBalance(t.Context(), GetBalanceInput{
		CustomerID: env.CustomerID,
		Currency:   env.Currency,
		AsOf:       &expiresAt,
	})
	require.NoError(t, err)
	require.True(t, balanceAtExpiry.Equal(alpacadecimal.Zero), "balance at expiry: %s", balanceAtExpiry)

	clock.FreezeTime(beforeExpiry)
	currentBeforeExpiry, err := facade.GetBalance(t.Context(), GetBalanceInput{
		CustomerID: env.CustomerID,
		Currency:   env.Currency,
	})
	require.NoError(t, err)
	require.True(t, currentBeforeExpiry.Equal(amount), "current balance before expiry: %s", currentBeforeExpiry)

	clock.FreezeTime(expiresAt)
	currentAtExpiry, err := facade.GetBalance(t.Context(), GetBalanceInput{
		CustomerID: env.CustomerID,
		Currency:   env.Currency,
	})
	require.NoError(t, err)
	require.True(t, currentAtExpiry.Equal(alpacadecimal.Zero), "current balance at expiry: %s", currentAtExpiry)
}

func TestFacadeGetBalanceAsOf(t *testing.T) {
	env := newTestEnv(t)
	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	firstBookedAt := time.Date(2026, 4, 10, 9, 0, 0, 0, time.UTC)
	secondBookedAt := firstBookedAt.Add(time.Minute)

	clock.FreezeTime(firstBookedAt)
	defer clock.UnFreeze()
	defer clock.ResetTime()
	env.bookFBOBalance(t, alpacadecimal.NewFromInt(100))
	env.fundOpenReceivable(t, alpacadecimal.NewFromInt(100))

	clock.FreezeTime(secondBookedAt)
	env.bookFBOBalance(t, alpacadecimal.NewFromInt(20))
	env.fundOpenReceivable(t, alpacadecimal.NewFromInt(20))

	balanceAtFirstBooking, err := facade.GetBalance(t.Context(), GetBalanceInput{
		CustomerID: env.CustomerID,
		Currency:   env.Currency,
		AsOf:       &firstBookedAt,
	})
	require.NoError(t, err)
	require.True(t, balanceAtFirstBooking.Equal(alpacadecimal.NewFromInt(100)), "balance as of first booking: %s", balanceAtFirstBooking)

	currentBalance, err := facade.GetBalance(t.Context(), GetBalanceInput{
		CustomerID: env.CustomerID,
		Currency:   env.Currency,
	})
	require.NoError(t, err)
	require.True(t, currentBalance.Equal(alpacadecimal.NewFromInt(120)))
}
