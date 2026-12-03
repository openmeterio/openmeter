package customerbalance

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/samber/mo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/breakage"
	"github.com/openmeterio/openmeter/openmeter/ledger/fbo"
	"github.com/openmeterio/openmeter/openmeter/ledger/transactions"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/clock"
)

// Book the credit and settle its receivable in one group. Readers see the
// whole increase at the given booking time, including when the commit is late.
func (e *testEnv) bookPaidCreditAt(t *testing.T, at time.Time, value int64, sourceID *string) {
	t.Helper()

	amount, currency := alpacadecimal.NewFromInt(value), e.CurrencyReference()
	inputs, err := transactions.ResolveTransactions(t.Context(), transactions.ResolverDependencies{
		AccountService: e.Deps.ResolversService, AccountCatalog: e.Deps.AccountService, BalanceQuerier: e.Deps.HistoricalLedger,
	}, transactions.ResolutionScope{CustomerID: e.CustomerID, Namespace: e.Namespace},
		transactions.IssueCustomerReceivableTemplate{At: at, Amount: amount, Currency: currency, SourceChargeID: sourceID},
		transactions.AuthorizeCustomerReceivablePaymentTemplate{At: at, Amount: amount, Currency: currency, SourceChargeID: sourceID},
		transactions.SettleCustomerReceivableFromPaymentTemplate{At: at, Amount: amount, Currency: currency, SourceChargeID: sourceID},
	)
	require.NoError(t, err)
	_, err = e.Deps.HistoricalLedger.CommitGroup(t.Context(), transactions.GroupInputs(e.Namespace, nil, inputs...))
	require.NoError(t, err)
}

func TestJournalCheckpointReusesEmptyOpening(t *testing.T) {
	// Given a customer with no funding sources.
	env := newTestEnv(t)
	ctx := t.Context()
	input := GetIncrementalBalanceInput{
		GetBalanceServiceInput: GetBalanceServiceInput{CustomerID: env.CustomerID, Currency: env.CurrencyReference()},
		StartedAt:              env.Now(),
	}
	cold, err := env.Service.GetIncrementalBalance(ctx, input)
	require.NoError(t, err)
	require.NotNil(t, cold.Checkpoint)
	require.Equal(t, float64(0), cold.Balance.Booked().InexactFloat64())

	// When this opening is stored, the empty source list survives JSON encoding.
	data, err := json.Marshal(cold.Checkpoint)
	require.NoError(t, err)
	var stored JournalCheckpoint
	require.NoError(t, json.Unmarshal(data, &stored))
	require.Equal(t, []SourceCheckpoint{}, stored.Sources)

	// Then a later read reuses the saved zero balance.
	input.StartedAt = input.StartedAt.Add(time.Minute)
	input.Checkpoints = []JournalCheckpoint{stored}
	warm, err := env.Service.GetIncrementalBalance(ctx, input)
	require.NoError(t, err)
	require.True(t, warm.Reused)
	require.Nil(t, warm.Checkpoint)
	require.Equal(t, cold.Balance, warm.Balance)
}

