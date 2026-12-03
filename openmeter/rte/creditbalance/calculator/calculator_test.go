package calculator_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/ledger/customerbalance"
	"github.com/openmeterio/openmeter/openmeter/rte"
	"github.com/openmeterio/openmeter/openmeter/rte/creditbalance"
	"github.com/openmeterio/openmeter/openmeter/rte/creditbalance/calculator"
	"github.com/openmeterio/openmeter/openmeter/testutils"
)

type sourceFunc func(context.Context, customerbalance.GetBalanceServiceInput) (customerbalance.Balance, error)

func (f sourceFunc) GetBalance(ctx context.Context, input customerbalance.GetBalanceServiceInput) (customerbalance.Balance, error) {
	return f(ctx, input)
}

type sourceBalance struct{ booked, spendable, live, pending int64 }

func (b sourceBalance) Booked() alpacadecimal.Decimal {
	return alpacadecimal.NewFromInt(b.booked)
}

func (b sourceBalance) Spendable() alpacadecimal.Decimal {
	return alpacadecimal.NewFromInt(b.spendable)
}

func (b sourceBalance) Live() alpacadecimal.Decimal {
	return alpacadecimal.NewFromInt(b.live)
}

func (b sourceBalance) Pending() alpacadecimal.Decimal {
	return alpacadecimal.NewFromInt(b.pending)
}

func TestCalculateUsesCurrentCustomerBalance(t *testing.T) {
	// Given a scoped credit calculation and the existing customer balance source.
	type requestContextKey struct{}
	ctx := context.WithValue(t.Context(), requestContextKey{}, "request")
	key := creditbalance.Key{
		CustomerID:    customer.CustomerID{Namespace: "rte-credit", ID: "customer"},
		Currency:      currencies.NewCurrencyReference("USD"),
		FeatureFilter: customerbalance.NewFeatureFilter([]string{"feature"}),
	}
	calc, err := calculator.New(calculator.Config{
		Logger: testutils.NewDiscardLogger(t),
		Source: sourceFunc(func(gotCtx context.Context, input customerbalance.GetBalanceServiceInput) (customerbalance.Balance, error) {
			require.Equal(t, ctx.Value(requestContextKey{}), gotCtx.Value(requestContextKey{}))
			require.Equal(t, ctx.Done(), gotCtx.Done())
			require.Equal(t, key.CustomerID, input.CustomerID)
			require.Equal(t, key.Currency, input.Currency)
			require.Equal(t, key.FeatureFilter, input.FeatureFilter)
			require.Nil(t, input.BalanceQuery.AsOf, "historical queries omit live usage")

			return sourceBalance{100, 90, 80, 10}, nil
		}),
	})
	require.NoError(t, err)

	// When RTE supplies its invocation time, it must not become a historical AsOf.
	result, err := calc.Calculate(ctx, rte.CalculateInput[creditbalance.Key]{
		Key: key,
		At:  time.Date(2026, time.January, 1, 0, 0, 15, 0, time.UTC),
	})
	require.NoError(t, err)

	// Then the bridge retains all four source balance values.
	require.Equal(t, float64(100), result.Booked.InexactFloat64())
	require.Equal(t, float64(90), result.Spendable.InexactFloat64())
	require.Equal(t, float64(80), result.Live.InexactFloat64())
	require.Equal(t, float64(10), result.Pending.InexactFloat64())
}

type checkpointSource struct {
	sourceFunc
	candidates []customerbalance.JournalCheckpoint
}

func (s *checkpointSource) GetIncrementalBalance(_ context.Context, input customerbalance.GetIncrementalBalanceInput) (customerbalance.GetIncrementalBalanceResult, error) {
	s.candidates = input.Checkpoints
	result := customerbalance.GetIncrementalBalanceResult{Balance: sourceBalance{booked: 100}}
	if len(input.Checkpoints) == 0 {
		result.Checkpoint = &customerbalance.JournalCheckpoint{AsOf: input.StartedAt}
	} else {
		result.Reused = true
	}

	return result, nil
}

func TestIncrementalCalculatorReplacesVersionOneCheckpoint(t *testing.T) {
	// Given a stored checkpoint from before per-source drawdowns.
	source := &checkpointSource{}
	calc, err := calculator.New(calculator.Config{Logger: testutils.NewDiscardLogger(t), Source: source})
	require.NoError(t, err)
	incremental, ok := calc.(rte.IncrementalCalculator[creditbalance.Key, creditbalance.Balance])
	require.True(t, ok)
	input := rte.CalculateInput[creditbalance.Key]{
		Key: creditbalance.Key{
			CustomerID: customer.CustomerID{Namespace: "rte-credit", ID: "customer"},
			Currency:   currencies.NewCurrencyReference("USD"),
		},
		At: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
	}
	old := rte.Checkpoint{
		At:   input.At,
		Data: json.RawMessage(`{"version":1,"journal":{"asOf":"2026-01-02T00:00:00Z","bookedFBO":"90"}}`),
	}

	// When RTE sees the old format, the ledger receives no opening and calculates from scratch.
	cold, err := incremental.CalculateIncremental(t.Context(), input, []rte.Checkpoint{old})
	require.NoError(t, err)
	require.Empty(t, source.candidates)
	require.Equal(t, float64(100), cold.Value.Booked.InexactFloat64())
	require.NotNil(t, cold.Checkpoint)
	var envelope struct {
		Version int `json:"version"`
	}
	require.NoError(t, json.Unmarshal(cold.Checkpoint.Data, &envelope))
	require.Equal(t, 2, envelope.Version)

	// Then the next calculation can reuse the replacement.
	input.At = input.At.Add(time.Minute)
	warm, err := incremental.CalculateIncremental(t.Context(), input, []rte.Checkpoint{*cold.Checkpoint})
	require.NoError(t, err)
	require.Len(t, source.candidates, 1)
	require.True(t, cold.Checkpoint.At.Equal(source.candidates[0].AsOf))
	require.Nil(t, warm.Checkpoint)
	require.Equal(t, cold.Value, warm.Value)
}
