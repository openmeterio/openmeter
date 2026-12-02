package service

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/samber/lo"
	"go.opentelemetry.io/otel/trace"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/framework/lockr"
	"github.com/openmeterio/openmeter/pkg/models"
)

const defaultListLimit = 100

// Config supplies persistence, transaction-scoped locking, telemetry and a direct event-bus publisher.
// The publisher must not use an outbox: wakeups are published after the database transaction ends.
type Config struct {
	// Use the registry built by v4.NewEventRegistry from domain-owned definitions.
	EventRegistry v4.EventRegistryService
	Adapter       v4.Adapter
	Locker        *lockr.Locker
	Publisher     eventbus.Publisher
	Logger        *slog.Logger
	Tracer        trace.Tracer
}

func (c Config) Validate() error {
	var errs []error
	if lo.IsNil(c.EventRegistry) {
		errs = append(errs, errors.New("event registry is required"))
	}

	if lo.IsNil(c.Adapter) {
		errs = append(errs, errors.New("adapter is required"))
	}

	if c.Locker == nil {
		errs = append(errs, errors.New("locker is required"))
	}

	if lo.IsNil(c.Publisher) {
		errs = append(errs, errors.New("publisher is required"))
	}

	if c.Logger == nil {
		errs = append(errs, errors.New("logger is required"))
	}

	if lo.IsNil(c.Tracer) {
		errs = append(errs, errors.New("tracer is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// Service manages desired Notification state. Provider convergence happens asynchronously.
type Service struct {
	eventRegistry v4.EventRegistryService
	adapter       v4.Adapter
	locker        *lockr.Locker
	publisher     eventbus.Publisher
	logger        *slog.Logger
	tracer        trace.Tracer
}

var (
	_ models.Validator  = Config{}
	_ v4.Service        = (*Service)(nil)
	_ v4.ChannelService = (*Service)(nil)
	_ v4.RuleService    = (*Service)(nil)
)

// New validates dependencies without opening a transaction or contacting providers.
func New(config Config) (*Service, error) {
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("invalid notification service configuration: %w", err)
	}

	return &Service{
		eventRegistry: config.EventRegistry,
		adapter:       config.Adapter,
		locker:        config.Locker,
		publisher:     config.Publisher,
		logger:        config.Logger,
		tracer:        config.Tracer,
	}, nil
}
