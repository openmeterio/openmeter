package credit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/engine"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	creditmetrics "github.com/openmeterio/openmeter/openmeter/credit/metrics"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// balanceRead holds the resolved inputs for replaying one owner from its opening.
// Phase usage is still measured when the engine reaches that phase.
type balanceRead struct {
	owner            grant.Owner
	period           timeutil.ClosedPeriod
	periodStart      time.Time
	firstPeriodStart time.Time
	opening          balance.Snapshot
	lookupPurpose    creditmetrics.LookupPurpose
	lookupOutcome    creditmetrics.LookupOutcome
	grants           []grant.Grant
	resets           timeutil.SimpleTimeline
}

func (m *connector) prepareBalanceRead(ctx context.Context, ownerID models.NamespacedID, at time.Time, purpose creditmetrics.LookupPurpose) (balanceRead, error) {
	if _, err := transaction.GetDriverFromContext(ctx); err != nil {
		reader := m.TransactionManager.WithOptions(sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})

		return transaction.Run(ctx, reader, func(ctx context.Context) (balanceRead, error) {
			return m.loadBalanceRead(ctx, ownerID, at, purpose)
		})
	}

	// Keep the caller's uncommitted writes visible. At READ COMMITTED, a reset
	// between the opening and owner reads means we must load both again.
	for range 3 {
		before, err := m.OwnerConnector.CountResets(ctx, ownerID)
		if err != nil {
			return balanceRead{}, fmt.Errorf("count usage resets: %w", err)
		}

		read, err := m.loadBalanceRead(ctx, ownerID, at, purpose)
		if err != nil {
			return balanceRead{}, err
		}

		if before == read.owner.Periods.ResetCount() {
			return read, nil
		}
	}

	return balanceRead{}, errors.New("usage resets changed repeatedly while loading the balance")
}

func (m *connector) loadBalanceRead(ctx context.Context, ownerID models.NamespacedID, at time.Time, purpose creditmetrics.LookupPurpose) (balanceRead, error) {
	// Include usage from the current partial minute.
	if minute := at.Truncate(time.Minute); minute.Before(at) {
		at = minute.Add(time.Minute)
	}

	saved, err := m.lookupSavedOpening(ctx, snapshotLookupParams{ownerID: ownerID, at: at, purpose: purpose})
	if err != nil {
		return balanceRead{}, err
	}

	owner := saved.owner
	if owner == nil {
		resolved, err := m.OwnerConnector.DescribeOwner(ctx, ownerID)
		if err != nil {
			return balanceRead{}, fmt.Errorf("failed to describe owner %s: %w", ownerID.ID, err)
		}

		owner = &resolved
	}

	if owner.Periods == nil {
		return balanceRead{}, fmt.Errorf("owner %s has no usage period definition", owner.ID)
	}

	periodStart, err := owner.Periods.GetUsagePeriodStartAt(at)
	if err != nil {
		return balanceRead{}, fmt.Errorf("get usage period start at %s for owner %s: %w", at, owner.ID, err)
	}

	period := timeutil.ClosedPeriod{From: owner.MeasureUsageFrom, To: at}
	if saved.snapshot != nil {
		period.From = saved.snapshot.At
	}

	firstPeriodStart, err := owner.Periods.GetUsagePeriodStartAt(period.From)
	if err != nil {
		return balanceRead{}, fmt.Errorf("get usage period start at %s for owner %s: %w", period.From, owner.ID, err)
	}

	resets, err := owner.Periods.GetResetTimelineInclusive(period)
	if err != nil {
		return balanceRead{}, fmt.Errorf("get reset times between %s and %s for owner %s: %w", period.From, at, owner.ID, err)
	}

	grants, err := m.listActiveGrantsBetween(ctx, owner.NamespacedID, period.From, at)
	if err != nil {
		return balanceRead{}, fmt.Errorf("list grants between %s and %s for owner %s: %w", period.From, at, owner.ID, err)
	}

	var opening balance.Snapshot
	if saved.snapshot == nil {
		opening = balance.NewStartingSnapshot(grants, period.From)
	} else {
		opening = *saved.snapshot
		// Grants that become effective at the opening may be absent from the saved balances.
		m.populateBalanceSnapshotWithMissingGrantsActiveAt(&opening, grants, period.From)
	}

	return balanceRead{
		owner:            *owner,
		period:           period,
		periodStart:      periodStart,
		firstPeriodStart: firstPeriodStart,
		opening:          opening,
		lookupOutcome:    saved.outcome,
		lookupPurpose:    purpose,
		grants:           grants,
		resets:           resets,
	}, nil
}

