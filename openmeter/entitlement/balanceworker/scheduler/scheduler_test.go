package scheduler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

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
			require.Zero(t, partition.queue.Len())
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

func TestSchedulerWaitingSeedsCoalesceWhileWorkersAreBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given one occupied worker and another due entitlement waiting for capacity.
		release := make(chan struct{})
		executed := &executionRecorder{}
		s := newTestScheduler(t, 1, func(ctx context.Context, event events.ScheduleRecalculationEvent) error {
			executed.record(event)
			if event.Entitlement.ID == "busy" {
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}

			return nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
		s.ClaimStarted(ctx, claim)
		now := time.Now()
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("busy", now.Add(-time.Hour))}))
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		synctest.Wait()
		waiting := testEvent("waiting", now)
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: waiting}))
		synctest.Wait()

		// When repeated seeds arrive before execution can start, keep one pending occurrence.
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("waiting", now.Add(time.Second))}))
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("waiting", now.Add(-time.Second))}))
		require.Equal(t, []PartitionStats{{Topic: "balance", Pending: 1, Executing: 1}}, s.Stats())
		close(release)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()

		// Then the waiting entitlement runs once at its earliest seeded due time.
		require.Equal(t, []events.ScheduleRecalculationEvent{
			testEvent("busy", now.Add(-time.Hour)),
			testEvent("waiting", now.Add(-time.Second)),
		}, executed.snapshot())
		require.Equal(t, []PartitionStats{{Topic: "balance"}}, s.Stats())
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
		require.Zero(t, oldPartition.queue.Len())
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
		partition := s.partitions[partitionKey{topic: "balance"}]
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
		// Then queued data is released without waiting for Watermill to return.
		require.Empty(t, s.partitions)
		require.Zero(t, partition.queue.Len())
		require.Empty(t, partition.entries)
		s.ClaimStopped(claim)
		cancel()
		require.NoError(t, <-done)
	})
}

func TestSchedulerExecutionFailureDoesNotBlockOtherWork(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "ordinary error", err: errors.New("execution failed")},
		{name: "cyclic error", err: &cyclicCallbackError{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Given an executor that returns an error.
				var calls atomic.Int32
				s := newTestScheduler(t, 1, func(context.Context, events.ScheduleRecalculationEvent) error {
					calls.Add(1)
					return tc.err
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
		})
	}
}

func TestSchedulerValidation(t *testing.T) {
	require.Error(t, (Config{}).Validate())
	require.Error(t, (EnqueueInput{}).Validate())
	s := newTestScheduler(t, 1, func(context.Context, events.ScheduleRecalculationEvent) error { return nil })
	workerConfig := s.config
	for _, workers := range []int{0, -1} {
		workerConfig.Workers = workers
		require.ErrorContains(t, workerConfig.Validate(), "workers must be positive")
	}

	workerConfig.Workers = 8
	require.NoError(t, workerConfig.Validate())

	invalidSize := s.config
	for _, size := range []int{0, -1} {
		invalidSize.MaxQueueSize = size
		require.ErrorContains(t, invalidSize.Validate(), "max queue size must be positive")
	}

	invalidTimeout := s.config
	invalidTimeout.Timeout = 0
	require.ErrorContains(t, invalidTimeout.Validate(), "timeout must be positive")
	invalidTimeout.Timeout = -time.Second
	require.ErrorContains(t, invalidTimeout.Validate(), "timeout must be positive")
	claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
	require.ErrorIs(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("ent", time.Now())}), ErrClaimNotOwned)
	require.Error(t, s.Enqueue(EnqueueInput{Claim: claim}))
}

func TestSchedulerDeduplicationIncludesNamespace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given equal due times, including IDs shared across namespaces and distinct IDs in one namespace.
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
		third := first
		third.Entitlement.ID = "another"

		// When each seed is duplicated, only occurrences within the same namespace coalesce.
		for range 2 {
			require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: first}))
			require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: second}))
			require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: third}))
		}

		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		synctest.Wait()
		require.ElementsMatch(t, []events.ScheduleRecalculationEvent{first, second, third}, executed.snapshot())
		cancel()
		require.NoError(t, <-done)
	})
}

