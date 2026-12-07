package credit

import (
	"context"
	"fmt"
	"time"

	"github.com/samber/lo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/engine"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	creditmetrics "github.com/openmeterio/openmeter/openmeter/credit/metrics"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type ResetUsageForOwnerParams struct {
	At              time.Time
	RetainAnchor    bool
	PreserveOverage bool
}

// BalanceAtResult includes the usage period containing the normalized calculation time.
type BalanceAtResult struct {
	engine.RunResult
	PeriodStart time.Time
}

// Generic connector for balance related operations.
type BalanceConnector interface {
	// GetBalanceAt returns the result of the engine.Run at a given time.
	// It tries to minimize execution cost by calculating from the latest valid snapshot, thus the length of the returned history WILL NOT be deterministic.
	GetBalanceAt(ctx context.Context, ownerID models.NamespacedID, at time.Time) (BalanceAtResult, error)
	// GetBalanceForPeriod returns the result of the engine.Run for the provided period.
	// The returned history will exactly match the provided period.
	GetBalanceForPeriod(ctx context.Context, ownerID models.NamespacedID, period timeutil.ClosedPeriod) (engine.RunResult, error)
	// ResetUsageForOwner resets the usage for an owner at a given time.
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

func (m *connector) GetBalanceAt(ctx context.Context, ownerID models.NamespacedID, at time.Time) (BalanceAtResult, error) {
	ctx, span := m.Tracer.Start(ctx, "credit.GetBalanceAt", cTrace.WithOwner(ownerID), trace.WithAttributes(attribute.String("at", at.String())))
	defer span.End()

	read, err := m.prepareBalanceRead(ctx, ownerID, at, creditmetrics.LookupPurposeBalance)
	if err != nil {
		return BalanceAtResult{}, err
	}

	result, err := m.runBalanceRead(ctx, read)
	if err != nil {
		return BalanceAtResult{}, err
	}

	return BalanceAtResult{RunResult: result, PeriodStart: read.periodStart}, nil
}

func (m *connector) GetBalanceForPeriod(ctx context.Context, ownerID models.NamespacedID, period timeutil.ClosedPeriod) (engine.RunResult, error) {
	ctx, span := m.Tracer.Start(ctx, "credit.GetBalanceForPeriod", cTrace.WithOwner(ownerID), cTrace.WithPeriod(period))
	defer span.End()

	var def engine.RunResult

	// FIXME: remove truncation
	// To include the current last minute lets round it trunc to the next minute
	if trunc := period.To.Truncate(time.Minute); trunc.Before(period.To) {
		period.To = trunc.Add(time.Minute)
	}

	// History starts at the requested boundary even when the latest saved
	// opening is earlier. Calculate that starting balance with the same owner
	// and period definition the remainder of this run will use.
	read, err := m.prepareBalanceRead(ctx, ownerID, period.From, creditmetrics.LookupPurposeHistory)
	if err != nil {
		return def, err
	}

	owner := read.owner
	resetTimesInclusive, err := owner.Periods.GetResetTimelineInclusive(period)
	if err != nil {
		return def, fmt.Errorf("failed to get reset times between %s and %s for owner %s: %w", period.From, period.To, ownerID.ID, err)
	}

	res, err := m.runBalanceRead(ctx, read)
	if err != nil {
		return def, err
	}

	// get all relevant grants
	grants, err := m.listActiveGrantsBetween(ctx, ownerID, res.Snapshot.At, period.To)
	if err != nil {
		return def, err
	}

	snap := res.Snapshot

	// These grants might not be present in the starting balance so lets fill them
	// This is only possible in case the grant becomes active exactly at the start of the first period
	m.populateBalanceSnapshotWithMissingGrantsActiveAt(&snap, grants, snap.At)

	firstPeriodStart, err := owner.Periods.GetUsagePeriodStartAt(period.From)
	if err != nil {
		return def, fmt.Errorf("get usage period start at %s for owner %s: %w", period.From, ownerID.ID, err)
	}

	eng, err := m.buildEngineForOwner(ctx, buildEngineForOwnerParams{
		firstPeriodStart:      firstPeriodStart,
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

	bal, lookupOutcome, err := m.getLastValidSnapshotAt(ctx, snapshotLookupParams{
		ownerID: ownerID,
		at:      at,
		owner:   &owner,
		purpose: creditmetrics.LookupPurposeReset,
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

	firstPeriodStart, err := m.OwnerConnector.GetUsagePeriodStartAt(ctx, ownerID, queriedPeriod.From)
	if err != nil {
		return nil, fmt.Errorf("get usage period start at %s for owner %s: %w", queriedPeriod.From, ownerID.ID, err)
	}

	eng, err := m.buildEngineForOwner(ctx, buildEngineForOwnerParams{
		firstPeriodStart:      firstPeriodStart,
		usageCachePolicy:      cache.CachePolicyDisabled,
		owner:                 owner,
		queryBounds:           queriedPeriod,
		inbetweenPeriodStarts: resetTimesInclusive,
	})
	if err != nil {
		return nil, err
	}

	m.SnapshotMetrics.Replay(ctx, ownerID, creditmetrics.LookupPurposeReset, lookupOutcome, queriedPeriod.To.Sub(bal.At))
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
		m.recordSnapshotWrite(ctx, ownerID, creditmetrics.WriteTriggerReset, creditmetrics.WriteOutcomeError)
		return nil, err
	}

	m.recordSnapshotWrite(ctx, ownerID, creditmetrics.WriteTriggerReset, creditmetrics.WriteOutcomeSaved)

	return &snap, nil
}
