package calculator

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/checkpoint"
	"github.com/openmeterio/openmeter/openmeter/ledger/fbo"
)

// Each source adds a predicate to the minimum balance query, so we read them
// in batches.
const drawdownBatchSize = 256

type readSourcesInput struct {
	// Query selects the FBO account and route, per source. Its AsOf is the
	// new cutoff.
	Query ledger.BalanceBucketQuery

	// Opening has booked amounts that are still correct at its own cutoff.
	// Without one, booked amounts are read from the full history.
	Opening *fboCheckpoint

	// Newest is the latest saved checkpoint, empty if there is none. A backdated
	// posting can make its booked amounts unusable while its drawdowns still hold.
	Newest fboCheckpoint

	// BookedCount is the number of entries booked through the cutoff.
	BookedCount int

	// Future lists the sources that have bookings after the cutoff.
	Future map[ledger.SourceKey]checkpoint.FutureBookings
}

// readSources builds each funding source's booked amount and drawdown at the
// new cutoff, reading from the ledger only what the saved checkpoints can't supply.
func (c *incrementalCalculator) readSources(ctx context.Context, input readSourcesInput) ([]sourceCheckpoint, error) {
	sources := make(sourceSet)
	if err := c.readBooked(ctx, input, sources); err != nil {
		return nil, err
	}

	changed := sources.applySchedules(input)
	if err := c.readDrawdowns(ctx, input.Query, sources, changed); err != nil {
		return nil, err
	}

	return sources.sorted(), nil
}

// readBooked sets each source's booked amount. With an opening it starts from
// the saved amounts and only reads what was booked since.
func (c *incrementalCalculator) readBooked(ctx context.Context, input readSourcesInput, sources sourceSet) error {
	query := input.Query
	if input.Opening != nil {
		for _, saved := range input.Opening.Sources {
			// Carry over the booked amount only. The future schedule is read
			// again at the new cutoff.
			source := sources.get(saved.SourceKey)
			source.Booked = saved.Booked
			source.Filters = saved.Filters
			source.Priority = saved.Priority
		}

		if input.Opening.BookedCount == input.BookedCount {
			return nil
		}

		query.BookedAfter = &input.Opening.At
	}

	buckets, err := c.config.Balances.GetBalanceBuckets(ctx, query)
	if err != nil {
		return fmt.Errorf("get booked balances by source: %w", err)
	}

	for _, bucket := range buckets {
		source := sources.get(bucket.SourceKey())
		source.Booked = source.Booked.Add(bucket.SettledAmount)
		source.setRoute(bucket)
	}

	return nil
}

// readDrawdowns asks the ledger how low each changed source's balance gets
// after the cutoff.
func (c *incrementalCalculator) readDrawdowns(ctx context.Context, query ledger.BalanceBucketQuery, sources sourceSet, changed []ledger.SourceKey) error {
	for batch := range slices.Chunk(changed, drawdownBatchSize) {
		minima, err := c.config.Balances.GetMinimumBalanceBuckets(ctx, ledger.MinimumBalanceBucketQuery{
			BalanceBucketQuery:             query,
			Sources:                        batch,
			ExcludeFutureAnnotationFilters: fbo.FutureBreakageFilter(),
		})
		if err != nil {
			return fmt.Errorf("get minimum balances by source: %w", err)
		}

		if len(minima) != len(batch) {
			return fmt.Errorf("expected a minimum for each of %d sources with future bookings, got %d", len(batch), len(minima))
		}

		for _, minimum := range minima {
			source := sources.get(minimum.SourceKey())
			source.Drawdown = source.Booked.Sub(minimum.SettledAmount)
			source.setRoute(minimum)
		}
	}

	return nil
}

// sourceSet collects the sources of the checkpoint being built.
type sourceSet map[ledger.SourceKey]*sourceCheckpoint

func (s sourceSet) get(key ledger.SourceKey) *sourceCheckpoint {
	source, ok := s[key]
	if !ok {
		source = &sourceCheckpoint{SourceKey: key}
		s[key] = source
	}

	return source
}

// applySchedules records each source's current future bookings and keeps the
// newest saved drawdown where those bookings haven't changed. It returns the
// sources whose drawdown has to be read again.
func (s sourceSet) applySchedules(input readSourcesInput) []ledger.SourceKey {
	saved := make(map[ledger.SourceKey]sourceCheckpoint, len(input.Newest.Sources))
	for _, source := range input.Newest.Sources {
		saved[source.SourceKey] = source
	}

	at := *input.Query.Filters.AsOf

	var changed []ledger.SourceKey
	for key, schedule := range input.Future {
		source := s.get(key)
		source.FutureCount = schedule.Count
		source.NextBooking = schedule.Next

		previous, ok := saved[key]
		if !ok || !previous.sameSchedule(at, schedule) {
			changed = append(changed, key)
			continue
		}

		source.Drawdown = previous.Drawdown
		// A source with only future bookings has no booked bucket to take its
		// route from.
		source.Filters = previous.Filters
		source.Priority = previous.Priority
	}

	return changed
}

func (s sourceSet) sorted() []sourceCheckpoint {
	// Return an empty list, not nil, when there are no sources: the checkpoint
	// is then saved with "sources": [] and stays readable.
	result := make([]sourceCheckpoint, 0, len(s))
	for _, source := range s {
		result = append(result, *source)
	}

	slices.SortFunc(result, func(a, b sourceCheckpoint) int {
		if order := cmp.Compare(a.SubAccountID, b.SubAccountID); order != 0 {
			return order
		}

		return cmp.Compare(a.SourceChargeID.OrEmpty(), b.SourceChargeID.OrEmpty())
	})

	return result
}