func newTestScheduler(t *testing.T, workers int, execute func(context.Context, events.ScheduleRecalculationEvent) error) *testScheduler {
	t.Helper()
	s, err := New(Config{
		MaxQueueSize: 2_000_000,
		Workers:      workers,
		Timeout:      120 * time.Second,
		MetricMeter:  noop.NewMeterProvider().Meter("test"),
		Logger:       slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)

	return &testScheduler{PeriodicRecalculationScheduler: s, execute: execute}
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

type testScheduler struct {
	*PeriodicRecalculationScheduler
	execute func(context.Context, events.ScheduleRecalculationEvent) error
}

func (s *testScheduler) Run(ctx context.Context) error {
	return s.PeriodicRecalculationScheduler.Run(ctx, s.execute)
}

func TestSchedulerGetOwnedPartitionClaimAndStatsFollowOwnership(t *testing.T) {
	// Given a queue attached to one live claim.
	s := newTestScheduler(t, 1, func(context.Context, events.ScheduleRecalculationEvent) error { return nil })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	claim := kafka.PartitionClaim{Topic: "balance", Partition: 2, ID: 1}
	s.ClaimStarted(ctx, claim)
	current, err := s.GetOwnedPartitionClaim(claim.Topic, claim.Partition)
	require.NoError(t, err)
	require.Equal(t, claim, current)
	require.NoError(t, s.Enqueue(EnqueueInput{Claim: current, Event: testEvent("ent", time.Now().Add(time.Hour))}))
	require.Equal(t, []PartitionStats{{Topic: "balance", Partition: 2, Pending: 1}}, s.Stats())

	// When the session is canceled before its stop notification, neither lookup nor gauges report ownership.
	cancel()
	_, err = s.GetOwnedPartitionClaim(claim.Topic, claim.Partition)
	require.ErrorIs(t, err, ErrClaimNotOwned)
	require.Empty(t, s.Stats())

	// Then a replacement claim rejects a seed bound to the old identity.
	replacement := claim
	replacement.ID++
	s.ClaimStarted(t.Context(), replacement)
	require.ErrorIs(t, s.Enqueue(EnqueueInput{Claim: current, Event: testEvent("old", time.Now())}), ErrClaimNotOwned)
	current, err = s.GetOwnedPartitionClaim(claim.Topic, claim.Partition)
	require.NoError(t, err)
	require.Equal(t, replacement, current)
	require.Equal(t, []PartitionStats{{Topic: "balance", Partition: 2}}, s.Stats())
	s.ClaimStopped(replacement)
}

func TestSchedulerRecalculationTimeoutReleasesWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given one worker and two due jobs, the first waits for its execution deadline.
		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { require.NoError(t, provider.Shutdown(t.Context())) }()
		s, err := New(Config{
			MaxQueueSize: 2_000_000,
			Workers:      1,
			Timeout:      2 * time.Second,
			Logger:       slog.New(slog.DiscardHandler),
			MetricMeter:  provider.Meter("test"),
		})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
		s.ClaimStarted(ctx, claim)
		started := time.Now()
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("slow", started.Add(-time.Second))}))
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("next", started)}))
		expired := make(chan error, 1)
		nextDeadline := make(chan time.Time, 1)
		done := make(chan error, 1)
		go func() {
			done <- s.Run(ctx, func(ctx context.Context, event events.ScheduleRecalculationEvent) error {
				if event.Entitlement.ID == "slow" {
					<-ctx.Done()
					expired <- ctx.Err()

					return ctx.Err()
				}

				deadline, _ := ctx.Deadline()
				nextDeadline <- deadline

				return nil
			})
		}()
		synctest.Wait()
		time.Sleep(2*time.Second - time.Nanosecond)
		synctest.Wait()
		select {
		case err := <-expired:
			t.Fatalf("execution expired before the configured timeout: %v", err)
		default:
		}

		// When the deadline expires, the worker can take the next queued occurrence.
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.ErrorIs(t, <-expired, context.DeadlineExceeded)
		require.Equal(t, started.Add(4*time.Second), <-nextDeadline, "queue waiting must not consume the next execution's budget")
		require.Equal(t, []PartitionStats{{Topic: "balance"}}, s.Stats())

		// Then timeouts are observable separately from claim loss and shutdown cancellation.
		var collected metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(t.Context(), &collected))
		outcomes := make(map[string]int64)
		for _, scope := range collected.ScopeMetrics {
			for _, item := range scope.Metrics {
				if item.Name != "balance_worker.scheduled.executions" {
					continue
				}

				for _, point := range item.Data.(metricdata.Sum[int64]).DataPoints {
					outcome, ok := point.Attributes.Value("outcome")
					require.True(t, ok)
					outcomes[outcome.AsString()] = point.Value
				}
			}
		}

		require.Equal(t, map[string]int64{"timeout": 1, "success": 1}, outcomes)
		cancel()
		require.NoError(t, <-done)
	})
}

