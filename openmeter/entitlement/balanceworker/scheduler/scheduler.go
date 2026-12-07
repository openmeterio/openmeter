package scheduler

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/events"
	"github.com/openmeterio/openmeter/openmeter/watermill/driver/kafka"
	"github.com/openmeterio/openmeter/pkg/models"
)

var (
	ErrClaimNotOwned    = errors.New("partition claim is not owned")
	ErrSchedulerStopped = errors.New("scheduler is stopped")

	_ kafka.PartitionObserver = (*Scheduler)(nil)
	_ models.Validator        = Config{}
	_ models.Validator        = EnqueueInput{}
)

type Config struct {
	// Workers is shared across all partitions owned by this scheduler.
	Workers int
	// Execute owns calculation, publication, timeouts and retries. It must honor
	// cancellation so partition loss and scheduler shutdown can stop its work.
	Execute func(context.Context, events.ScheduleRecalculationEvent) error
	Logger  *slog.Logger
}

func (c Config) Validate() error {
	var errs []error
	if c.Workers < 1 || c.Workers > 4 {
		errs = append(errs, errors.New("workers must be between 1 and 4"))
	}

	if c.Execute == nil {
		errs = append(errs, errors.New("execute is required"))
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

// Scheduler holds disposable schedules for currently owned Kafka partitions.
// Construct one per worker process; Run supplies the shared execution pool.
type Scheduler struct {
	config Config

	mu         sync.Mutex
	partitions map[partitionKey]*partitionQueue
	wake       chan struct{}
	started    bool
	stopped    bool
}

func New(config Config) (*Scheduler, error) {
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("create recalculation scheduler: %w", err)
	}

	return &Scheduler{
		config:     config,
		partitions: make(map[partitionKey]*partitionQueue),
		wake:       make(chan struct{}, 1),
	}, nil
}

func (s *Scheduler) ClaimStarted(ctx context.Context, claim kafka.PartitionClaim) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || ctx.Err() != nil {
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
	s.partitions[key] = &partitionQueue{
		claim:   claim,
		ctx:     claimCtx,
		cancel:  cancel,
		entries: make(map[models.NamespacedID]*recalculation),
	}
	s.notify()
}

func (s *Scheduler) ClaimStopped(claim kafka.PartitionClaim) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := partitionKey{topic: claim.Topic, partition: claim.Partition}
	if partition := s.partitions[key]; partition != nil && partition.claim.ID == claim.ID {
		partition.stop()
		delete(s.partitions, key)
		s.notify()
	}
}

// Enqueue never waits for a due time or an execution slot. For a queued entitlement,
// the earliest seed wins so a later seed cannot postpone overdue work.
func (s *Scheduler) Enqueue(input EnqueueInput) error {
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

	if entry := partition.entries[input.Event.Entitlement]; entry != nil {
		if entry.inFlight {
			// Coalesce repeats of the running occurrence, but retain an earlier
			// candidate for the next occurrence until the running callback finishes.
			if input.Event.RecalculateAt.After(entry.event.RecalculateAt) &&
				(entry.next == nil || input.Event.RecalculateAt.Before(entry.next.RecalculateAt)) {
				entry.next = &input.Event
			}

			return nil
		}

		if input.Event.RecalculateAt.Before(entry.event.RecalculateAt) {
			entry.event = input.Event
			heap.Fix(&partition.queue, entry.index)
			if entry.index == 0 {
				s.notify()
			}
		}

		return nil
	}

	entry := &recalculation{event: input.Event}
	partition.entries[input.Event.Entitlement] = entry
	heap.Push(&partition.queue, entry)
	// Later entries cannot change the dispatcher's next wakeup. Avoid waking it
	// for every entitlement in a periodic seed batch.
	if entry.index == 0 {
		s.notify()
	}

	return nil
}

// Run may be called once. Cancellation discards schedules, cancels executions and
// waits for the execution callbacks to return. It does not drain future work.
func (s *Scheduler) Run(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("scheduler has already started")
	}

	s.started = true
	s.mu.Unlock()

	jobs := make(chan scheduledJob)
	var workers sync.WaitGroup
	for range s.config.Workers {
		workers.Add(1)
		go s.work(ctx, jobs, &workers)
	}

	s.dispatch(ctx, jobs)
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

func (s *Scheduler) dispatch(ctx context.Context, jobs chan<- scheduledJob) {
	for ctx.Err() == nil {
		job, delay := s.next(time.Now())
		if job != nil {
			select {
			case jobs <- *job:
			case <-job.partition.ctx.Done():
				s.finish(*job)
			case <-ctx.Done():
				return
			}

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

// next compares only partition heads; the heaps keep the cost independent of the
// total entitlement count. A negative delay means no partition has queued work.
func (s *Scheduler) next(now time.Time) (*scheduledJob, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var earliest *partitionQueue
	for _, partition := range s.partitions {
		if partition.ctx.Err() != nil || len(partition.queue) == 0 {
			continue
		}

		if earliest == nil || partition.queue[0].event.RecalculateAt.Before(earliest.queue[0].event.RecalculateAt) {
			earliest = partition
		}
	}

	if earliest == nil {
		return nil, -1
	}

	delay := earliest.queue[0].event.RecalculateAt.Sub(now)
	if delay > 0 {
		return nil, delay
	}

	entry := heap.Pop(&earliest.queue).(*recalculation)
	entry.inFlight = true

	return &scheduledJob{partition: earliest, entry: entry, event: entry.event}, 0
}

func (s *Scheduler) work(ctx context.Context, jobs <-chan scheduledJob, workers *sync.WaitGroup) {
	defer workers.Done()
	for job := range jobs {
		// Both process shutdown and claim loss cancel execution. Never retain the
		// Kafka seed message's context: it ends when that seed is acknowledged.
		executionCtx, cancel := context.WithCancel(job.partition.ctx)
		stop := context.AfterFunc(ctx, cancel)
		if ctx.Err() == nil && executionCtx.Err() == nil {
			if err := s.config.Execute(executionCtx, job.event); err != nil && executionCtx.Err() == nil {
				s.config.Logger.WarnContext(executionCtx, "scheduled entitlement recalculation failed",
					"error", err, "entitlement", job.event.Entitlement, "recalculate_at", job.event.RecalculateAt)
			}
		}

		stop()
		cancel()
		s.finish(job)
	}
}

func (s *Scheduler) finish(job scheduledJob) {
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
		heap.Push(&partition.queue, job.entry)
	} else {
		delete(partition.entries, job.event.Entitlement)
	}

	s.notify()
}

func (s *Scheduler) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
