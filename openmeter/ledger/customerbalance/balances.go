package customerbalance

import (
	"context"
	"fmt"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
)

// Collection updates the ledger and the outstanding charge in one commit.
// Load both sides together, then release the connection before querying usage.
func (s *service) GetBalances(ctx context.Context, input GetBalancesInput) ([]BalanceByCurrency, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	read := newBalanceChargeRead(input.AsOf, nil)
	discover := len(input.Currencies.Codes) == 0
	var refs []currencies.CurrencyReference
	loaded := make(map[string]CalculateBalanceFromLedgerInput)
	err := transaction.RunWithNoValue(ctx, s.BalanceSnapshot, func(ctx context.Context) error {
		accounts, err := s.AccountResolver.GetCustomerAccounts(ctx, input.CustomerID)
		if err != nil {
			return fmt.Errorf("get customer accounts: %w", err)
		}

		ledgerRead := balanceLedgerRead{service: s, accounts: accounts, at: read.at}
		if discover {
			refs, err = ledgerRead.currencies(ctx, nil)
		} else {
			refs, err = ledgerRead.requestedCurrencies(ctx, dedupeCurrencies(input.Currencies.Codes))
		}

		if err != nil {
			return err
		}

		if !discover {
			read.currencies = refs
		}

		if err := read.load(ctx, s, input); err != nil {
			return err
		}

		candidates := refs
		if discover {
			candidates, err = read.candidateCurrencies(refs)
			if err != nil {
				return err
			}
		}

		for _, ref := range candidates {
			request := GetBalanceServiceInput{
				CustomerID:    input.CustomerID,
				Currency:      ref,
				FeatureFilter: normalizeFeatureFilter(input.FeatureFilter),
				BalanceQuery:  ledger.BalanceQuery{AsOf: input.AsOf},
			}

			values, err := ledgerRead.balance(ctx, request)
			if err != nil {
				return err
			}

			loaded[ref.IdentityKey()] = values
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	if err := read.rate(ctx, s, input); err != nil {
		return nil, err
	}

	if discover {
		refs = read.visibleCurrencies(refs)
	}

	balances := make([]BalanceByCurrency, 0, len(refs))
	for _, ref := range refs {
		values, ok := loaded[ref.IdentityKey()]
		if !ok {
			return nil, fmt.Errorf("missing ledger inputs for %s", ref.GetCode())
		}

		balances = append(balances, BalanceByCurrency{
			Currency:         ref.GetCode(),
			CustomCurrencyID: ref.CustomCurrencyID,
			Balance:          s.calculateBalanceFromLedger(values, read),
		})
	}

	return balances, nil
}

// A credit-only charge can introduce a currency even without funds. Read
// these candidates in the snapshot, then decide which rows to show after rating.
func (r *balanceChargeRead) candidateCurrencies(refs []currencies.CurrencyReference) ([]currencies.CurrencyReference, error) {
	refs = r.withPendingCurrencies(refs)
	for _, item := range r.eligible {
		mode, err := item.charge.SettlementMode()
		if err != nil {
			return nil, err
		}

		if mode != productcatalog.CreditOnlySettlementMode {
			continue
		}

		refs = append(refs, item.currency)
	}

	return lo.UniqBy(refs, currencies.CurrencyReference.IdentityKey), nil
}

func (r *balanceChargeRead) withPendingCurrencies(refs []currencies.CurrencyReference) []currencies.CurrencyReference {
	for _, grant := range r.pending {
		refs = append(refs, grant.Intent.Currency.Reference())
	}

	return refs
}

func (r *balanceChargeRead) visibleCurrencies(refs []currencies.CurrencyReference) []currencies.CurrencyReference {
	refs = r.withPendingCurrencies(refs)
	for _, item := range r.live {
		if item.impact.UnboundedAmount().IsPositive() {
			refs = append(refs, item.currency)
		}
	}

	return lo.UniqBy(refs, currencies.CurrencyReference.IdentityKey)
}
