package credit

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/samber/lo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/engine"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/syncx"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type ResetUsageForOwnerParams struct {
	At              time.Time
	RetainAnchor    bool
	PreserveOverage bool
}

// Generic connector for balance related operations.
type BalanceConnector interface {
	// GetBalanceAt returns the result of the engine.Run at a given time.
	// It tries to minimize execution cost by calculating from the latest valid snapshot, thus the length of the returned history WILL NOT be deterministic.
	GetBalanceAt(ctx context.Context, ownerID models.NamespacedID, at time.Time) (engine.RunResult, error)
	// GetBalanceForPeriod returns the result of the engine.Run for the provided period.
	// The returned history will exactly match the provided period.
	GetBalanceForPeriod(ctx context.Context, ownerID models.NamespacedID, period timeutil.ClosedPeriod) (engine.RunResult, error)
	// ResetUsageForOwner returns the snapshot persisted for the new period.
	// A point read can spend preserved overage against grants activating at the reset.
	ResetUsageForOwner(ctx context.Context, ownerID models.NamespacedID, params ResetUsageForOwnerParams) (balanceAfterReset *balance.Snapshot, err error)
	// GetLastValidSnapshotAt fetches the last valid snapshot for an owner.
	GetLastValidSnapshotAt(ctx context.Context, owner models.NamespacedID, at time.Time) (balance.Snapshot, error)
}

var _ BalanceConnector = &connector{}

type skipBalanceSnapshotWrite struct{}

// WithoutBalanceSnapshotWrites lets a shadow reader reuse existing snapshots without
// taking the owner lock or saving checkpoints that would change later production reads.
// It also permits usage cache reads while preventing cache creation and refresh.
func WithoutBalanceSnapshotWrites(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipBalanceSnapshotWrite{}, true)
}

