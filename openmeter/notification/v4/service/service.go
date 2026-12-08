package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/samber/lo"
	"go.opentelemetry.io/otel/trace"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/servicehooks"
)

const defaultListLimit = 100

// Config supplies persistence, telemetry and a direct event-bus publisher.
// The publisher must not use an outbox: wakeups are published after the database transaction ends.
type Config struct {
	// Use the registry built by v4.NewEventRegistry from domain-owned definitions.
	EventRegistry v4.EventRegistryService
	Adapter       v4.Adapter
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
	hooks         servicehooks.Registry[v4.LifecycleEvent]
	eventRegistry v4.EventRegistryService
	adapter       v4.Adapter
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
		publisher:     config.Publisher,
		logger:        config.Logger,
		tracer:        config.Tracer,
	}, nil
}

// RegisterHook adds a named lifecycle hook before the first hook invocation.
func (s *Service) RegisterHook(name string, hook servicehooks.Hook[v4.LifecycleEvent], options ...servicehooks.RegisterOption) error {
	return s.hooks.Register(name, hook, options...)
}

// invokeLifecycleHooks validates and detaches snapshots before dispatch. The
// hook owns any after-commit callback; failures here still roll back the mutation.
func (s *Service) invokeLifecycleHooks(ctx context.Context, event v4.LifecycleEvent) error {
	if err := event.Validate(); err != nil {
		return fmt.Errorf("invalid lifecycle event: %w", err)
	}

	snapshot, err := event.Clone()
	if err != nil {
		return err
	}

	if err := s.hooks.Invoke(ctx, snapshot); err != nil {
		return fmt.Errorf("failed to invoke lifecycle hooks: %w", err)
	}

	return nil
}
