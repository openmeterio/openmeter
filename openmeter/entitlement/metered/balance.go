package meteredentitlement

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/engine"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	creditmetrics "github.com/openmeterio/openmeter/openmeter/credit/metrics"
	"github.com/openmeterio/openmeter/openmeter/entitlement"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/convert"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type EntitlementBalance struct {
	EntitlementID string `json:"entitlementId"`
	// Point in time value for balance
	Balance float64 `json:"balance"`
	// Period delta for usage
	UsageInPeriod float64 `json:"usageInPeriod"`
	// Point in time value for overage
	Overage float64 `json:"overage"`
	// Total amount in period, composite of usage delta + current point in time balance
	TotalAvailableGrantAmount float64            `json:"totalAvailableGrantAmount"` // IN PERIOD
	GrantBalances             map[string]float64 `json:"grantBalances"`
	StartOfPeriod             time.Time          `json:"startOfPeriod"`
}

// EntitlementBalanceHistoryWindow lives in the entitlement package so the
// customer-scoped API facade can return it without importing this package.
type EntitlementBalanceHistoryWindow = entitlement.BalanceHistoryWindow

type WindowSize string

const (
	// We don't support minute precision as that results in an extremely heavy calculation
	// WindowSizeMinute WindowSize = "MINUTE"
	WindowSizeHour WindowSize = "HOUR"
	WindowSizeDay  WindowSize = "DAY"
)

type BalanceHistoryParams struct {
	From           *time.Time
	To             *time.Time
	WindowSize     WindowSize
	WindowTimeZone time.Location
}

func (e *connector) GetEntitlementBalance(ctx context.Context, entitlementID models.NamespacedID, at time.Time) (*EntitlementBalance, error) {
	ctx, span := e.tracer.Start(ctx, "meteredentitlement.GetEntitlementBalance", mTrace.WithEntitlement(entitlementID),
		trace.WithAttributes(attribute.String("at", at.Format(time.RFC3339))))
	defer span.End()

	res, err := e.balanceConnector.GetBalanceAt(ctx, entitlementID, at)
	if err != nil {
		span.SetStatus(codes.Error, "")

		var missing grant.OwnerNotFoundError
		if errors.As(err, &missing) {
			return nil, &entitlement.NotFoundError{EntitlementID: entitlementID}
		}

		return nil, fmt.Errorf("failed to get balance since snapshot: %w", err)
	}

	span.SetAttributes(creditmetrics.MeterAggregation(res.RunParams.Meter.Aggregation))

	grantBalances := make(map[string]float64, len(res.Snapshot.Balances))
	for grantID, balance := range res.Snapshot.Balances {
		grantBalances[grantID] = balance
	}

	return &EntitlementBalance{
		EntitlementID:             entitlementID.ID,
		Balance:                   res.Snapshot.Balance(),
		UsageInPeriod:             res.Snapshot.UsageSnapshot.Usage,
		Overage:                   res.Snapshot.Overage,
		TotalAvailableGrantAmount: res.Snapshot.UsageSnapshot.TotalGrantUsage + res.Snapshot.Balance(),
		GrantBalances:             grantBalances,
		StartOfPeriod:             res.PeriodStart,
	}, nil
}

