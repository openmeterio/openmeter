package v4

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/event/metadata"
	"github.com/openmeterio/openmeter/openmeter/session"
	"github.com/openmeterio/openmeter/openmeter/watermill/marshaler"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
)

// Service manages Notification resources independently of delivery providers.
type Service interface {
	ChannelService
	RuleService
	EventService
}

// ChannelService manages desired Channel state using shared inputs across Channel types.
// Channel results contain concrete pointers, such as *WebhookChannel; errors return nil.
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
	) (Channel, error)

	// CreateChannel persists desired state without waiting for provider provisioning.
	CreateChannel(
		ctx context.Context,
		input CreateChannelInput,
	) (Channel, error)

	// UpdateChannel applies supplied changes while preserving omitted fields.
	UpdateChannel(
		ctx context.Context,
		input UpdateChannelInput,
	) (Channel, error)

	// DeleteChannel soft-deletes the Channel while preserving its identity and history.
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
	UpdateRule(
		ctx context.Context,
		input UpdateRuleInput,
	) (*Rule, error)

	// DeleteRule removes the Rule from future evaluation without changing existing Events.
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

	Type     *filter.FilterString
	Disabled *filter.FilterBoolean

	// Nil or empty includes all resources; Eq selects deleted or active resources.
	Deleted *filter.FilterBoolean
}

var _ models.Validator = (*ListChannelsInput)(nil)

