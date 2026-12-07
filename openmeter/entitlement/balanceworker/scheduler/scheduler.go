package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/google/btree"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/semaphore"

	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/events"
	"github.com/openmeterio/openmeter/openmeter/watermill/driver/kafka"
	"github.com/openmeterio/openmeter/pkg/log"
	"github.com/openmeterio/openmeter/pkg/models"
)

const (
	recalculationOutcomeSuccess   = "success"
	recalculationOutcomeError     = "error"
	recalculationOutcomePreempted = "preempted"
	recalculationOutcomeCanceled  = "canceled"
	recalculationOutcomeTimeout   = "timeout"
)

var (
	// ErrRecalculationPreempted tells the scheduler that live work canceled this
	// disposable occurrence. Count it separately without warning or retrying.
	ErrRecalculationPreempted = errors.New("periodic recalculation preempted by live work")
	ErrClaimNotOwned          = errors.New("partition claim is not owned")
	ErrSchedulerStopped       = errors.New("scheduler is stopped")

	errRecalculationPanicked = errors.New("scheduled recalculation panicked")

	_ kafka.PartitionObserver = (*PeriodicRecalculationScheduler)(nil)
	_ models.Validator        = Config{}
	_ models.Validator        = EnqueueInput{}
)

type Config struct {
	// Workers is the total number of recalculations that can run across all partitions.
	Workers int
	// MaxQueueSize limits pending recalculations per partition; running jobs are excluded.
	MaxQueueSize int
	// Timeout limits each recalculation, including time spent waiting for a calculation lock.
	Timeout     time.Duration
	Logger      *slog.Logger
	MetricMeter metric.Meter
}

