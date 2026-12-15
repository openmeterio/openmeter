package v4

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
	"github.com/openmeterio/openmeter/pkg/servicehooks"
)

// Service manages Notification resources independently of delivery providers.
type Service interface {
	ChannelService
	RuleService
	EventService

	// RegisterHook adds a named lifecycle hook during startup, before the first mutation.
	RegisterHook(name string, hook servicehooks.Hook[LifecycleEvent], options ...servicehooks.RegisterOption) error
}

// ChannelService manages desired Channel state using shared inputs across Channel types.
// Results expose managed identity and lifecycle state; errors return nil.
type ChannelService interface {
	// ListChannels returns a cursor-paginated collection of Channels.
	ListChannels(
		ctx context.Context,
		input ListChannelsInput,
	) (*ListChannelsResult, error)

	// GetChannel also returns soft-deleted Channels so deletion differs from absence.
	GetChannel(
		ctx context.Context,
		input GetChannelInput,
	) (ManagedChannel, error)

	// CreateChannel persists desired state without waiting for provider provisioning.
	CreateChannel(
		ctx context.Context,
		input CreateChannelInput,
	) (ManagedChannel, error)

	// UpdateChannel applies supplied changes while preserving omitted fields.
	// Deleted Channels are returned unchanged without publishing an event.
	UpdateChannel(
		ctx context.Context,
		input UpdateChannelInput,
	) (ManagedChannel, error)

	// DeleteChannel soft-deletes the Channel while preserving its identity and history.
	// Already-deleted Channels are ignored without publishing an event.
	DeleteChannel(
		ctx context.Context,
		input DeleteChannelInput,
	) error
}

// RuleService manages Rule configuration; domain workers own evaluation.
type RuleService interface {
	// ListRules returns a cursor-paginated collection of Rules.
	ListRules(
		ctx context.Context,
		input ListRulesInput,
	) (*ListRulesResult, error)

	// GetRule returns the stored Rule configuration and revision.
	GetRule(
		ctx context.Context,
		input GetRuleInput,
	) (*Rule, error)

	// CreateRule validates configuration against its registered Event type.
	CreateRule(
		ctx context.Context,
		input CreateRuleInput,
	) (*Rule, error)

	// UpdateRule validates changes before persistence applies them. Before committing,
	// it verifies that the returned revision is the previous revision plus one.
	// A mismatch rolls back the update; empty updates fail validation.
	// Deleted Rules are returned unchanged without publishing an event.
	UpdateRule(
		ctx context.Context,
		input UpdateRuleInput,
	) (*Rule, error)

	// DeleteRule removes the Rule from future evaluation without changing existing Events.
	// Already-deleted Rules are ignored without publishing an event.
	DeleteRule(
		ctx context.Context,
		input DeleteRuleInput,
	) error
}

// EventService creates immutable Events and exposes their persisted delivery state.
type EventService interface {
	// ListEvents returns a cursor-paginated collection of Events.
	ListEvents(
		ctx context.Context,
		input ListEventsInput,
	) (*ListEventsResult, error)

	// GetEvent reads the persisted Event without contacting a provider.
	GetEvent(
		ctx context.Context,
		input GetEventInput,
	) (*Event, error)

	// CreateEvent is for domain producers, not a public HTTP creation endpoint.
	// Every call creates a new Event; producers must deduplicate before calling.
	CreateEvent(
		ctx context.Context,
		input CreateEventInput,
	) (*Event, error)

	// ResendEvent schedules another dispatch to selected existing destinations.
	// It preserves the Event identity and payload rather than creating a new Event.
	ResendEvent(
		ctx context.Context,
		input ResendEventInput,
	) error

	// ListEventDeliveryStatuses returns persisted statuses using cursor pagination.
	ListEventDeliveryStatuses(
		ctx context.Context,
		input ListEventDeliveryStatusesInput,
	) (*ListEventDeliveryStatusesResult, error)

	// GetEventDeliveryStatus reads the persisted status for an Event–Channel pair.
	GetEventDeliveryStatus(
		ctx context.Context,
		input GetEventDeliveryStatusInput,
	) (*EventDeliveryStatus, error)
}

// ListInput scopes a cursor-paginated query to one namespace. A nil limit uses
// the service default; validation does not assign defaults or mutate the input.
type ListInput struct {
	Namespace string
	Cursor    *pagination.Cursor
	Limit     *int
}

var _ models.Validator = (*ListInput)(nil)