func (i ListChannelsInput) Validate() error {
	var errs []error

	if err := i.ListInput.Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.Type != nil {
		if err := i.Type.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid channel type filter: %w", err))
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

type ListChannelsResult = pagination.Result[Channel]

type GetChannelInput = ResourceInput

type CreateChannelInput struct {
	Namespace       string
	Type            ChannelType
	Name            string
	Metadata        models.Metadata
	Disabled        bool
	EventTypeFilter EventTypeFilter
	Config          ChannelConfig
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

	if i.Type != ChannelTypeWebhook {
		errs = append(errs, errors.New("invalid channel type"))
	}

	switch {
	case lo.IsNil(i.Config):
		errs = append(errs, errors.New("channel configuration is required"))
	default:
		if err := i.Config.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid channel configuration: %w", err))
		}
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

	// A supplied filter replaces the current filter; an empty filter selects catch-all.
	EventTypeFilter *EventTypeFilter

	// Nil preserves configuration. Supplied updates contain independently optional fields.
	Config ChannelConfigUpdate
}

var _ models.Validator = (*UpdateChannelInput)(nil)

func (i UpdateChannelInput) Validate() error {
	var errs []error

	if err := (ResourceInput{NamespacedID: i.NamespacedID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.Name != nil && strings.TrimSpace(*i.Name) == "" {
		errs = append(errs, errors.New("name must not be blank when provided"))
	}

	if i.Config != nil {
		switch {
		case lo.IsNil(i.Config):
			errs = append(errs, errors.New("invalid channel configuration: typed nil update"))
		default:
			if err := i.Config.Validate(); err != nil {
				errs = append(errs, fmt.Errorf("invalid channel configuration: %w", err))
			}
		}
	}

	if i.EventTypeFilter != nil {
		if err := i.EventTypeFilter.Validate(); err != nil {
			errs = append(errs, err)
		}
	}

	if i.Name == nil && i.Disabled == nil && i.Metadata == nil && i.EventTypeFilter == nil &&
		(lo.IsNil(i.Config) || i.Config.IsEmpty()) {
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

var _ models.Validator = (*CreateRuleInput)(nil)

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

var _ models.Validator = (*UpdateRuleInput)(nil)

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

// channelEventSnapshot excludes credentials and provider-owned data from system events.
func channelEventSnapshot(channel Channel) (Channel, error) {
	source, ok := channel.(*WebhookChannel)
	if !ok || source == nil {
		return nil, fmt.Errorf("invalid channel event resource: expected webhook channel")
	}

	copy := *source
	copy.Metadata = maps.Clone(source.Metadata)
	copy.EventTypeFilter = slices.Clone(source.EventTypeFilter)
	var err error
	copy.Annotations, err = source.Annotations.Clone()
	if err != nil {
		return nil, fmt.Errorf("failed to clone channel annotations: %w", err)
	}

	if source.DeletedAt != nil {
		copy.DeletedAt = new(*source.DeletedAt)
	}

	copy.Config.SigningSecret = ""
	copy.Config.CustomHeaders = nil
	copy.ProviderData = nil

	return &copy, nil
}

const (
	ChannelEventSubsystem  metadata.EventSubsystem = "notification"
	ChannelCreateEventName metadata.EventName      = "channel.created"
	ChannelUpdateEventName metadata.EventName      = "channel.updated"
	ChannelDeleteEventName metadata.EventName      = "channel.deleted"
)

// NewChannelCreateEvent captures resource state and the session user before publication.
func NewChannelCreateEvent(ctx context.Context, resource Channel) (ChannelCreateEvent, error) {
	snapshot, err := channelEventSnapshot(resource)
	if err != nil {
		return ChannelCreateEvent{}, err
	}

	event := ChannelCreateEvent{Channel: snapshot}
	if userID := session.GetSessionUserID(ctx); userID != nil {
		event.UserID = new(*userID)
	}

	return event, event.Validate()
}

// ChannelCreateEvent records the resource state when it was created.
type ChannelCreateEvent struct {
	Channel Channel `json:"channel"`
	UserID  *string `json:"userId,omitempty"`
}

var _ marshaler.Event = ChannelCreateEvent{}

func (e ChannelCreateEvent) EventName() string {
	return metadata.GetEventName(metadata.EventType{Subsystem: ChannelEventSubsystem, Name: ChannelCreateEventName, Version: "v1"})
}

func (e ChannelCreateEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Channel.(*WebhookChannel)
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "channel", resource.ID)

	return metadata.EventMetadata{ID: ulid.Make().String(), Source: path, Subject: path, Time: resource.CreatedAt}
}

func (e ChannelCreateEvent) Validate() error {
	resource, ok := e.Channel.(*WebhookChannel)
	if !ok || resource == nil {
		return models.NewGenericValidationError(errors.New("webhook channel is required"))
	}

	var errs []error
	if err := (ResourceInput{NamespacedID: resource.NamespacedID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// NewChannelUpdateEvent captures resource state and the session user before publication.
func NewChannelUpdateEvent(ctx context.Context, resource Channel) (ChannelUpdateEvent, error) {
	snapshot, err := channelEventSnapshot(resource)
	if err != nil {
		return ChannelUpdateEvent{}, err
	}

	event := ChannelUpdateEvent{Channel: snapshot}
	if userID := session.GetSessionUserID(ctx); userID != nil {
		event.UserID = new(*userID)
	}

	return event, event.Validate()
}

// ChannelUpdateEvent records the resource state when it was updated.
type ChannelUpdateEvent struct {
	Channel Channel `json:"channel"`
	UserID  *string `json:"userId,omitempty"`
}

var _ marshaler.Event = ChannelUpdateEvent{}

func (e ChannelUpdateEvent) EventName() string {
	return metadata.GetEventName(metadata.EventType{Subsystem: ChannelEventSubsystem, Name: ChannelUpdateEventName, Version: "v1"})
}

func (e ChannelUpdateEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Channel.(*WebhookChannel)
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "channel", resource.ID)

	return metadata.EventMetadata{ID: ulid.Make().String(), Source: path, Subject: path, Time: resource.UpdatedAt}
}

func (e ChannelUpdateEvent) Validate() error {
	resource, ok := e.Channel.(*WebhookChannel)
	if !ok || resource == nil {
		return models.NewGenericValidationError(errors.New("webhook channel is required"))
	}

	var errs []error
	if err := (ResourceInput{NamespacedID: resource.NamespacedID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// NewChannelDeleteEvent captures resource state and the session user before publication.
func NewChannelDeleteEvent(ctx context.Context, resource Channel) (ChannelDeleteEvent, error) {
	snapshot, err := channelEventSnapshot(resource)
	if err != nil {
		return ChannelDeleteEvent{}, err
	}

	event := ChannelDeleteEvent{Channel: snapshot}
	if userID := session.GetSessionUserID(ctx); userID != nil {
		event.UserID = new(*userID)
	}

	return event, event.Validate()
}

// ChannelDeleteEvent records the resource state when it was deleted.
type ChannelDeleteEvent struct {
	Channel Channel `json:"channel"`
	UserID  *string `json:"userId,omitempty"`
}

var _ marshaler.Event = ChannelDeleteEvent{}

func (e ChannelDeleteEvent) EventName() string {
	return metadata.GetEventName(metadata.EventType{Subsystem: ChannelEventSubsystem, Name: ChannelDeleteEventName, Version: "v1"})
}

func (e ChannelDeleteEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Channel.(*WebhookChannel)
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "channel", resource.ID)

	return metadata.EventMetadata{ID: ulid.Make().String(), Source: path, Subject: path, Time: *resource.DeletedAt}
}

func (e ChannelDeleteEvent) Validate() error {
	resource, ok := e.Channel.(*WebhookChannel)
	if !ok || resource == nil {
		return models.NewGenericValidationError(errors.New("webhook channel is required"))
	}

	var errs []error
	if err := (ResourceInput{NamespacedID: resource.NamespacedID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if resource.DeletedAt == nil {
		errs = append(errs, errors.New("deleted at is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

const (
	RuleEventSubsystem  metadata.EventSubsystem = "notification"
	RuleCreateEventName metadata.EventName      = "rule.created"
	RuleUpdateEventName metadata.EventName      = "rule.updated"
	RuleDeleteEventName metadata.EventName      = "rule.deleted"
)

// NewRuleCreateEvent captures resource state and the session user before publication.
func NewRuleCreateEvent(ctx context.Context, resource *Rule) (RuleCreateEvent, error) {
	snapshot, err := resource.Clone()
	if err != nil {
		return RuleCreateEvent{}, err
	}

	event := RuleCreateEvent{Rule: snapshot}
	if userID := session.GetSessionUserID(ctx); userID != nil {
		event.UserID = new(*userID)
	}

	return event, event.Validate()
}

// RuleCreateEvent records the resource state when it was created.
type RuleCreateEvent struct {
	Rule   *Rule   `json:"rule"`
	UserID *string `json:"userId,omitempty"`
}

var _ marshaler.Event = RuleCreateEvent{}

func (e RuleCreateEvent) EventName() string {
	return metadata.GetEventName(metadata.EventType{Subsystem: RuleEventSubsystem, Name: RuleCreateEventName, Version: "v1"})
}

func (e RuleCreateEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Rule
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "rule", resource.ID)

	return metadata.EventMetadata{ID: ulid.Make().String(), Source: path, Subject: path, Time: resource.CreatedAt}
}

func (e RuleCreateEvent) Validate() error {
	resource := e.Rule
	if resource == nil {
		return models.NewGenericValidationError(errors.New("rule is required"))
	}

	var errs []error
	if err := (ResourceInput{NamespacedID: resource.NamespacedID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// NewRuleUpdateEvent captures resource state and the session user before publication.
func NewRuleUpdateEvent(ctx context.Context, resource *Rule) (RuleUpdateEvent, error) {
	snapshot, err := resource.Clone()
	if err != nil {
		return RuleUpdateEvent{}, err
	}

	event := RuleUpdateEvent{Rule: snapshot}
	if userID := session.GetSessionUserID(ctx); userID != nil {
		event.UserID = new(*userID)
	}

	return event, event.Validate()
}

// RuleUpdateEvent records the resource state when it was updated.
type RuleUpdateEvent struct {
	Rule   *Rule   `json:"rule"`
	UserID *string `json:"userId,omitempty"`
}

var _ marshaler.Event = RuleUpdateEvent{}

func (e RuleUpdateEvent) EventName() string {
	return metadata.GetEventName(metadata.EventType{Subsystem: RuleEventSubsystem, Name: RuleUpdateEventName, Version: "v1"})
}

func (e RuleUpdateEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Rule
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "rule", resource.ID)

	return metadata.EventMetadata{ID: ulid.Make().String(), Source: path, Subject: path, Time: resource.UpdatedAt}
}

func (e RuleUpdateEvent) Validate() error {
	resource := e.Rule
	if resource == nil {
		return models.NewGenericValidationError(errors.New("rule is required"))
	}

	var errs []error
	if err := (ResourceInput{NamespacedID: resource.NamespacedID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// NewRuleDeleteEvent captures resource state and the session user before publication.
func NewRuleDeleteEvent(ctx context.Context, resource *Rule) (RuleDeleteEvent, error) {
	snapshot, err := resource.Clone()
	if err != nil {
		return RuleDeleteEvent{}, err
	}

	event := RuleDeleteEvent{Rule: snapshot}
	if userID := session.GetSessionUserID(ctx); userID != nil {
		event.UserID = new(*userID)
	}

	return event, event.Validate()
}

// RuleDeleteEvent records the resource state when it was deleted.
type RuleDeleteEvent struct {
	Rule   *Rule   `json:"rule"`
	UserID *string `json:"userId,omitempty"`
}

var _ marshaler.Event = RuleDeleteEvent{}

func (e RuleDeleteEvent) EventName() string {
	return metadata.GetEventName(metadata.EventType{Subsystem: RuleEventSubsystem, Name: RuleDeleteEventName, Version: "v1"})
}

func (e RuleDeleteEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Rule
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "rule", resource.ID)

	return metadata.EventMetadata{ID: ulid.Make().String(), Source: path, Subject: path, Time: *resource.DeletedAt}
}

func (e RuleDeleteEvent) Validate() error {
	resource := e.Rule
	if resource == nil {
		return models.NewGenericValidationError(errors.New("rule is required"))
	}

	var errs []error
	if err := (ResourceInput{NamespacedID: resource.NamespacedID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if resource.DeletedAt == nil {
		errs = append(errs, errors.New("deleted at is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

const (
	EventEventSubsystem  metadata.EventSubsystem = "notification"
	EventCreateEventName metadata.EventName      = "event.created"
)

// NewEventCreateEvent captures immutable content for reconciliation after commit.
// Consumers must tolerate repeated publication of this reconciliation signal.
func NewEventCreateEvent(ctx context.Context, resource *Event) (EventCreateEvent, error) {
	snapshot, err := eventSnapshot(resource)
	if err != nil {
		return EventCreateEvent{}, err
	}

	event := EventCreateEvent{Event: snapshot}

	if userID := session.GetSessionUserID(ctx); userID != nil {
		event.UserID = new(*userID)
	}

	return event, event.Validate()
}

// EventCreateEvent wakes reconciliation for an existing, durably stored Event.
type EventCreateEvent struct {
	Event  *Event  `json:"event"`
	UserID *string `json:"userId,omitempty"`
}

var _ marshaler.Event = EventCreateEvent{}

func (e EventCreateEvent) EventName() string {
	return metadata.GetEventName(metadata.EventType{Subsystem: EventEventSubsystem, Name: EventCreateEventName, Version: "v1"})
}

func (e EventCreateEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Event
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "event", resource.ID)

	return metadata.EventMetadata{ID: ulid.Make().String(), Source: path, Subject: path, Time: resource.CreatedAt}
}

func (e EventCreateEvent) Validate() error {
	if e.Event == nil {
		return models.NewGenericValidationError(errors.New("event is required"))
	}

	return (ResourceInput{NamespacedID: e.Event.NamespacedID}).Validate()
}

// eventSnapshot isolates queued notifications from caller mutations and omits
// provider-owned state, which consumers must read from persistence.
func eventSnapshot(resource *Event) (*Event, error) {
	if resource == nil {
		return nil, nil
	}

	snapshot := *resource
	snapshot.Payload = bytes.Clone(resource.Payload)
	snapshot.ProviderData = nil
	var err error
	snapshot.Annotations, err = resource.Annotations.Clone()
	if err != nil {
		return nil, fmt.Errorf("failed to clone event annotations: %w", err)
	}

	if resource.RuleSnapshot != nil {
		snapshot.RuleSnapshot = new(*resource.RuleSnapshot)
		snapshot.RuleSnapshot.Configuration = bytes.Clone(resource.RuleSnapshot.Configuration)
	}

	return &snapshot, nil
}

const EventResendEventName metadata.EventName = "event.resend_requested"

// NewEventResendEvent captures the original Event and selected destinations.
func NewEventResendEvent(ctx context.Context, resource *Event, channelIDs []string) (EventResendEvent, error) {
	snapshot, err := eventSnapshot(resource)
	if err != nil {
		return EventResendEvent{}, err
	}

	event := EventResendEvent{Event: snapshot, ChannelIDs: slices.Clone(channelIDs), RequestedAt: clock.Now()}
	if userID := session.GetSessionUserID(ctx); userID != nil {
		event.UserID = new(*userID)
	}

	return event, event.Validate()
}

// EventResendEvent wakes reconciliation after selected deliveries have been reset.
// Consumers re-read current generations rather than applying this snapshot as state.
type EventResendEvent struct {
	Event       *Event    `json:"event"`
	ChannelIDs  []string  `json:"channelIds"`
	UserID      *string   `json:"userId,omitempty"`
	RequestedAt time.Time `json:"requestedAt"`
}

var _ marshaler.Event = EventResendEvent{}

func (e EventResendEvent) EventName() string {
	return metadata.GetEventName(metadata.EventType{Subsystem: EventEventSubsystem, Name: EventResendEventName, Version: "v1"})
}

func (e EventResendEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Event
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "event", resource.ID)

	return metadata.EventMetadata{ID: ulid.Make().String(), Source: path, Subject: path, Time: e.RequestedAt}
}

func (e EventResendEvent) Validate() error {
	if e.Event == nil {
		return models.NewGenericValidationError(errors.New("event is required"))
	}

	var errs []error
	if err := (ResendEventInput{NamespacedID: e.Event.NamespacedID, ChannelIDs: &e.ChannelIDs}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if e.RequestedAt.IsZero() {
		errs = append(errs, errors.New("requested at is required"))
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
	if f.Like != nil || f.Nlike != nil || f.Ilike != nil || f.Nilike != nil ||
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
