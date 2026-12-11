package service

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	tracexv2 "github.com/openmeterio/openmeter/pkg/framework/tracex/v2"
)

// GetEventDeliveryStatus reads persisted state without registry validation or provider calls.
func (s *Service) GetEventDeliveryStatus(ctx context.Context, input v4.GetEventDeliveryStatusInput) (*v4.EventDeliveryStatus, error) {
	return tracexv2.NewSpan(
		s.tracer,
		"notification.service.get_event_delivery_status",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
			attribute.String("notification.event.id", input.EventID),
			attribute.String("notification.channel.id", input.ChannelID),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid get event delivery status input: %w", err)
		}

		return s.adapter.GetEventDeliveryStatus(ctx, input)
	})
}

// ListEventDeliveryStatuses reads persisted state without registry validation or provider calls.
func (s *Service) ListEventDeliveryStatuses(ctx context.Context, input v4.ListEventDeliveryStatusesInput) (*v4.ListEventDeliveryStatusesResult, error) {
	return tracexv2.NewSpan(
		s.tracer,
		"notification.service.list_event_delivery_statuses",
		trace.WithAttributes(
			attribute.String("namespace", input.Namespace),
		),
	).Do2(ctx, func(ctx context.Context) (*v4.ListEventDeliveryStatusesResult, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("invalid list event delivery statuses input: %w", err)
		}

		if input.Limit == nil {
			input.Limit = new(defaultListLimit)
		}

		return s.adapter.ListEventDeliveryStatuses(ctx, input)
	})
}