// GetBalanceSinceSnapshot returns the result of the engine.Run since a given snapshot.
func (m *connector) getBalanceSinceSnapshot(ctx context.Context, owner grant.Owner, snap balance.Snapshot, at time.Time) (engine.RunResult, error) {
	ownerID := owner.NamespacedID
	ctx, span := m.Tracer.Start(ctx, "credit.GetBalanceSinceSnapshot", cTrace.WithOwner(ownerID), trace.WithAttributes(attribute.String("at", at.String())))
	defer span.End()

	var def engine.RunResult
	m.Logger.Debug("getting balance of owner since snapshot", "owner", ownerID.ID, "since", snap.At, "at", at)

	period := timeutil.ClosedPeriod{
		From: snap.At,
		To:   at,
	}

	// get all usage resets between queryied period
	resetTimesInclusive, err := m.OwnerConnector.GetResetTimelineInclusive(ctx, ownerID, period)
	if err != nil {
		return def, fmt.Errorf("failed to get reset times between %s and %s for owner %s: %w", period.From, period.To, ownerID.ID, err)
	}

	// get all relevant grants
	grants, err := m.listActiveGrantsBetween(ctx, ownerID, period.From, period.To)
	if err != nil {
		return def, fmt.Errorf("failed to list active grants at %s for owner %s: %w", at, ownerID.ID, err)
	}

	// These grants might not be present in the starting balance so lets fill them
	// This is only possible in case the grant becomes active exactly at the start of the current period
	m.populateBalanceSnapshotWithMissingGrantsActiveAt(&snap, grants, period.From)

	// A saved snapshot must be computed from source usage, so phases ending at or
	// before the snapshot cutoff bypass the usage cache. The cutoff costs a period
	// lookup: resolve it at most once, and only when a phase cannot be decided without it.
	var (
		snapshotNotAfter func(context.Context) (time.Time, error)
		sourceUsageOnly  func(context.Context, time.Time) (bool, error)
		// End of the earliest phase that may have used the cache. No snapshot is
		// saved at or after it, whatever the decisions below predicted.
		cachedPhaseEnd time.Time
	)

	if ctx.Value(skipBalanceSnapshotWrite{}) != true && owner.Meter.Aggregation != meter.MeterAggregationLatest {
		now := clock.Now()
		snapshotNotAfter = syncx.OnceValues(func(ctx context.Context) (time.Time, error) {
			periodStart, err := m.OwnerConnector.GetUsagePeriodStartAt(ctx, ownerID, at)
			if err != nil {
				return time.Time{}, fmt.Errorf("failed to get usage period start at %s for owner %s: %w", at, ownerID.ID, err)
			}

			return m.getSnapshotNotAfter(periodStart, now), nil
		})

		// The cutoff is the later of the grace cutoff and the usage period start.
		graceCutoff := m.getSnapshotNotAfter(time.Time{}, now)

		// A read ending on a reset, grant activity change or recurrence gets a zero-length final
		// segment, so a snapshot can be saved at the query time itself. Otherwise
		// nothing follows the phase ending there and it cannot feed a snapshot.
		terminalSegmentAtQueryEnd := slices.ContainsFunc(resetTimesInclusive.GetTimes(), func(reset time.Time) bool {
			return reset.Equal(at)
		}) || slices.ContainsFunc(grants, func(g grant.Grant) bool {
			return g.ChangesActivityAt(at) || grantRecursAt(g, at)
		})

		sourceUsageOnly = func(ctx context.Context, phaseEnd time.Time) (bool, error) {
			sourceOnly := !phaseEnd.After(graceCutoff)

			if phaseEnd.Equal(at) && !terminalSegmentAtQueryEnd {
				sourceOnly = false
			} else if !sourceOnly {
				notAfter, err := snapshotNotAfter(ctx)
				if err != nil {
					return false, err
				}

				sourceOnly = !phaseEnd.After(notAfter)
			}

			if !sourceOnly && (cachedPhaseEnd.IsZero() || phaseEnd.Before(cachedPhaseEnd)) {
				cachedPhaseEnd = phaseEnd
			}

			return sourceOnly, nil
		}
	}

	eng, err := m.buildEngineForOwner(ctx, buildEngineForOwnerParams{
		usageCachePolicy:      cache.CachePolicyEnabled,
		sourceUsageOnly:       sourceUsageOnly,
		owner:                 owner,
		queryBounds:           period,
		inbetweenPeriodStarts: resetTimesInclusive,
	})
	if err != nil {
		return def, err
	}

	result, err := m.runEngineInSpan(ctx, eng, engine.RunParams{
		Grants:           grants,
		StartingSnapshot: snap,
		Until:            period.To,
		ResetBehavior:    owner.ResetBehavior,
		Resets:           resetTimesInclusive.After(period.From),
		Meter:            owner.Meter,
	})
	if err != nil {
		return def, fmt.Errorf("failed to calculate balance for owner %s at %s: %w", ownerID.ID, at, err)
	}

	// Let's remove any grants that are not active at the query time
	err = m.removeInactiveGrantsFromSnapshotAt(&result.Snapshot, grants, at)
	if err != nil {
		return def, fmt.Errorf("failed to remove inactive grants from snapshot: %w", err)
	}

	if ctx.Value(skipBalanceSnapshotWrite{}) == true {
		return result, nil
	}

	// LATEST usage cannot resume from a cumulative checkpoint. Avoid the
	// snapshot-only period lookup as well as persistence work for these meters.
	if owner.Meter.Aggregation == meter.MeterAggregationLatest {
		return result, nil
	}

	// Segment zero starts at the existing checkpoint. Without another segment
	// there is no new breakpoint to persist, regardless of the snapshot cutoff.
	if len(result.History.Segments()) < 2 {
		return result, nil
	}

	notAfter, err := snapshotNotAfter(ctx)
	if err != nil {
		return def, err
	}

	// Let's see if a snapshot should be saved
	// TODO: it might be the case that we don't save any snapshots as they require a history breakpoint. To solve this,
	// we should introduce artificial history breakpoints in the engine, but that would result in more streaming.Query calls, so first lets improve the visibility of what's happening.
	if err := m.snapshotEngineResult(ctx, snapshotParams{
		grants:     grants,
		owner:      ownerID,
		notAfter:   notAfter,
		before:     cachedPhaseEnd,
		meter:      owner.Meter,
		unitConfig: owner.UnitConfig,
	}, result); err != nil {
		return def, fmt.Errorf("failed to snapshot engine result: %w", err)
	}

	// return balance
	return result, nil
}