type cyclicCallbackError struct{}

func (*cyclicCallbackError) Error() string {
	return "execution failed"
}

func (e *cyclicCallbackError) Unwrap() error {
	return e
}

type privateCallbackError struct {
	secret string
}

func (privateCallbackError) Error() string {
	return "broken calculation"
}

func TestSchedulerPanicReleasesOccurrenceAndContinues(t *testing.T) {
	cases := []struct {
		name       string
		panicValue any
		interrupt  func(context.Context, context.CancelFunc, context.CancelFunc)
		advance    time.Duration
		calls      []string
		outcomes   map[string]int64
	}{
		{
			name:       "error with private fields",
			panicValue: privateCallbackError{secret: "private-panic-secret"},
			interrupt:  func(context.Context, context.CancelFunc, context.CancelFunc) {},
			calls:      []string{"panicking", "next"},
			outcomes:   map[string]int64{"error": 1, "success": 1},
		},
		{
			name:       "panic",
			panicValue: "broken calculation",
			interrupt:  func(context.Context, context.CancelFunc, context.CancelFunc) {},
			calls:      []string{"panicking", "next"},
			outcomes:   map[string]int64{"error": 1, "success": 1},
		},
		{
			name:       "claim canceled before panic",
			panicValue: "broken calculation",
			interrupt:  func(_ context.Context, cancelClaim, _ context.CancelFunc) { cancelClaim() },
			calls:      []string{"panicking", "next"},
			outcomes:   map[string]int64{"error": 1, "success": 1},
		},
		{
			name:       "shutdown before panic",
			panicValue: "broken calculation",
			interrupt: func(ctx context.Context, _, cancelRun context.CancelFunc) {
				cancelRun()
				<-ctx.Done()
			},
			calls:    []string{"panicking"},
			outcomes: map[string]int64{"error": 1},
		},
		{
			name:       "deadline before panic",
			panicValue: "broken calculation",
			interrupt:  func(ctx context.Context, _, _ context.CancelFunc) { <-ctx.Done() },
			advance:    120 * time.Second,
			calls:      []string{"panicking", "next"},
			outcomes:   map[string]int64{"error": 1, "success": 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Given one scheduler worker, a panicking calculation and another due entitlement.
				reader := sdkmetric.NewManualReader()
				provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
				defer func() { require.NoError(t, provider.Shutdown(t.Context())) }()
				var logs bytes.Buffer
				s, err := New(Config{
					MaxQueueSize: 2_000_000,
					Workers:      1,
					Timeout:      120 * time.Second,
					Logger:       slog.New(slog.NewTextHandler(&logs, nil)),
					MetricMeter:  provider.Meter("test"),
				})
				require.NoError(t, err)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				claimCtx, cancelClaim := context.WithCancel(ctx)
				defer cancelClaim()
				claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
				s.ClaimStarted(claimCtx, claim)
				nextClaim := kafka.PartitionClaim{Topic: "balance", Partition: 1, ID: 2}
				s.ClaimStarted(ctx, nextClaim)
				require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("panicking", time.Now().Add(-time.Second))}))
				require.NoError(t, s.Enqueue(EnqueueInput{Claim: nextClaim, Event: testEvent("next", time.Now())}))
				var calls []string
				var failedContext context.Context
				done := make(chan error, 1)

				// When the first callback panics, recovery must be scoped to that calculation.
				go func() {
					done <- s.Run(ctx, func(ctx context.Context, event events.ScheduleRecalculationEvent) error {
						calls = append(calls, event.Entitlement.ID)
						if event.Entitlement.ID == "panicking" {
							failedContext = ctx
							tc.interrupt(ctx, cancelClaim, cancel)
							panic(tc.panicValue)
						}

						return nil
					})
				}()
				synctest.Wait()

				time.Sleep(tc.advance)
				synctest.Wait()

				// Then panic reporting survives cancellation and other owned work can continue.
				require.Equal(t, tc.calls, calls)
				for _, partition := range s.partitions {
					require.Zero(t, partition.queue.Len())
					require.Empty(t, partition.entries)
				}

				require.Error(t, failedContext.Err())
				require.Equal(t, 1, strings.Count(logs.String(), "scheduled entitlement recalculation panicked"))
				require.Contains(t, logs.String(), "level=ERROR")
				require.NotContains(t, logs.String(), "scheduled entitlement recalculation failed")
				require.NotContains(t, logs.String(), "private-panic-secret")
				require.Contains(t, logs.String(), "code.stacktrace=")
				require.Contains(t, logs.String(), "entitlement=")
				require.Contains(t, logs.String(), "recalculate_at=")
				require.Contains(t, logs.String(), "broken calculation")
				require.Contains(t, logs.String(), "runtime/debug.Stack")
				var collected metricdata.ResourceMetrics
				require.NoError(t, reader.Collect(t.Context(), &collected))
				outcomes := make(map[string]int64)
				for _, scope := range collected.ScopeMetrics {
					for _, item := range scope.Metrics {
						if item.Name != "balance_worker.scheduled.executions" {
							continue
						}

						for _, point := range item.Data.(metricdata.Sum[int64]).DataPoints {
							outcome, ok := point.Attributes.Value("outcome")
							require.True(t, ok)
							outcomes[outcome.AsString()] = point.Value
						}
					}
				}

				require.Equal(t, tc.outcomes, outcomes)
				time.Sleep(time.Hour)
				synctest.Wait()
				require.Equal(t, tc.calls, calls, "failed occurrences must not be retried")
				cancel()
				require.NoError(t, <-done)
			})
		})
	}
}

