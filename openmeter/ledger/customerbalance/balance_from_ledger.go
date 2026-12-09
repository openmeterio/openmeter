package customerbalance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/pkg/models"
)

// CalculateBalanceFromLedgerInput supplies the ledger amounts for the same
// customer, currency, feature scope and booking time as the balance request.
type CalculateBalanceFromLedgerInput struct {
	GetBalanceServiceInput
	BookedFBO ledger.Balance
	// Advance is signed receivable debt. It can take the customer's total below zero.
	Advance          ledger.Balance
	SpendableSources []SpendableSource
}

func (i CalculateBalanceFromLedgerInput) Validate() error {
	var errs []error
	if err := i.GetBalanceServiceInput.Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.BalanceQuery.After != nil {
		errs = append(errs, errors.New("transaction cursors are only supported for booked balance queries"))
	}

	for index, source := range i.SpendableSources {
		if err := source.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("spendable source %d: %w", index, err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// CalculateBalanceFromLedger applies charge and pending-grant state to ledger
// amounts supplied by the caller. Live allocation consumes a copy of the sources.
func (s *service) CalculateBalanceFromLedger(ctx context.Context, input CalculateBalanceFromLedgerInput) (Balance, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	input.SpendableSources = slices.Clone(input.SpendableSources)

	return s.calculateBalanceFromLedger(ctx, input)
}

func (s *service) calculateBalanceFromLedger(ctx context.Context, input CalculateBalanceFromLedgerInput) (Balance, error) {
	result := balance{booked: input.BookedFBO.Add(input.Advance), spendable: input.Advance}
	for _, source := range input.SpendableSources {
		result.spendable = result.spendable.Add(source.Amount)
	}

	read := input.charges
	if read == nil {
		read = newBalanceChargeRead(input.BalanceQuery.AsOf, []currencies.CurrencyReference{input.Currency})
	}

	live := alpacadecimal.Zero
	// Open-charge state is only available as a current projection. Historical
	// queries return zero instead of mixing current impacts with a past ledger
	// balance that never represented one coherent point in time.
	if input.BalanceQuery.AsOf == nil {
		items, err := read.liveImpacts(ctx, s, input.CustomerID, normalizeFeatureFilter(input.FeatureFilter))
		if err != nil {
			return nil, fmt.Errorf("get charge live balance impacts: %w", err)
		}

		// Apply unbooked usage against credit that collection could still consume.
		var impacts []Impact
		for _, item := range items {
			if currencyReferenceMatches(item.currency, input.Currency) {
				impacts = append(impacts, item.impact)
			}
		}

		slices.SortStableFunc(input.SpendableSources, SpendableSource.compare)
		live = s.balanceCalculator.CalculateLiveBalanceFromSources(result.spendable, input.SpendableSources, impacts)
	}

	grants, err := read.pendingGrants(ctx, s, input.CustomerID, normalizeFeatureFilter(input.FeatureFilter))
	if err != nil {
		return nil, fmt.Errorf("get pending grant amount: %w", err)
	}

	result.live = live
	for _, grant := range grants {
		if currencyReferenceMatches(grant.Intent.Currency.Reference(), input.Currency) {
			result.pending = result.pending.Add(grant.Intent.CreditAmount)
		}
	}

	return result, nil
}

// SpendableSource carries the capacity FBO makes available for a subaccount.
// Filters determine which charges may use it. CreditPriority orders eligible sources.
type SpendableSource struct {
	SubAccountID   string
	Filters        ledger.CreditFilters
	CreditPriority *int
	Amount         ledger.Balance
}

func (s SpendableSource) Validate() error {
	var errs []error
	if s.SubAccountID == "" {
		errs = append(errs, errors.New("subaccount ID is required"))
	}

	if s.Amount.IsNegative() {
		errs = append(errs, errors.New("spendable amount must not be negative"))
	}

	if err := s.Filters.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("credit filters: %w", err))
	}

	if s.CreditPriority != nil {
		if err := ledger.ValidateCreditPriority(*s.CreditPriority); err != nil {
			errs = append(errs, fmt.Errorf("credit priority: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// compare keeps the source walk aligned with collection order. This matters for
// live balance because source amounts are consumed in-memory as impacts are
// applied, so a shared unrestricted source exhausted by one impact must not be
// counted again for a later impact.
func (s SpendableSource) compare(other SpendableSource) int {
	if c := cmp.Compare(lo.FromPtrOr(s.CreditPriority, ledger.DefaultCustomerFBOPriority), lo.FromPtrOr(other.CreditPriority, ledger.DefaultCustomerFBOPriority)); c != 0 {
		return c
	}

	leftRestricted := !s.Filters.IsEmpty()
	rightRestricted := !other.Filters.IsEmpty()
	if leftRestricted != rightRestricted {
		if leftRestricted {
			return -1
		}

		return 1
	}

	return cmp.Compare(s.SubAccountID, other.SubAccountID)
}
