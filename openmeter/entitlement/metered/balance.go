package meteredentitlement

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/engine"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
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
	ctx, span := e.tracer.Start(ctx, "meteredentitlement.GetEntitlementBalance", trace.WithAttributes(
		attribute.String("entitlement_id", entitlementID.ID),
		attribute.String("at", at.Format(time.RFC3339)),
	))
	defer span.End()

	e.logger.DebugContext(ctx, "Getting entitlement balance", "entitlement", entitlementID, "at", at)

	// We round up to closest full minute to include all the partial usage in the last minute of querying
	// Not that this will never throw us to a different usage period
	if trunc := at.Truncate(time.Minute); trunc.Before(at) {
		at = trunc.Add(time.Minute)
	}

	nsOwner := models.NamespacedID{
		Namespace: entitlementID.Namespace,
		ID:        entitlementID.ID,
	}

	startOfPeriod, err := e.ownerConnector.GetUsagePeriodStartAt(ctx, nsOwner, at)
	if err != nil {
		return nil, fmt.Errorf("failed to get current usage period start at: %w", err)
	}

	// Let's calculate balance since the last snapshot
	res, err := e.balanceConnector.GetBalanceAt(ctx, nsOwner, at)
	if err != nil {
		return nil, fmt.Errorf("failed to get balance since snapshot: %w", err)
	}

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
		StartOfPeriod:             startOfPeriod,
	}, nil
}

func (e *connector) GetEntitlementBalanceHistory(ctx context.Context, entitlementID models.NamespacedID, params BalanceHistoryParams) ([]EntitlementBalanceHistoryWindow, engine.GrantBurnDownHistory, error) {
	ctx, span := e.tracer.Start(ctx, "meteredentitlement.GetEntitlementBalanceHistory")
	defer span.End()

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
	size := meter.WindowSize(params.WindowSize)
	first, err := size.Truncate(period.From)
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, err
	}

	// Due to windowing, it is possible that a window is before the entitlement's startOfMeasurement, we need to filter these out
	if first.Before(ent.MeasureUsageFrom) {
		first, err = size.NextBoundary(first)
		if err != nil {
			return nil, engine.GrantBurnDownHistory{}, err
		}
	}

	// 1. Let's get the history for the period
	historyPeriod := period
	// If the window starts earlier than our period, we need to query the engine starting from the window start
	if first.Before(period.From) {
		historyPeriod.From = first
	}

	result, err := e.balanceConnector.GetBalanceForPeriod(ctx, owner.NamespacedID, historyPeriod)
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to get balance history: %w", err)
	}

	if !first.Before(period.To) {
		return []EntitlementBalanceHistoryWindow{}, result.History, nil
	}

	segments := result.History.Segments()
	if owner.Meter.Aggregation == meter.MeterAggregationLatest {
		// Starting an engine run mid-period resets LATEST grants to their limits.
		// Use the original segment for windows so a shorter history request sees the same readings.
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
				return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to get LATEST grant history: %w", err)
			}

			segments = full.History.Segments()
		}
	}

	// 2. Let's query the windowed usage data
	query := owner.DefaultQueryParams
	query.From, query.To = &period.From, &period.To
	query.WindowSize, query.WindowTimeZone = &size, &params.WindowTimeZone
	rows, err := e.streamingConnector.QueryMeter(ctx, owner.Namespace, owner.Meter, query)
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to query windowed usage: %w", err)
	}

	// Clickhouse only returns rows where there is usage data. The history response needs to contain each window even if there is no usage data, so we need to fill in the missing windows with 0 usage
	// A LATEST reading of zero is a real reading.
	usageByStart := make(map[int64]float64, len(rows))
	for _, row := range rows {
		usageByStart[row.WindowStart.Unix()] = owner.ConvertUsage(row.Value)
	}

	querier := balance.NewUsageQuerier(balance.UsageQuerierConfig{
		StreamingConnector: e.streamingConnector,
		DescribeOwner:      func(context.Context, models.NamespacedID) (grant.Owner, error) { return owner, nil },
		GetUsagePeriodStartAt: func(_ context.Context, _ models.NamespacedID, at time.Time) (time.Time, error) {
			period, err := ent.UsagePeriod.GetCurrentPeriodAt(at)
			return period.From, err
		},
	})
	// 3. and then we merge the two
	grid := historyWindowGrid{
		period:      period,
		size:        size,
		first:       first,
		usage:       usageByStart,
		segments:    segments,
		owner:       owner,
		usagePeriod: ent.UsagePeriod,
	}
	queryUsage := func(from, to time.Time) (float64, error) {
		return querier.QueryUsage(ctx, owner.NamespacedID, timeutil.ClosedPeriod{From: from, To: to})
	}
	if owner.Meter.Aggregation == meter.MeterAggregationUniqueCount {
		counts, err := grid.distinctCountsAtOpenings(ctx, e.streamingConnector)
		if err != nil {
			return nil, engine.GrantBurnDownHistory{}, err
		}

		queryUsage = func(from, to time.Time) (float64, error) {
			return owner.ConvertUsage(counts[to.Unix()] - counts[from.Unix()]), nil
		}
	}

	windows, err := grid.withOpeningBalances(queryUsage)
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, err
	}

	return windows, result.History, nil
}

