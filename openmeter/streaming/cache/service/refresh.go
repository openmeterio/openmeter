package service

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	"github.com/openmeterio/openmeter/pkg/clock"
)

type refreshJob struct {
	input cache.QueryMeterInput
	key   cache.Key
}

// Copy the customer's subjects and mutable query fields. A queued refresh can
// run after the request finishes or changes those values.
func newRefreshJob(input cache.QueryMeterInput, key cache.Key) *refreshJob {
	input.Params = input.Params.Clone()
	input.Meter.GroupBy = maps.Clone(input.Meter.GroupBy)
	if input.Meter.EventFrom != nil {
		input.Meter.EventFrom = lo.ToPtr(*input.Meter.EventFrom)
	}

	if input.Meter.ValueProperty != nil {
		input.Meter.ValueProperty = lo.ToPtr(*input.Meter.ValueProperty)
	}

	input.Params.FilterCustomer = lo.Map(input.Params.FilterCustomer, func(customer streaming.Customer, _ int) streaming.Customer {
		attribution := customer.GetUsageAttribution()
		attribution.SubjectKeys = slices.Clone(attribution.SubjectKeys)
		if attribution.Key != nil {
			attribution.Key = lo.ToPtr(*attribution.Key)
		}

		return refreshCustomer{attribution}
	})

	// Use UTC so equivalent start times cannot enqueue duplicate refreshes.
	key.From = key.From.UTC()

	return &refreshJob{input: input, key: key}
}

type refreshCustomer struct {
	attribution streaming.CustomerUsageAttribution
}

func (c refreshCustomer) GetUsageAttribution() streaming.CustomerUsageAttribution {
	return c.attribution
}

// Close rejects new refreshes, cancels active ones and waits for them to stop
// before callers close the database and streaming connector. Waiting jobs are discarded.
func (s *Service) Close() {
	if s == nil {
		return
	}

	s.lifecycleMu.Lock()
	s.closed = true
	s.cancel()
	s.lifecycleMu.Unlock()
	s.workers.Wait()
	s.builds.Wait()
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	for len(s.queue) > 0 {
		<-s.queue
		s.metrics.RecordQueueDepth(s.ctx, -1)
	}

	s.pending.Clear()
}

func (s *Service) enqueueRefresh(ctx context.Context, input cache.QueryMeterInput, key cache.Key) {
	job := newRefreshJob(input, key)
	s.lifecycleMu.RLock()
	defer s.lifecycleMu.RUnlock()
	if s.closed || s.ctx.Err() != nil {
		s.metrics.RecordRefreshQueue(ctx, "stopped")
		return
	}

	if _, exists := s.pending.LoadOrStore(job.key, struct{}{}); exists {
		s.metrics.RecordRefreshQueue(ctx, "duplicate")
		return
	}

	s.metrics.RecordQueueDepth(ctx, 1)
	select {
	case s.queue <- job:
		s.metrics.RecordRefreshQueue(ctx, "queued")
	default:
		// A full queue must not delay entitlement reads. Use the existing cache entry
		// and let a later request enqueue its refresh.
		s.pending.Delete(job.key)
		s.metrics.RecordQueueDepth(ctx, -1)
		s.metrics.RecordRefreshQueue(ctx, "full")
	}
}

func (s *Service) runRefreshWorker() {
	for s.ctx.Err() == nil {
		select {
		case <-s.ctx.Done():
			return
		case job := <-s.queue:
			s.metrics.RecordQueueDepth(s.ctx, -1)
			_, err := s.rebuild(s.ctx, job)
			if err != nil && s.ctx.Err() == nil {
				s.logger.WarnContext(s.ctx, "background usage cache refresh failed", "error", err)
			}

			// Allow another refresh for this key only after the database write finishes.
			s.pending.Delete(job.key)
		}
	}
}

// rebuild keeps the caller's context so initial builds share its database
// transaction. Workers pass the service context so queued jobs can outlive requests.
func (s *Service) rebuild(ctx context.Context, job *refreshJob) (*cache.Entry, error) {
	s.lifecycleMu.RLock()
	if s.closed || s.ctx.Err() != nil {
		s.lifecycleMu.RUnlock()
		return nil, context.Canceled
	}

	// Close uses the same lock to prevent new builds before waiting for them.
	s.builds.Add(1)
	s.lifecycleMu.RUnlock()
	defer s.builds.Done()
	buildCtx, cancel := context.WithTimeout(ctx, s.refreshTimeout)
	defer cancel()
	stopShutdownCancellation := context.AfterFunc(s.ctx, cancel)
	defer stopShutdownCancellation()
	started := time.Now()
	outcome := "skipped"
	defer func() { s.metrics.RecordRefresh(buildCtx, outcome, time.Since(started)) }()

	// A queued job may have waited while another caller refreshed the row.
	// Recheck freshness and bounds before scanning history.
	lookup := s.getAvailableCache(buildCtx, job.input, job.key)
	if !lookup.Available {
		if err := buildCtx.Err(); err != nil {
			outcome = "failed"
			return nil, err
		}

		// A synchronous caller records the bypass in queryWithCache. Background
		// jobs skip this entry without counting a user query that never happened.
		return lookup.Entry, nil
	}

	entry := lookup.Entry
	if s.isEntryFresh(entry, clock.Now()) {
		return entry, nil
	}

	outcome = "success"
	rebuilt, err := s.refresh(buildCtx, job.input, job.key, entry)
	if err != nil {
		outcome = "failed"
		return nil, fmt.Errorf("rebuild usage cache: %w", err)
	}

	return rebuilt, nil
}
