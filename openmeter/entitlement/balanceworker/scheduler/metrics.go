package scheduler

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type metrics struct {
	busySkips  metric.Int64Counter
	seeds      metric.Int64Counter
	executions metric.Int64Counter
	duration   metric.Float64Histogram
	lateness   metric.Float64Histogram
	pending    metric.Int64ObservableGauge
	executing  metric.Int64ObservableGauge
}

func newMetrics(meter metric.Meter) (metrics, error) {
	var m metrics
	var err error
	m.busySkips, err = meter.Int64Counter("balance_worker.scheduled.busy_skips", metric.WithDescription("Periodic occurrences skipped because the same entitlement is already being calculated"))
	if err != nil {
		return m, err
	}

	m.seeds, err = meter.Int64Counter("balance_worker.scheduled.seeds", metric.WithDescription("Accepted schedule seeds, including coalesced duplicates"))
	if err != nil {
		return m, err
	}

	m.executions, err = meter.Int64Counter("balance_worker.scheduled.executions", metric.WithDescription("Completed schedule occurrences by outcome; success includes filtered work"))
	if err != nil {
		return m, err
	}

	m.duration, err = meter.Float64Histogram("balance_worker.scheduled.duration", metric.WithUnit("s"), metric.WithDescription("Execution time including lock waits"))
	if err != nil {
		return m, err
	}

	m.lateness, err = meter.Float64Histogram("balance_worker.scheduled.lateness", metric.WithUnit("s"), metric.WithDescription("Delay between due time and execution start"))
	if err != nil {
		return m, err
	}

	m.pending, err = meter.Int64ObservableGauge("balance_worker.scheduled.pending", metric.WithDescription("Queued occurrences per owned partition"))
	if err != nil {
		return m, err
	}

	m.executing, err = meter.Int64ObservableGauge("balance_worker.scheduled.executing", metric.WithDescription("Dispatched occurrences per partition, including at most one waiting for a worker"))

	return m, err
}

func (m metrics) observe(meter metric.Meter, schedules *PeriodicRecalculationScheduler) (metric.Registration, error) {
	registration, err := meter.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
		for _, partition := range schedules.Stats() {
			attrs := metric.WithAttributes(attribute.String("topic", partition.Topic), attribute.Int("partition", int(partition.Partition)))
			observer.ObserveInt64(m.pending, int64(partition.Pending), attrs)
			observer.ObserveInt64(m.executing, int64(partition.Executing), attrs)
		}

		return nil
	}, m.pending, m.executing)
	if err != nil {
		return nil, fmt.Errorf("observe scheduled recalculation queues: %w", err)
	}

	return registration, nil
}
