package credit

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/samber/lo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/engine"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	creditmetrics "github.com/openmeterio/openmeter/openmeter/credit/metrics"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/unitconfig"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// A balance read inside a transaction must see grants changed by that caller
// and reuse the connection it already holds.
func (m *connector) listActiveGrantsBetween(ctx context.Context, owner models.NamespacedID, from, to time.Time) ([]grant.Grant, error) {
	return entutils.TransactingRepo(ctx, m.GrantRepo, func(ctx context.Context, repo grant.Repo) ([]grant.Grant, error) {
		return repo.ListActiveGrantsBetween(ctx, owner, from, to)
	})
}

// GetLastValidSnapshotAt fetches the last valid snapshot for an owner.
// If no usable snapshot exists returns a default snapshot for measurement start to recalculate the entire history.
func (m *connector) GetLastValidSnapshotAt(ctx context.Context, owner models.NamespacedID, at time.Time) (balance.Snapshot, error) {
	saved, _, err := m.getLastValidSnapshotAt(ctx, snapshotLookupParams{
		ownerID: owner,
		at:      at,
		purpose: creditmetrics.LookupPurposeStandalone,
	})

	return saved, err
}

type snapshotLookupParams struct {
	ownerID models.NamespacedID
	at      time.Time
	purpose creditmetrics.LookupPurpose
	// A reset has already resolved its owner before selecting the opening.
	owner *grant.Owner
}

// The owner is fetched to validate an existing candidate. Point-in-time reads
// reuse it for the calculation. A missing row requires no validation.
type savedOpening struct {
	snapshot *balance.Snapshot
	owner    *grant.Owner
	outcome  creditmetrics.LookupOutcome
}

func (m *connector) getLastValidSnapshotAt(ctx context.Context, params snapshotLookupParams) (balance.Snapshot, creditmetrics.LookupOutcome, error) {
	opening, err := m.lookupSavedOpening(ctx, params)
	if opening.snapshot != nil {
		return *opening.snapshot, opening.outcome, err
	}

	if err != nil {
		return balance.Snapshot{}, opening.outcome, err
	}

	snapshot, err := m.startOfMeasurementSnapshot(ctx, params.ownerID, params.at)

	return snapshot, opening.outcome, err
}

func (m *connector) lookupSavedOpening(ctx context.Context, params snapshotLookupParams) (savedOpening, error) {
	ctx, span := m.Tracer.Start(ctx, "credit.GetLastValidSnapshotAt", cTrace.WithOwner(params.ownerID), trace.WithAttributes(attribute.String("at", params.at.String())))
	defer span.End()

	opening := savedOpening{outcome: creditmetrics.LookupOutcomeError}
	defer func() { m.SnapshotMetrics.Lookup(ctx, params.ownerID, params.purpose, opening.outcome) }()

	saved, err := m.BalanceSnapshotService.GetLatestValidAt(ctx, params.ownerID, params.at)
	if err != nil {
		if _, ok := lo.ErrorsAs[*balance.NoSavedBalanceForOwnerError](err); ok {
			opening.outcome = creditmetrics.LookupOutcomeMissing
			m.Logger.DebugContext(ctx, "no saved balance found for owner, calculating from start of measurement")

			return opening, nil
		}

		return opening, fmt.Errorf("failed to get latest valid grant balance at %s for owner %s: %w", params.at, params.ownerID.ID, err)
	}

	opening.snapshot = &saved
	opening.owner = params.owner
	if opening.owner == nil {
		owner, err := m.OwnerConnector.DescribeOwner(ctx, params.ownerID)
		if err != nil {
			return opening, fmt.Errorf("failed to describe owner %s: %w", params.ownerID.ID, err)
		}

		opening.owner = &owner
	}

	if !m.canResume(ctx, saved, *opening.owner) {
		opening.snapshot = nil
		opening.outcome = creditmetrics.LookupOutcomeIncompatible

		return opening, nil
	}

	opening.outcome = creditmetrics.LookupOutcomeHit

	return opening, nil
}

// Mixing old balances in raw units with converted incremental usage produces an
// invalid balance. Replay from measurement start in the owner's current regime.
func (m *connector) canResume(ctx context.Context, saved balance.Snapshot, owner grant.Owner) bool {
	if saved.UnitConfig.Equal(owner.UnitConfig) {
		return true
	}

	m.Logger.WarnContext(ctx, "balance snapshot unit_config regime does not match owner; recomputing from start of measurement")

	return false
}

