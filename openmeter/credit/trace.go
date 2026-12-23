package credit

import (
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/openmeterio/openmeter/openmeter/credit/engine"
	creditmetrics "github.com/openmeterio/openmeter/openmeter/credit/metrics"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type ctrace struct{}

var cTrace = &ctrace{}

func (c ctrace) WithOwner(owner models.NamespacedID) trace.SpanStartEventOption {
	return trace.WithAttributes(
		attribute.String("owner_id", owner.ID),
		attribute.String("owner_namespace", owner.Namespace),
	)
}

func (c ctrace) WithPeriod(period timeutil.ClosedPeriod) trace.SpanStartEventOption {
	return trace.WithAttributes(
		attribute.Float64("query.range_seconds", period.To.Sub(period.From).Seconds()),
	)
}

func (c ctrace) WithEngineParams(params engine.RunParams) trace.SpanStartEventOption {
	return trace.WithAttributes(
		creditmetrics.MeterAggregation(params.Meter.Aggregation),
		attribute.Float64("query.range_seconds", params.Until.Sub(params.StartingSnapshot.At).Seconds()),
		attribute.Int("query.grant_count", len(params.Grants)),
		attribute.Int("query.reset_count", len(params.Resets.GetTimes())),
	)
}
