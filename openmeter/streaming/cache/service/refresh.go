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

// Snapshot the resolved attribution and mutable query fields: queued work can
// outlive the request that supplied them, including its database transaction.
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

	// time.Time equality includes its location; normalize keys for queue deduplication.
	key.From = key.From.UTC()

	return &refreshJob{input: input, key: key}
}

type refreshCustomer struct {
	attribution streaming.CustomerUsageAttribution
}

func (c refreshCustomer) GetUsageAttribution() streaming.CustomerUsageAttribution {
	return c.attribution
}

// Close stops queue admission, cancels refreshes and waits before database and
// streaming dependencies are closed. Queued work is best effort, not drained.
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
		// Entitlement reads must not wait for queue capacity. Leave this key
		// eligible for a later request to retry while serving its existing prefix.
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

			// Keep the key reserved through recalculation and cache replacement.
			s.pending.Delete(job.key)
		}
	}
}

// Rebuilds run independently and recheck the record before scanning history.
// Use the application DB context while respecting cancellation of this caller.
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
	buildCtx, cancel := context.WithTimeout(s.ctx, s.refreshTimeout)
	defer cancel()
	stopCancellation := context.AfterFunc(ctx, cancel)
	defer stopCancellation()
	started := time.Now()
	outcome := "skipped"
	defer func() { s.metrics.RecordRefresh(buildCtx, outcome, time.Since(started)) }()

	// A queued job may have waited while another caller refreshed the row.
	// Recheck freshness and bounds before scanning history.
	entry, available := s.getAvailableCache(buildCtx, job.input, job.key)
	if !available {
		if err := buildCtx.Err(); err != nil {
			outcome = "failed"
			return nil, err
		}

		return nil, nil
	}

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
