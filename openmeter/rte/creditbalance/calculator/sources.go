package calculator

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/checkpoint"
	"github.com/openmeterio/openmeter/openmeter/ledger/fbo"
)

func (c *incrementalCalculator) readSources(ctx context.Context, query ledger.BalanceBucketQuery, opening *fboCheckpoint, candidates []fboCheckpoint, future map[ledger.SourceKey]checkpoint.FutureBookings, bookedCount int) ([]sourceCheckpoint, error) {
	sources := make(map[ledger.SourceKey]sourceCheckpoint)
	if opening != nil {
		for _, saved := range opening.Sources {
			// Future commitments are checked separately at the new cutoff.
			sources[saved.SourceKey] = sourceCheckpoint{
				SourceKey: saved.SourceKey, Booked: saved.Booked, Filters: saved.Filters, Priority: saved.Priority,
			}
		}
	}

	if opening == nil || opening.BookedCount != bookedCount {
		movements := query
		if opening != nil {
			movements.BookedAfter = &opening.At
		}

		buckets, err := c.config.Balances.GetBalanceBuckets(ctx, movements)
		if err != nil {
			return nil, fmt.Errorf("get booked balances by source: %w", err)
		}

		for _, bucket := range buckets {
			key := bucket.SourceKey()
			source := sources[key]
			source.SourceKey = key
			source.Booked = source.Booked.Add(bucket.SettledAmount)
			route := bucket.Address.Route().Route()
			source.Filters, source.Priority = route.Filters, route.CreditPriority
			sources[key] = source
		}
	}

	// A backdated posting may invalidate an opening's booked amount while its
	// future drawdown remains reusable.
	prior := make(map[ledger.SourceKey]sourceCheckpoint)
	if len(candidates) != 0 {
		for _, saved := range candidates[0].Sources {
			prior[saved.SourceKey] = saved
		}
	}

	var dirty []ledger.SourceKey
	for key, schedule := range future {
		source := sources[key]
		source.SourceKey = key
		source.FutureCount, source.NextBooking = schedule.Count, schedule.Next
		if saved, ok := prior[key]; ok && saved.sameSchedule(*query.Filters.AsOf, schedule) {
			source.Drawdown = saved.Drawdown
			// A future-only source has no booked movement to carry its route.
			source.Filters, source.Priority = saved.Filters, saved.Priority
		} else {
			dirty = append(dirty, key)
		}

		sources[key] = source
	}

	for batch := range slices.Chunk(dirty, 256) {
		minima, err := c.config.Balances.GetMinimumBalanceBuckets(ctx, ledger.MinimumBalanceBucketQuery{
			BalanceBucketQuery:             query,
			Sources:                        batch,
			ExcludeFutureAnnotationFilters: fbo.FutureBreakageFilter(),
		})
		if err != nil {
			return nil, fmt.Errorf("get minimum balances by source: %w", err)
		}

		if len(minima) != len(batch) {
			return nil, fmt.Errorf("expected a minimum for each of %d sources with future bookings, got %d", len(batch), len(minima))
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

	// Empty portfolios must round-trip as a valid opening as well.
	result := slices.AppendSeq(make([]sourceCheckpoint, 0, len(sources)), maps.Values(sources))
	slices.SortFunc(result, func(a, b sourceCheckpoint) int {
		if order := cmp.Compare(a.SubAccountID, b.SubAccountID); order != 0 {
			return order
		}

		return cmp.Compare(a.SourceChargeID.OrEmpty(), b.SourceChargeID.OrEmpty())
	})

	return result, nil
}