func TestJournalCheckpointRecalculatesCurrentCharges(t *testing.T) {
	// Given funded credits and a charge that can use at most their spendable amount.
	env := newTestEnv(t)
	ctx := t.Context()
	env.bookFBOBalance(t, alpacadecimal.NewFromInt(100))
	env.fundOpenReceivable(t, alpacadecimal.NewFromInt(100))
	env.createUsageBasedCharge(t, alpacadecimal.NewFromInt(1), productcatalog.CreditThenInvoiceSettlementMode, env.sp())
	env.addUsage(25, env.Now().Add(-20*time.Minute))

	input := GetIncrementalBalanceInput{GetBalanceServiceInput: GetBalanceServiceInput{
		CustomerID: env.CustomerID, Currency: env.CurrencyReference(),
	}}
	first, err := env.Service.GetIncrementalBalance(ctx, input)
	require.NoError(t, err)
	require.NotNil(t, first.Checkpoint)
	require.Equal(t, float64(75), first.Balance.Live().InexactFloat64())

	// When additional usage predates the last read and a new pending grant is created.
	data, err := json.Marshal(first.Checkpoint)
	require.NoError(t, err)
	var stored JournalCheckpoint
	require.NoError(t, json.Unmarshal(data, &stored))
	input.Checkpoints = []JournalCheckpoint{stored}
	env.addUsage(30, env.Now().Add(-25*time.Minute))
	env.createPendingInvoiceCreditGrant(t, alpacadecimal.NewFromInt(10), env.Currency)

	// Then the journal is reusable across serialization. Charge inputs are read again.
	result, err := env.Service.GetIncrementalBalance(ctx, input)
	require.NoError(t, err)
	require.True(t, result.Reused)
	require.Nil(t, result.Checkpoint, "a reuse keeps the original journal boundary")
	require.Equal(t, float64(45), result.Balance.Live().InexactFloat64())
	require.Equal(t, float64(10), result.Balance.Pending().InexactFloat64())

	full, err := env.Service.GetBalance(ctx, input.GetBalanceServiceInput)
	require.NoError(t, err)
	require.Equal(t, full, result.Balance)

	// A sibling key on the same accounts needs its own eligible-source projection.
	input.FeatureFilter = NewUnrestrictedFeatureFilter()
	other, err := env.Service.GetIncrementalBalance(ctx, input)
	require.NoError(t, err)
	require.False(t, other.Reused)
}

func TestJournalCheckpointExpiresAtFutureBooking(t *testing.T) {
	// Given an already recorded funding group which becomes effective an hour later.
	env := newTestEnv(t)
	ctx := t.Context()
	now := env.Now()
	future := now.Add(time.Hour)
	clock.FreezeTime(future)
	defer clock.UnFreeze()
	env.bookFBOBalance(t, alpacadecimal.NewFromInt(50))
	env.fundOpenReceivable(t, alpacadecimal.NewFromInt(50))

	clock.FreezeTime(now)
	defer clock.UnFreeze()
	input := GetIncrementalBalanceInput{GetBalanceServiceInput: GetBalanceServiceInput{
		CustomerID: env.CustomerID, Currency: env.CurrencyReference(),
	}}
	first, err := env.Service.GetIncrementalBalance(ctx, input)
	require.NoError(t, err)
	require.NotNil(t, first.Checkpoint)
	require.Equal(t, float64(0), first.Balance.Booked().InexactFloat64())
	require.Equal(t, float64(0), first.Balance.Spendable().InexactFloat64())
	require.Len(t, first.Checkpoint.Sources, 1, "retain a source whose only posting is future funding")
	require.NotNil(t, first.Checkpoint.NextBooking)
	require.True(t, future.Equal(*first.Checkpoint.NextBooking))

	input.Checkpoints = []JournalCheckpoint{*first.Checkpoint}

	// When the clock reaches the booking, entry counts still match but balances change.
	clock.FreezeTime(future)
	defer clock.UnFreeze()
	current, err := env.Service.GetIncrementalBalance(ctx, input)
	require.NoError(t, err)
	require.True(t, current.Reused, "the opening amounts advance through the scheduled booking")
	require.NotNil(t, current.Checkpoint)
	require.Equal(t, float64(50), current.Balance.Booked().InexactFloat64())
	require.Equal(t, float64(50), current.Balance.Spendable().InexactFloat64())
	full, err := env.Service.GetBalance(ctx, input.GetBalanceServiceInput)
	require.NoError(t, err)
	require.Equal(t, full, current.Balance)
}

