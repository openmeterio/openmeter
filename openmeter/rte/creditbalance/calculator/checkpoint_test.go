package calculator

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/mo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/account"
	"github.com/openmeterio/openmeter/openmeter/ledger/checkpoint"
	"github.com/openmeterio/openmeter/openmeter/ledger/fbo"
	"github.com/openmeterio/openmeter/openmeter/rte"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestDecodeCheckpoints(t *testing.T) {
	// Given one current checkpoint and several incompatible records in the same history.
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	scope := checkpointScope{Account: models.NamespacedID{Namespace: "ns", ID: "fbo"}, Currency: "USD", FeatureScope: "all"}
	stored := fboCheckpoint{
		Version: checkpointVersion, At: at, Scope: scope, BookedCount: 1,
		Sources: []sourceCheckpoint{{
			SourceKey: ledger.SourceKey{SubAccountID: "sub"}, Booked: alpacadecimal.NewFromInt(15),
			Filters: ledger.CreditFilters{Version: ledger.CreditFiltersVersion1},
		}},
	}
	encode := func(value fboCheckpoint) rte.Checkpoint {
		t.Helper()
		data, err := json.Marshal(value)
		require.NoError(t, err)

		return rte.Checkpoint{At: value.At, Data: data}
	}

	otherScope := stored
	otherScope.Scope.FeatureScope = "unrestricted"
	missingSources := stored
	missingSources.Sources = []sourceCheckpoint{}
	invalidPriority := stored
	priority := 0
	invalidPriority.Sources = []sourceCheckpoint{{SourceKey: ledger.SourceKey{SubAccountID: "sub"}, Priority: &priority}}
	expiredAtCapture := stored
	expiredAtCapture.Sources = []sourceCheckpoint{{SourceKey: ledger.SourceKey{SubAccountID: "sub"}, FutureCount: 1, NextBooking: at}}
	mismatchedTime := encode(stored)
	mismatchedTime.At = at.Add(-time.Hour)
	history := []rte.Checkpoint{
		{At: at, Data: json.RawMessage(`{"version":2,"journal":{}}`)},
		encode(otherScope), encode(expiredAtCapture), mismatchedTime, encode(missingSources), encode(invalidPriority), encode(stored),
	}

	// When reading the history, only an opening for this exact route and cutoff can be used.
	require.Equal(t, []fboCheckpoint{stored}, decodeCheckpoints(history, scope, at))
	require.Empty(t, decodeCheckpoints(history, scope, at.Add(-time.Minute)))
}

func TestSourceCheckpointRequiresBothAmounts(t *testing.T) {
	for _, incomplete := range []string{`{"booked":"0"}`, `{"drawdown":"0"}`, `{"booked":"0","drawdown":null}`} {
		var source sourceCheckpoint
		require.Error(t, json.Unmarshal([]byte(incomplete), &source))
	}
}

type sourceBalanceReader struct {
	ledger.BalanceQuerier
	booked  func(ledger.BalanceBucketQuery) ([]ledger.BalanceBucket, error)
	minimum func(ledger.MinimumBalanceBucketQuery) ([]ledger.BalanceBucket, error)
}

func (r sourceBalanceReader) GetBalanceBuckets(_ context.Context, query ledger.BalanceBucketQuery) ([]ledger.BalanceBucket, error) {
	return r.booked(query)
}

func (r sourceBalanceReader) GetMinimumBalanceBuckets(_ context.Context, query ledger.MinimumBalanceBucketQuery) ([]ledger.BalanceBucket, error) {
	return r.minimum(query)
}

func TestReadSourcesRescansOnlyChangedSchedules(t *testing.T) {
	// Given two funding sources that share a subaccount. One future posting
	// matured and was replaced, leaving the same count. A third source is new.
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	unchanged := ledger.SourceKey{SubAccountID: "sub", SourceChargeID: mo.Some("a")}
	matured := ledger.SourceKey{SubAccountID: "sub", SourceChargeID: mo.Some("b")}
	newSource := ledger.SourceKey{SubAccountID: "sub", SourceChargeID: mo.Some("c")}
	next := at.Add(time.Hour)
	opening := fboCheckpoint{
		At:          at.Add(-time.Hour),
		BookedCount: 5,
		Sources: []sourceCheckpoint{
			{SourceKey: unchanged, Booked: alpacadecimal.NewFromInt(50), Drawdown: alpacadecimal.NewFromInt(10), FutureCount: 1, NextBooking: next},
			{SourceKey: matured, Booked: alpacadecimal.NewFromInt(30), Drawdown: alpacadecimal.NewFromInt(20), FutureCount: 1, NextBooking: at},
		},
	}
	future := map[ledger.SourceKey]checkpoint.FutureBookings{
		unchanged: {Count: 1, Next: next},
		matured:   {Count: 1, Next: next},
		newSource: {Count: 1, Next: next},
	}

	route := ledger.Route{Currency: currencies.NewCurrencyReference("USD")}
	address, err := account.NewAddressFromData(account.AddressData{
		SubAccountID: "sub", AccountType: ledger.AccountTypeCustomerFBO, RouteID: "route", Route: route,
	})
	require.NoError(t, err)

	bucket := func(key ledger.SourceKey, amount int64) ledger.BalanceBucket {
		return ledger.BalanceBucket{
			Address:       address,
			GroupByValues: map[string]*string{ledger.BalanceBucketGroupBySourceChargeID: key.SourceChargeID.ToPointer()},
			SettledAmount: alpacadecimal.NewFromInt(amount),
		}
	}

	reader := sourceBalanceReader{
		booked: func(query ledger.BalanceBucketQuery) ([]ledger.BalanceBucket, error) {
			require.Equal(t, &opening.At, query.BookedAfter)
			require.Equal(t, &at, query.Filters.AsOf)

			return []ledger.BalanceBucket{bucket(matured, -20)}, nil
		},
		minimum: func(query ledger.MinimumBalanceBucketQuery) ([]ledger.BalanceBucket, error) {
			require.ElementsMatch(t, []ledger.SourceKey{matured, newSource}, query.Sources)
			require.Equal(t, fbo.FutureBreakageFilter(), query.ExcludeFutureAnnotationFilters)
			require.Nil(t, query.BookedAfter, "minimum needs the complete source history")

			return []ledger.BalanceBucket{bucket(matured, 3), bucket(newSource, -8)}, nil
		},
	}
	calculator := incrementalCalculator{config: IncrementalConfig{Balances: reader}}

	// When the matured posting is added to the opening, only the affected schedules
	// need fresh minima. The new source starts from a zero booked amount.
	query := ledger.BalanceBucketQuery{Filters: ledger.Filters{AsOf: &at}}
	sources, err := calculator.readSources(t.Context(), query, &opening, []fboCheckpoint{opening}, future, opening.BookedCount+1)
	require.NoError(t, err)
	require.Len(t, sources, 3)

	// Then A keeps its previous drawdown and B and C carry their new ones.
	for i, want := range []float64{10, 7, 8} {
		require.Equal(t, want, sources[i].Drawdown.InexactFloat64())
	}
}
