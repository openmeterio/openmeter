package customerbalance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/fbo"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/cmpx"
	"github.com/openmeterio/openmeter/pkg/models"
)

// JournalCheckpoint holds booked balances before live charges are allocated.
// Each funding source keeps its own future drawdown and next booking, even
// when its signed balance is zero or negative.
type JournalCheckpoint struct {
	Scope          balanceScope              `json:"scope"`
	EntryCount     int                       `json:"entryCount"`
	EffectiveCount int                       `json:"effectiveCount"`
	AsOf           time.Time                 `json:"asOf"`
	NextBooking    *time.Time                `json:"nextBooking,omitempty"`
	Advance        alpacadecimal.Decimal     `json:"advance"`
	Sources        []ledger.SourceCheckpoint `json:"sourceBalances"`
}

type balanceScope struct {
	FBOAccount        string `json:"fboAccount"`
	ReceivableAccount string `json:"receivableAccount"`
	Currency          string `json:"currency"`
	AllFeatures       bool   `json:"allFeatures"`
	Feature           string `json:"feature,omitempty"`
}

func (i GetIncrementalBalanceInput) balanceScope(accounts ledger.CustomerAccounts) (balanceScope, error) {
	// A hydrated custom currency matches its exact persisted precision. Its
	// unhydrated reference is a prefix filter, even for the same currency ID.
	serialize := i.Currency.MarshalText
	if !i.Currency.IsResolved() {
		serialize = i.Currency.MarshalTextPrefix
	}

	currency, err := serialize()
	if err != nil {
		return balanceScope{}, err
	}

	scope := balanceScope{
		FBOAccount:        accounts.FBOAccount.ID().ID,
		ReceivableAccount: accounts.ReceivableAccount.ID().ID,
		Currency:          string(currency),
		AllFeatures:       i.FeatureFilter.IsAbsent(),
	}
	if features := i.FeatureFilter.OrEmpty(); len(features) > 0 {
		scope.Feature = features[0]
	}

	return scope, nil
}

func (cp JournalCheckpoint) matches(scope balanceScope, at time.Time) bool {
	if cp.Scope != scope || cp.Sources == nil || cp.EffectiveCount < 0 || cp.EffectiveCount > cp.EntryCount ||
		cp.AsOf.IsZero() || at.Before(cp.AsOf) {
		return false
	}

	// A missing next booking can only mean all entries are already effective.
	if (cp.NextBooking == nil) != (cp.EffectiveCount == cp.EntryCount) ||
		(cp.NextBooking != nil && !cp.NextBooking.After(cp.AsOf)) {
		return false
	}

	seen := make(map[ledger.SourceKey]struct{}, len(cp.Sources))
	for _, source := range cp.Sources {
		if source.SubAccountID == "" || source.FutureCount < 0 || source.Drawdown.IsNegative() ||
			(source.ExpiresAt == nil) != (source.FutureCount == 0) ||
			(source.ExpiresAt != nil && !source.ExpiresAt.After(cp.AsOf)) ||
			(source.FutureCount == 0 && !source.Drawdown.IsZero()) {
			return false
		}

		if _, duplicate := seen[source.SourceKey]; duplicate {
			return false
		}

		seen[source.SourceKey] = struct{}{}
	}

	return true
}

// Clamp each source before combining capacity on a subaccount. Report whether
// a negative minimum needs the ordinary FBO diagnostic path.
func (cp JournalCheckpoint) projection() (ledgerProjection, bool) {
	projection := ledgerProjection{advance: cp.Advance}
	bySubAccount := make(map[string]int)
	var negativeMinimum bool
	for _, source := range cp.Sources {
		projection.bookedFBO = projection.bookedFBO.Add(source.Booked)
		available := source.Booked.Sub(source.Drawdown)
		if !available.IsPositive() {
			negativeMinimum = negativeMinimum || available.IsNegative()
			continue
		}

		projection.spendableFBO = projection.spendableFBO.Add(available)
		if i, ok := bySubAccount[source.SubAccountID]; ok {
			projection.sources[i].amount = projection.sources[i].amount.Add(available)
			continue
		}

		bySubAccount[source.SubAccountID] = len(projection.sources)
		projection.sources = append(projection.sources, liveBalanceSource{
			cursor: source.SubAccountID,
			route:  ledger.Route{Filters: source.Filters, CreditPriority: source.Priority},
			amount: available,
		})
	}

	slices.SortFunc(projection.sources, cmpx.Compare[liveBalanceSource])

	return projection, negativeMinimum
}

type GetIncrementalBalanceInput struct {
	GetBalanceServiceInput
	// StartedAt sets the opening boundary for this current calculation. Charges
	// and live usage still use their normal current-read semantics.
	StartedAt   time.Time
	Checkpoints []JournalCheckpoint
}