func TestJournalCheckpointUsesCalculationStart(t *testing.T) {
	env := newTestEnv(t)
	start := env.Now()

	// The posting is already recorded when the ledger read runs, but becomes
	// effective after this calculation's cutoff. Live charges still count.
	clock.FreezeTime(start.Add(time.Minute))
	defer clock.UnFreeze()
	env.bookFBOBalance(t, alpacadecimal.NewFromInt(50))
	env.fundOpenReceivable(t, alpacadecimal.NewFromInt(50))
	env.createFlatFeeCharge(t, alpacadecimal.NewFromInt(10), productcatalog.CreditOnlySettlementMode, env.sp())

	input := GetIncrementalBalanceInput{
		GetBalanceServiceInput: GetBalanceServiceInput{CustomerID: env.CustomerID, Currency: env.CurrencyReference()},
		StartedAt:              start,
	}
	result, err := env.Service.GetIncrementalBalance(t.Context(), input)
	require.NoError(t, err)
	require.NotNil(t, result.Checkpoint)
	require.True(t, start.Equal(result.Checkpoint.AsOf))
	require.Equal(t, float64(0), result.Balance.Booked().InexactFloat64())
	require.Equal(t, float64(-10), result.Balance.Live().InexactFloat64())

	// A wrapper around ordinary balance reads keeps the same checkpoint reader.
	env.Service.BalanceQuerier = struct{ ledger.BalanceQuerier }{env.Deps.HistoricalLedger}
	input.Checkpoints = []JournalCheckpoint{*result.Checkpoint}
	warm, err := env.Service.GetIncrementalBalance(t.Context(), input)
	require.NoError(t, err)
	require.True(t, warm.Reused)
	require.Equal(t, result.Balance, warm.Balance)
}

func TestJournalCheckpointResumesBeforeLatePosting(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	start := env.Now()
	input := GetIncrementalBalanceInput{GetBalanceServiceInput: GetBalanceServiceInput{
		CustomerID: env.CustomerID, Currency: env.CurrencyReference(),
	}}
	fund := func(n int64) {
		env.bookFBOBalance(t, alpacadecimal.NewFromInt(n))
		env.fundOpenReceivable(t, alpacadecimal.NewFromInt(n))
	}
	assertBalance := func(want float64, reused bool) JournalCheckpoint {
		t.Helper()
		result, err := env.Service.GetIncrementalBalance(ctx, input)
		require.NoError(t, err)
		require.Equal(t, reused, result.Reused)
		require.NotNil(t, result.Checkpoint)
		require.Equal(t, want, result.Balance.Booked().InexactFloat64())
		full, err := env.Service.GetBalance(ctx, input.GetBalanceServiceInput)
		require.NoError(t, err)
		require.Equal(t, full, result.Balance)

		return *result.Checkpoint
	}

	// Given an opening balance of 100 and another 20 booked an hour later.
	fund(100)
	first := assertBalance(100, false)
	clock.FreezeTime(start.Add(time.Hour))
	defer clock.UnFreeze()
	fund(20)
	input.Checkpoints = []JournalCheckpoint{first}
	second := assertBalance(120, true)

	// A later commit backdates a posting into the interval between the two
	// checkpoints. Only the first opening is still valid.
	clock.FreezeTime(start.Add(30 * time.Minute))
	defer clock.UnFreeze()
	fund(5)
	clock.FreezeTime(start.Add(2 * time.Hour))
	defer clock.UnFreeze()
	input.Checkpoints = []JournalCheckpoint{second, first}
	assertBalance(125, true)

	// A new posting at the first boundary belongs to its prefix as well.
	clock.FreezeTime(start)
	defer clock.UnFreeze()
	fund(1)
	clock.FreezeTime(start.Add(2 * time.Hour))
	defer clock.UnFreeze()
	assertBalance(126, false)
}