// startOfMeasurementSnapshot builds a fresh zero snapshot at the owner's start of
// measurement, used when no usable snapshot exists (none saved, or the latest one was
// computed under a different unit_config regime — see GetLastValidSnapshotAt). Its
// UnitConfig is left nil because it carries no usage yet; the recomputed result saved
// afterwards is stamped with the current regime (see saveSnapshot / snapshotParams).
func (m *connector) startOfMeasurementSnapshot(ctx context.Context, owner models.NamespacedID, at time.Time) (balance.Snapshot, error) {
	startOfMeasurement, err := m.OwnerConnector.GetStartOfMeasurement(ctx, owner)
	if err != nil {
		return balance.Snapshot{}, err
	}

	grants, err := m.listActiveGrantsBetween(ctx, owner, startOfMeasurement, at)
	if err != nil {
		return balance.Snapshot{}, err
	}

	return balance.NewStartingSnapshot(grants, startOfMeasurement), nil
}

func (m *connector) runEngineInSpan(ctx context.Context, eng engine.Engine, runParams engine.RunParams) (engine.RunResult, error) {
	ctx, span := m.Tracer.Start(ctx, "credit.runEngine", cTrace.WithEngineParams(runParams))
	defer span.End()

	if span.IsRecording() {
		resets := lo.Map(runParams.Resets.GetTimes(), func(t time.Time, _ int) string { return t.Format(time.RFC3339) })
		span.SetAttributes(attribute.String("resets", strings.Join(resets, ", ")))
	}

	res, err := eng.Run(ctx, runParams)

	if span.IsRecording() {
		span.SetAttributes(attribute.Int("query.segment_count", len(res.History.Segments())))

		// Keep the segment boundaries even if the engine only completed part of the run.
		periods, marshalErr := json.Marshal(res.History.GetPeriods())
		if marshalErr != nil {
			m.Logger.WarnContext(ctx, "failed to marshal periods for tracing", "error", marshalErr)
		} else {
			span.SetAttributes(attribute.String("periods", string(periods)))
		}
	}

	return res, err
}

type buildEngineForOwnerParams struct {
	firstPeriodStart time.Time
	// Resets leave caching disabled so their transaction never reads or writes cache entries.
	usageCachePolicy cache.CachePolicy
	// sourceUsageOnly reports whether the phase ending at the given time can feed a
	// balance snapshot saved by this run. Such phases query source usage instead of
	// the usage cache. Nil means the run saves no snapshot.
	sourceUsageOnly func(phaseEnd time.Time) bool
	// The owner that will be queried
	owner grant.Owner
	// A limit to that period that can be queried
	queryBounds timeutil.ClosedPeriod
	// A timeline of all reset events that have happened inside query bounds
	inbetweenPeriodStarts timeutil.SimpleTimeline
}

// Every phase reads usage with the same attribution, conversion and period boundaries.
func (m *connector) buildEngineForOwner(ctx context.Context, params buildEngineForOwnerParams) (engine.Engine, error) {
	ctx, span := m.Tracer.Start(ctx, "credit.buildEngineForOwner", cTrace.WithOwner(params.owner.NamespacedID), cTrace.WithPeriod(params.queryBounds))
	defer span.End()

	span.SetAttributes(
		creditmetrics.MeterAggregation(params.owner.Meter.Aggregation),
		attribute.Int("query.group_filter_count", len(params.owner.DefaultQueryParams.FilterGroupBy)),
	)

	// Let's validate the parameters
	if params.queryBounds.From.IsZero() || params.queryBounds.To.IsZero() {
		return nil, fmt.Errorf("query bounds must have both from and to set")
	}

	// These are the period boundaries that UNIQUE_COUNT needs for its two
	// period-to-date queries. All phases reuse the same resolved owner.
	firstPeriodStart := params.firstPeriodStart
	times := append([]time.Time{firstPeriodStart}, params.inbetweenPeriodStarts.GetTimes()...)
	times = append(times, params.queryBounds.To)

	usagePeriods := SortedPeriodsFromDedupedTimes(times)

	if len(usagePeriods) == 0 {
		// If we didn't have at least 2 different timestamps, we need to create a period from the first start time and the bound
		usagePeriods = []timeutil.ClosedPeriod{{From: firstPeriodStart, To: params.queryBounds.To}}
	}

	usageConfig := balance.UsageQuerierConfig{
		StreamingConnector: m.StreamingConnector,
		Owner:              params.owner,
		UsagePeriods:       usagePeriods,
	}

	// Persisted snapshots must not depend on the usage cache's visibility assumption.
	sourceUsageQuerier := balance.NewUsageQuerier(usageConfig)

	if m.UsageCache != nil && params.owner.UsageCacheIdentifier != "" && params.usageCachePolicy != cache.CachePolicyDisabled {
		usageConfig.UsageCache = m.UsageCache
		usageConfig.UsageCachePolicy = params.usageCachePolicy
		if ctx.Value(skipBalanceSnapshotWrite{}) == true {
			usageConfig.UsageCachePolicy = cache.CachePolicyReadOnly
		}
	}

	usageQuerier := balance.NewUsageQuerier(usageConfig)

	// Distinct counts always read period-to-date usage directly from the meter.
	phaseCachePolicy := "disabled"
	if usageConfig.UsageCache != nil && params.owner.Meter.Aggregation != meter.MeterAggregationUniqueCount {
		phaseCachePolicy = string(usageConfig.UsageCachePolicy)
	}

	engineConfig := engine.EngineConfig{
		QueryUsage: func(ctx context.Context, from, to time.Time) (float64, error) {
			period := timeutil.ClosedPeriod{From: from, To: to}
			ctx, span := m.Tracer.Start(ctx, "credit.QueryUsageFn", trace.WithAttributes(
				attribute.String("from", from.String()),
				attribute.String("to", to.String()),
				attribute.Float64("query.phase_range_seconds", to.Sub(from).Seconds()),
			))
			defer span.End()

			// Let's validate we're not querying outside the bounds
			if !params.queryBounds.ContainsInclusive(from) || !params.queryBounds.ContainsInclusive(to) {
				return 0.0, fmt.Errorf("query bounds between %s and %s do not contain query from %s to %s: %t %t", params.queryBounds.From, params.queryBounds.To, from, to, params.queryBounds.ContainsInclusive(from), params.queryBounds.ContainsInclusive(to))
			}

			// Without the cache both queriers are the same, so skip the decision.
			if usageConfig.UsageCache != nil && params.sourceUsageOnly != nil && params.sourceUsageOnly(to) {
				span.SetAttributes(attribute.String("query.usage_cache_policy", "disabled"))
				return sourceUsageQuerier.QueryUsage(ctx, period)
			}

			span.SetAttributes(attribute.String("query.usage_cache_policy", phaseCachePolicy))

			return usageQuerier.QueryUsage(ctx, period)
		},
	}

	return engine.NewEngine(engineConfig), nil
}

