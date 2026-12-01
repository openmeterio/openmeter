package balance

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// UsageQuerier is a helper for querying usage for a given owner and period.
type UsageQuerier interface {
	QueryUsage(ctx context.Context, ownerID models.NamespacedID, period timeutil.ClosedPeriod) (float64, error)
}

// PhaseUsageReader queries the same customer, meter and filters for a half-open interval.
// Value also reports whether the scalar read suggested an empty interval. Only
// HasEvents can certify that no matching source rows exist.
type PhaseUsageReader struct {
	Value     func(timeutil.ClosedPeriod) (value float64, empty bool, err error)
	HasEvents func(timeutil.ClosedPeriod) (bool, error)
}

// PhaseUsageQuery returns the phase's raw usage. The owner applies unit conversion once.
type PhaseUsageQuery func(timeutil.ClosedPeriod, PhaseUsageReader) (float64, error)

type GetBalanceWithUsageQueryInput struct {
	OwnerID    models.NamespacedID
	At         time.Time
	UsageQuery PhaseUsageQuery
}

func (i GetBalanceWithUsageQueryInput) Validate() error {
	var errs []error
	if err := i.OwnerID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("owner ID: %w", err))
	}

	if i.At.IsZero() {
		errs = append(errs, errors.New("at is required"))
	}

	if i.UsageQuery == nil {
		errs = append(errs, errors.New("usage query is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type UsageQuerierConfig struct {
	PhaseUsageQuery       PhaseUsageQuery
	StreamingConnector    streaming.Connector
	DescribeOwner         func(ctx context.Context, id models.NamespacedID) (grant.Owner, error)
	GetUsagePeriodStartAt func(ctx context.Context, ownerID models.NamespacedID, at time.Time) (time.Time, error)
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

func (u *usageQuerier) QueryUsage(ctx context.Context, ownerID models.NamespacedID, period timeutil.ClosedPeriod) (float64, error) {
	owner, err := u.DescribeOwner(ctx, ownerID)
	if err != nil {
		return 0.0, err
	}

	var rawUsage float64
	switch owner.Meter.Aggregation {
	case meter.MeterAggregationUniqueCount:
		rawUsage, err = u.queryUniqueCount(ctx, ownerID, owner, period)
	case meter.MeterAggregationSum, meter.MeterAggregationCount, meter.MeterAggregationLatest:
		if period.From.Equal(period.To) {
			return 0, nil
		}

		rawUsage, err = u.queryPhase(ctx, ownerID.Namespace, owner, period)
	default:
		return 0, fmt.Errorf("unsupported aggregation %s", owner.Meter.Aggregation)
	}

	if err != nil {
		return 0, err
	}

	// Grant calculations and snapshot backfills both consume the owner's billing unit.
	return owner.ConvertUsage(rawUsage), nil
}

// Compare cumulative distinct counts so a value already seen in an earlier
// grant phase contributes no new usage in this one.
func (u *usageQuerier) queryUniqueCount(ctx context.Context, ownerID models.NamespacedID, owner grant.Owner, period timeutil.ClosedPeriod) (float64, error) {
	start, err := u.GetUsagePeriodStartAt(ctx, ownerID, period.From)
	if err != nil {
		return 0, err
	}

	countThrough := func(at time.Time) (float64, error) {
		if start.Equal(at) {
			return 0, nil
		}

		value, _, err := u.readMeter(ctx, ownerID.Namespace, owner, timeutil.ClosedPeriod{From: start, To: at})

		return value, err
	}

	endCount, err := countThrough(period.To)
	if err != nil {
		return 0, err
	}

	startCount, err := countThrough(period.From)
	if err != nil {
		return 0, err
	}

	delta := alpacadecimal.NewFromFloat(endCount).Sub(alpacadecimal.NewFromFloat(startCount))

	return delta.InexactFloat64(), nil
}

func (u *usageQuerier) queryPhase(ctx context.Context, namespace string, owner grant.Owner, period timeutil.ClosedPeriod) (float64, error) {
	read := func(window timeutil.ClosedPeriod) (float64, bool, error) {
		return u.readMeter(ctx, namespace, owner, window)
	}

	// LATEST needs the last value across the whole phase.
	if u.PhaseUsageQuery != nil && owner.Meter.Aggregation != meter.MeterAggregationLatest {
		if hasEvents := u.phaseEventCheck(ctx, namespace, owner); hasEvents != nil {
			return u.PhaseUsageQuery(period, PhaseUsageReader{Value: read, HasEvents: hasEvents})
		}
	}

	value, _, err := read(period)

	return value, err
}

// Prefer matching raw events. A count can also establish emptiness, but positive
// and negative SUM inputs can cancel even when the interval contains events.
func (u *usageQuerier) phaseEventCheck(ctx context.Context, namespace string, owner grant.Owner) func(timeutil.ClosedPeriod) (bool, error) {
	if source, ok := u.StreamingConnector.(streaming.MeterEventChecker); ok {
		return func(period timeutil.ClosedPeriod) (bool, error) {
			return source.HasMeterEvents(ctx, namespace, owner.Meter, meterQueryParams(owner, period))
		}
	}

	if owner.Meter.Aggregation == meter.MeterAggregationCount {
		return func(period timeutil.ClosedPeriod) (bool, error) {
			count, _, err := u.readMeter(ctx, namespace, owner, period)
			return count != 0, err
		}
	}

	return nil
}

func (u *usageQuerier) readMeter(ctx context.Context, namespace string, owner grant.Owner, period timeutil.ClosedPeriod) (value float64, empty bool, err error) {
	rows, err := u.StreamingConnector.QueryMeter(ctx, namespace, owner.Meter, meterQueryParams(owner, period))
	if err != nil {
		return 0, false, fmt.Errorf("failed to query meter %s: %w", owner.Meter.Key, err)
	}

	value, err = singleMeterValue(rows)
	empty = len(rows) == 0 || (owner.Meter.Aggregation == meter.MeterAggregationCount && value == 0)

	return value, empty, err
}

func singleMeterValue(rows []meter.MeterQueryRow) (float64, error) {
	switch len(rows) {
	case 0:
		return 0, nil
	case 1:
		return rows[0].Value, nil
	default:
		return 0, fmt.Errorf("expected 1 row, got %d", len(rows))
	}
}

func meterQueryParams(owner grant.Owner, period timeutil.ClosedPeriod) streaming.QueryParams {
	params := owner.DefaultQueryParams
	params.From, params.To = &period.From, &period.To

	return params
}