// grantRecursAt reports whether the grant recurs exactly at the given time, which
// makes the engine end a run at that time with a zero-length segment.
func grantRecursAt(g grant.Grant, at time.Time) bool {
	if g.Recurrence == nil || !g.ActiveAt(at) {
		return false
	}

	next, err := g.Recurrence.NextAfter(at, timeutil.Inclusive)
	// Treat an unresolvable recurrence as recurring: reading source usage is always safe.
	return err != nil || next.Equal(at)
}

func (m *connector) GetBalanceAt(ctx context.Context, ownerID models.NamespacedID, at time.Time) (engine.RunResult, error) {
	ctx, span := m.Tracer.Start(ctx, "credit.GetBalanceAt", cTrace.WithOwner(ownerID), trace.WithAttributes(attribute.String("at", at.String())))
	defer span.End()

	m.Logger.Debug("getting balance of owner", "owner", ownerID.ID, "at", at)

	owner, err := m.OwnerConnector.DescribeOwner(ctx, ownerID)
	if err != nil {
		return engine.RunResult{}, fmt.Errorf("failed to describe owner %s: %w", ownerID.ID, err)
	}

	return m.getBalanceAtForOwner(ctx, owner, at)
}

// getBalanceAtForOwner uses the same conversion configuration and attribution
// for snapshot validation and every usage query in this calculation.
func (m *connector) getBalanceAtForOwner(ctx context.Context, owner grant.Owner, at time.Time) (engine.RunResult, error) {
	var def engine.RunResult

	// FIXME: remove truncation
	// To include the current last minute lets round it trunc to the next minute
	if trunc := at.Truncate(time.Minute); trunc.Before(at) {
		at = trunc.Add(time.Minute)
	}

	// get last valid grantbalances
	snap, err := m.getLastValidSnapshotAt(ctx, snapshotLookupParams{
		ownerID: owner.NamespacedID,
		at:      at,
		owner:   &owner,
	})
	if err != nil {
		return def, err
	}

	return m.getBalanceSinceSnapshot(ctx, owner, snap, at)
}

