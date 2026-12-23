package metrics

import (
	"go.opentelemetry.io/otel/attribute"

	"github.com/openmeterio/openmeter/openmeter/meter"
)

// MeterAggregation exports only known meter types, including on failed requests.
func MeterAggregation(aggregation meter.MeterAggregation) attribute.KeyValue {
	if !aggregation.IsValid(string(aggregation)) {
		return attribute.String("meter.aggregation", "unknown")
	}

	return attribute.String("meter.aggregation", string(aggregation))
}