func TestJournalCheckpointPreservesSpendableSources(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	start := env.Now()
	input := GetIncrementalBalanceInput{GetBalanceServiceInput: GetBalanceServiceInput{
		CustomerID: env.CustomerID, Currency: env.CurrencyReference(),
	}}
	fund := func(n int64, priority int, features ...string) {
		amount := alpacadecimal.NewFromInt(n)
		inputs, err := transactions.ResolveTransactions(ctx, transactions.ResolverDependencies{
			AccountService: env.Deps.ResolversService, AccountCatalog: env.Deps.AccountService, BalanceQuerier: env.Deps.HistoricalLedger,
		}, transactions.ResolutionScope{CustomerID: env.CustomerID, Namespace: env.Namespace}, transactions.IssueCustomerReceivableTemplate{
			At: env.Now(), Currency: env.CurrencyReference(), Amount: amount,
			CreditPriority: &priority, Filters: ledger.CreditFilters{Features: features},
		})
		require.NoError(t, err)
		_, err = env.Deps.HistoricalLedger.CommitGroup(ctx, transactions.GroupInputs(env.Namespace, nil, inputs...))
		require.NoError(t, err)
		env.fundOpenReceivableWithFeatures(t, amount, features)
	}

	// Given two sources. Only the unrestricted one will receive later bookings.
	fund(40, 200, "api")
	fund(20, ledger.DefaultCustomerFBOPriority)
	opening, err := env.Service.GetIncrementalBalance(ctx, input)
	require.NoError(t, err)
	require.NotNil(t, opening.Checkpoint)
	input.Checkpoints = []JournalCheckpoint{*opening.Checkpoint}

	// A new restricted source is ahead of the unrestricted one in collection order.
	// Future usage reserves five now. The three-credit expiry counts only at its booking.
	clock.FreezeTime(start.Add(time.Hour))
	defer clock.UnFreeze()
	fund(10, 10, testFeatureKey)
	env.createFlatFeeCharge(t, alpacadecimal.NewFromInt(30), productcatalog.CreditThenInvoiceSettlementMode, env.sp(), testFeatureKey)
	env.bookFBOUsage(t, start.Add(2*time.Hour), transactions.PostingAmount{
		Address: env.FBOSubAccount(t, ledger.DefaultCustomerFBOPriority).Address(),
		Amount:  alpacadecimal.NewFromInt(5),
	})
	env.bookBreakageIssuance(t, breakage.PlanIssuanceInput{
		CustomerID: env.CustomerID, Currency: env.CurrencyReference(),
		Amount: alpacadecimal.NewFromInt(3), ExpiresAt: start.Add(3 * time.Hour),
	})

	for _, test := range []struct {
		at                time.Duration
		booked, spendable float64
	}{
		{time.Hour, 70, 65},
		{2 * time.Hour, 65, 65},
		{3 * time.Hour, 62, 62},
	} {
		t.Run(test.at.String(), func(t *testing.T) {
			clock.FreezeTime(start.Add(test.at))
			defer clock.UnFreeze()
			next, err := env.Service.GetIncrementalBalance(ctx, input)
			require.NoError(t, err)
			require.True(t, next.Reused)
			require.NotNil(t, next.Checkpoint)
			require.Equal(t, test.booked, next.Balance.Booked().InexactFloat64())
			require.Equal(t, test.spendable, next.Balance.Spendable().InexactFloat64())
			require.Equal(t, float64(40), next.Balance.Live().InexactFloat64(), "the fee cannot spend the unchanged credits restricted to another feature")

			cold, err := env.Service.GetIncrementalBalance(ctx, GetIncrementalBalanceInput{GetBalanceServiceInput: input.GetBalanceServiceInput})
			require.NoError(t, err)
			require.Equal(t, cold.Balance, next.Balance)
			require.ElementsMatch(t, cold.Checkpoint.Sources, next.Checkpoint.Sources)
			input.Checkpoints = []JournalCheckpoint{*next.Checkpoint}
		})
	}
}

// Capture the scope of each minimum read, including unscoped reads (nil).
type observedMinimumReads struct {
	ledger.BalanceQuerier
	calls [][]ledger.SourceKey
}

func (r *observedMinimumReads) GetMinimumBalanceBuckets(ctx context.Context, query ledger.MinimumBalanceBucketQuery) ([]ledger.BalanceBucket, error) {
	r.calls = append(r.calls, query.Sources)
	return r.BalanceQuerier.GetMinimumBalanceBuckets(ctx, query)
}

