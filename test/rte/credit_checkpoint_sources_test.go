package rte_test

import (
	"context"
	"errors"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/customerbalance"
	historicaladapter "github.com/openmeterio/openmeter/openmeter/ledger/historical/adapter"
	"github.com/openmeterio/openmeter/openmeter/ledger/transactions"
	"github.com/openmeterio/openmeter/openmeter/rte"
	"github.com/openmeterio/openmeter/openmeter/rte/creditbalance"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	creditstest "github.com/openmeterio/openmeter/test/credits"
)

func (s *RTEIntegrationSuite) TestIncrementalCreditFutureFundingAndSourceDrawdowns() {
	t := s.T()
	ctx := t.Context()
	at := time.Date(2026, time.January, 8, 12, 0, 0, 0, time.UTC)
	customer := s.CreateLedgerBackedCustomer(s.GetUniqueNamespace("rte-credit-sources"), "funded")
	key := creditbalance.Key{CustomerID: customer.GetID(), Currency: currencies.NewCurrencyReference(creditstest.USD)}
	target, err := rte.NewCalculationTarget(key)
	require.NoError(t, err)

	replica := s.newCreditTestReplica(eventbus.NewMock(t), noop.NewMeterProvider().Meter("test"), true)
	refresh := rte.EnsureFreshInput{Target: target, PullTTL: 24 * time.Hour, MaxAge: time.Second}

	// Given two funding sources on the same subaccount, only the first is funded now.
	s.postFundedCredits(ctx, key, at, 100)
	accounts, err := s.LedgerResolver.GetCustomerAccounts(ctx, key.CustomerID)
	require.NoError(t, err)
	fbo, err := accounts.FBOAccount.GetSubAccountForRoute(ctx, ledger.CustomerFBORouteParams{
		Currency: key.Currency, CreditPriority: ledger.DefaultCustomerFBOPriority,
	})
	require.NoError(t, err)

	book := func(templates ...transactions.TransactionTemplate) {
		t.Helper()
		inputs, err := transactions.ResolveTransactions(ctx, transactions.ResolverDependencies{
			AccountService: s.LedgerResolver,
			AccountCatalog: s.LedgerAccountService,
			BalanceQuerier: s.BalanceQuerier,
		}, transactions.ResolutionScope{CustomerID: key.CustomerID, Namespace: key.CustomerID.Namespace}, templates...)
		require.NoError(t, err)

		_, err = s.Ledger.CommitGroup(ctx, transactions.GroupInputs(key.CustomerID.Namespace, nil, inputs...))
		require.NoError(t, err)
	}

	scheduledGrant := ulid.Make().String()
	fundedAt := at.Add(2 * time.Hour)
	funding := alpacadecimal.NewFromInt(50)
	book(
		transactions.IssueCustomerReceivableTemplate{At: fundedAt, Currency: key.Currency, Amount: funding, SourceChargeID: &scheduledGrant},
		transactions.AuthorizeCustomerReceivablePaymentTemplate{At: fundedAt, Currency: key.Currency, Amount: funding, SourceChargeID: &scheduledGrant},
		transactions.SettleCustomerReceivableFromPaymentTemplate{At: fundedAt, Currency: key.Currency, Amount: funding, SourceChargeID: &scheduledGrant},
	)

	usageCharge := ulid.Make().String()
	spend := func(when time.Time, grant *string, amount int64) {
		t.Helper()
		book(transactions.TransferCustomerFBOToAccruedTemplate{
			At: when, Currency: key.Currency,
			Sources: []transactions.PostingAmount{{
				Address: fbo.Address(),
				Amount:  alpacadecimal.NewFromInt(amount),
				Identity: ledger.EntryIdentityParts{Provenance: ledger.Provenance{
					SourceChargeID: grant,
					SpendChargeID:  &usageCharge,
				}},
			}},
		})
	}
	spend(at.Add(4*time.Hour), nil, 40)
	spend(at.Add(3*time.Hour), &scheduledGrant, 15)

	check := func(when time.Time, booked, spendable float64) {
		t.Helper()
		clock.FreezeTime(when)
		defer clock.UnFreeze()

		require.NoError(t, replica.demand.EnsureFresh(ctx, refresh))
		state, err := replica.engine.CreditBalances().Get(ctx, key)
		require.NoError(t, err)
		require.Equal(t, booked, state.Value.Booked.InexactFloat64())
		require.Equal(t, spendable, state.Value.Spendable.InexactFloat64())
		require.Equal(t, spendable, state.Value.Live.InexactFloat64())

		ordinary, err := s.CustomerBalanceSvc.GetBalance(ctx, customerbalance.GetBalanceServiceInput{
			CustomerID: key.CustomerID, Currency: key.Currency,
		})
		require.NoError(t, err)
		require.True(t, ordinary.Spendable().Equal(state.Value.Spendable))
	}

	// The first source reserves 40. The second can supply 35 only from its funding time.
	check(at, 100, 60)
	check(fundedAt, 150, 95)

	// A later write overdraws the first source. The second source still supplies 35.
	spend(at.Add(4*time.Hour), nil, 80)
	check(fundedAt.Add(time.Minute), 150, 35)

	// When the second source's debit takes effect, its booked amount falls to 35.
	check(at.Add(3*time.Hour), 135, 35)
}

func (s *RTEIntegrationSuite) TestIncrementalCreditSeesCallerTransaction() {
	t := s.T()
	ctx := t.Context()
	at := time.Date(2026, time.January, 8, 12, 0, 0, 0, time.UTC)
	clock.FreezeTime(at)
	defer clock.UnFreeze()

	// Given a committed opening and stored balance of 100.
	customer := s.CreateLedgerBackedCustomer(s.GetUniqueNamespace("rte-credit-tx"), "funded")
	key := creditbalance.Key{CustomerID: customer.GetID(), Currency: currencies.NewCurrencyReference(creditstest.USD)}
	target, err := rte.NewCalculationTarget(key)
	require.NoError(t, err)

	replica := s.newCreditTestReplica(eventbus.NewMock(t), noop.NewMeterProvider().Meter("test"), true)
	refresh := rte.EnsureFreshInput{Target: target, PullTTL: time.Hour, MaxAge: time.Second}

	s.postFundedCredits(ctx, key, at, 100)
	require.NoError(t, replica.demand.EnsureFresh(ctx, refresh))
	before, err := replica.engine.CreditBalances().Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, float64(100), before.Value.Spendable.InexactFloat64())

	// When the caller posts 15 and refreshes in the same transaction, both the
	// ledger read and the stored balance must see its uncommitted posting.
	clock.FreezeTime(at.Add(time.Minute))
	defer clock.UnFreeze()

	var inside rte.State[creditbalance.Balance]
	rollback := errors.New("roll back the caller's funding and refresh")
	err = transaction.RunWithNoValue(ctx, historicaladapter.NewRepo(s.DBClient), func(ctx context.Context) error {
		s.postFundedCredits(ctx, key, clock.Now(), 15)
		if err := replica.demand.EnsureFresh(ctx, refresh); err != nil {
			return err
		}

		var err error
		inside, err = replica.engine.CreditBalances().Get(ctx, key)
		if err != nil {
			return err
		}

		return rollback
	})
	require.ErrorIs(t, err, rollback)
	require.Equal(t, float64(115), inside.Value.Booked.InexactFloat64())
	require.Equal(t, float64(115), inside.Value.Spendable.InexactFloat64())

	// Then rolling back the caller also restores the previous RTE state.
	after, err := replica.engine.CreditBalances().Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