func (m *connector) GetBalanceForPeriod(ctx context.Context, ownerID models.NamespacedID, period timeutil.ClosedPeriod) (engine.RunResult, error) {
	ctx, span := m.Tracer.Start(ctx, "credit.GetBalanceForPeriod", cTrace.WithOwner(ownerID), cTrace.WithPeriod(period))
	defer span.End()

	m.Logger.Debug("calculating history for owner", "owner", ownerID.ID, "period", period)

	var def engine.RunResult

	// FIXME: remove truncation
	// To include the current last minute lets round it trunc to the next minute
	if trunc := period.To.Truncate(time.Minute); trunc.Before(period.To) {
		period.To = trunc.Add(time.Minute)
	}

	// get all usage resets between queryied period
	resetTimesInclusive, err := m.OwnerConnector.GetResetTimelineInclusive(ctx, ownerID, period)
	if err != nil {
		return def, fmt.Errorf("failed to get reset times between %s and %s for owner %s: %w", period.From, period.To, ownerID.ID, err)
	}

	owner, err := m.OwnerConnector.DescribeOwner(ctx, ownerID)
	if err != nil {
		return def, fmt.Errorf("failed to describe owner %s: %w", ownerID.ID, err)
	}

	// For the history result to start from the correct period start we need to start from a synthetic snapshot by calculating the balance at the period start
	res, err := m.getBalanceAtForOwner(ctx, owner, period.From)
	if err != nil {
		return def, err
	}

	// get all relevant grants
	grants, err := m.listActiveGrantsBetween(ctx, ownerID, res.Snapshot.At, period.To)
	if err != nil {
		return def, err
	}

	snap := res.Snapshot
	segments := res.History.Segments()
	last := len(segments) - 1
	if owner.Meter.Aggregation != meter.MeterAggregationLatest && last >= 0 &&
		segments[last].From.Equal(snap.At) && segments[last].OverageAtStart != snap.Overage {
		// The point balance has already paid the overage. History shows that payment
		// in its first segment, starting with the grant's opening balance.
		snap, err = res.History.GetSnapshotAtStartOfSegment(last)
		if err != nil {
			return def, err
		}

		// Old segments can contain grants that expired before the requested history.
		if err := m.removeInactiveGrantsFromSnapshotAt(&snap, res.RunParams.Grants, snap.At); err != nil {
			return def, fmt.Errorf("filter grants at history opening: %w", err)
		}
	}

	// These grants might not be present in the starting balance so lets fill them
	// This is only possible in case the grant becomes active exactly at the start of the first period
	m.populateBalanceSnapshotWithMissingGrantsActiveAt(&snap, grants, snap.At)

	eng, err := m.buildEngineForOwner(ctx, buildEngineForOwnerParams{
		usageCachePolicy:      cache.CachePolicyEnabled,
		owner:                 owner,
		queryBounds:           period,
		inbetweenPeriodStarts: resetTimesInclusive,
	})
	if err != nil {
		return def, err
	}

	result, err := m.runEngineInSpan(ctx, eng, engine.RunParams{
		Grants:           grants,
		StartingSnapshot: snap,
		Until:            period.To,
		ResetBehavior:    owner.ResetBehavior,
		Resets:           resetTimesInclusive.After(snap.At),
		Meter:            owner.Meter,
	})
	if err != nil {
		return def, fmt.Errorf("failed to calculate balance for owner %s at %s: %w", ownerID.ID, period.From, err)
	}

	return result, nil
}