func TestJournalCheckpointRefreshesOnlyDirtySourceDrawdowns(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	at := env.Now().UTC().Truncate(time.Second)
	address := env.FBOSubAccount(t, ledger.DefaultCustomerFBOPriority).Address()
	otherCharge := ulid.Make().String()
	sourceA := ledger.SourceKey{SubAccountID: address.SubAccountID()}
	sourceB := ledger.SourceKey{SubAccountID: address.SubAccountID(), SourceChargeID: mo.Some(otherCharge)}

	spend := func(sourceID *string, offset time.Duration, amount int64) {
		t.Helper()

		env.bookFBOUsage(t, at.Add(offset), transactions.PostingAmount{
			Address: address,
			Amount:  alpacadecimal.NewFromInt(amount),
			Identity: ledger.EntryIdentityParts{Provenance: ledger.Provenance{
				SourceChargeID: sourceID,
				SpendChargeID:  lo.ToPtr("usage"),
			}},
		})
	}

	reads := &observedMinimumReads{BalanceQuerier: env.Service.BalanceQuerier}
	env.Service.BalanceQuerier = reads
	input := GetIncrementalBalanceInput{GetBalanceServiceInput: GetBalanceServiceInput{
		CustomerID: env.CustomerID, Currency: env.CurrencyReference(),
	}}
	check := func(offset time.Duration, booked, spendable float64, rescanned ...ledger.SourceKey) {
		t.Helper()
		clock.FreezeTime(at.Add(offset))
		defer clock.UnFreeze()

		reads.calls = nil
		result, err := env.Service.GetIncrementalBalance(ctx, input)
		require.NoError(t, err)
		if len(rescanned) == 0 {
			require.Empty(t, reads.calls)
		} else {
			require.Len(t, reads.calls, 1)
			require.ElementsMatch(t, rescanned, reads.calls[0])
		}

		require.Equal(t, booked, result.Balance.Booked().InexactFloat64())
		require.Equal(t, spendable, result.Balance.Spendable().InexactFloat64())

		full, err := env.Service.GetBalance(ctx, input.GetBalanceServiceInput)
		require.NoError(t, err)
		require.Equal(t, full, result.Balance)
		require.NotNil(t, result.Checkpoint)
		input.Checkpoints = []JournalCheckpoint{*result.Checkpoint}
	}

	// Given two grants sharing a subaccount, A has a drawdown of 40 and B has 80.
	env.bookPaidCreditAt(t, at, 100, nil)
	env.bookPaidCreditAt(t, at, 100, &otherCharge)
	spend(nil, 2*time.Hour, 40)
	spend(&otherCharge, 4*time.Hour, 80)
	check(0, 200, 80, sourceA, sourceB)

	// A top-up changes booked and spendable together; both future schedules still hold.
	env.bookPaidCreditAt(t, at.Add(time.Minute), 20, nil)
	check(time.Minute, 220, 100)

	// Two new bookings for A coalesce into one scan. B still has exactly the same drawdown.
	spend(nil, time.Hour, 25)
	env.bookPaidCreditAt(t, at.Add(2*time.Hour), 10, nil)
	check(2*time.Minute, 220, 85, sourceA)

	// At A's expiry, one booking matures and a new future debit replaces it in the
	// count. The count alone now matches, but reusing the old drawdown is unsafe.
	spend(nil, 3*time.Hour, 15)
	check(time.Hour, 195, 70, sourceA)

	// A late effective posting changes the opening, without changing either future schedule.
	spend(&otherCharge, -time.Minute, 10)
	check(time.Hour+time.Minute, 185, 60)

	// B's future balance is now negative. A's remaining 50 is still available.
	spend(&otherCharge, 4*time.Hour, 30)
	check(time.Hour+2*time.Minute, 185, 50, sourceB)
}

