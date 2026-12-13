package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/openmeterio/openmeter/openmeter/rte"
	rtemetrics "github.com/openmeterio/openmeter/openmeter/rte/metrics"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
)

// Registration pairs a calculator with the store for its key and result types.
type Registration[K rte.Key, Result any] struct {
	Calculator rte.Calculator[K, Result]
	Store      rte.Store[K, Result]
}

func (r Registration[K, Result]) Validate() error {
	var errs []error

	if r.Calculator == nil {
		errs = append(errs, errors.New("calculator is required"))
	}

	if r.Store == nil {
		errs = append(errs, errors.New("store is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type calculation[K rte.Key, Result any] struct {
	metrics      rtemetrics.Calculation
	calculator   rte.Calculator[K, Result]
	store        rte.Store[K, Result]
	publisher    eventbus.Publisher
	updatedEvent func(rte.StoreInput[K, Result]) (rte.CalculationUpdatedEvent, error)

	// Both are set only when the calculator and the store support checkpoints.
	incremental rte.IncrementalCalculator[K, Result]
	checkpoints rte.CheckpointStore[K, Result]
}

func newCalculation[K rte.Key, Result any](r Registration[K, Result], metrics rtemetrics.Calculation, publisher eventbus.Publisher, updatedEvent func(rte.StoreInput[K, Result]) (rte.CalculationUpdatedEvent, error)) *calculation[K, Result] {
	c := &calculation[K, Result]{
		metrics:      metrics,
		calculator:   r.Calculator,
		store:        r.Store,
		publisher:    publisher,
		updatedEvent: updatedEvent,
	}

	incremental, canResume := r.Calculator.(rte.IncrementalCalculator[K, Result])
	checkpoints, canSave := r.Store.(rte.CheckpointStore[K, Result])
	if canResume && canSave {
		c.incremental = incremental
		c.checkpoints = checkpoints
	}

	return c
}

func (c *calculation[K, Result]) Calculate(ctx context.Context, key K) (rte.State[Result], error) {
	return c.calculate(ctx, key, false)
}

func (c *calculation[K, Result]) calculate(ctx context.Context, key K, useCheckpoints bool) (rte.State[Result], error) {
	if err := key.Validate(); err != nil {
		return rte.State[Result]{}, err
	}

	started := time.Now()
	outcome := rtemetrics.CalculationOutcomeFailed
	method := rtemetrics.CalculationMethodFull
	defer func() {
		c.metrics.Calculated(ctx, started, outcome, method)
	}()

	input := rte.CalculateInput[K]{Key: key, At: clock.Now()}
	write, method, err := c.compute(ctx, input, useCheckpoints)
	if err != nil {
		return rte.State[Result]{}, fmt.Errorf("calculate: %w", err)
	}

	updated := false
	state, err := transaction.Run(ctx, c.store, func(ctx context.Context) (rte.State[Result], error) {
		result, err := c.store.Store(ctx, write)
		if err != nil {
			return rte.State[Result]{}, err
		}

		updated = result.Updated
		if updated {
			event, err := c.updatedEvent(rte.StoreInput[K, Result]{Key: key, State: result.State})
			if err != nil {
				return rte.State[Result]{}, err
			}

			if err := c.publisher.Publish(ctx, event); err != nil {
				return rte.State[Result]{}, fmt.Errorf("publish calculation update: %w", err)
			}
		}

		return result.State, nil
	})
	if err == nil {
		outcome = rtemetrics.CalculationOutcomeSuperseded
		if updated {
			outcome = rtemetrics.CalculationOutcomeUpdated
		}
	}

	return state, err
}

// compute runs the calculation and returns what to store. Checkpoints are
// used only when the caller asks for them and this calculation supports them.
func (c *calculation[K, Result]) compute(ctx context.Context, input rte.CalculateInput[K], useCheckpoints bool) (rte.StoreInput[K, Result], rtemetrics.CalculationMethod, error) {
	if useCheckpoints && c.incremental != nil {
		return c.computeIncremental(ctx, input)
	}

	write := rte.StoreInput[K, Result]{Key: input.Key, State: rte.State[Result]{CalculatedAt: input.At}}
	value, err := c.calculator.Calculate(ctx, input)
	write.State.Value = value

	return write, rtemetrics.CalculationMethodFull, err
}

func (c *calculation[K, Result]) computeIncremental(ctx context.Context, input rte.CalculateInput[K]) (rte.StoreInput[K, Result], rtemetrics.CalculationMethod, error) {
	write := rte.StoreInput[K, Result]{Key: input.Key, State: rte.State[Result]{CalculatedAt: input.At}}

	history, err := c.checkpoints.GetCheckpoints(ctx, input.Key)
	if err != nil {
		return write, rtemetrics.CalculationMethodCheckpointMiss, fmt.Errorf("get checkpoints: %w", err)
	}

	candidates := history.Candidates(input.At)
	result, err := c.incremental.CalculateIncremental(ctx, input, candidates)
	method := checkpointMethod(result.Use)
	if err != nil {
		return write, method, err
	}

	write.State.Value = result.Value
	if result.Checkpoint != nil {
		// Put the new checkpoint first so it replaces a saved one for the same
		// time, then apply the same limits as on read.
		next := append(rte.Checkpoints{*result.Checkpoint}, candidates...).Candidates(input.At)
		write.Checkpoints = &next
	}

	return write, method, nil
}

func checkpointMethod(use rte.CheckpointUse) rtemetrics.CalculationMethod {
	switch use {
	case rte.CheckpointUseReused:
		return rtemetrics.CalculationMethodCheckpointHit
	case rte.CheckpointUseAdvanced:
		return rtemetrics.CalculationMethodCheckpointAdvanced
	default:
		return rtemetrics.CalculationMethodCheckpointMiss
	}
}

func (c *calculation[K, Result]) Get(ctx context.Context, key K) (rte.State[Result], error) {
	if err := key.Validate(); err != nil {
		return rte.State[Result]{}, err
	}

	start := time.Now()
	state, err := c.store.Get(ctx, key)
	switch {
	case err == nil:
		c.metrics.Read(ctx, start, rtemetrics.ReadOutcomeHit)
	case models.IsGenericNotFoundError(err):
		c.metrics.Read(ctx, start, rtemetrics.ReadOutcomeMissing)
	default:
		c.metrics.Read(ctx, start, rtemetrics.ReadOutcomeFailed)
	}

	return state, err
}
