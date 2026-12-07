package balance

import (
	"context"
	"fmt"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// UsageQuerier is a helper for querying usage for a given owner and period.
type UsageQuerier interface {
	QueryUsage(ctx context.Context, period timeutil.ClosedPeriod) (float64, error)
}

type UsageQuerierConfig struct {
	StreamingConnector streaming.Connector
	UsageCache         cache.Service
	UsageCachePolicy   cache.CachePolicy
	Owner              grant.Owner
	// UsagePeriods are ordered by start time. A boundary shared by adjacent
	// periods belongs to the earlier one for the UNIQUE_COUNT baseline query.
	UsagePeriods []timeutil.ClosedPeriod
}

type usageQuerier struct {
	UsageQuerierConfig
}

func NewUsageQuerier(conf UsageQuerierConfig) UsageQuerier {
	return &usageQuerier{
		UsageQuerierConfig: conf,
	}
}

var _ UsageQuerier = (*usageQuerier)(nil)

func (u *usageQuerier) QueryUsage(ctx context.Context, period timeutil.ClosedPeriod) (float64, error) {
	owner := u.Owner
	params := owner.DefaultQueryParams.Clone()

	// Let's query the meter based on the aggregation
	switch owner.Meter.Aggregation {
	case meter.MeterAggregationUniqueCount:
		periodStart, err := u.periodStartAt(period.From)
		if err != nil {
			return 0.0, err
		}

		// To get the UNIQUE_COUNT value between `from` and `to` we need to:
		// 1. Query between the period start and `to` to get the unique count at `to`
		// 2. Query between the period start and `from` to get the unique count at `from`
		// 3. Subtract the two values
		params.From = &periodStart
		params.To = &period.To

		var (
			valueTo   = 0.0
			valueFrom = 0.0
		)

		if !periodStart.Equal(period.To) {
			trace.SpanFromContext(ctx).SetAttributes(attribute.Float64("query.distinct_end_read_range_seconds", period.To.Sub(periodStart).Seconds()))
			rows, err := u.StreamingConnector.QueryMeter(ctx, owner.Namespace, owner.Meter, params)
			if err != nil {
				return 0.0, fmt.Errorf("failed to query meter %s: %w", owner.Meter.Key, err)
			}

			valueTo, err = u.getValueFromRows(rows)
			if err != nil {
				return 0.0, err
			}
		}

		params.To = &period.From

		// If the two times are different we need to query the value at `from`
		if !params.From.Equal(*params.To) && !periodStart.Equal(period.From) {
			trace.SpanFromContext(ctx).SetAttributes(attribute.Float64("query.distinct_start_read_range_seconds", period.From.Sub(periodStart).Seconds()))
			rows, err := u.StreamingConnector.QueryMeter(ctx, owner.Namespace, owner.Meter, params)
			if err != nil {
				return 0.0, fmt.Errorf("failed to query meter %s: %w", owner.Meter.Key, err)
			}

			valueFrom, err = u.getValueFromRows(rows)
			if err != nil {
				return 0.0, err
			}
		}

		// Let's do an accurate subsctraction
		vTo := alpacadecimal.NewFromFloat(valueTo)
		vFrom := alpacadecimal.NewFromFloat(valueFrom)

		return owner.ConvertUsage(vTo.Sub(vFrom).InexactFloat64()), nil

	// For other aggregation types we can simply query the meter
	case meter.MeterAggregationSum, meter.MeterAggregationCount, meter.MeterAggregationLatest:
		// If the two times are the same we can return 0.0 as there's no usage
		if period.From.Equal(period.To) {
			return 0.0, nil
		}

		params.From = &period.From
		params.To = &period.To

		// Let's query the meter
		var (
			rows []meter.MeterQueryRow
			err  error
		)
		if u.UsageCache != nil && owner.UsageCacheIdentifier != "" && u.UsageCachePolicy != cache.CachePolicyDisabled {
			rows, err = u.UsageCache.QueryMeter(ctx, cache.QueryMeterInput{
				Namespace:  owner.Namespace,
				Identifier: owner.UsageCacheIdentifier,
				Meter:      owner.Meter,
				Params:     params,
				Policy:     u.UsageCachePolicy,
			})
		} else {
			rows, err = u.StreamingConnector.QueryMeter(ctx, owner.Namespace, owner.Meter, params)
		}

		if err != nil {
			return 0.0, fmt.Errorf("failed to query meter %s: %w", owner.Meter.Key, err)
		}

		usage, err := u.getValueFromRows(rows)
		if err != nil {
			return 0.0, err
		}

		// Convert raw metered usage into the entitlement's billing unit (OM-400).
		// Identity when the owner has no UnitConfig. Both the engine's usage source
		// and the snapshot service's backfill querier route through here, so converted
		// and raw usage can never be mixed for a given owner.
		return owner.ConvertUsage(usage), nil
	default:
		return 0.0, fmt.Errorf("unsupported aggregation %s", owner.Meter.Aggregation)
	}
}

func (u *usageQuerier) periodStartAt(at time.Time) (time.Time, error) {
	for _, period := range u.UsagePeriods {
		if period.ContainsInclusive(at) {
			return period.From, nil
		}
	}

	return time.Time{}, fmt.Errorf("no usage period contains %s", at)
}

func (u *usageQuerier) getValueFromRows(rows []meter.MeterQueryRow) (float64, error) {
	// We expect only one row
	if len(rows) > 1 {
		return 0.0, fmt.Errorf("expected 1 row, got %d", len(rows))
	}

	if len(rows) == 0 {
		return 0.0, nil
	}

	return rows[0].Value, nil
}