func (i GetIncrementalBalanceInput) Validate() error {
	if i.BalanceQuery.AsOf != nil || i.BalanceQuery.After != nil {
		return models.NewGenericValidationError(errors.New("journal checkpoints require a current balance query"))
	}

	return i.GetBalanceServiceInput.Validate()
}

type GetIncrementalBalanceResult struct {
	Balance    Balance
	Checkpoint *JournalCheckpoint
	Reused     bool
}

// GetIncrementalBalance reuses a verified ledger projection and always reads
// the current charge lifecycle, pending grants and usage through GetBalance's
// allocation path.
func (s *service) GetIncrementalBalance(ctx context.Context, input GetIncrementalBalanceInput) (GetIncrementalBalanceResult, error) {
	if err := input.Validate(); err != nil {
		return GetIncrementalBalanceResult{}, err
	}

	at := input.StartedAt
	if at.IsZero() {
		at = clock.Now()
	}

	query := ledger.BalanceQuery{AsOf: &at}

	accounts, err := s.AccountResolver.GetCustomerAccounts(ctx, input.CustomerID)
	if err != nil {
		return GetIncrementalBalanceResult{}, fmt.Errorf("get customer accounts: %w", err)
	}

	var journal ledger.JournalReader
	if provider, ok := s.BalanceQuerier.(interface{ BalanceJournal() ledger.JournalReader }); ok {
		journal = provider.BalanceJournal()
	}

	if journal == nil {
		projection, err := s.getBalanceSources(ctx, input.GetBalanceServiceInput, accounts, query)
		if err != nil {
			return GetIncrementalBalanceResult{}, err
		}

		value, err := s.applyChargeBalances(ctx, input.GetBalanceServiceInput, projection)

		return GetIncrementalBalanceResult{Balance: value}, err
	}

	scope, err := input.balanceScope(accounts)
	if err != nil {
		return GetIncrementalBalanceResult{}, fmt.Errorf("get journal scope: %w", err)
	}

	entries := ledger.AccountEntryScope{
		Namespace:  input.CustomerID.Namespace,
		AccountIDs: []string{scope.FBOAccount, scope.ReceivableAccount},
	}
	coverageInput := ledger.AccountBookingCoverageInput{AccountEntryScope: entries, AsOf: at}
	candidates := make([]JournalCheckpoint, 0, len(input.Checkpoints))
	var entryCount *int
	for _, cp := range input.Checkpoints {
		if !cp.matches(scope, at) {
			continue
		}

		if cp.NextBooking == nil || at.Before(*cp.NextBooking) {
			if entryCount == nil {
				count, err := journal.CountAccountEntries(ctx, entries)
				if err != nil {
					return GetIncrementalBalanceResult{}, fmt.Errorf("count account entries: %w", err)
				}

				entryCount = &count
			}

			if cp.EntryCount == *entryCount {
				if projection, negativeMinimum := cp.projection(); !negativeMinimum {
					value, err := s.applyChargeBalances(ctx, input.GetBalanceServiceInput, projection)

					return GetIncrementalBalanceResult{Balance: value, Reused: true}, err
				}
			}
		}

		candidates = append(candidates, cp)
		coverageInput.Earlier = append(coverageInput.Earlier, cp.AsOf)
	}

	coverage, err := journal.GetAccountBookingCoverage(ctx, coverageInput)
	if err != nil {
		return GetIncrementalBalanceResult{}, fmt.Errorf("verify journal prefixes: %w", err)
	}

	var previous *JournalCheckpoint
	for i := range candidates {
		// Postings are append-only. An unchanged count behind this boundary
		// proves every posting that makes up the opening amount is still there.
		if candidates[i].EffectiveCount == coverage.EffectiveEarlier[i] {
			previous = &candidates[i]
			break
		}
	}

	checkpoint := JournalCheckpoint{
		Scope: scope, AsOf: at, NextBooking: coverage.NextBooking,
		EntryCount: coverage.EntryCount, EffectiveCount: coverage.EffectiveAtAsOf,
	}

	sourceQuery := ledger.SourceBookingsInput{AccountID: accounts.FBOAccount.ID(), Route: input.bookedRoute(), AsOf: at}
	if previous == nil {
		checkpoint.Advance, err = s.BalanceQuerier.GetAccountBalance(ctx, accounts.ReceivableAccount, input.advanceRoute(), query)
	} else {
		sourceQuery.After = &previous.AsOf
		var movement ledger.Balance
		movement, err = journal.SumAccountMovement(ctx, ledger.AccountMovementInput{
			AccountID: accounts.ReceivableAccount.ID(), Route: input.advanceRoute(), After: previous.AsOf, Through: at,
		})
		checkpoint.Advance = previous.Advance.Add(movement)
	}

	if err != nil {
		return GetIncrementalBalanceResult{}, fmt.Errorf("get advance balance: %w", err)
	}

	checkpoint.Sources, err = readSourceCheckpoints(ctx, journal, sourceQuery, previous, candidates)
	if err != nil {
		return GetIncrementalBalanceResult{}, err
	}

	projection, negativeMinimum := checkpoint.projection()
	if negativeMinimum {
		// FBO owns the metric and diagnostic for a negative per-source minimum.
		projection.spendableFBO, projection.sources, err = s.getSpendableSources(ctx, input.GetBalanceServiceInput, scope.FBOAccount, &at)
		if err != nil {
			return GetIncrementalBalanceResult{}, err
		}
	}

	// A concurrent posting can invalidate the prefix or land between the
	// spendable and booked reads. Retry the full projection at the same cutoff.
	after, err := journal.CountAccountEntries(ctx, entries)
	if err != nil {
		return GetIncrementalBalanceResult{}, fmt.Errorf("recheck account entries: %w", err)
	}

	if after != coverage.EntryCount {
		projection, err = s.getBalanceSources(ctx, input.GetBalanceServiceInput, accounts, query)
		if err != nil {
			return GetIncrementalBalanceResult{}, err
		}

		rechecked, err := journal.CountAccountEntries(ctx, entries)
		if err != nil {
			return GetIncrementalBalanceResult{}, fmt.Errorf("recheck account entries after retry: %w", err)
		}

		if rechecked != after {
			return GetIncrementalBalanceResult{}, errors.New("account entries changed during balance retry")
		}

		value, err := s.applyChargeBalances(ctx, input.GetBalanceServiceInput, projection)

		return GetIncrementalBalanceResult{Balance: value}, err
	}

	value, err := s.applyChargeBalances(ctx, input.GetBalanceServiceInput, projection)

	return GetIncrementalBalanceResult{Balance: value, Checkpoint: &checkpoint, Reused: previous != nil}, err
}