func (e *connector) GetEntitlementBalanceHistory(ctx context.Context, entitlementID models.NamespacedID, params BalanceHistoryParams) (_ []EntitlementBalanceHistoryWindow, _ engine.GrantBurnDownHistory, err error) {
	ctx, span := e.tracer.Start(ctx, "meteredentitlement.GetEntitlementBalanceHistory", mTrace.WithEntitlement(entitlementID))
	defer func() {
		if err != nil {
			span.SetStatus(codes.Error, "")
		}

		span.End()
	}()

	// TODO: we should guard against abuse, getting history is expensive

	// validate that we're working with a metered entitlement
	entRepoEntity, err := e.entitlementRepo.GetEntitlement(ctx, entitlementID)
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, err
	}

	if entRepoEntity == nil {
		return nil, engine.GrantBurnDownHistory{}, &entitlement.NotFoundError{EntitlementID: entitlementID}
	}

	ent, err := ParseFromGenericEntitlement(entRepoEntity)
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, err
	}

	if params.From == nil {
		params.From = &ent.LastReset
	}

	if params.To == nil {
		params.To = convert.ToPointer(clock.Now())
	}

	span.SetAttributes(
		attribute.String("period_from", params.From.String()),
		attribute.String("period_to", params.To.String()),
	)

	// query period cannot be before start of measuring usage
	if params.From.Before(ent.MeasureUsageFrom) {
		return nil, engine.GrantBurnDownHistory{}, models.NewGenericValidationError(fmt.Errorf("from %s cannot be before %s", params.From.UTC().Format(time.RFC3339), ent.MeasureUsageFrom.UTC().Format(time.RFC3339)))
	}

	owner, err := e.ownerConnector.DescribeOwner(ctx, models.NamespacedID{
		Namespace: entitlementID.Namespace,
		ID:        entitlementID.ID,
	})
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to describe owner: %w", err)
	}

	// History merges meter usage queried directly here with per-segment balances from
	// the engine. The engine already returns balances in converted units (via the
	// balance querier, which calls owner.ConvertUsage), so the raw meter values queried
	// below must be converted the same way — owner.ConvertUsage — or the running balance
	// would mix units. Identity when the owner has no UnitConfig (feature off / no
	// snapshot), so history is unchanged from before.

	// Windows are aligned in the requested time zone both by the meter query and by
	// the grid filled below, which truncates in the location the bounds carry.
	// FIXME: remove truncation
	period := timeutil.ClosedPeriod{
		From: params.From.In(&params.WindowTimeZone).Truncate(time.Minute),
		To:   params.To.In(&params.WindowTimeZone).Truncate(time.Minute),
	}
	// If `to` time is not truncated to minute we assume to query until the next minute so fresh usage data shows up
	if period.To.Before(*params.To) {
		period.To = period.To.Add(time.Minute)
	}

	// We need to truncate to the window size
	windowSize := meter.WindowSize(params.WindowSize)
	firstWindowStart, err := windowSize.Truncate(period.From)
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, err
	}

	span.SetAttributes(
		creditmetrics.MeterAggregation(owner.Meter.Aggregation),
		attribute.String("query.window_size", string(windowSize)),
		attribute.Float64("query.range_seconds", period.To.Sub(period.From).Seconds()),
		attribute.Int("query.group_filter_count", len(owner.DefaultQueryParams.FilterGroupBy)),
	)

	// Due to windowing, it is possible that a window is before the entitlement's startOfMeasurement, we need to filter these out
	if firstWindowStart.Before(ent.MeasureUsageFrom) {
		firstWindowStart, err = windowSize.NextBoundary(firstWindowStart)
		if err != nil {
			return nil, engine.GrantBurnDownHistory{}, err
		}
	}

	// 1. Let's get the history for the period
	historyPeriod := period
	// If the window starts earlier than our period, we need to query the engine starting from the window start
	if firstWindowStart.Before(period.From) {
		historyPeriod.From = firstWindowStart
	}

	result, err := e.balanceConnector.GetBalanceForPeriod(ctx, owner.NamespacedID, historyPeriod)
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to get balance history: %w", err)
	}

	if !firstWindowStart.Before(period.To) {
		span.SetAttributes(attribute.Int("query.window_count", 0))
		return []EntitlementBalanceHistoryWindow{}, result.History, nil
	}

	segments := result.History.Segments()

	switch owner.Meter.Aggregation {
	case meter.MeterAggregationLatest:
		// Grant amounts are limits here, and the engine resets balances to them
		// wherever a run starts. A run starting mid-period loses the reading from
		// before the request, so the windows use the segments since the period start.
		usagePeriod, err := ent.UsagePeriod.GetCurrentPeriodAt(historyPeriod.From)
		if err != nil {
			return nil, engine.GrantBurnDownHistory{}, err
		}

		from := usagePeriod.From
		if from.Before(ent.MeasureUsageFrom) {
			from = ent.MeasureUsageFrom
		}

		if from.Before(historyPeriod.From) {
			full, err := e.balanceConnector.GetBalanceForPeriod(ctx, owner.NamespacedID, timeutil.ClosedPeriod{From: from, To: period.To})
			if err != nil {
				return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to get balance history since period start: %w", err)
			}

			segments = full.History.Segments()
		}
	}

	// 2. Let's query the windowed usage data
	query := owner.DefaultQueryParams
	query.From = &period.From
	query.To = &period.To
	query.WindowSize = &windowSize
	query.WindowTimeZone = &params.WindowTimeZone

	rows, err := e.streamingConnector.QueryMeter(ctx, owner.Namespace, owner.Meter, query)
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to query windowed usage: %w", err)
	}

	span.SetAttributes(attribute.Int("query.window_rows", len(rows)))

	// Clickhouse only returns rows where there is usage data. The history response needs to contain each window even if there is no usage data, so we need to fill in the missing windows with 0 usage
	// Zero usage isn't the same as no events, so windows without rows stay out of the map.
	usageByWindowStart := make(map[int64]float64, len(rows))
	for _, row := range rows {
		usageByWindowStart[row.WindowStart.Unix()] = owner.ConvertUsage(row.Value)
	}

	// 3. and then we merge the two
	segmentWindows, err := layoutHistoryWindows(segments, windowSize, firstWindowStart, period.To)
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, err
	}

	grid := historyWindowGrid{
		owner:              owner,
		usagePeriod:        ent.UsagePeriod,
		requestedFrom:      period.From,
		usageByWindowStart: usageByWindowStart,
		segments:           segmentWindows,
	}

	// Where the windowed usage can't tell how much a segment used before a window
	// opens, we ask the meter.
	var usageBetween func(from, to time.Time) (float64, error)
	var openingQueries int

	switch owner.Meter.Aggregation {
	case meter.MeterAggregationUniqueCount:
		// The usage querier runs two meter queries per distinct count delta, so we
		// load every count up front instead.
		counts, err := grid.distinctCountsAtOpenings(ctx, e.streamingConnector)
		if err != nil {
			return nil, engine.GrantBurnDownHistory{}, err
		}

		usageBetween = func(from, to time.Time) (float64, error) {
			return owner.ConvertUsage(counts[to.Unix()] - counts[from.Unix()]), nil
		}
	default:
		querier := balance.NewUsageQuerier(balance.UsageQuerierConfig{
			StreamingConnector: e.streamingConnector,
			Owner:              owner,
		})

		usageBetween = func(from, to time.Time) (float64, error) {
			openingQueries++
			return querier.QueryUsage(ctx, timeutil.ClosedPeriod{From: from, To: to})
		}
	}

	windows, err := grid.withOpeningBalances(usageBetween)
	span.SetAttributes(attribute.Int("query.opening_usage_reads", openingQueries))
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, err
	}

	span.SetAttributes(attribute.Int("query.window_count", len(windows)))

	return windows, result.History, nil
}