func (m *connector) runBalanceRead(ctx context.Context, read balanceRead) (engine.RunResult, error) {
	ctx, span := m.Tracer.Start(ctx, "credit.GetBalanceSinceSnapshot", cTrace.WithPeriod(read.period))
	defer span.End()

	query := buildEngineForOwnerParams{
		owner:                 read.owner,
		firstPeriodStart:      read.firstPeriodStart,
		queryBounds:           read.period,
		inbetweenPeriodStarts: read.resets,
		usageCachePolicy:      cache.CachePolicyEnabled,
	}

	var checkpoint *snapshotParams
	writeOutcome := creditmetrics.WriteOutcomeNoBreakpoint
	switch {
	case ctx.Value(skipBalanceSnapshotWrite{}) == true:
		writeOutcome = creditmetrics.WriteOutcomeReadOnly
	case read.owner.Meter.Aggregation == meter.MeterAggregationLatest:
		writeOutcome = creditmetrics.WriteOutcomeUnsupported
	default:
		checkpoint = &snapshotParams{
			owner:      read.owner.NamespacedID,
			grants:     read.grants,
			unitConfig: read.owner.UnitConfig,
			resetCount: read.owner.Periods.ResetCount(),
			notAfter:   m.getSnapshotNotAfter(read.periodStart, clock.Now()),
		}

		// A reset or recurrence exactly at the end adds a terminal segment, so
		// the preceding usage can feed a checkpoint even at the requested time.
		terminalSegment := slices.ContainsFunc(read.resets.GetTimes(), read.period.To.Equal) ||
			slices.ContainsFunc(read.grants, func(g grant.Grant) bool { return grantRecursAt(g, read.period.To) })

		query.sourceUsageOnly = func(phaseEnd time.Time) bool {
			if !phaseEnd.After(checkpoint.notAfter) && (!phaseEnd.Equal(read.period.To) || terminalSegment) {
				return true
			}

			// A saved opening must exclude every phase that may have read cached usage.
			if checkpoint.before.IsZero() || phaseEnd.Before(checkpoint.before) {
				checkpoint.before = phaseEnd
			}

			return false
		}
	}

	eng, err := m.buildEngineForOwner(ctx, query)
	if err != nil {
		return engine.RunResult{}, err
	}

	m.SnapshotMetrics.Replay(ctx, read.lookupPurpose, read.lookupOutcome, read.period.To.Sub(read.opening.At))
	result, err := m.runEngineInSpan(ctx, eng, engine.RunParams{
		Grants:           read.grants,
		StartingSnapshot: read.opening,
		Until:            read.period.To,
		ResetBehavior:    read.owner.ResetBehavior,
		Resets:           read.resets.After(read.period.From),
		Meter:            read.owner.Meter,
	})
	if err != nil {
		return engine.RunResult{}, fmt.Errorf("calculate balance for owner %s at %s: %w", read.owner.ID, read.period.To, err)
	}

	if err := m.removeInactiveGrantsFromSnapshotAt(&result.Snapshot, read.grants, read.period.To); err != nil {
		return engine.RunResult{}, fmt.Errorf("remove inactive grants from snapshot: %w", err)
	}

	// The first segment starts at the opening. Only a later segment can supply a new snapshot.
	if checkpoint != nil && len(result.History.Segments()) >= 2 {
		writeOutcome, err = m.snapshotEngineResult(ctx, *checkpoint, result)
	}

	m.recordSnapshotWrite(ctx, creditmetrics.WriteTriggerBalance, writeOutcome)
	if err != nil {
		return engine.RunResult{}, fmt.Errorf("save balance snapshot: %w", err)
	}

	return result, nil
}

func grantRecursAt(g grant.Grant, at time.Time) bool {
	if g.Recurrence == nil || !g.ActiveAt(at) {
		return false
	}

	next, err := g.Recurrence.NextAfter(at, timeutil.Inclusive)
	// Treat an unresolvable recurrence as recurring: reading source usage is always safe.
	return err != nil || next.Equal(at)
}