func (c Config) Validate() error {
	var errs []error
	if c.MaxQueueSize <= 0 {
		errs = append(errs, errors.New("max queue size must be positive"))
	}

	if c.Timeout <= 0 {
		errs = append(errs, errors.New("timeout must be positive"))
	}

	if c.MetricMeter == nil {
		errs = append(errs, errors.New("metric meter is required"))
	}

	if c.Workers < 1 || c.Workers > 4 {
		errs = append(errs, errors.New("workers must be between 1 and 4"))
	}

	if c.Logger == nil {
		errs = append(errs, errors.New("logger is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type EnqueueInput struct {
	Claim kafka.PartitionClaim
	Event events.ScheduleRecalculationEvent
}

func (i EnqueueInput) Validate() error {
	var errs []error
	if i.Claim.Topic == "" || i.Claim.Partition < 0 || i.Claim.ID == 0 {
		errs = append(errs, errors.New("a valid partition claim is required"))
	}

	if err := i.Event.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("event: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// PeriodicRecalculationScheduler keeps pending recalculations in memory for the
// Kafka partitions assigned to this worker. Losing a partition drops its pending work.
type PeriodicRecalculationScheduler struct {
	config  Config
	metrics metrics

	mu         sync.Mutex
	partitions map[partitionKey]*partitionQueue
	wake       chan struct{}
	started    bool
	stopped    bool
}

func New(config Config) (*PeriodicRecalculationScheduler, error) {
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("create recalculation scheduler: %w", err)
	}

	metrics, err := newMetrics(config.MetricMeter)
	if err != nil {
		return nil, fmt.Errorf("create scheduler metrics: %w", err)
	}

	return &PeriodicRecalculationScheduler{
		config:     config,
		metrics:    metrics,
		partitions: make(map[partitionKey]*partitionQueue),
		wake:       make(chan struct{}, 1),
	}, nil
}

func (s *PeriodicRecalculationScheduler) ClaimStarted(ctx context.Context, claim kafka.PartitionClaim) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}

	if err := ctx.Err(); err != nil {
		s.config.Logger.WarnContext(ctx, "ignoring scheduled recalculation claim with canceled context",
			"error", err, "topic", claim.Topic, "partition", claim.Partition, "claim_id", claim.ID)

		return
	}

	key := partitionKey{topic: claim.Topic, partition: claim.Partition}
	if previous := s.partitions[key]; previous != nil {
		// IDs increase within the process. A delayed or repeated start must not
		// replace a newer claim's queue.
		if previous.claim.ID >= claim.ID {
			return
		}

		previous.stop()
	}

	claimCtx, cancel := context.WithCancel(ctx)
	// Watermill can still be waiting for acknowledgement after session cancellation.
	// Release pending schedules then, without waiting for ConsumeClaim to return.
	context.AfterFunc(claimCtx, func() { s.ClaimStopped(claim) })
	s.partitions[key] = &partitionQueue{
		claim:   claim,
		ctx:     claimCtx,
		cancel:  cancel,
		queue:   btree.NewG(recalculationTreeDegree, (*recalculation).less),
		entries: make(map[models.NamespacedID]*recalculation),
	}
	s.notify()
}

func (s *PeriodicRecalculationScheduler) ClaimStopped(claim kafka.PartitionClaim) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := partitionKey{topic: claim.Topic, partition: claim.Partition}
	if partition := s.partitions[key]; partition != nil && partition.claim.ID == claim.ID {
		partition.stop()
		delete(s.partitions, key)
		s.notify()
	}
}

// Enqueue adds a recalculation without waiting for it to run. If the entitlement
// is already queued, keep the earlier due time so repeated messages cannot delay it.
func (s *PeriodicRecalculationScheduler) Enqueue(input EnqueueInput) error {
	if err := input.Validate(); err != nil {
		return fmt.Errorf("enqueue recalculation: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return ErrSchedulerStopped
	}

	partition := s.partitions[partitionKey{topic: input.Claim.Topic, partition: input.Claim.Partition}]
	if partition == nil || partition.claim.ID != input.Claim.ID || partition.ctx.Err() != nil {
		return ErrClaimNotOwned
	}

	s.metrics.seeds.Add(partition.ctx, 1)

	if entry := partition.entries[input.Event.Entitlement]; entry != nil {
		if entry.inFlight {
			// Ignore duplicates of the running recalculation. For later schedules,
			// keep the earliest due time and run it after the current calculation finishes.
			if input.Event.RecalculateAt.After(entry.event.RecalculateAt) &&
				(entry.next == nil || input.Event.RecalculateAt.Before(entry.next.RecalculateAt)) {
				entry.next = &input.Event
			}

			return nil
		}

		if input.Event.RecalculateAt.Before(entry.event.RecalculateAt) {
			// Remove the old ordering key before changing its due time.
			partition.queue.Delete(entry)
			entry.event = input.Event
			partition.queue.ReplaceOrInsert(entry)
			if first, _ := partition.queue.Min(); first == entry {
				s.notify()
			}
		}

		return nil
	}

	entry := &recalculation{event: input.Event}
	s.enqueuePending(partition, entry)
	// Wake the dispatcher only when the next due time changes. A seed batch can
	// contain many entitlements that are scheduled for later.
	if first, _ := partition.queue.Min(); first == entry {
		s.notify()
	}

	return nil
}

// enqueuePending makes room before admitting new work, including a follow-up
// seed saved during a running calculation. Evicted seeds rely on a later seed run.
// The caller holds s.mu.
func (s *PeriodicRecalculationScheduler) enqueuePending(partition *partitionQueue, entry *recalculation) {
	for partition.queue.Len() >= s.config.MaxQueueSize {
		if !partition.warnedQueueFull {
			s.config.Logger.WarnContext(partition.ctx, "scheduled recalculation queue full; dropping latest-due entries",
				"topic", partition.claim.Topic, "partition", partition.claim.Partition, "max_queue_size", s.config.MaxQueueSize)
			partition.warnedQueueFull = true
		}

		evicted, _ := partition.queue.DeleteMax()
		delete(partition.entries, evicted.event.Entitlement)
	}

	partition.entries[entry.event.Entitlement] = entry
	partition.queue.ReplaceOrInsert(entry)
}

// Run starts the worker pool and waits for shutdown. Call it once per scheduler.
// On cancellation it drops pending work and waits for running calculations to stop.
// The execute callback calculates and publishes the balance once,
// and must stop when its context is canceled.
func (s *PeriodicRecalculationScheduler) Run(ctx context.Context, execute func(context.Context, events.ScheduleRecalculationEvent) error) error {
	if execute == nil {
		return errors.New("execute is required")
	}

	registration, err := s.metrics.observe(s.config.MetricMeter, s)
	if err != nil {
		return err
	}

	defer func() {
		if err := registration.Unregister(); err != nil {
			s.config.Logger.WarnContext(ctx, "unregister scheduled recalculation metrics", "error", err)
		}
	}()

	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("scheduler has already started")
	}

	s.started = true
	s.mu.Unlock()

	jobs := make(chan scheduledJob)
	workerSlots := semaphore.NewWeighted(int64(s.config.Workers))
	var workers sync.WaitGroup
	for range s.config.Workers {
		workers.Add(1)
		go s.work(ctx, jobs, workerSlots, &workers, execute)
	}

	s.dispatch(ctx, jobs, workerSlots)
	s.mu.Lock()
	s.stopped = true
	for _, partition := range s.partitions {
		partition.stop()
	}

	clear(s.partitions)
	s.mu.Unlock()
	close(jobs)
	workers.Wait()

	return nil
}

type scheduledJob struct {
	partition *partitionQueue
	entry     *recalculation
	event     events.ScheduleRecalculationEvent
}

func (s *PeriodicRecalculationScheduler) dispatch(ctx context.Context, jobs chan<- scheduledJob, workerSlots *semaphore.Weighted) {
	for ctx.Err() == nil {
		// Keep seeds pending and coalescible until a worker slot is available.
		if err := workerSlots.Acquire(ctx, 1); err != nil {
			return
		}

		delay, jobSelected := func() (time.Duration, bool) {
			handedOff := false
			defer func() {
				// After handoff, the worker owns the slot until the calculation finishes.
				if !handedOff {
					workerSlots.Release(1)
				}
			}()

			job, delay := s.next(time.Now())
			if job == nil {
				return delay, false
			}

			select {
			case jobs <- *job:
				handedOff = true
			case <-job.partition.ctx.Done():
				s.finish(*job)
			case <-ctx.Done():
			}

			return 0, true
		}()
		if jobSelected {
			continue
		}

		var timer *time.Timer
		var due <-chan time.Time
		if delay >= 0 {
			timer = time.NewTimer(delay)
			due = timer.C
		}

		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-due:
		}

		if timer != nil {
			timer.Stop()
		}
	}
}

