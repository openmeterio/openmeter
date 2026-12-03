package adapter

import (
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/mo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/checkpoint"
	ledgerhistorical "github.com/openmeterio/openmeter/openmeter/ledger/historical"
	transactionstestutils "github.com/openmeterio/openmeter/openmeter/ledger/transactions/testutils"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestRepoCheckpointReads(t *testing.T) {
	env := NewTestEnv(t)
	t.Cleanup(func() { env.Close(t) })
	ctx := t.Context()
	namespace := testNamespace()
	route := ledger.Route{Currency: currencies.NewCurrencyReference(currencyx.Code("USD"))}
	fbo := env.createSubAccountOfType(t, namespace, ledger.AccountTypeCustomerFBO, route)
	wash := env.createSubAccountOfType(t, namespace, ledger.AccountTypeWash, route)
	group, err := env.repo.CreateTransactionGroup(ctx, ledgerhistorical.CreateTransactionGroupInput{Namespace: namespace})
	require.NoError(t, err)

	book := func(at time.Time, value int64, source *string) {
		t.Helper()
		amount := alpacadecimal.NewFromInt(value)
		_, err := env.repo.BookTransaction(ctx, models.NamespacedID{Namespace: namespace, ID: group.ID},
			mustSetUpHistoricalTransactionInput(t, at, []*transactionstestutils.AnyEntryInput{
				provenanceEntryInput(t, fbo, amount, source, nil),
				provenanceEntryInput(t, wash, amount.Neg(), source, nil),
			}))
		require.NoError(t, err)
	}

	// Given two sources on one subaccount, the unsourced future postings cancel
	// at the same instant, while the named source has a later debit.
	opening := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	asOf := opening.Add(time.Hour)
	next := asOf.Add(time.Hour)
	last := next.Add(time.Hour)
	sourceID := "01J00000000000000000000001"
	book(opening, 100, nil)
	book(asOf, 20, &sourceID)
	book(next, -5, nil)
	book(next, 5, nil)
	book(last, -25, &sourceID)

	scope := checkpoint.AccountEntryScope{Namespace: namespace, AccountIDs: []string{fbo.AccountID}}
	input := checkpoint.AccountBookingCoverageInput{
		AccountEntryScope: scope,
		AsOf:              asOf,
		Earlier:           []time.Time{opening, opening.Add(-time.Hour)},
	}
	before, err := env.repo.GetAccountBookingCoverage(ctx, input)
	require.NoError(t, err)
	require.Equal(t, 2, before.EffectiveAtAsOf)
	require.Equal(t, []int{1, 0}, before.EffectiveEarlier)

	// When two later writes book at and before the opening, the saved opening
	// has missed both entries. Neither belongs in (opening, asOf].
	book(opening, 4, &sourceID)
	book(opening.Add(-time.Hour), 1, nil)

	t.Run("coverage counts each entry by booking time", func(t *testing.T) {
		count, err := env.repo.CountAccountEntries(t.Context(), scope)
		require.NoError(t, err)
		require.Equal(t, 7, count)

		coverage, err := env.repo.GetAccountBookingCoverage(t.Context(), input)
		require.NoError(t, err)
		require.Equal(t, count, coverage.EntryCount)
		require.Equal(t, 4, coverage.EffectiveAtAsOf)
		require.Equal(t, []int{3, 1}, coverage.EffectiveEarlier)
		require.NotNil(t, coverage.NextBooking)
		require.Equal(t, next, coverage.NextBooking.UTC())

		coverage, err = env.repo.GetAccountBookingCoverage(t.Context(), checkpoint.AccountBookingCoverageInput{AccountEntryScope: scope, AsOf: last})
		require.NoError(t, err)
		require.Equal(t, count, coverage.EffectiveAtAsOf)
		require.Nil(t, coverage.NextBooking)
	})

	perSource := ledger.BalanceBucketQuery{
		Namespace: namespace,
		Filters:   ledger.Filters{AccountID: &fbo.AccountID, AsOf: &asOf},
		GroupBy:   []string{ledger.BalanceBucketGroupBySourceChargeID},
	}
	t.Run("movements exclude the opening and include the cutoff", func(t *testing.T) {
		query := perSource
		query.BookedAfter = &opening
		movements, err := env.repo.GetBalanceBuckets(t.Context(), query)
		require.NoError(t, err)
		requireBalanceBucketAmounts(t, movements, map[string]float64{sourceChargeKey(&sourceID): 20})
	})

	unsourced := ledger.SourceKey{SubAccountID: fbo.ID}
	named := ledger.SourceKey{SubAccountID: fbo.ID, SourceChargeID: mo.Some(sourceID)}
	t.Run("future bookings include both sides of a net-zero movement", func(t *testing.T) {
		bookings, err := env.repo.ListFutureBookings(t.Context(), checkpoint.FutureBookingsInput{
			AccountID: models.NamespacedID{Namespace: namespace, ID: fbo.AccountID},
			AsOf:      asOf,
		})
		require.NoError(t, err)
		require.Len(t, bookings, 2)
		require.Equal(t, 2, bookings[unsourced].Count)
		require.NotNil(t, bookings[unsourced].Next)
		require.Equal(t, next, bookings[unsourced].Next.UTC())
		require.Equal(t, 1, bookings[named].Count)
		require.NotNil(t, bookings[named].Next)
		require.Equal(t, last, bookings[named].Next.UTC())
	})

	t.Run("a selected minimum includes the full history of just that source", func(t *testing.T) {
		for _, tc := range []struct {
			source  ledger.SourceKey
			minimum float64
		}{
			{source: unsourced, minimum: 101},
			{source: named, minimum: -1},
		} {
			buckets, err := env.repo.GetMinimumBalanceBuckets(t.Context(), ledger.MinimumBalanceBucketQuery{
				BalanceBucketQuery: perSource,
				Sources:            []ledger.SourceKey{tc.source},
			})
			require.NoError(t, err)
			require.Len(t, buckets, 1)
			require.Equal(t, tc.source, buckets[0].SourceKey())
			require.Equal(t, tc.minimum, buckets[0].SettledAmount.InexactFloat64())
		}
	})
}