type bookedBalancesWithConcurrentPosting struct {
	ledger.BalanceQuerier
	post func()
}

func (r *bookedBalancesWithConcurrentPosting) GetBalanceBuckets(ctx context.Context, query ledger.BalanceBucketQuery) ([]ledger.BalanceBucket, error) {
	result, err := r.BalanceQuerier.GetBalanceBuckets(ctx, query)
	if err == nil && slices.Contains(query.GroupBy, ledger.BalanceBucketGroupBySourceChargeID) {
		r.post()
	}

	return result, err
}

type spendableWithAfterRead struct {
	spendableBalanceQuerier
	afterRead func()
}

func (s spendableWithAfterRead) GetSpendableBalanceBuckets(ctx context.Context, query fbo.SpendableBalanceBucketQuery) ([]ledger.BalanceBucket, error) {
	buckets, err := s.spendableBalanceQuerier.GetSpendableBalanceBuckets(ctx, query)
	if err == nil {
		s.afterRead()
	}

	return buckets, err
}

func TestJournalCheckpointNewNegativeMinimumUsesFBORead(t *testing.T) {
	// Given two grants on the same subaccount, 40 of the first grant's 50 credits
	// are already reserved. The other grant still has all 20 credits available.
	env := newTestEnv(t)
	ctx := t.Context()
	at := env.Now().UTC().Truncate(time.Second)
	peer := ulid.Make().String()
	env.bookPaidCreditAt(t, at, 50, nil)
	env.bookPaidCreditAt(t, at, 20, &peer)
	debit := transactions.PostingAmount{
		Address:  env.FBOSubAccount(t, ledger.DefaultCustomerFBOPriority).Address(),
		Amount:   alpacadecimal.NewFromInt(40),
		Identity: ledger.EntryIdentityParts{Provenance: ledger.Provenance{SpendChargeID: lo.ToPtr("usage")}},
	}
	env.bookFBOUsage(t, at.Add(time.Hour), debit)
	input := GetIncrementalBalanceInput{
		GetBalanceServiceInput: GetBalanceServiceInput{CustomerID: env.CustomerID, Currency: env.CurrencyReference()},
		StartedAt:              at,
	}
	opening, err := env.Service.GetIncrementalBalance(ctx, input)
	require.NoError(t, err)
	require.NotNil(t, opening.Checkpoint)
	require.Equal(t, float64(30), opening.Balance.Spendable().InexactFloat64())

	// When another 15 is spent now, the unchanged reservation takes the first
	// grant to -5. FBO observes that minimum before excluding the grant.
	reads := 0
	env.Service.FBO = spendableWithAfterRead{env.Service.FBO, func() { reads++ }}
	input.StartedAt = at.Add(time.Minute)
	debit.Amount = alpacadecimal.NewFromInt(15)
	env.bookFBOUsage(t, input.StartedAt, debit)
	input.Checkpoints = []JournalCheckpoint{*opening.Checkpoint}
	updated, err := env.Service.GetIncrementalBalance(ctx, input)
	require.NoError(t, err)
	require.NotNil(t, updated.Checkpoint)
	require.Equal(t, 1, reads)
	require.Equal(t, float64(55), updated.Balance.Booked().InexactFloat64())
	require.Equal(t, float64(20), updated.Balance.Spendable().InexactFloat64())

	// Then replay leaves the peer's 20 available without observing the same minimum again.
	input.StartedAt = at.Add(2 * time.Minute)
	input.Checkpoints = []JournalCheckpoint{*updated.Checkpoint}
	replayed, err := env.Service.GetIncrementalBalance(ctx, input)
	require.NoError(t, err)
	require.True(t, replayed.Reused)
	require.Nil(t, replayed.Checkpoint)
	require.Equal(t, updated.Balance, replayed.Balance)
	require.Equal(t, 1, reads)
}

