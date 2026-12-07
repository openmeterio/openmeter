package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/events"
	"github.com/openmeterio/openmeter/openmeter/watermill/driver/kafka"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestSchedulerDueTimesAndOrdering(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given interleaved partition queues, including one overdue occurrence.
		executed := &executionRecorder{}
		s := newTestScheduler(t, 1, func(_ context.Context, event events.ScheduleRecalculationEvent) error {
			executed.record(event)
			return nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := kafka.PartitionClaim{Topic: "balance", Partition: 0, ID: 1}
		second := kafka.PartitionClaim{Topic: "balance", Partition: 1, ID: 2}
		s.ClaimStarted(ctx, first)
		s.ClaimStarted(ctx, second)
		now := time.Now()
		for _, input := range []EnqueueInput{
			{Claim: first, Event: testEvent("third", now.Add(3*time.Second))},
			{Claim: second, Event: testEvent("first", now.Add(time.Second))},
			{Claim: first, Event: testEvent("second", now.Add(2*time.Second))},
			{Claim: second, Event: testEvent("overdue", now.Add(-time.Hour))},
		} {
			require.NoError(t, s.Enqueue(input))
		}

		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		synctest.Wait()
		require.Equal(t, []events.ScheduleRecalculationEvent{testEvent("overdue", now.Add(-time.Hour))}, executed.snapshot())

		// When time advances, dispatch occurs at the due time, never before it.
		time.Sleep(time.Second - time.Nanosecond)
		synctest.Wait()
		require.Len(t, executed.snapshot(), 1)
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.Len(t, executed.snapshot(), 2)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.Equal(t, []events.ScheduleRecalculationEvent{
			testEvent("overdue", now.Add(-time.Hour)),
			testEvent("first", now.Add(time.Second)),
			testEvent("second", now.Add(2*time.Second)),
			testEvent("third", now.Add(3*time.Second)),
		}, executed.snapshot())

		// Then completed schedules are removed; tomorrow requires another seed.
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		require.Len(t, executed.snapshot(), 4)
		for _, partition := range s.partitions {
			require.Empty(t, partition.entries)
			require.Empty(t, partition.queue)
		}

		cancel()
		require.NoError(t, <-done)
	})
}

func TestSchedulerEarlierSeedWakesTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given an entitlement queued for later, with a timer already waiting.
		executed := &executionRecorder{}
		s := newTestScheduler(t, 1, func(_ context.Context, event events.ScheduleRecalculationEvent) error {
			executed.record(event)
			return nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
		s.ClaimStarted(ctx, claim)
		now := time.Now()
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("ent", now.Add(time.Hour))}))
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		synctest.Wait()

		// When an earlier seed and repeated later seeds arrive, retain the earliest.
		earlier := testEvent("ent", now.Add(time.Minute))
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: earlier}))
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("ent", now.Add(2*time.Hour))}))
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: earlier}))
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()

		// Then the timer was interrupted and the coalesced work executes once.
		require.Equal(t, []events.ScheduleRecalculationEvent{earlier}, executed.snapshot())
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		require.Len(t, executed.snapshot(), 1)
		cancel()
		require.NoError(t, <-done)
	})
}

func TestSchedulerSeedsDuringExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a running occurrence and spare pool capacity.
		release := make(chan struct{}, 2)
		executed := &executionRecorder{}
		s := newTestScheduler(t, 2, func(ctx context.Context, event events.ScheduleRecalculationEvent) error {
			executed.record(event)
			select {
			case <-release:
			case <-ctx.Done():
			}

			return nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
		s.ClaimStarted(ctx, claim)
		now := time.Now()
		first := testEvent("ent", now)
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: first}))
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		synctest.Wait()

		// When duplicates and a later occurrence arrive, preserve just the next earliest.
		for _, due := range []time.Time{now, now.Add(-time.Second), now.Add(20 * time.Second), now.Add(10 * time.Second)} {
			require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("ent", due)}))
		}

		time.Sleep(10 * time.Second)
		synctest.Wait()
		require.Equal(t, []events.ScheduleRecalculationEvent{first}, executed.snapshot(), "same entitlement must not overlap")

		// Then finishing the first callback releases the next occurrence, not its duplicates.
		release <- struct{}{}
		synctest.Wait()
		require.Equal(t, []events.ScheduleRecalculationEvent{first, testEvent("ent", now.Add(10*time.Second))}, executed.snapshot())
		release <- struct{}{}
		synctest.Wait()
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		require.Len(t, executed.snapshot(), 2)
		cancel()
		require.NoError(t, <-done)
	})
}

func TestSchedulerSharedConcurrencyAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given many partitions and entitlements, all due immediately.
		var active, calls atomic.Int32
		cleanupCtx, finishCleanup := context.WithCancel(t.Context())
		defer finishCleanup()
		s := newTestScheduler(t, 4, func(ctx context.Context, _ events.ScheduleRecalculationEvent) error {
			active.Add(1)
			calls.Add(1)
			defer active.Add(-1)
			<-ctx.Done()
			<-cleanupCtx.Done()

			return ctx.Err()
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for partition := range int32(8) {
			claim := kafka.PartitionClaim{Topic: "balance", Partition: partition, ID: uint64(partition + 1)}
			s.ClaimStarted(ctx, claim)
			require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent(fmt.Sprintf("ent-%d", partition), time.Now())}))
		}

		// When the scheduler starts, the pool bounds all partitions together.
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		synctest.Wait()
		require.Equal(t, int32(4), active.Load())
		require.Equal(t, int32(4), calls.Load())

		// Then shutdown cancels callbacks, drops pending work and waits for cleanup.
		cancel()
		synctest.Wait()
		require.Empty(t, done)
		finishCleanup()
		require.NoError(t, <-done)
		require.Zero(t, active.Load())
		require.Equal(t, int32(4), calls.Load())
		require.Empty(t, s.partitions)
		claim := kafka.PartitionClaim{Topic: "balance", ID: 9}
		s.ClaimStarted(t.Context(), claim)
		require.Empty(t, s.partitions, "late starts cannot revive a stopped scheduler")
		require.ErrorIs(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("ent", time.Now())}), ErrSchedulerStopped)
		require.Error(t, s.Run(t.Context()))
	})
}

func TestSchedulerClaimRemovalAndReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given an old claim with pending schedules and an independently retained topic.
		executed := &executionRecorder{}
		s := newTestScheduler(t, 1, func(_ context.Context, event events.ScheduleRecalculationEvent) error {
			executed.record(event)
			return nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		old := kafka.PartitionClaim{Topic: "balance", ID: 1}
		retained := kafka.PartitionClaim{Topic: "other", ID: 2}
		s.ClaimStarted(ctx, old)
		s.ClaimStarted(ctx, retained)
		due := time.Now().Add(time.Second)
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: old, Event: testEvent("discarded", due)}))
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: retained, Event: testEvent("retained", due.Add(time.Second))}))

		// When the partition is reacquired, delayed old start/stop calls must not erase it.
		s.ClaimStopped(old)
		replacement := kafka.PartitionClaim{Topic: "balance", ID: 3}
		s.ClaimStarted(ctx, replacement)
		s.ClaimStarted(ctx, old)
		s.ClaimStopped(old)
		require.ErrorIs(t, s.Enqueue(EnqueueInput{Claim: old, Event: testEvent("stale", due)}), ErrClaimNotOwned)
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: replacement, Event: testEvent("new", due)}))
		// Repeated start notifications do not clear schedules already admitted.
		s.ClaimStarted(ctx, replacement)
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		time.Sleep(2 * time.Second)
		synctest.Wait()

		// Then only the current claim and the retained topic execute.
		require.Equal(t, []events.ScheduleRecalculationEvent{testEvent("new", due), testEvent("retained", due.Add(time.Second))}, executed.snapshot())
		cancel()
		require.NoError(t, <-done)
	})
}

func TestSchedulerRevocationDuringExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given an executing old claim that delays cleanup after cancellation.
		now := time.Now()
		oldDue := now.Add(-time.Minute)
		cleanupCtx, finishCleanup := context.WithCancel(t.Context())
		defer finishCleanup()
		var oldCanceled atomic.Bool
		var calls atomic.Int32
		s := newTestScheduler(t, 2, func(ctx context.Context, event events.ScheduleRecalculationEvent) error {
			calls.Add(1)
			if event.RecalculateAt.Equal(oldDue) {
				<-ctx.Done()
				oldCanceled.Store(true)
				<-cleanupCtx.Done()
			}

			return nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		old := kafka.PartitionClaim{Topic: "balance", ID: 1}
		s.ClaimStarted(ctx, old)
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: old, Event: testEvent("ent", oldDue)}))
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: old, Event: testEvent("discarded", now.Add(time.Hour))}))
		oldPartition := s.partitions[partitionKey{topic: "balance"}]
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		synctest.Wait()

		// When ownership changes, cancel the old execution and discard its queued data.
		replacement := kafka.PartitionClaim{Topic: "balance", ID: 2}
		s.ClaimStarted(ctx, replacement)
		synctest.Wait()
		require.True(t, oldCanceled.Load())
		require.Empty(t, oldPartition.queue)
		require.Empty(t, oldPartition.entries)
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: replacement, Event: testEvent("ent", now.Add(time.Second))}))
		s.ClaimStopped(old)
		finishCleanup()
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()

		// Then late completion of the old callback cannot remove the replacement's entry.
		require.Equal(t, int32(2), calls.Load())
		time.Sleep(time.Hour)
		synctest.Wait()
		require.Equal(t, int32(2), calls.Load())
		cancel()
		require.NoError(t, <-done)
	})
}

func TestSchedulerClaimContextCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given active and queued work under one claim.
		var calls atomic.Int32
		s := newTestScheduler(t, 1, func(ctx context.Context, _ events.ScheduleRecalculationEvent) error {
			calls.Add(1)
			<-ctx.Done()

			return ctx.Err()
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		claimCtx, revoke := context.WithCancel(ctx)
		defer revoke()
		claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
		s.ClaimStarted(claimCtx, claim)
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("running", time.Now())}))
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("future", time.Now().Add(time.Second))}))
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		synctest.Wait()

		// When session cancellation precedes ClaimStopped, admission and execution stop.
		revoke()
		synctest.Wait()
		require.ErrorIs(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("late", time.Now())}), ErrClaimNotOwned)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, int32(1), calls.Load())
		s.ClaimStopped(claim)
		cancel()
		require.NoError(t, <-done)
	})
}

func TestSchedulerExecutionFailureDoesNotBlockOtherWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given an executor that has exhausted its retries and returns an error.
		var calls atomic.Int32
		s := newTestScheduler(t, 1, func(context.Context, events.ScheduleRecalculationEvent) error {
			calls.Add(1)
			return errors.New("execution failed")
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
		s.ClaimStarted(ctx, claim)
		for _, id := range []string{"first", "second"} {
			require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent(id, time.Now())}))
		}

		// When it fails, release the entry and execution slot rather than retrying in a tight loop.
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		synctest.Wait()
		require.Equal(t, int32(2), calls.Load())
		require.Empty(t, s.partitions[partitionKey{topic: "balance"}].entries)
		time.Sleep(time.Hour)
		synctest.Wait()
		require.Equal(t, int32(2), calls.Load())
		cancel()
		require.NoError(t, <-done)
	})
}

func TestSchedulerValidation(t *testing.T) {
	require.Error(t, (Config{}).Validate())
	require.Error(t, (Config{Workers: 5}).Validate())
	require.Error(t, (EnqueueInput{}).Validate())
	s := newTestScheduler(t, 1, func(context.Context, events.ScheduleRecalculationEvent) error { return nil })
	claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
	require.ErrorIs(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("ent", time.Now())}), ErrClaimNotOwned)
	require.Error(t, s.Enqueue(EnqueueInput{Claim: claim}))
}

func TestSchedulerDeduplicationIncludesNamespace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given equal entitlement IDs belonging to different namespaces in one partition.
		executed := &executionRecorder{}
		s := newTestScheduler(t, 1, func(_ context.Context, event events.ScheduleRecalculationEvent) error {
			executed.record(event)
			return nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
		s.ClaimStarted(ctx, claim)
		first := testEvent("ent", time.Now())
		second := first
		second.Entitlement.Namespace = "other"

		// When each seed is duplicated, only occurrences within the same namespace coalesce.
		for range 2 {
			require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: first}))
			require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: second}))
		}

		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		synctest.Wait()
		require.ElementsMatch(t, []events.ScheduleRecalculationEvent{first, second}, executed.snapshot())
		cancel()
		require.NoError(t, <-done)
	})
}

func newTestScheduler(t *testing.T, workers int, execute func(context.Context, events.ScheduleRecalculationEvent) error) *Scheduler {
	t.Helper()
	s, err := New(Config{
		Workers: workers,
		Execute: execute,
		Logger:  slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)

	return s
}

func testEvent(id string, at time.Time) events.ScheduleRecalculationEvent {
	return events.ScheduleRecalculationEvent{
		Entitlement:   models.NamespacedID{Namespace: "test", ID: id},
		RecalculateAt: at,
	}
}

// Timers can wake an executor after a synctest.Wait; protect both recorded writes
// and snapshots instead of relying on fake-clock advancement for synchronization.
type executionRecorder struct {
	mu     sync.Mutex
	events []events.ScheduleRecalculationEvent
}

func (r *executionRecorder) record(event events.ScheduleRecalculationEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *executionRecorder) snapshot() []events.ScheduleRecalculationEvent {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.events)
}
