package balanceworker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/entitlement/snapshot"
	"github.com/openmeterio/openmeter/pkg/models"
)

// calculationLocks coordinates scheduled and Kafka-triggered calculations through
// publication. Sequential scans are fast because only a few balance-worker
// calculations run concurrently. Completed calculations are removed immediately.
type calculationLocks struct {
	mu      sync.Mutex
	ongoing []*ongoingCalculation
}

type ongoingCalculation struct {
	owner       models.NamespacedID
	operation   snapshot.ValueOperationType
	done        chan struct{}
	calculating bool
}

type calculationLockInput struct {
	Entitlement   models.NamespacedID
	Operation     snapshot.ValueOperationType
	SkipIfRunning bool
}

func (i calculationLockInput) Validate() error {
	var errs []error
	if err := i.Entitlement.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("entitlement: %w", err))
	}

	if err := i.Operation.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("operation: %w", err))
	}

	if i.SkipIfRunning && i.Operation != snapshot.ValueOperationUpdate {
		errs = append(errs, errors.New("only periodic updates may skip a running calculation"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type calculationLease struct {
	locks       *calculationLocks
	calculation *ongoingCalculation
}

// A nil lease without an error means a periodic duplicate was skipped. Live
// events, resets, and work following an ongoing reset wait.
func (l *calculationLocks) acquire(ctx context.Context, input calculationLockInput) (*calculationLease, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		result := l.tryAcquire(input)
		if result.lease != nil {
			return result.lease, nil
		}

		if result.skip {
			return nil, nil
		}

		select {
		case <-result.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

type calculationLockAttempt struct {
	lease *calculationLease
	skip  bool
	done  <-chan struct{}
}

func (l *calculationLocks) tryAcquire(input calculationLockInput) calculationLockAttempt {
	l.mu.Lock()
	defer l.mu.Unlock()

	current, _ := lo.Find(l.ongoing, func(calculation *ongoingCalculation) bool {
		return calculation.owner == input.Entitlement
	})
	if current == nil {
		calculation := &ongoingCalculation{
			owner:     input.Entitlement,
			operation: input.Operation,
			done:      make(chan struct{}),
		}
		l.ongoing = append(l.ongoing, calculation)

		return calculationLockAttempt{lease: &calculationLease{locks: l, calculation: calculation}}
	}

	return calculationLockAttempt{
		skip: input.SkipIfRunning && current.calculating && current.operation != snapshot.ValueOperationReset,
		done: current.done,
	}
}

// Filtering an old live event does not satisfy a newer periodic seed. Enable
// skipping only after the owner has passed its notification and watermark checks.
func (l *calculationLease) markCalculating() {
	l.locks.mu.Lock()
	defer l.locks.mu.Unlock()
	l.calculation.calculating = true
}

func (l *calculationLease) release() {
	l.locks.mu.Lock()
	defer l.locks.mu.Unlock()
	if index := slices.Index(l.locks.ongoing, l.calculation); index >= 0 {
		l.locks.ongoing = slices.Delete(l.locks.ongoing, index, index+1)
		close(l.calculation.done)
	}
}