func TestSchedulerQueueLimitEvictsLatestBeforeInsert(t *testing.T) {
	// Given a full queue populated in arbitrary due-time order.
	var logs bytes.Buffer
	s := newTestScheduler(t, 1, func(context.Context, events.ScheduleRecalculationEvent) error { return nil })
	s.config.MaxQueueSize = 5
	s.config.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
	s.ClaimStarted(t.Context(), claim)
	now := time.Now()
	for _, hour := range []int{1, 9, 3, 7, 5} {
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent(fmt.Sprint(hour), now.Add(time.Duration(hour)*time.Hour))}))
	}

	// When a duplicate moves earlier, no entry is evicted and the tree ordering is updated.
	require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("9", now.Add(2*time.Hour))}))
	require.Empty(t, logs.String())
	require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("4", now.Add(4*time.Hour))}))
	partition := s.partitions[partitionKey{topic: "balance"}]
	require.NotContains(t, partition.entries, testEvent("7", now).Entitlement)

	// Even a new later seed is admitted: eviction happens before insertion.
	require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("20", now.Add(20*time.Hour))}))
	require.NotContains(t, partition.entries, testEvent("5", now).Entitlement)
	require.Equal(t, 5, partition.queue.Len())
	require.Len(t, partition.entries, 5)
	require.Equal(t, 1, strings.Count(logs.String(), "scheduled recalculation queue full"))

	// Then only the retained entries execute, in chronological order.
	for _, id := range []string{"1", "9", "3", "4", "20"} {
		job, _ := s.next(now.Add(24 * time.Hour))
		require.NotNil(t, job)
		require.Equal(t, id, job.event.Entitlement.ID)
		s.finish(*job)
	}

	require.Zero(t, partition.queue.Len())
	require.Empty(t, partition.entries)
	// An evicted entitlement can be seeded again; no deduplication entry survives eviction.
	require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("7", now)}))
	job, _ := s.next(now)
	require.NotNil(t, job)
	require.Equal(t, "7", job.event.Entitlement.ID)
	s.finish(*job)
}