type snapshotParams struct {
	// All grants used at engine.Run
	grants []grant.Grant
	// Owner of the snapshot
	owner models.NamespacedID
	// Snapshot is saved if the segment is not after this time & the start of the current usage period (at time of snapshot)
	notAfter time.Time
	// When set, the snapshot must also start before this time: the phase ending
	// here may have used the usage cache, and cached usage is never persisted.
	before time.Time
	// unitConfig is the owner's current conversion regime, stamped onto the saved
	// snapshot so the resume path can detect a later regime change (OM-400). Nil = raw.
	unitConfig *unitconfig.UnitConfig
}

// It is assumed that there are no snapshots persisted during the length of the history (as engine.Run starts with a snapshot that should be the last valid snapshot)
func (m *connector) snapshotEngineResult(ctx context.Context, snapParams snapshotParams, runRes engine.RunResult) (creditmetrics.WriteOutcome, error) {
	ctx, span := m.Tracer.Start(ctx, "credit.snapshotEngineResult", cTrace.WithOwner(snapParams.owner))
	defer span.End()

	segs := runRes.History.Segments()
	skipped := creditmetrics.WriteOutcomeAfterCutoff

	// i >= 1 because:
	// The first segment starts with the last valid snapshot and we don't want to create another snapshot for that same time
	for i := len(segs) - 1; i >= 1; i-- {
		seg := segs[i]

		if seg.From.After(snapParams.notAfter) {
			continue
		}

		// An otherwise eligible snapshot must also exclude phases that may
		// have read cached usage. An earlier boundary may still be usable.
		if !snapParams.before.IsZero() && !seg.From.Before(snapParams.before) {
			skipped = creditmetrics.WriteOutcomeCachedUsage
			continue
		}

		// Acquire the owner lock only when there is a new eligible checkpoint;
		// balance reads without one need no snapshot transaction or locking read.
		if err := transaction.RunWithNoValue(ctx, m.GrantRepo, func(ctx context.Context) error {
			return m.OwnerConnector.LockOwnerForTx(ctx, snapParams.owner, false)
		}); err != nil {
			// If we failed to acquire the lock we simply don't save the snapshot.
			return creditmetrics.WriteOutcomeLockSkipped, nil
		}

		snap, err := runRes.History.GetSnapshotAtStartOfSegment(i)
		if err != nil {
			return creditmetrics.WriteOutcomeError, fmt.Errorf("failed to get snapshot at start of segment: %w", err)
		}

		if _, err := m.saveSnapshot(ctx, snapParams, snap); err != nil {
			return creditmetrics.WriteOutcomeError, fmt.Errorf("failed to save snapshot: %w", err)
		}

		return creditmetrics.WriteOutcomeSaved, nil
	}

	return skipped, nil
}

