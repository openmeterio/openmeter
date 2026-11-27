package v4

import (
	"context"
	"errors"

	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
)

var _ Service = UnimplementedService{}

// UnimplementedService stands in for the Notification service until it
// exists, so the API can already serve the target shapes. Every operation
// returns a not implemented error. Remove it once the real service is wired.
type UnimplementedService struct{}

var errServiceNotImplemented = models.NewGenericNotImplementedError(errors.New("notification v4 service is not implemented yet"))

func (UnimplementedService) ListEvents(context.Context, ListEventsInput) (pagination.Result[EventWithDeliverySummary], error) {
	return pagination.Result[EventWithDeliverySummary]{}, errServiceNotImplemented
}

func (UnimplementedService) GetEvent(context.Context, models.NamespacedID) (*EventWithDeliveryStatuses, error) {
	return nil, errServiceNotImplemented
}

func (UnimplementedService) ResendEvent(context.Context, ResendEventInput) error {
	return errServiceNotImplemented
}

func (UnimplementedService) SendTestEvent(context.Context, SendTestEventInput) (*EventWithDeliveryStatuses, error) {
	return nil, errServiceNotImplemented
}

func (UnimplementedService) ListRules(context.Context, ListRulesInput) (pagination.Result[Rule], error) {
	return pagination.Result[Rule]{}, errServiceNotImplemented
}

func (UnimplementedService) CreateRule(context.Context, CreateRuleInput) (*Rule, error) {
	return nil, errServiceNotImplemented
}

func (UnimplementedService) GetRule(context.Context, models.NamespacedID) (*Rule, error) {
	return nil, errServiceNotImplemented
}

func (UnimplementedService) ReplaceRule(context.Context, ReplaceRuleInput) (*Rule, error) {
	return nil, errServiceNotImplemented
}

func (UnimplementedService) DeleteRule(context.Context, models.NamespacedID) error {
	return errServiceNotImplemented
}

func (UnimplementedService) ListChannels(context.Context, ListChannelsInput) (pagination.Result[Channel], error) {
	return pagination.Result[Channel]{}, errServiceNotImplemented
}

func (UnimplementedService) CreateChannel(context.Context, CreateChannelInput) (*Channel, error) {
	return nil, errServiceNotImplemented
}

func (UnimplementedService) GetChannel(context.Context, models.NamespacedID) (*Channel, error) {
	return nil, errServiceNotImplemented
}

func (UnimplementedService) ReplaceChannel(context.Context, ReplaceChannelInput) (*Channel, error) {
	return nil, errServiceNotImplemented
}

func (UnimplementedService) DeleteChannel(context.Context, models.NamespacedID) (*Channel, error) {
	return nil, errServiceNotImplemented
}
