package customerbalance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/checkpoint"
	"github.com/openmeterio/openmeter/openmeter/ledger/fbo"
	"github.com/openmeterio/openmeter/pkg/cmpx"
	"github.com/openmeterio/openmeter/pkg/models"
)

// SourceCheckpoint saves a source's signed booked amount and the drop to its
// lowest future balance. Keep a negative minimum even though FBO cannot spend it.
type SourceCheckpoint struct {
	ledger.SourceKey
	Booked      ledger.Balance       `json:"booked"`
	Drawdown    ledger.Balance       `json:"drawdown"`
	FutureCount int                  `json:"futureCount"`
	ExpiresAt   *time.Time           `json:"expiresAt,omitempty"`
	Priority    *int                 `json:"priority,omitempty"`
	Filters     ledger.CreditFilters `json:"filters"`
}

// Before the first future booking takes effect, the append-only schedule can
// only grow. After that boundary, a new booking could replace one in the count.
func (s SourceCheckpoint) canReuseDrawdown(at time.Time, future checkpoint.FutureBookings) bool {
	return s.ExpiresAt != nil && at.Before(*s.ExpiresAt) && s.FutureCount == future.Count
}

func (s *service) readSourceCheckpoints(ctx context.Context, perSource ledger.BalanceBucketQuery, opening *JournalCheckpoint, candidates []JournalCheckpoint) ([]SourceCheckpoint, error) {
	sources, err := s.readBookedSources(ctx, perSource, opening)
	if err != nil {
		return nil, err
	}

	at := *perSource.Filters.AsOf
	future, err := s.CheckpointReader.ListFutureBookings(ctx, checkpoint.FutureBookingsInput{
		AccountID: models.NamespacedID{Namespace: perSource.Namespace, ID: *perSource.Filters.AccountID},
		Route:     perSource.Filters.Route,
		AsOf:      at,
	})
	if err != nil {
		return nil, fmt.Errorf("check future bookings: %w", err)
	}

	// A backdated entry can invalidate the most recent booked opening while
	// leaving its future drawdowns reusable.
	prior := make(map[ledger.SourceKey]SourceCheckpoint)
	if len(candidates) > 0 {
		for _, source := range candidates[0].Sources {
			prior[source.SourceKey] = source
		}
	}

	var dirty []ledger.SourceKey
	for key, schedule := range future {
		source := sources[key]
		source.SourceKey = key
		source.FutureCount, source.ExpiresAt = schedule.Count, schedule.Next
		if saved, ok := prior[key]; ok && saved.canReuseDrawdown(at, schedule) {
			source.Drawdown = saved.Drawdown
			// A future-only source may have no booked movements to carry its route.
			source.Filters, source.Priority = saved.Filters, saved.Priority
		} else {
			dirty = append(dirty, key)
		}

		sources[key] = source
	}

	if err := s.refreshDrawdowns(ctx, perSource, dirty, sources); err != nil {
		return nil, err
	}

	// An empty opening is still reusable for a customer who has no funding.
	result := slices.AppendSeq(make([]SourceCheckpoint, 0, len(sources)), maps.Values(sources))
	slices.SortFunc(result, func(a, b SourceCheckpoint) int {
		if order := cmp.Compare(a.SubAccountID, b.SubAccountID); order != 0 {
			return order
		}

		return cmp.Compare(a.SourceChargeID.OrEmpty(), b.SourceChargeID.OrEmpty())
	})

	return result, nil
}

func (s *service) readBookedSources(ctx context.Context, query ledger.BalanceBucketQuery, opening *JournalCheckpoint) (map[ledger.SourceKey]SourceCheckpoint, error) {
	sources := make(map[ledger.SourceKey]SourceCheckpoint)
	if opening != nil {
		query.BookedAfter = &opening.AsOf
		for _, source := range opening.Sources {
			// Start at the verified booked amounts. Refresh the schedule as of this read.
			sources[source.SourceKey] = SourceCheckpoint{
				SourceKey: source.SourceKey, Booked: source.Booked,
				Filters: source.Filters, Priority: source.Priority,
			}
		}
	}

	movements, err := s.BalanceQuerier.GetBalanceBuckets(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("get booked balances by source: %w", err)
	}

	for _, movement := range movements {
		key := movement.SourceKey()
		source := sources[key]
		source.SourceKey = key
		source.Booked = source.Booked.Add(movement.SettledAmount)
		route := movement.Address.Route().Route()
		source.Filters, source.Priority = route.Filters, route.CreditPriority
		sources[key] = source
	}

	return sources, nil
}

func (s *service) refreshDrawdowns(ctx context.Context, perSource ledger.BalanceBucketQuery, dirty []ledger.SourceKey, sources map[ledger.SourceKey]SourceCheckpoint) error {
	// Only sources with a changed schedule need the ordinary minimum calculation.
	// Limit the number of source predicates in each statement.
	for batch := range slices.Chunk(dirty, 256) {
		minima, err := s.BalanceQuerier.GetMinimumBalanceBuckets(ctx, ledger.MinimumBalanceBucketQuery{
			BalanceBucketQuery:             perSource,
			Sources:                        batch,
			ExcludeFutureAnnotationFilters: fbo.FutureBreakageFilter(),
		})
		if err != nil {
			return fmt.Errorf("get minimum balances by source: %w", err)
		}

		if len(minima) != len(batch) {
			return errors.New("missing minimum balance for a source with future bookings")
		}

		for _, minimum := range minima {
			key := minimum.SourceKey()
			source := sources[key]
			source.Drawdown = source.Booked.Sub(minimum.SettledAmount)
			route := minimum.Address.Route().Route()
			source.Filters, source.Priority = route.Filters, route.CreditPriority
			sources[key] = source
		}
	}

	return nil
}

func (s *service) projectOpening(ctx context.Context, cp JournalCheckpoint, accountID models.NamespacedID, at time.Time) ledgerProjection {
	projection := ledgerProjection{advance: cp.Advance}
	bySubAccount := make(map[string]int)
	for _, source := range cp.Sources {
		projection.bookedFBO = projection.bookedFBO.Add(source.Booked)
		available := s.FBO.SpendableSourceAmount(ctx, fbo.SourceMinimum{
			AccountID: accountID,
			At:        at,
			Source:    source.SourceKey,
			Amount:    source.Booked.Sub(source.Drawdown),
		})
		if available.IsZero() {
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

	return projection
}
