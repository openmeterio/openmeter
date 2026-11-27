package channels

import (
	"context"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/framework/transport/httptransport"
)

type Handler interface {
	ListNotificationChannels() ListNotificationChannelsHandler
	CreateNotificationChannel() CreateNotificationChannelHandler
	GetNotificationChannel() GetNotificationChannelHandler
	UpdateNotificationChannel() UpdateNotificationChannelHandler
	DeleteNotificationChannel() DeleteNotificationChannelHandler
}

type handler struct {
	resolveNamespace func(ctx context.Context) (string, error)
	service          v4.ChannelService
	options          []httptransport.HandlerOption
}

func New(
	resolveNamespace func(ctx context.Context) (string, error),
	service v4.ChannelService,
	options ...httptransport.HandlerOption,
) Handler {
	return &handler{
		resolveNamespace: resolveNamespace,
		service:          service,
		options:          options,
	}
}
