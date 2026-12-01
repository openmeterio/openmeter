package meteredentitlement

import (
	"context"
	"fmt"
	"time"

	"github.com/samber/lo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/openmeterio/openmeter/openmeter/credit/engine"
	"github.com/openmeterio/openmeter/openmeter/entitlement"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/convert"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/slicesx"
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
	fullPeriodTruncated := timeutil.ClosedPeriod{
		From: params.From.In(&params.WindowTimeZone).Truncate(time.Minute),
		To:   params.To.In(&params.WindowTimeZone).Truncate(time.Minute),
	}

	// If `to` time is not truncated to minute we assume to query until the next minute so fresh usage data shows up
	if !params.To.Truncate(time.Minute).Equal(*params.To) {
		fullPeriodTruncated.To = fullPeriodTruncated.To.Add(time.Minute)
	}

	// 1. Let's query the windowed usage data
	getBaseQuery := func() streaming.QueryParams {
		base := owner.DefaultQueryParams

		base.From = convert.ToPointer(fullPeriodTruncated.From)
		base.To = convert.ToPointer(fullPeriodTruncated.To)
		base.WindowSize = convert.ToPointer(meter.WindowSize(params.WindowSize))
		base.WindowTimeZone = &params.WindowTimeZone

		return base
	}

	// 2. and we get the windowed usage data
	meterRows, err := e.queryMeter(ctx, owner.Namespace, owner.Meter, getBaseQuery())
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to query meter: %w", err)
	}

	// If we get 0 rows that means the windowsize is larger than the queried period.
	// In this case we simply query for the entire period.
	if len(meterRows) == 0 {
		nonWindowedParams := getBaseQuery()
		nonWindowedParams.WindowSize = nil
		nonWindowedParams.WindowTimeZone = nil
		meterRows, err = e.queryMeter(ctx, owner.NamespacedID.Namespace, owner.Meter, nonWindowedParams)
		if err != nil {
			return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to query meter: %w", err)
		}
	}

	// Clickhouse only returns rows where there is usage data. The history response needs to contain each window even if there is no usage data, so we need to fill in the missing windows with 0 usage

	// We need to truncate to the window size
	startOfFirstWindowThatShouldBePresent, err := meter.WindowSize(params.WindowSize).Truncate(fullPeriodTruncated.From)
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to truncate to window size: %w", err)
	}

	endOfLastWindowThatShouldBePresent, err := meter.WindowSize(params.WindowSize).Truncate(fullPeriodTruncated.To)
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to truncate to window size: %w", err)
	}

	// If we did truncate we need to advance one window size to the right so the original period.To is included
	if !endOfLastWindowThatShouldBePresent.Equal(fullPeriodTruncated.To) {
		endOfLastWindowThatShouldBePresent, err = meter.WindowSize(params.WindowSize).AddTo(endOfLastWindowThatShouldBePresent)
		if err != nil {
			return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to add window size: %w", err)
		}
	}

	// Now, let's fill the missing windows
	allRows := make([]meter.MeterQueryRow, 0)

	// by this point we know we can add params.WindowSize
	for current := startOfFirstWindowThatShouldBePresent; current.Before(endOfLastWindowThatShouldBePresent); current, _ = meter.WindowSize(params.WindowSize).AddTo(current) {
		wEnd, _ := meter.WindowSize(params.WindowSize).AddTo(current)
		row := meter.MeterQueryRow{
			WindowStart: current,
			WindowEnd:   wEnd,
		}

		// Let's see if there's a matching row in meterRows
		matchingRow, ok := lo.Find(meterRows, func(row meter.MeterQueryRow) bool {
			return row.WindowStart.Equal(current) && row.WindowEnd.Equal(wEnd)
		})

		if ok {
			row.Value = owner.ConvertUsage(matchingRow.Value)
			row.Subject = matchingRow.Subject
			row.GroupBy = matchingRow.GroupBy
		}

		allRows = append(allRows, row)
	}

	// Due to windowing, it is possible that a window is before the entitlement's startOfMeasurement, we need to filter these out
	allRows = lo.Filter(allRows, func(row meter.MeterQueryRow, _ int) bool {
		return !row.WindowStart.Before(ent.MeasureUsageFrom)
	})

	// 2. Let's get the history for the period
	periodToQueryEngine := fullPeriodTruncated

	if len(allRows) > 0 {
		// If the window starts earlier than our period, we need to query the engine starting from the window start
		if allRows[0].WindowStart.Before(fullPeriodTruncated.From) {
			periodToQueryEngine.From = allRows[0].WindowStart
		}
	}

	historyRes, err := e.balanceConnector.GetBalanceForPeriod(ctx, owner.NamespacedID, timeutil.ClosedPeriod{
		From: periodToQueryEngine.From,
		To:   periodToQueryEngine.To,
	})
	if err != nil {
		return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to get balance history: %w", err)
	}

	segments := historyRes.History.Segments()
	if len(segments) == 0 {
		return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("returned history is empty")
	}

	windows := make([]EntitlementBalanceHistoryWindow, 0, len(allRows))
	previousSegment := -1
	var segmentBalance, usageSinceSegmentStart float64
	for _, row := range allRows {
		segment, idx, ok := slicesx.Last(segments, func(segment engine.GrantBurnDownHistorySegment) bool {
			return !segment.From.After(row.WindowStart)
		})
		if !ok {
			return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("no balance found for time %s", row.WindowStart.Format(time.RFC3339))
		}

		if idx != previousSegment {
			segmentBalance = segment.BalanceAtStart.Balance()
			usageSinceSegmentStart = 0
			previousSegment = idx

			// A grant or reset can start a segment partway through the previous window.
			if segment.From.Before(row.WindowStart) {
				query := getBaseQuery()
				query.From = &segment.From
				query.To = &row.WindowStart
				query.WindowSize = nil
				query.WindowTimeZone = nil
				rows, err := e.queryMeter(ctx, owner.Namespace, owner.Meter, query)
				if err != nil {
					return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("failed to query meter: %w", err)
				}

				if len(rows) > 1 {
					return nil, engine.GrantBurnDownHistory{}, fmt.Errorf("expected at most 1 row, got %d", len(rows))
				}

				if len(rows) == 1 {
					usageSinceSegmentStart = owner.ConvertUsage(rows[0].Value)
				}
			}
		}

		balance, overage := segmentBalance, segment.OverageAtStart
		if row.WindowStart.After(segment.From) {
			// The engine burns carried overage together with usage in the segment.
			overage += usageSinceSegmentStart
			if balance > 0 {
				covered := min(balance, overage)
				balance -= covered
				overage -= covered
			}
		}

		windows = append(windows, EntitlementBalanceHistoryWindow{
			From:           row.WindowStart.In(&params.WindowTimeZone),
			To:             row.WindowEnd.In(&params.WindowTimeZone),
			UsageInPeriod:  row.Value,
			BalanceAtStart: balance,
			OverageAtStart: overage,
		})
		usageSinceSegmentStart += row.Value
	}

	return windows, historyRes.History, nil
}

// queryMeter is a wrapper around streamingConnector.QueryMeter that accepts a 0 length period and returns 0 for it
func (e *connector) queryMeter(ctx context.Context, namespace string, m meter.Meter, params streaming.QueryParams) ([]meter.MeterQueryRow, error) {
	if params.From != nil && params.To != nil && params.From.Equal(*params.To) {
		return []meter.MeterQueryRow{
			{
				Value:       0,
				WindowStart: *params.From,
				WindowEnd:   *params.To,
			},
		}, nil
	}

	return e.streamingConnector.QueryMeter(ctx, namespace, m, params)
}