// A caller can still roll back a successful save. The operation span can end
// before that transaction commits, so it records pending_commit in that case.
func (m *connector) recordSnapshotWrite(ctx context.Context, owner models.NamespacedID, trigger creditmetrics.WriteTrigger, outcome creditmetrics.WriteOutcome) {
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.String("credit.snapshot.write.trigger", string(trigger)))

	var callerTx transaction.Driver
	if outcome == creditmetrics.WriteOutcomeSaved {
		callerTx, _ = transaction.GetDriverFromContext(ctx)
	}

	if callerTx == nil {
		span.SetAttributes(attribute.String("credit.snapshot.write.outcome", string(outcome)))
		m.SnapshotMetrics.Write(ctx, owner, trigger, outcome)

		return
	}

	span.SetAttributes(attribute.String("credit.snapshot.write.outcome", "pending_commit"))
	if m.SnapshotMetrics == nil {
		return
	}

	tx, ok := callerTx.(interface{ AfterCommit(func()) error })
	if !ok {
		m.Logger.WarnContext(ctx, "cannot observe snapshot commit on this transaction driver")
		return
	}

	if err := tx.AfterCommit(func() { m.SnapshotMetrics.Write(ctx, owner, trigger, outcome) }); err != nil {
		m.Logger.WarnContext(ctx, "could not register snapshot commit metric", "error", err)
	}
}

func (m *connector) saveSnapshot(ctx context.Context, params snapshotParams, snap balance.Snapshot) (balance.Snapshot, error) {
	ctx, span := m.Tracer.Start(ctx, "credit.saveSnapshot", cTrace.WithOwner(params.owner))
	defer span.End()

	// Let's validate the timestamp
	if !snap.At.Truncate(m.Granularity).Equal(snap.At) {
		return snap, fmt.Errorf("snapshot timestamp %s is not aligned to granularity %s", snap.At, m.Granularity)
	}

	if err := m.removeInactiveGrantsFromSnapshotAt(&snap, params.grants, snap.At); err != nil {
		return snap, fmt.Errorf("failed to remove inactive grants from snapshot: %w", err)
	}

	// Stamp the regime this snapshot was computed under so the resume path can reject it
	// if the owner's unit_config later changes (OM-400).
	snap.UnitConfig = params.unitConfig

	if err := m.BalanceSnapshotService.Save(ctx, params.owner, []balance.Snapshot{snap}); err != nil {
		return snap, fmt.Errorf("failed to save snapshot: %w", err)
	}

	m.Logger.DebugContext(ctx, "saved balance snapshot")

	return snap, nil
}

// Fills in the snapshot's GrantBalanceMap with the provided grants so the Engine can use them.
func (m *connector) populateBalanceSnapshotWithMissingGrantsActiveAt(snapshot *balance.Snapshot, grants []grant.Grant, at time.Time) {
	for _, grant := range grants {
		if _, ok := snapshot.Balances[grant.ID]; !ok {
			if grant.ActiveAt(at) {
				snapshot.Balances.Set(grant.ID, grant.Amount)
			} else {
				snapshot.Balances.Set(grant.ID, 0.0)
			}
		}
	}
}

// Removes grants that are not active at the given time from the snapshot.
func (m *connector) removeInactiveGrantsFromSnapshotAt(snapshot *balance.Snapshot, grants []grant.Grant, at time.Time) error {
	grantMap := make(map[string]grant.Grant)
	for _, grant := range grants {
		grantMap[grant.ID] = grant
	}

	filtered := balance.Map{}
	for grantID, grantBalance := range snapshot.Balances {
		grant, ok := grantMap[grantID]
		if !ok {
			return fmt.Errorf("grant %s not found when removing inactive grants", grantID)
		}

		if grant.ActiveAt(at) {
			filtered.Set(grantID, grantBalance)
		}
	}

	snapshot.Balances = filtered

	return nil
}

// Returns a list of non-overlapping periods between the sorted times.
func SortedPeriodsFromDedupedTimes(ts []time.Time) []timeutil.ClosedPeriod {
	times := lo.UniqBy(ts, func(t time.Time) int64 {
		// We unique by unixnano because time.Time == time.Time comparison is finicky
		return t.UnixNano()
	})

	if len(times) < 2 {
		return nil
	}

	// sort
	sort.Slice(times, func(i, j int) bool {
		return times[i].Before(times[j])
	})

	periods := make([]timeutil.ClosedPeriod, 0, len(times)-1)
	for i := 1; i < len(times); i++ {
		periods = append(periods, timeutil.ClosedPeriod{From: times[i-1], To: times[i]})
	}

	return periods
}