// historySegmentWindows are the windows that open during a burn-down segment.
type historySegmentWindows struct {
	engine.GrantBurnDownHistorySegment
	windows []timeutil.ClosedPeriod
}

// layoutHistoryWindows files each window in [first, until) under the segment it
// opens in. Segments without a window opening are left out.
func layoutHistoryWindows(segments []engine.GrantBurnDownHistorySegment, size meter.WindowSize, first, until time.Time) ([]historySegmentWindows, error) {
	var layout []historySegmentWindows

	start := first
	for _, segment := range segments {
		var windows []timeutil.ClosedPeriod
		for start.Before(segment.To) && start.Before(until) {
			end, err := size.NextBoundary(start)
			if err != nil {
				return nil, err
			}

			windows = append(windows, timeutil.ClosedPeriod{From: start, To: end})
			start = end
		}

		if len(windows) > 0 {
			layout = append(layout, historySegmentWindows{GrantBurnDownHistorySegment: segment, windows: windows})
		}
	}

	if start.Before(until) {
		return nil, fmt.Errorf("balance history does not cover window at %s", start)
	}

	return layout, nil
}

type historyWindowGrid struct {
	owner       grant.Owner
	usagePeriod entitlement.UsagePeriod
	segments    []historySegmentWindows

	// The first window can start before the request, but its usage is only
	// known from here on.
	requestedFrom time.Time
	// Windows without events are missing.
	usageByWindowStart map[int64]float64
}

// A segment usage delta covers [segment.From, window.From). We need it when
// the previous window's usage can't tell us how much to deduct at this opening.
func (g historyWindowGrid) needsSegmentUsageDelta(segment historySegmentWindows, i int) bool {
	if !segment.windows[i].From.After(segment.From) {
		// The window opens together with the segment, nothing was used yet.
		return false
	}

	// A grant, a reset or the request itself can start partway through the
	// previous window. Its usage then doesn't line up with the segment start.
	if i == 0 || segment.windows[i-1].From.Before(g.requestedFrom) {
		return true
	}

	switch g.owner.Meter.Aggregation {
	case meter.MeterAggregationUniqueCount:
		// A distinct value in the previous window might have been charged already,
		// so we can't just add that window's count to the running total.
		_, hasEvents := g.usageByWindowStart[segment.windows[i-1].From.Unix()]

		return hasEvents
	default:
		return false
	}
}

