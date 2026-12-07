package calculator

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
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
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	scope := checkpointScope{
		Account:      models.NamespacedID{Namespace: "ns", ID: "fbo"},
		Currency:     "USD",
		FeatureScope: "all",
	}
	usable := fboCheckpoint{
		Version:     checkpointVersion,
		At:          at,
		Scope:       scope,
		BookedCount: 1,
		Sources: []sourceCheckpoint{{
			SourceKey: ledger.SourceKey{SubAccountID: "sub"},
			Booked:    alpacadecimal.NewFromInt(15),
			Filters:   ledger.CreditFilters{Version: ledger.CreditFiltersVersion1},
		}},
	}

	encode := func(cp fboCheckpoint) rte.Checkpoint {
		t.Helper()
		data, err := json.Marshal(cp)
		require.NoError(t, err)

		return rte.Checkpoint{At: cp.At, Data: data}
	}

	// Each rejected case differs from the usable checkpoint in one way.
	changed := func(change func(*fboCheckpoint)) rte.Checkpoint {
		cp := usable
		cp.Sources = slices.Clone(usable.Sources)
		change(&cp)

		return encode(cp)
	}

	storedUnderAnotherTime := encode(usable)
	storedUnderAnotherTime.At = at.Add(-time.Hour)

	rejected := map[string]rte.Checkpoint{
		"older format": changed(func(cp *fboCheckpoint) {
			cp.Version = checkpointVersion - 1
		}),
		"another feature scope": changed(func(cp *fboCheckpoint) {
			cp.Scope.FeatureScope = "unrestricted"
		}),
		"booked entries without sources": changed(func(cp *fboCheckpoint) {
			cp.Sources = []sourceCheckpoint{}
		}),
		"invalid priority": changed(func(cp *fboCheckpoint) {
			cp.Sources[0].Priority = lo.ToPtr(0)
		}),
		"next booking not after the cutoff": changed(func(cp *fboCheckpoint) {
			cp.Sources[0].FutureCount = 1
			cp.Sources[0].NextBooking = at
		}),
		"stored under another time": storedUnderAnotherTime,
	}

	for name, stored := range rejected {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, decodeCheckpoints([]rte.Checkpoint{stored}, scope, at))
		})
	}

	t.Run("taken after the requested time", func(t *testing.T) {
		require.Empty(t, decodeCheckpoints([]rte.Checkpoint{encode(usable)}, scope, at.Add(-time.Minute)))
	})

	t.Run("keeps the usable checkpoint from a mixed history", func(t *testing.T) {
		history := append(slices.Collect(maps.Values(rejected)), encode(usable))

		require.Equal(t, []fboCheckpoint{usable}, decodeCheckpoints(history, scope, at))
	})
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
	sources, err := calculator.readSources(t.Context(), readSourcesInput{
		Query:       query,
		Opening:     &opening,
		Newest:      opening,
		BookedCount: opening.BookedCount + 1,
		Future:      future,
	})
	require.NoError(t, err)
	require.Len(t, sources, 3)

	// Then A keeps its previous drawdown and B and C carry their new ones.
	for i, want := range []float64{10, 7, 8} {
		require.Equal(t, want, sources[i].Drawdown.InexactFloat64())
	}
}