// next checks the earliest recalculation in each partition, without scanning all
// queued entitlements. A negative delay means there is no pending work.
func (s *PeriodicRecalculationScheduler) next(now time.Time) (*scheduledJob, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var earliest *partitionQueue
	var first *recalculation
	for _, partition := range s.partitions {
		if partition.ctx.Err() != nil || partition.queue.Len() == 0 {
			continue
		}

		candidate, _ := partition.queue.Min()
		if first == nil || candidate.event.RecalculateAt.Before(first.event.RecalculateAt) {
			earliest = partition
			first = candidate
		}
	}

	if earliest == nil {
		return nil, -1
	}

	delay := first.event.RecalculateAt.Sub(now)
	if delay > 0 {
		return nil, delay
	}

	entry, _ := earliest.queue.DeleteMin()
	entry.inFlight = true

	return &scheduledJob{partition: earliest, entry: entry, event: entry.event}, 0
}

func (s *PeriodicRecalculationScheduler) work(ctx context.Context, jobs <-chan scheduledJob, workerSlots *semaphore.Weighted, workers *sync.WaitGroup, execute func(context.Context, events.ScheduleRecalculationEvent) error) {
	defer workers.Done()
	for job := range jobs {
		// Give this recalculation its own deadline. Losing the partition or stopping
		// the worker cancels it sooner. The original Kafka message context cannot be
		// used here because acknowledging the scheduling message cancels it.
		executionCtx, cancel := context.WithTimeout(job.partition.ctx, s.config.Timeout)
		stop := context.AfterFunc(ctx, cancel)
		if ctx.Err() == nil && executionCtx.Err() == nil {
			started := time.Now()
			s.metrics.lateness.Record(executionCtx, max(0, started.Sub(job.event.RecalculateAt).Seconds()))
			outcome := recalculationOutcomeSuccess
			if err := s.executeRecalculation(executionCtx, job.event, execute); err != nil {
				// Cancellation must not hide a panic or replace its failure metric.
				switch {
				case err == errRecalculationPanicked:
					outcome = recalculationOutcomeError
				case errors.Is(err, ErrRecalculationPreempted):
					outcome = recalculationOutcomePreempted
				case ctx.Err() == nil && job.partition.ctx.Err() == nil && errors.Is(executionCtx.Err(), context.DeadlineExceeded):
					outcome = recalculationOutcomeTimeout
				case executionCtx.Err() != nil:
					outcome = recalculationOutcomeCanceled
				default:
					outcome = recalculationOutcomeError
				}

				switch {
				case err == errRecalculationPanicked:
					// executeRecalculation already logged the panic with its stack trace.
				case outcome == recalculationOutcomeError || outcome == recalculationOutcomeTimeout:
					s.config.Logger.WarnContext(executionCtx, "scheduled entitlement recalculation failed",
						"error", err, "entitlement", job.event.Entitlement, "recalculate_at", job.event.RecalculateAt)
				}
			}

			attributes := metric.WithAttributes(attribute.String("outcome", outcome))
			s.metrics.executions.Add(executionCtx, 1, attributes)
			s.metrics.duration.Record(executionCtx, time.Since(started).Seconds(), attributes)
		}

		stop()
		cancel()
		s.finish(job)
		workerSlots.Release(1)
	}
}

