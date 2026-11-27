package eventtypes

import (
	"context"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/framework/transport/httptransport"
)

type Handler interface {
	ListNotificationEventTypes() ListNotificationEventTypesHandler
	GetNotificationEventType() GetNotificationEventTypeHandler
	TestNotificationEventType() TestNotificationEventTypeHandler
}

// Event types are the same in every namespace, so listing and getting them
// reads the registry without resolving the namespace. Only the test operation
// creates an Event, in the caller's namespace.
type handler struct {
	resolveNamespace func(ctx context.Context) (string, error)
	registry         *v4.EventRegistry
	events           v4.EventService
	options          []httptransport.HandlerOption
}

func New(
	resolveNamespace func(ctx context.Context) (string, error),
	registry *v4.EventRegistry,
	events v4.EventService,
	options ...httptransport.HandlerOption,
) Handler {
	return &handler{
		resolveNamespace: resolveNamespace,
		registry:         registry,
		events:           events,
		options:          options,
	}
}