func TestConcurrentPostingDuringColdBalance(t *testing.T) {
	for _, tc := range []struct {
		name     string
		postings int
	}{
		{name: "retry returns consistent ledger and current charges", postings: 1},
		{name: "a second concurrent posting fails the calculation", postings: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given a scheduled credit that wasn't available at the opening cutoff.
			env := newTestEnv(t)
			start := env.Now()
			env.bookPaidCreditAt(t, start.Add(time.Minute), 50, nil)
			clock.FreezeTime(start.Add(2 * time.Minute))
			defer clock.UnFreeze()
			env.createFlatFeeCharge(t, alpacadecimal.NewFromInt(3), productcatalog.CreditOnlySettlementMode, env.sp())

			// When funding commits during the source read, the retry uses the ordinary FBO path.
			posts := 0
			post := func() {
				if posts < tc.postings {
					env.bookPaidCreditAt(t, start, 25, nil)
					posts++
				}
			}
			env.Service.BalanceQuerier = &bookedBalancesWithConcurrentPosting{
				BalanceQuerier: env.Service.BalanceQuerier,
				post:           post,
			}
			env.Service.FBO = spendableWithAfterRead{env.Service.FBO, post}
			result, err := env.Service.GetIncrementalBalance(t.Context(), GetIncrementalBalanceInput{
				GetBalanceServiceInput: GetBalanceServiceInput{CustomerID: env.CustomerID, Currency: env.CurrencyReference()},
				StartedAt:              start,
			})
			require.Equal(t, tc.postings, posts)
			require.Nil(t, result.Checkpoint)

			// Then retries use the same cutoff and a second race cannot publish a mixed balance.
			if tc.postings == 2 {
				require.ErrorContains(t, err, "account entries changed during balance retry")
				require.Nil(t, result.Balance)

				return
			}

			require.NoError(t, err)
			require.Equal(t, float64(25), result.Balance.Booked().InexactFloat64())
			require.Equal(t, float64(25), result.Balance.Spendable().InexactFloat64())
			require.Equal(t, float64(22), result.Balance.Live().InexactFloat64())
		})
	}
}

func TestBackdatedPostingDuringAdvanceRetriesFullCalculation(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	start := env.Now()
	input := GetIncrementalBalanceInput{GetBalanceServiceInput: GetBalanceServiceInput{
		CustomerID: env.CustomerID, Currency: env.CurrencyReference(),
	}}
	env.bookPaidCreditAt(t, start, 10, nil)
	first, err := env.Service.GetIncrementalBalance(ctx, input)
	require.NoError(t, err)
	require.NotNil(t, first.Checkpoint)
	input.Checkpoints = []JournalCheckpoint{*first.Checkpoint}

	// Given a reusable opening, a later booking, and a booking after the cutoff.
	input.StartedAt = start.Add(time.Hour)
	env.bookPaidCreditAt(t, input.StartedAt, 20, nil)
	env.bookPaidCreditAt(t, start.Add(2*time.Hour), 50, nil)
	clock.FreezeTime(start.Add(3 * time.Hour))
	defer clock.UnFreeze()
	env.createFlatFeeCharge(t, alpacadecimal.NewFromInt(7), productcatalog.CreditOnlySettlementMode, env.sp())
	env.Service.BalanceQuerier = &bookedBalancesWithConcurrentPosting{
		BalanceQuerier: env.Service.BalanceQuerier,
		post: func() {
			// When a commit at the first boundary invalidates the verified prefix.
			env.bookPaidCreditAt(t, start, 5, nil)
		},
	}

	result, err := env.Service.GetIncrementalBalance(ctx, input)
	require.NoError(t, err)
	require.False(t, result.Reused)
	require.Nil(t, result.Checkpoint)
	// Then the retry excludes the later 50 credits but still sees the current fee.
	require.Equal(t, float64(35), result.Balance.Booked().InexactFloat64())
	require.Equal(t, float64(35), result.Balance.Spendable().InexactFloat64())
	require.Equal(t, float64(28), result.Balance.Live().InexactFloat64())
}