func TestSchedulerQueueLimitPreservesRunningWorkAndBoundsFollowup(t *testing.T) {
	// Given one running calculation and a full pending queue.
	s := newTestScheduler(t, 1, func(context.Context, events.ScheduleRecalculationEvent) error { return nil })
	s.config.MaxQueueSize = 2
	claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
	s.ClaimStarted(t.Context(), claim)
	now := time.Now()
	require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("running", now)}))
	running, _ := s.next(now)
	require.NotNil(t, running)
	for _, hour := range []int{1, 2, 4} {
		require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent(fmt.Sprint(hour), now.Add(time.Duration(hour)*time.Hour))}))
	}

	partition := s.partitions[partitionKey{topic: "balance"}]
	require.Same(t, running.entry, partition.entries[running.event.Entitlement])
	require.Equal(t, 2, partition.queue.Len())
	require.Len(t, partition.entries, 3)

	// When a follow-up seed arrives during execution, it must also make room on completion.
	require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent("running", now.Add(3*time.Hour))}))
	s.finish(*running)

	// Then the follow-up replaces the latest pending entry without exceeding the limit.
	require.Equal(t, 2, partition.queue.Len())
	require.Len(t, partition.entries, 2)
	require.NotContains(t, partition.entries, testEvent("4", now).Entitlement)
	for _, id := range []string{"1", "running"} {
		job, _ := s.next(now.Add(24 * time.Hour))
		require.NotNil(t, job)
		require.Equal(t, id, job.event.Entitlement.ID)
		s.finish(*job)
	}

	require.Empty(t, partition.entries)
}

func TestSchedulerQueueLimitWarnsOncePerClaim(t *testing.T) {
	// Given two independently bounded partition queues with equal due times.
	var logs bytes.Buffer
	s := newTestScheduler(t, 1, func(context.Context, events.ScheduleRecalculationEvent) error { return nil })
	s.config.MaxQueueSize = 1
	s.config.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	now := time.Now()
	for _, claim := range []kafka.PartitionClaim{
		{Topic: "balance", Partition: 0, ID: 1},
		{Topic: "balance", Partition: 1, ID: 2},
		{Topic: "balance", Partition: 0, ID: 3},
	} {
		s.ClaimStarted(t.Context(), claim)
		// When each queue overflows repeatedly, only its first eviction warns.
		for _, id := range []string{"first", "second", "third"} {
			require.NoError(t, s.Enqueue(EnqueueInput{Claim: claim, Event: testEvent(id, now)}))
		}

		partition := s.partitions[partitionKey{topic: claim.Topic, partition: claim.Partition}]
		require.Equal(t, 1, partition.queue.Len())
		require.Len(t, partition.entries, 1)
		require.Contains(t, partition.entries, testEvent("third", now).Entitlement)
	}

	// Then each claim warns once, including a new claim for a previously owned partition.
	require.Equal(t, 3, strings.Count(logs.String(), "scheduled recalculation queue full"))
	oldPartition := s.partitions[partitionKey{topic: "balance", partition: 0}]
	s.ClaimStopped(kafka.PartitionClaim{Topic: "balance", ID: 3})
	require.Zero(t, oldPartition.queue.Len())
	require.Empty(t, oldPartition.entries)
}
