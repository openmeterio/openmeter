package balanceworker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/scheduler"
	"github.com/openmeterio/openmeter/openmeter/entitlement/snapshot"
	"github.com/openmeterio/openmeter/pkg/models"
)

// calculationLocks coordinates scheduled and Kafka-triggered calculations through
// publication. Sequential scans are fast because only a few balance-worker
// calculations run concurrently. Entries are removed after the calculation and
// its waiting callers finish.
type calculationLocks struct {
	mu      sync.Mutex
	ongoing []*ongoingCalculation
}

// Waiting callers keep the entry alive between releasing and acquiring a lease.
type ongoingCalculation struct {
	owner       models.NamespacedID
	holder      *calculationLease
	waiters     int
	liveWaiters int
}

type calculationLockInput struct {
	Entitlement models.NamespacedID
	Operation   snapshot.ValueOperationType
	Source      EventSource
}

func (i calculationLockInput) Validate() error {
	var errs []error
	if err := i.Entitlement.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("entitlement: %w", err))
	}

	if err := i.Operation.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("operation: %w", err))
	}

	if err := i.Source.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("source: %w", err))
	}

	if i.Source == EventSourcePeriodicRecalculation && i.Operation != snapshot.ValueOperationUpdate {
		errs = append(errs, errors.New("periodic recalculations must use the update operation"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type calculationLease struct {
	locks       *calculationLocks
	calculation *ongoingCalculation
	ctx         context.Context
	done        chan struct{}
	source      EventSource
	operation   snapshot.ValueOperationType
	calculating bool
	// Only periodic calculations can be canceled by another caller.
	cancel context.CancelCauseFunc
}

// A nil lease without an error means an actual current-state calculation made
// periodic work redundant. Waiting live work instead preempts periodic callers.
// Live events cancel periodic holders, then wait for their cleanup to finish;
// live events never cancel one another, and periodic work waits for resets.
func (l *calculationLocks) acquire(ctx context.Context, input calculationLockInput) (*calculationLease, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	current, _ := lo.Find(l.ongoing, func(calculation *ongoingCalculation) bool {
		return calculation.owner == input.Entitlement
	})
	if current == nil {
		current = &ongoingCalculation{owner: input.Entitlement}
		l.ongoing = append(l.ongoing, current)
	}

	isTriggeredByLiveEvent := input.Source == EventSourceLive
	current.waiters++
	if isTriggeredByLiveEvent {
		current.liveWaiters++
	}

	defer func() {
		// Every return holds mu, including cancellation after waiting below.
		current.waiters--
		if isTriggeredByLiveEvent {
			current.liveWaiters--
		}

		l.removeIdle(current)
	}()

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		holder := current.holder
		switch {
		case !isTriggeredByLiveEvent && current.liveWaiters > 0:
			// Give waiting live events priority, even if the previous holder has
			// already released its lease and a periodic seed gets here first.
			return nil, scheduler.ErrRecalculationPreempted

		case holder == nil:
			// Take ownership until calculation, publication, and watermark
			// recording finish. Only periodic work can be canceled by live events.
			lease := &calculationLease{
				locks:       l,
				calculation: current,
				ctx:         ctx,
				done:        make(chan struct{}),
				source:      input.Source,
				operation:   input.Operation,
			}
			if input.Source == EventSourcePeriodicRecalculation {
				lease.ctx, lease.cancel = context.WithCancelCause(ctx)
			}

			current.holder = lease

			return lease, nil

		case isTriggeredByLiveEvent && holder.source == EventSourcePeriodicRecalculation:
			// Ask the periodic calculation to stop. The live event must still
			// wait for it to finish before starting its own calculation.
			holder.cancel(scheduler.ErrRecalculationPreempted)

		case !isTriggeredByLiveEvent && holder.calculating &&
			holder.operation != snapshot.ValueOperationReset && holder.ctx.Err() == nil:
			// An ongoing current-balance calculation satisfies this periodic seed.
			// A reset's period-start snapshot or canceled work cannot replace it.
			return nil, nil

		default:
			// Wait for live work, resets, filtering, or canceled work to finish.
		}

		l.mu.Unlock()
		select {
		case <-holder.done:
		case <-ctx.Done():
		}

		l.mu.Lock()
	}
}

// Call with mu held. Waiting callers still use this entry after the holder exits.
func (l *calculationLocks) removeIdle(current *ongoingCalculation) {
	if current.holder != nil || current.waiters > 0 {
		return
	}

	if index := slices.Index(l.ongoing, current); index >= 0 {
		l.ongoing = slices.Delete(l.ongoing, index, index+1)
	}
}

// Filtering an old live event does not satisfy a newer periodic seed. Enable
// skipping only after the owner has passed its notification and watermark checks.
func (l *calculationLease) markCalculating() {
	l.locks.mu.Lock()
	defer l.locks.mu.Unlock()
	l.calculating = true
}

func (l *calculationLease) release() {
	l.locks.mu.Lock()
	defer l.locks.mu.Unlock()
	if l.cancel != nil {
		l.cancel(nil)
	}

	l.calculation.holder = nil
	close(l.done)
	l.locks.removeIdle(l.calculation)
}
