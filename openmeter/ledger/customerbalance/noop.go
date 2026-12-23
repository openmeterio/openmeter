package customerbalance

import (
	"context"

	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/openmeter/currencies"
)

type noopBalance struct{}

var _ Balance = noopBalance{}

func (noopBalance) Booked() alpacadecimal.Decimal {
	return alpacadecimal.Zero
}

func (noopBalance) Spendable() alpacadecimal.Decimal {
	return alpacadecimal.Zero
}

func (noopBalance) Live() alpacadecimal.Decimal {
	return alpacadecimal.Zero
}

func (noopBalance) Pending() alpacadecimal.Decimal {
	return alpacadecimal.Zero
}

type NoopService struct{}

var _ Service = NoopService{}

func (s NoopService) GetBalances(ctx context.Context, input GetBalancesInput) ([]BalanceByCurrency, error) {
	refs, err := s.GetBalanceCurrencies(ctx, input)
	if err != nil {
		return nil, err
	}

	balances := make([]BalanceByCurrency, 0, len(refs))
	for _, ref := range refs {
		balances = append(balances, BalanceByCurrency{Currency: ref.GetCode(), Balance: noopBalance{}})
	}

	return balances, nil
}

func (NoopService) GetBalance(context.Context, GetBalanceServiceInput) (Balance, error) {
	return noopBalance{}, nil
}

func (NoopService) CalculateBalanceFromLedger(context.Context, CalculateBalanceFromLedgerInput) (Balance, error) {
	return noopBalance{}, nil
}

func (NoopService) GetBookedBalance(context.Context, GetBalanceServiceInput) (alpacadecimal.Decimal, error) {
	return alpacadecimal.Zero, nil
}

func (NoopService) ListCreditTransactions(context.Context, ListCreditTransactionsInput) (ListCreditTransactionsResult, error) {
	return ListCreditTransactionsResult{}, nil
}

func (NoopService) GetBalanceCurrencies(_ context.Context, input GetBalanceCurrenciesInput) ([]currencies.CurrencyReference, error) {
	references := make([]currencies.CurrencyReference, 0, len(input.Currencies.Codes))
	for _, code := range dedupeCurrencies(input.Currencies.Codes) {
		if code.IsFiat() {
			references = append(references, currencies.NewCurrencyReference(code))
		}
	}

	return references, nil
}

func NewNoopService() Service {
	return NoopService{}
}