func (m *connector) ResetUsageForOwner(ctx context.Context, ownerID models.NamespacedID, params ResetUsageForOwnerParams) (*balance.Snapshot, error) {
	ctx, span := m.Tracer.Start(ctx, "credit.ResetUsageForOwner", cTrace.WithOwner(ownerID), trace.WithAttributes(attribute.String("at", params.At.String())))
	defer span.End()

	// Cannot reset for the future
	if params.At.After(clock.Now()) {
		return nil, models.NewGenericValidationError(fmt.Errorf("cannot reset at %s in the future", params.At))
	}

	owner, err := m.OwnerConnector.DescribeOwner(ctx, ownerID)
	if err != nil {
		return nil, fmt.Errorf("failed to describe owner %s: %w", ownerID.ID, err)
	}

	// FIXME: remove truncation
	at := params.At.Truncate(time.Minute)

	// check if reset is possible (not before current period)
	periodStart, err := m.OwnerConnector.GetUsagePeriodStartAt(ctx, ownerID, clock.Now())
	if err != nil {
		if _, ok := lo.ErrorsAs[*grant.OwnerNotFoundError](err); ok {
			return nil, err
		}

		return nil, fmt.Errorf("failed to get current usage period start for owner %s at %s: %w", ownerID.ID, at, err)
	}

	if at.Before(periodStart) {
		return nil, models.NewGenericValidationError(fmt.Errorf("reset at %s is before current usage period start %s", at, periodStart))
	}

	resetsSinceTime, err := m.OwnerConnector.GetResetTimelineInclusive(ctx, ownerID, timeutil.ClosedPeriod{From: at, To: clock.Now()})
	if err != nil {
		return nil, fmt.Errorf("failed to get reset times since %s for owner %s: %w", at, ownerID.ID, err)
	}

	if rts := resetsSinceTime.After(at).GetTimes(); len(rts) > 0 {
		lastReset := rts[len(rts)-1]
		return nil, models.NewGenericValidationError(fmt.Errorf("reset at %s is before last reset at %s", at, lastReset))
	}

	bal, err := m.getLastValidSnapshotAt(ctx, snapshotLookupParams{
		ownerID: ownerID,
		at:      at,
		owner:   &owner,
	})
	if err != nil {
		return nil, err
	}

	period := timeutil.ClosedPeriod{
		From: bal.At,
		To:   at,
	}

	// get all usage resets between queryied period
	resetTimesInclusive, err := m.OwnerConnector.GetResetTimelineInclusive(ctx, ownerID, period)
	if err != nil {
		return nil, fmt.Errorf("failed to get reset times between %s and %s for owner %s: %w", period.From, period.To, ownerID.ID, err)
	}

	// Let's also add the at time to the resets
	resetTimes := append(resetTimesInclusive.GetTimes(), at)
	resetTimeline := timeutil.NewSimpleTimeline(resetTimes)

	// This gets overwritten by the inputs
	resetBehavior := owner.ResetBehavior
	resetBehavior.PreserveOverage = params.PreserveOverage

	grants, err := m.listActiveGrantsBetween(ctx, ownerID, bal.At, at)
	if err != nil {
		return nil, fmt.Errorf("failed to list active grants at %s for owner %s: %w", at, ownerID.ID, err)
	}

	m.populateBalanceSnapshotWithMissingGrantsActiveAt(&bal, grants, bal.At)

	// Let's define the period the engine will be queried for
	queriedPeriod := timeutil.ClosedPeriod{
		From: bal.At,
		To:   at,
	}

	eng, err := m.buildEngineForOwner(ctx, buildEngineForOwnerParams{
		usageCachePolicy:      cache.CachePolicyDisabled,
		owner:                 owner,
		queryBounds:           queriedPeriod,
		inbetweenPeriodStarts: resetTimesInclusive,
	})
	if err != nil {
		return nil, err
	}

	res, err := m.runEngineInSpan(ctx, eng, engine.RunParams{
		Grants:           grants,
		StartingSnapshot: bal,
		Until:            queriedPeriod.To,
		ResetBehavior:    resetBehavior,
		Resets:           resetTimeline.After(bal.At),
		Meter:            owner.Meter,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to calculate balance for reset: %w", err)
	}

	snap := res.Snapshot
	if owner.Meter.Aggregation != meter.MeterAggregationLatest {
		// The final segment opens at the reset, after rollover and grant changes.
		// Keep any overage it is about to pay so history can show that payment.
		snap, err = res.History.GetSnapshotAtStartOfSegment(len(res.History.Segments()) - 1)
		if err != nil {
			return nil, fmt.Errorf("get opening balance at reset: %w", err)
		}
	}

	_, err = transaction.Run(ctx, m.TransactionManager, func(ctx context.Context) (*balance.Snapshot, error) {
		err = m.OwnerConnector.LockOwnerForTx(ctx, ownerID, true)
		if err != nil {
			return nil, fmt.Errorf("failed to lock owner %s: %w", ownerID.ID, err)
		}

		if err := m.BalanceSnapshotService.InvalidateAfter(ctx, ownerID, at); err != nil {
			return nil, fmt.Errorf("failed to invalidate snapshots after %s: %w", at, err)
		}

		// Let's save the snapshot
		snap, err = m.saveSnapshot(ctx, snapshotParams{
			grants:     grants,
			owner:      ownerID,
			notAfter:   at,
			meter:      owner.Meter,
			unitConfig: owner.UnitConfig,
		}, snap)
		if err != nil {
			return nil, fmt.Errorf("failed to save snapshot: %w", err)
		}

		// Let's end the current usage period
		err = m.OwnerConnector.EndCurrentUsagePeriod(ctx, ownerID, grant.EndCurrentUsagePeriodParams{
			At:           at,
			RetainAnchor: params.RetainAnchor,
		})
		if err != nil {
			return nil, err
		}

		return nil, nil
	})
	if err != nil {
		return nil, err
	}

	return &snap, nil
}