type historyWindowGrid struct {
	segments    []engine.GrantBurnDownHistorySegment
	owner       grant.Owner
	usagePeriod entitlement.UsagePeriod
	period      timeutil.ClosedPeriod
	size        meter.WindowSize
	first       time.Time
	usage       map[int64]float64
}

// A value can occur in many windows and still consume credit only once in the
// usage period. Get the counts at both ends of each segment-to-opening delta.
func (g historyWindowGrid) distinctCountsAtOpenings(ctx context.Context, source streaming.Connector) (map[int64]float64, error) {
	boundsByPeriod := make(map[int64][]time.Time)
	start := g.first
	for _, segment := range g.segments {
		var bounds []time.Time
		var previous time.Time
		for start.Before(segment.To) && start.Before(g.period.To) {
			_, observed := g.usage[previous.Unix()]
			if start.After(segment.From) && g.needsUsageDelta(previous, observed) {
				if len(bounds) == 0 {
					bounds = append(bounds, segment.From)
				}

				bounds = append(bounds, start)
			}

			next, err := g.size.NextBoundary(start)
			if err != nil {
				return nil, err
			}

			previous, start = start, next
		}

		if len(bounds) == 0 {
			continue
		}

		period, err := g.usagePeriod.GetCurrentPeriodAt(segment.From)
		if err != nil {
			return nil, err
		}

		key := period.From.Unix()
		boundsByPeriod[key] = append(boundsByPeriod[key], bounds...)
	}

	counts := make(map[int64]float64)
	for periodStart, bounds := range boundsByPeriod {
		from := time.Unix(periodStart, 0)
		query := g.owner.DefaultQueryParams.Clone()
		query.From, query.To = &from, &bounds[len(bounds)-1]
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

// Partial windows need a delta from the segment start. Distinct counts also
// need that delta after any populated window, since values can repeat.
func (g historyWindowGrid) needsUsageDelta(previous time.Time, observed bool) bool {
	return previous.Before(g.period.From) || (g.owner.Meter.Aggregation == meter.MeterAggregationUniqueCount && observed)
}

func (g historyWindowGrid) withOpeningBalances(queryUsage func(from, to time.Time) (float64, error)) ([]EntitlementBalanceHistoryWindow, error) {
	windows := make([]EntitlementBalanceHistoryWindow, 0)
	start := g.first
	for _, segment := range g.segments {
		if !start.Before(segment.To) {
			continue
		}

		// We'll use these balances to continuously deduct usage from
		grantBalance := segment.BalanceAtStart.Balance()
		var previous time.Time
		var usage float64
		for start.Before(segment.To) && start.Before(g.period.To) {
			end, err := g.size.NextBoundary(start)
			if err != nil {
				return nil, err
			}

			balance, overage := grantBalance, segment.OverageAtStart
			if start.After(segment.From) {
				value, observed := g.usage[previous.Unix()]
				switch {
				case g.needsUsageDelta(previous, observed):
					// A grant or reset can start a segment partway through the previous window.
					// We need to query the usage between the two timestamps. Distinct
					// counts also need a period-wide delta when a window has events.
					usage, err = queryUsage(segment.From, start)
					if err != nil {
						return nil, fmt.Errorf("failed to get usage at window opening: %w", err)
					}
				case g.owner.Meter.Aggregation == meter.MeterAggregationLatest:
					if observed {
						usage = value
					}
				default:
					usage += value
				}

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
				From:           start,
				To:             end,
				UsageInPeriod:  g.usage[start.Unix()],
				BalanceAtStart: balance,
				OverageAtStart: overage,
			})
			previous, start = start, end
		}
	}

	if start.Before(g.period.To) {
		return nil, fmt.Errorf("balance history does not cover window at %s", start)
	}

	return windows, nil
}