func (i ListInput) Validate() error {
	var errs []error

	if strings.TrimSpace(i.Namespace) == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if i.Cursor != nil {
		if err := i.Cursor.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid cursor: %w", err))
		}
	}

	if i.Limit != nil && *i.Limit < 1 {
		errs = append(errs, errors.New("limit must be positive"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// ResourceInput identifies a persisted Notification resource within its namespace.
type ResourceInput struct {
	models.NamespacedID
}

var _ models.Validator = (*ResourceInput)(nil)

func (i ResourceInput) Validate() error {
	var errs []error

	if strings.TrimSpace(i.Namespace) == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if strings.TrimSpace(i.ID) == "" {
		errs = append(errs, errors.New("id is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type ListChannelsInput struct {
	ListInput

	ChannelType *filter.FilterString
	EventType   *filter.FilterString
	Disabled    *filter.FilterBoolean

	// Nil or empty includes all resources; Eq selects deleted or active resources.
	Deleted *filter.FilterBoolean
}

var _ models.Validator = (*ListChannelsInput)(nil)

func (i ListChannelsInput) Validate() error {
	var errs []error

	if err := i.ListInput.Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.ChannelType != nil {
		if err := i.ChannelType.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid channel type filter: %w", err))
		}
	}

	if i.EventType != nil {
		if err := validateEventTypeQueryFilter(i.EventType); err != nil {
			errs = append(errs, fmt.Errorf("invalid event type filter: %w", err))
		}
	}

	if i.Disabled != nil {
		if err := i.Disabled.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid disabled filter: %w", err))
		}
	}

	if i.Deleted != nil {
		if err := i.Deleted.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid deleted filter: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type ListChannelsResult = pagination.Result[ManagedChannel]

type GetChannelInput = ResourceInput

type CreateChannelInput struct {
	Namespace       string
	ChannelType     ChannelType
	Name            string
	Metadata        models.Metadata
	Disabled        bool
	EventTypeFilter EventTypeFilter

	// Config requires a WebhookConfig value; nil and pointers are invalid.
	Config ChannelConfig
}

var _ models.Validator = (*CreateChannelInput)(nil)

func (i CreateChannelInput) Validate() error {
	var errs []error

	if strings.TrimSpace(i.Namespace) == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if strings.TrimSpace(i.Name) == "" {
		errs = append(errs, errors.New("name is required"))
	}

	if i.ChannelType != ChannelTypeWebhook {
		errs = append(errs, errors.New("invalid channel type"))
	}

	switch value := i.Config.(type) {
	case nil:
		errs = append(errs, errors.New("channel configuration is required"))
	case WebhookConfig:
		if err := value.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid channel configuration: %w", err))
		}
	default:
		errs = append(errs, fmt.Errorf("invalid channel configuration: expected WebhookConfig value, got %T", i.Config))
	}

	if err := i.EventTypeFilter.Validate(); err != nil {
		errs = append(errs, err)
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type UpdateChannelInput struct {
	models.NamespacedID

	Name     *string
	Metadata *models.Metadata
	Disabled *bool

	// A supplied filter replaces the current filter; an empty filter stops forwarding.
	EventTypeFilter *EventTypeFilter

	// Nil preserves configuration. Supply a WebhookConfigUpdate value, not a pointer;
	// its fields are independently optional.
	Config ChannelConfigUpdate
}

var (
	_ models.Validator                           = (*UpdateChannelInput)(nil)
	_ models.CustomValidator[UpdateChannelInput] = (*UpdateChannelInput)(nil)
)

// ValidateWith applies supplied validators; include Validate explicitly when structural checks are needed.
func (i UpdateChannelInput) ValidateWith(validators ...models.ValidatorFunc[UpdateChannelInput]) error {
	return models.Validate(i, validators...)
}

func (i UpdateChannelInput) Validate() error {
	var errs []error

	if err := (ResourceInput{NamespacedID: i.NamespacedID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.Name != nil && strings.TrimSpace(*i.Name) == "" {
		errs = append(errs, errors.New("name must not be blank when provided"))
	}

	configEmpty := i.Config == nil
	switch value := i.Config.(type) {
	case nil:
	case WebhookConfigUpdate:
		configEmpty = value.IsEmpty()
		if err := value.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid channel configuration: %w", err))
		}
	default:
		errs = append(errs, fmt.Errorf("invalid channel configuration update: expected WebhookConfigUpdate value, got %T", i.Config))
	}

	if i.EventTypeFilter != nil {
		if err := i.EventTypeFilter.Validate(); err != nil {
			errs = append(errs, err)
		}
	}

	if i.Name == nil && i.Disabled == nil && i.Metadata == nil && i.EventTypeFilter == nil &&
		configEmpty {
		errs = append(errs, errors.New("at least one channel update field is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type DeleteChannelInput = ResourceInput

type ListRulesInput struct {
	ListInput

	EventType *filter.FilterString
	Disabled  *filter.FilterBoolean

	// Nil or empty includes all resources; Eq selects deleted or active resources.
	Deleted *filter.FilterBoolean
}

var _ models.Validator = (*ListRulesInput)(nil)

func (i ListRulesInput) Validate() error {
	var errs []error

	if err := i.ListInput.Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.EventType != nil {
		if err := validateEventTypeQueryFilter(i.EventType); err != nil {
			errs = append(errs, fmt.Errorf("invalid event type filter: %w", err))
		}
	}

	if i.Disabled != nil {
		if err := i.Disabled.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid disabled filter: %w", err))
		}
	}

	if i.Deleted != nil {
		if err := i.Deleted.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid deleted filter: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type ListRulesResult = pagination.Result[Rule]

type GetRuleInput = ResourceInput

type CreateRuleInput struct {
	Namespace string
	Name      string
	EventType EventType
	Config    json.RawMessage
	Disabled  bool
	Metadata  models.Metadata
}

var (
	_ models.Validator                        = (*CreateRuleInput)(nil)
	_ models.CustomValidator[CreateRuleInput] = (*CreateRuleInput)(nil)
)

// ValidateWith collects callback errors without reclassifying operational failures.
func (i CreateRuleInput) ValidateWith(validators ...models.ValidatorFunc[CreateRuleInput]) error {
	var errs []error

	for _, validator := range validators {
		if err := validator(i); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (i CreateRuleInput) Validate() error {
	var errs []error

	if strings.TrimSpace(i.Namespace) == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if strings.TrimSpace(i.Name) == "" {
		errs = append(errs, errors.New("name is required"))
	}

	if err := i.EventType.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid event type: %w", err))
	}

	if !json.Valid(i.Config) {
		errs = append(errs, errors.New("configuration must be valid JSON"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// UpdateRuleInput preserves omitted fields. The Event type cannot be changed.
type UpdateRuleInput struct {
	models.NamespacedID

	Name     *string
	Config   *json.RawMessage
	Disabled *bool
	Metadata *models.Metadata
}

var (
	_ models.Validator                        = (*UpdateRuleInput)(nil)
	_ models.CustomValidator[UpdateRuleInput] = (*UpdateRuleInput)(nil)
)

// ValidateWith collects callback errors without reclassifying operational failures.
func (i UpdateRuleInput) ValidateWith(validators ...models.ValidatorFunc[UpdateRuleInput]) error {
	var errs []error

	for _, validator := range validators {
		if err := validator(i); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (i UpdateRuleInput) Validate() error {
	var errs []error

	if err := (ResourceInput{NamespacedID: i.NamespacedID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.Name != nil && strings.TrimSpace(*i.Name) == "" {
		errs = append(errs, errors.New("name must not be blank when provided"))
	}

	if i.Config != nil && !json.Valid(*i.Config) {
		errs = append(errs, errors.New("configuration must be valid JSON"))
	}

	if i.Name == nil && i.Config == nil && i.Disabled == nil && i.Metadata == nil {
		errs = append(errs, errors.New("at least one rule update field is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type DeleteRuleInput = ResourceInput

type ListEventsInput struct {
	ListInput

	EventType *filter.FilterString
	CreatedAt *filter.FilterTime
}

var _ models.Validator = (*ListEventsInput)(nil)

func (i ListEventsInput) Validate() error {
	var errs []error

	if err := i.ListInput.Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.EventType != nil {
		if err := validateEventTypeQueryFilter(i.EventType); err != nil {
			errs = append(errs, fmt.Errorf("invalid event type filter: %w", err))
		}
	}

	if i.CreatedAt != nil {
		if err := i.CreatedAt.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid created at filter: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type ListEventsResult = pagination.Result[Event]

type GetEventInput = ResourceInput

type CreateEventInput struct {
	Namespace    string
	EventType    EventType
	Payload      json.RawMessage
	Annotations  models.Annotations
	RuleSnapshot *RuleSnapshot
}

var _ models.Validator = (*CreateEventInput)(nil)

func (i CreateEventInput) Validate() error {
	var errs []error

	if strings.TrimSpace(i.Namespace) == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if err := i.EventType.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid event type: %w", err))
	}

	if !json.Valid(i.Payload) {
		errs = append(errs, errors.New("payload must be valid JSON"))
	}

	for key := range i.Annotations {
		if strings.HasPrefix(key, "notification.") {
			errs = append(errs, errors.New("notification annotation prefix is reserved"))

			break
		}
	}

	if _, err := json.Marshal(i.Annotations); err != nil {
		errs = append(errs, fmt.Errorf("invalid annotations: %w", err))
	}

	if i.RuleSnapshot != nil {
		if err := i.RuleSnapshot.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid rule snapshot: %w", err))
		}

		if i.RuleSnapshot.EventType != i.EventType {
			errs = append(errs, errors.New("rule snapshot event type must match event type"))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type ResendEventInput struct {
	models.NamespacedID

	// Nil selects every existing destination; an explicitly empty selection is invalid.
	ChannelIDs *[]string
}

var _ models.Validator = (*ResendEventInput)(nil)

func (i ResendEventInput) Validate() error {
	var errs []error

	if err := (ResourceInput{NamespacedID: i.NamespacedID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.ChannelIDs != nil {
		if len(*i.ChannelIDs) == 0 {
			errs = append(errs, errors.New("channel ids must not be empty when provided"))
		}

		seen := make(map[string]struct{}, len(*i.ChannelIDs))
		for idx, id := range *i.ChannelIDs {
			if strings.TrimSpace(id) == "" {
				errs = append(errs, fmt.Errorf("channel ids[%d] must not be blank", idx))
			}

			if _, ok := seen[id]; ok {
				errs = append(errs, fmt.Errorf("channel ids[%d] is duplicated", idx))
			}

			seen[id] = struct{}{}
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type ListEventDeliveryStatusesInput struct {
	ListInput

	EventID   *filter.FilterULID
	ChannelID *filter.FilterULID
	State     *filter.FilterString
}

var _ models.Validator = (*ListEventDeliveryStatusesInput)(nil)

func (i ListEventDeliveryStatusesInput) Validate() error {
	var errs []error

	if err := i.ListInput.Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.EventID != nil {
		if err := i.EventID.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid event id filter: %w", err))
		}
	}

	if i.ChannelID != nil {
		if err := i.ChannelID.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid channel id filter: %w", err))
		}
	}

	if i.State != nil {
		if err := i.State.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid state filter: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type ListEventDeliveryStatusesResult = pagination.Result[EventDeliveryStatus]

type GetEventDeliveryStatusInput struct {
	Namespace string
	EventID   string
	ChannelID string
}

var _ models.Validator = (*GetEventDeliveryStatusInput)(nil)

func (i GetEventDeliveryStatusInput) Validate() error {
	var errs []error

	if strings.TrimSpace(i.Namespace) == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if strings.TrimSpace(i.EventID) == "" {
		errs = append(errs, errors.New("event id is required"))
	}

	if strings.TrimSpace(i.ChannelID) == "" {
		errs = append(errs, errors.New("channel id is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// validateEventTypeQueryFilter keeps resolution outside the service. Exact
// identities need not exist in this replica's Registry to query persisted data.
func validateEventTypeQueryFilter(f *filter.FilterString) error {
	if err := f.Validate(); err != nil {
		return err
	}

	var errs []error
	if f.Exists != nil || f.Like != nil || f.Nlike != nil || f.Ilike != nil || f.Nilike != nil ||
		f.Contains != nil || f.Ncontains != nil || f.Gt != nil || f.Gte != nil || f.Lt != nil || f.Lte != nil {
		errs = append(errs, errors.New("event type filters require exact comparisons or resolved sets"))
	}

	var values []string
	if f.Eq != nil {
		values = append(values, *f.Eq)
	}

	if f.Ne != nil {
		values = append(values, *f.Ne)
	}

	if f.In != nil {
		values = append(values, *f.In...)
	}

	if f.Nin != nil {
		values = append(values, *f.Nin...)
	}

	for idx, value := range values {
		if _, err := ParseEventType(value); err != nil {
			errs = append(errs, fmt.Errorf("invalid event type operand[%d]: %w", idx, err))
		}
	}

	if f.And != nil {
		for idx, child := range *f.And {
			if err := validateEventTypeQueryFilter(&child); err != nil {
				errs = append(errs, fmt.Errorf("invalid and[%d]: %w", idx, err))
			}
		}
	}

	if f.Or != nil {
		for idx, child := range *f.Or {
			if err := validateEventTypeQueryFilter(&child); err != nil {
				errs = append(errs, fmt.Errorf("invalid or[%d]: %w", idx, err))
			}
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