// Recover per calculation so a panic releases the occurrence and the worker
// can process the next entitlement. Failed occurrences are not retried.
func (s *PeriodicRecalculationScheduler) executeRecalculation(ctx context.Context, event events.ScheduleRecalculationEvent, execute func(context.Context, events.ScheduleRecalculationEvent) error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			s.config.Logger.ErrorContext(ctx, "scheduled entitlement recalculation panicked",
				"error", fmt.Sprintf("%v", recovered), log.OTelCodeStackTrace, string(debug.Stack()),
				"entitlement", event.Entitlement, "recalculate_at", event.RecalculateAt)
			err = errRecalculationPanicked
		}
	}()

	return execute(ctx, event)
}

func (s *PeriodicRecalculationScheduler) finish(job scheduledJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	claim := job.partition.claim
	partition := s.partitions[partitionKey{topic: claim.Topic, partition: claim.Partition}]
	if partition != job.partition {
		return
	}

	if job.entry.next != nil && partition.ctx.Err() == nil {
		job.entry.event = *job.entry.next
		job.entry.next = nil
		job.entry.inFlight = false
		s.enqueuePending(partition, job.entry)
	} else {
		delete(partition.entries, job.event.Entitlement)
	}

	s.notify()
}

func (s *PeriodicRecalculationScheduler) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// GetOwnedPartitionClaim returns the claim this worker holds for the partition.
// Pass it to Enqueue, which rejects it if ownership changes in the meantime.
func (s *PeriodicRecalculationScheduler) GetOwnedPartitionClaim(topic string, partition int32) (kafka.PartitionClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	queue := s.partitions[partitionKey{topic: topic, partition: partition}]
	if s.stopped || queue == nil || queue.ctx.Err() != nil {
		return kafka.PartitionClaim{}, ErrClaimNotOwned
	}

	return queue.claim, nil
}

type PartitionStats struct {
	Topic     string
	Partition int32
	Pending   int
	Executing int
}

// Stats reports queue sizes for each owned partition without scanning its entitlements.
func (s *PeriodicRecalculationScheduler) Stats() []PartitionStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	stats := make([]PartitionStats, 0, len(s.partitions))
	for key, partition := range s.partitions {
		if partition.ctx.Err() != nil {
			continue
		}

		stats = append(stats, PartitionStats{
			Topic:     key.topic,
			Partition: key.partition,
			Pending:   partition.queue.Len(),
			Executing: len(partition.entries) - partition.queue.Len(),
		})
	}

	return stats
}

// RecordBusySkip counts periodic recalculations skipped because the same
// entitlement is already being calculated. Other skips use the existing filter metrics.
func (s *PeriodicRecalculationScheduler) RecordBusySkip(ctx context.Context) {
	s.metrics.busySkips.Add(ctx, 1)
}
