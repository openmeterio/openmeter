package eventhandler

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	oteltracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/openmeterio/openmeter/openmeter/notification"
)

func TestReconcileListsEventsThroughService(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{
			name: "no due deliveries",
		},
		{
			name: "service failure is propagated",
			err:  errors.New("failed to list events"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// given a service that finds no work or fails, without a direct repository
			service := &reconcileNotificationService{err: tt.err}
			handler := &Handler{
				service:        service,
				workerPoolSize: 1,
				logger:         slog.New(slog.DiscardHandler),
				tracer:         oteltracenoop.NewTracerProvider().Tracer("test"),
			}

			// when polling for deliveries to reconcile
			err := handler.Reconcile(t.Context())

			// then discovery goes through the service and preserves its error
			require.ErrorIs(t, err, tt.err)
			require.Len(t, service.inputs, 1)

			input := service.inputs[0]
			require.Empty(t, input.Namespaces)
			require.NotNil(t, input.Expand)
			require.True(t, input.Expand.DeliveryStatus)
			require.Equal(t, []string{"PENDING", "SENDING", "RESENDING"}, *input.DeliveryStatus.In)
		})
	}
}

type reconcileNotificationService struct {
	notification.Service
	inputs []notification.ListEventsInput
	err    error
}

func (s *reconcileNotificationService) ListEvents(_ context.Context, input notification.ListEventsInput) (notification.ListEventsResult, error) {
	s.inputs = append(s.inputs, input)

	return notification.ListEventsResult{}, s.err
}
