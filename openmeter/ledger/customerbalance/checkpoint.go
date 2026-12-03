package customerbalance

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/checkpoint"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/models"
)

// JournalCheckpoint holds booked balances before live charges are allocated.
// Each funding source keeps its own future drawdown and next booking, even
// when its signed balance is zero or negative.
type JournalCheckpoint struct {
	Scope          balanceScope          `json:"scope"`
	EntryCount     int                   `json:"entryCount"`
	EffectiveCount int                   `json:"effectiveCount"`
	AsOf           time.Time             `json:"asOf"`
	NextBooking    *time.Time            `json:"nextBooking,omitempty"`
	Advance        alpacadecimal.Decimal `json:"advance"`
	Sources        []SourceCheckpoint    `json:"sourceBalances"`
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

	scope, err := input.balanceScope(accounts)
	if err != nil {
		return GetIncrementalBalanceResult{}, fmt.Errorf("get journal scope: %w", err)
	}

	entries := checkpoint.AccountEntryScope{
		Namespace:  input.CustomerID.Namespace,
		AccountIDs: []string{scope.FBOAccount, scope.ReceivableAccount},
	}
	coverageInput := checkpoint.AccountBookingCoverageInput{AccountEntryScope: entries, AsOf: at}
	candidates := make([]JournalCheckpoint, 0, len(input.Checkpoints))
	var entryCount *int
	for _, cp := range input.Checkpoints {
		if !cp.matches(scope, at) {
			continue
		}

		if cp.NextBooking == nil || at.Before(*cp.NextBooking) {
			if entryCount == nil {
				count, err := s.CheckpointReader.CountAccountEntries(ctx, entries)
				if err != nil {
					return GetIncrementalBalanceResult{}, fmt.Errorf("count account entries: %w", err)
				}

				entryCount = &count
			}

			if cp.EntryCount == *entryCount {
				projection, _ := cp.projection()
				value, err := s.applyChargeBalances(ctx, input.GetBalanceServiceInput, projection)

				return GetIncrementalBalanceResult{Balance: value, Reused: true}, err
			}
		}

		candidates = append(candidates, cp)
		coverageInput.Earlier = append(coverageInput.Earlier, cp.AsOf)
	}

	coverage, err := s.CheckpointReader.GetAccountBookingCoverage(ctx, coverageInput)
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

	nextOpening := JournalCheckpoint{
		Scope: scope, AsOf: at, NextBooking: coverage.NextBooking,
		EntryCount: coverage.EntryCount, EffectiveCount: coverage.EffectiveAtAsOf,
	}

	nextOpening.Advance, err = s.BalanceQuerier.GetAccountBalance(ctx, accounts.ReceivableAccount, input.advanceRoute(), query)
	if err != nil {
		return GetIncrementalBalanceResult{}, fmt.Errorf("get advance balance: %w", err)
	}

	perSource := ledger.BalanceBucketQuery{
		Namespace: input.CustomerID.Namespace,
		Filters:   ledger.Filters{AccountID: &scope.FBOAccount, Route: input.bookedRoute(), AsOf: &at},
		GroupBy:   []string{ledger.BalanceBucketGroupBySourceChargeID},
	}
	nextOpening.Sources, err = s.readSourceCheckpoints(ctx, perSource, previous, candidates)
	if err != nil {
		return GetIncrementalBalanceResult{}, err
	}

	projection, hasNegativeMinimum := nextOpening.projection()
	if hasNegativeMinimum {
		// When a rebuilt source appears overdrawn, use FBO's ledger read for
		// the spendable balance. It reports the source before excluding it.
		projection.spendableFBO, projection.sources, err = s.getSpendableSources(ctx, input.GetBalanceServiceInput, scope.FBOAccount, &at)
		if err != nil {
			return GetIncrementalBalanceResult{}, err
		}
	}

	// A concurrent posting can invalidate the prefix or land between the
	// spendable and booked reads. Retry the full projection at the same cutoff.
	after, err := s.CheckpointReader.CountAccountEntries(ctx, entries)
	if err != nil {
		return GetIncrementalBalanceResult{}, fmt.Errorf("recheck account entries: %w", err)
	}

	if after != coverage.EntryCount {
		projection, err := s.getBalanceSources(ctx, input.GetBalanceServiceInput, accounts, query)
		if err != nil {
			return GetIncrementalBalanceResult{}, err
		}

		rechecked, err := s.CheckpointReader.CountAccountEntries(ctx, entries)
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

	return GetIncrementalBalanceResult{Balance: value, Checkpoint: &nextOpening, Reused: previous != nil}, err
}
