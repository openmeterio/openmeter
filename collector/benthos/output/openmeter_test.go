package output

import (
	"context"
	"testing"

	_ "github.com/redpanda-data/benthos/v4/public/components/pure"
	"github.com/redpanda-data/benthos/v4/public/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestUpdateMessageSpanSetsMappedAttributes(t *testing.T) {
	// given an output configured with the default tracing attributes mapping
	conf, err := openmeterOutputConfig().ParseYAML(`url: http://localhost:8888`, nil)
	require.NoError(t, err)

	output, err := newOpenMeterOutput(conf, service.MockResources())
	require.NoError(t, err)

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))

	msg := service.NewMessage([]byte(`{"id":"event-id","source":"event-source","subject":"event-subject","type":"request"}`))
	ctx, span := provider.Tracer("test").Start(context.Background(), "message")

	// when the message span is updated
	output.UpdateMessageSpan(context.Background(), msg.WithContext(ctx))
	span.End()

	// then the mapped event fields are set as span attributes
	require.Len(t, recorder.Ended(), 1)
	assert.ElementsMatch(t, []attribute.KeyValue{
		attribute.String("openmeter.event.id", "event-id"),
		attribute.String("openmeter.event.source", "event-source"),
		attribute.String("openmeter.event.subject", "event-subject"),
	}, recorder.Ended()[0].Attributes())
}