func readSourceCheckpoints(ctx context.Context, journal ledger.JournalReader, query ledger.SourceBookingsInput, previous *JournalCheckpoint, candidates []JournalCheckpoint) ([]ledger.SourceCheckpoint, error) {
	bookings, err := journal.ListSourceBookings(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("get source bookings: %w", err)
	}

	// Only a verified opening can supply booked balances. The newest matching
	// checkpoint may still supply a drawdown even when backdated postings changed
	// the opening balance. Those postings didn't change the future schedule.
	sources := make(map[ledger.SourceKey]ledger.SourceCheckpoint)
	if previous != nil {
		for _, source := range previous.Sources {
			sources[source.SourceKey] = source
		}
	}

	priorDrawdowns := make(map[ledger.SourceKey]ledger.SourceCheckpoint)
	if len(candidates) > 0 {
		for _, source := range candidates[0].Sources {
			priorDrawdowns[source.SourceKey] = source
		}
	}

	var dirty []ledger.SourceKey
	for _, booking := range bookings {
		booking.Booked = booking.Booked.Add(sources[booking.SourceKey].Booked)
		source := ledger.SourceCheckpoint{SourceBooking: booking}
		if booking.FutureCount > 0 {
			if prior, ok := priorDrawdowns[booking.SourceKey]; ok && prior.CanReuseDrawdown(query.AsOf, booking) {
				source.Drawdown = prior.Drawdown
			} else {
				dirty = append(dirty, booking.SourceKey)
			}
		}

		sources[booking.SourceKey] = source
	}

	if len(dirty) > 0 {
		drawdowns, err := journal.GetSourceDrawdowns(ctx, ledger.SourceDrawdownsInput{
			SourceBookingsInput:            query,
			Sources:                        dirty,
			ExcludeFutureAnnotationFilters: fbo.FutureBreakageFilter(),
		})
		if err != nil {
			return nil, fmt.Errorf("get source drawdowns: %w", err)
		}

		for _, key := range dirty {
			drawdown, ok := drawdowns[key]
			if !ok {
				return nil, errors.New("missing drawdown for a source with future bookings")
			}

			source := sources[key]
			source.Drawdown = drawdown
			sources[key] = source
		}
	}

	// Preserve a stable representation across reads and replicas.
	result := make([]ledger.SourceCheckpoint, 0, len(sources))
	for _, source := range sources {
		result = append(result, source)
	}

	slices.SortFunc(result, func(a, b ledger.SourceCheckpoint) int {
		if order := cmp.Compare(a.SubAccountID, b.SubAccountID); order != 0 {
			return order
		}

		return cmp.Compare(a.SourceChargeID.OrEmpty(), b.SourceChargeID.OrEmpty())
	})

	return result, nil
}
