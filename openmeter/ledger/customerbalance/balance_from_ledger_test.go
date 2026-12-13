package customerbalance

import (
	"slices"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/clock"
)

func TestCalculateBalanceFromLedger(t *testing.T) {
	// Given 12 unrestricted credits and 40 restricted to storage, only the
	// unrestricted credits can cover a charge for 30 API calls.
	env := newTestEnv(t)
	unrestricted := alpacadecimal.NewFromInt(12)
	storage := alpacadecimal.NewFromInt(40)
	env.bookFBOBalance(t, unrestricted)
	env.fundOpenReceivable(t, unrestricted)
	env.bookFBOBalanceWithFeatures(t, storage, []string{"storage"})
	env.fundOpenReceivableWithFeatures(t, storage, []string{"storage"})

	env.addUsage(30, env.Now().Add(-30*time.Minute))
	env.createUsageBasedCharge(t, alpacadecimal.NewFromInt(1), productcatalog.CreditThenInvoiceSettlementMode, env.sp())
	env.createPendingInvoiceCreditGrant(t, alpacadecimal.NewFromInt(7), env.Currency)

	request := GetBalanceServiceInput{CustomerID: env.CustomerID, Currency: env.CurrencyReference()}
	direct, err := env.Service.GetBalance(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, float64(52), direct.Spendable().InexactFloat64())
	require.Equal(t, float64(40), direct.Live().InexactFloat64())
	require.Equal(t, float64(7), direct.Pending().InexactFloat64())

	// When more funding is posted, the caller still supplies the original 52.
	asOf := env.Now()
	clock.FreezeTime(asOf.Add(time.Minute))
	defer clock.UnFreeze()

	env.bookFBOBalance(t, unrestricted)
	env.fundOpenReceivable(t, unrestricted)
	input := CalculateBalanceFromLedgerInput{
		GetBalanceServiceInput: request,
		BookedFBO:              unrestricted.Add(storage),
		SpendableSources: []SpendableSource{
			{SubAccountID: "unrestricted", Amount: unrestricted},
			{SubAccountID: "storage", Filters: ledger.CreditFilters{Features: []string{"storage"}}, Amount: storage},
		},
	}

	// Then allocation uses the supplied amounts and leaves them reusable in their original order.
	original := slices.Clone(input.SpendableSources)
	for range 2 {
		got, err := env.Service.CalculateBalanceFromLedger(t.Context(), input)
		require.NoError(t, err)
		require.Equal(t, direct, got)
		require.Equal(t, original, input.SpendableSources)
	}

	// A new pending grant still changes the answer before it has any ledger postings.
	env.createPendingInvoiceCreditGrant(t, alpacadecimal.NewFromInt(5), env.Currency)
	got, err := env.Service.CalculateBalanceFromLedger(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, float64(52), got.Booked().InexactFloat64())
	require.Equal(t, float64(40), got.Live().InexactFloat64())
	require.Equal(t, float64(12), got.Pending().InexactFloat64())

	// Historical reads use their cutoff for pending grants and omit open charges.
	input.BalanceQuery.AsOf = &asOf
	historical, err := env.Service.CalculateBalanceFromLedger(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, float64(0), historical.Live().InexactFloat64())
	require.Equal(t, float64(7), historical.Pending().InexactFloat64())
}