// distinctCountsAtOpenings loads the counts behind every usage delta
// withOpeningBalances will ask for, keyed by the time they count up to.
// A value can occur in many windows and still consume credit only once in the
// usage period, so every count starts at the usage period start. That also
// lets one meter query cover a whole usage period.
func (g historyWindowGrid) distinctCountsAtOpenings(ctx context.Context, source streaming.Connector) (map[int64]float64, error) {
	boundsByPeriodStart := make(map[int64][]time.Time)
	boundaryCount := 0
	for _, segment := range g.segments {
		var openings []time.Time
		for i, window := range segment.windows {
			if g.needsSegmentUsageDelta(segment, i) {
				openings = append(openings, window.From)
			}
		}

		if len(openings) == 0 {
			continue
		}

		period, err := g.usagePeriod.GetCurrentPeriodAt(segment.From)
		if err != nil {
			return nil, err
		}

		// A delta is the count at the opening minus the count at the segment start.
		key := period.From.Unix()
		boundsByPeriodStart[key] = append(boundsByPeriodStart[key], segment.From)
		boundsByPeriodStart[key] = append(boundsByPeriodStart[key], openings...)
		boundaryCount += 1 + len(openings)
	}

	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Int("query.distinct_batches_planned", len(boundsByPeriodStart)),
		attribute.Int("query.distinct_boundaries_planned", boundaryCount),
	)

	counts := make(map[int64]float64)
	for periodStart, bounds := range boundsByPeriodStart {
		from := time.Unix(periodStart, 0)

		query := g.owner.DefaultQueryParams.Clone()
		query.From = &from
		query.To = &bounds[len(bounds)-1]
		query.UniqueCountAt = bounds

		rows, err := source.QueryMeter(ctx, g.owner.Namespace, g.owner.Meter, query)
		if err != nil {
			return nil, fmt.Errorf("failed to query distinct counts at window openings: %w", err)
		}

		if len(rows) != len(bounds) {
			return nil, fmt.Errorf("expected %d distinct counts, got %d", len(bounds), len(rows))
		}

		for _, row := range rows {
			counts[row.WindowEnd.Unix()] = row.Value
		}
	}

	return counts, nil
}

// withOpeningBalances reports each window's own usage and the balance and
// overage it opens with. usageBetween is only asked for the usage between a
// segment start and a later window opening.
func (g historyWindowGrid) withOpeningBalances(usageBetween func(from, to time.Time) (float64, error)) ([]EntitlementBalanceHistoryWindow, error) {
	windows := make([]EntitlementBalanceHistoryWindow, 0)

	for _, segment := range g.segments {
		grantBalance := segment.BalanceAtStart.Balance()
		// Usage in the segment before the current window opens.
		var usage float64

		for i, window := range segment.windows {
			if g.needsSegmentUsageDelta(segment, i) {
				delta, err := usageBetween(segment.From, window.From)
				if err != nil {
					return nil, fmt.Errorf("failed to get usage at window opening: %w", err)
				}

				usage = delta
			} else if i > 0 {
				previous, hasEvents := g.usageByWindowStart[segment.windows[i-1].From.Unix()]
				switch g.owner.Meter.Aggregation {
				case meter.MeterAggregationLatest:
					// The last reading stays in effect through windows without events.
					if hasEvents {
						usage = previous
					}
				default:
					usage += previous
				}
			}

			// A window opening together with the segment shows where the segment
			// starts. Later ones deduct the usage since then.
			balance, overage := grantBalance, segment.OverageAtStart
			if window.From.After(segment.From) {
				// FIXME: clean up these calculations
				// deduct balance and increase overage if needed
				overage += usage
				if balance > 0 {
					covered := min(balance, overage)
					balance -= covered
					overage -= covered
				}
			}

			windows = append(windows, EntitlementBalanceHistoryWindow{
				From:           window.From,
				To:             window.To,
				UsageInPeriod:  g.usageByWindowStart[window.From.Unix()],
				BalanceAtStart: balance,
				OverageAtStart: overage,
			})
		}
	}

	return windows, nil
}
