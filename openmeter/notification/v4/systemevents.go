package v4

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/openmeterio/openmeter/openmeter/event/metadata"
	"github.com/openmeterio/openmeter/openmeter/session"
	"github.com/openmeterio/openmeter/openmeter/watermill/marshaler"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/models"
)

// ChannelEventSnapshot is the safe, type-independent representation published on
// the internal bus. Config contains only fields approved by the Channel type.
// Provider data is deliberately absent; consumers read it from persistence.
type ChannelEventSnapshot struct {
	ChannelManagedFields
	ChannelMeta

	Config json.RawMessage `json:"config,omitempty"`
}

var _ models.Validator = (*ChannelEventSnapshot)(nil)

func (s *ChannelEventSnapshot) Validate() error {
	if s == nil {
		return models.NewGenericValidationError(errors.New("channel is required"))
	}

	var errs []error
	if err := (ResourceInput{NamespacedID: s.NamespacedID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if s.Type == "" {
		errs = append(errs, errors.New("channel type is required"))
	}

	if len(s.Config) > 0 && !json.Valid(s.Config) {
		errs = append(errs, errors.New("invalid channel snapshot configuration"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// EventSnapshot preserves the endpoint URL, but never publishes headers, signing
// secrets or provider data. Published state must not change with the resource.
func (w *WebhookChannel) EventSnapshot() (*ChannelEventSnapshot, error) {
	if w == nil {
		return nil, models.NewGenericValidationError(errors.New("channel is required"))
	}

	meta := w.AsMeta()
	meta.Metadata = maps.Clone(meta.Metadata)
	meta.EventTypeFilter = slices.Clone(meta.EventTypeFilter)

	annotations, err := meta.Annotations.Clone()
	if err != nil {
		return nil, fmt.Errorf("failed to clone channel annotations: %w", err)
	}

	meta.Annotations = annotations

	// Allowlist safe fields so new configuration attributes are not published by default.
	config, err := json.Marshal(struct {
		URL string `json:"url"`
	}{
		URL: w.Config.URL,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to serialize channel snapshot configuration: %w", err)
	}

	return &ChannelEventSnapshot{
		ChannelManagedFields: w.ManagedFields(),
		ChannelMeta:          meta,
		Config:               config,
	}, nil
}

// channelEventSnapshotter separates event redaction from common metadata access.
// Each concrete type owns which configuration fields are safe to publish.
type channelEventSnapshotter interface {
	EventSnapshot() (*ChannelEventSnapshot, error)
}

func channelEventSnapshot(channel ManagedChannel) (*ChannelEventSnapshot, error) {
	if channel == nil {
		return nil, models.NewGenericValidationError(errors.New("channel is required"))
	}

	snapshotter, ok := channel.(channelEventSnapshotter)
	if !ok {
		return nil, fmt.Errorf("invalid channel event resource: snapshot generation is unsupported for %T", channel)
	}

	return snapshotter.EventSnapshot()
}

const (
	ChannelEventSubsystem  metadata.EventSubsystem = "notification"
	ChannelCreateEventName metadata.EventName      = "channel.created"
	ChannelUpdateEventName metadata.EventName      = "channel.updated"
	ChannelDeleteEventName metadata.EventName      = "channel.deleted"
)

// NewChannelCreateEvent captures resource state and the session user before publication.
func NewChannelCreateEvent(ctx context.Context, resource ManagedChannel) (ChannelCreateEvent, error) {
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
	Channel *ChannelEventSnapshot `json:"channel"`
	UserID  *string               `json:"userId,omitempty"`
}

var _ marshaler.Event = ChannelCreateEvent{}

func (e ChannelCreateEvent) EventName() string {
	return metadata.GetEventName(metadata.EventType{
		Subsystem: ChannelEventSubsystem,
		Name:      ChannelCreateEventName,
		Version:   "v1",
	})
}

func (e ChannelCreateEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Channel
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "channel", resource.ID)

	return metadata.EventMetadata{
		ID:      ulid.Make().String(),
		Source:  path,
		Subject: path,
		Time:    resource.CreatedAt,
	}
}

func (e ChannelCreateEvent) Validate() error {
	return e.Channel.Validate()
}

// NewChannelUpdateEvent captures resource state and the session user before publication.
func NewChannelUpdateEvent(ctx context.Context, resource ManagedChannel) (ChannelUpdateEvent, error) {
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
	Channel *ChannelEventSnapshot `json:"channel"`
	UserID  *string               `json:"userId,omitempty"`
}

var _ marshaler.Event = ChannelUpdateEvent{}

func (e ChannelUpdateEvent) EventName() string {
	return metadata.GetEventName(metadata.EventType{
		Subsystem: ChannelEventSubsystem,
		Name:      ChannelUpdateEventName,
		Version:   "v1",
	})
}

func (e ChannelUpdateEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Channel
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "channel", resource.ID)

	return metadata.EventMetadata{
		ID:      ulid.Make().String(),
		Source:  path,
		Subject: path,
		Time:    resource.UpdatedAt,
	}
}

func (e ChannelUpdateEvent) Validate() error {
	return e.Channel.Validate()
}

// NewChannelDeleteEvent captures resource state and the session user before publication.
func NewChannelDeleteEvent(ctx context.Context, resource ManagedChannel) (ChannelDeleteEvent, error) {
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
	Channel *ChannelEventSnapshot `json:"channel"`
	UserID  *string               `json:"userId,omitempty"`
}

var _ marshaler.Event = ChannelDeleteEvent{}

func (e ChannelDeleteEvent) EventName() string {
	return metadata.GetEventName(metadata.EventType{
		Subsystem: ChannelEventSubsystem,
		Name:      ChannelDeleteEventName,
		Version:   "v1",
	})
}

func (e ChannelDeleteEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Channel
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "channel", resource.ID)

	return metadata.EventMetadata{
		ID:      ulid.Make().String(),
		Source:  path,
		Subject: path,
		Time:    *resource.DeletedAt,
	}
}

func (e ChannelDeleteEvent) Validate() error {
	if err := e.Channel.Validate(); err != nil {
		return err
	}

	if e.Channel.DeletedAt == nil {
		return models.NewGenericValidationError(errors.New("deleted at is required"))
	}

	return nil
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
	return metadata.GetEventName(metadata.EventType{
		Subsystem: RuleEventSubsystem,
		Name:      RuleCreateEventName,
		Version:   "v1",
	})
}

func (e RuleCreateEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Rule
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "rule", resource.ID)

	return metadata.EventMetadata{
		ID:      ulid.Make().String(),
		Source:  path,
		Subject: path,
		Time:    resource.CreatedAt,
	}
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
	return metadata.GetEventName(metadata.EventType{
		Subsystem: RuleEventSubsystem,
		Name:      RuleUpdateEventName,
		Version:   "v1",
	})
}

func (e RuleUpdateEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Rule
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "rule", resource.ID)

	return metadata.EventMetadata{
		ID:      ulid.Make().String(),
		Source:  path,
		Subject: path,
		Time:    resource.UpdatedAt,
	}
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
	return metadata.GetEventName(metadata.EventType{
		Subsystem: RuleEventSubsystem,
		Name:      RuleDeleteEventName,
		Version:   "v1",
	})
}

func (e RuleDeleteEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Rule
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "rule", resource.ID)

	return metadata.EventMetadata{
		ID:      ulid.Make().String(),
		Source:  path,
		Subject: path,
		Time:    *resource.DeletedAt,
	}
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
	return metadata.GetEventName(metadata.EventType{
		Subsystem: EventEventSubsystem,
		Name:      EventCreateEventName,
		Version:   "v1",
	})
}

func (e EventCreateEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Event
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "event", resource.ID)

	return metadata.EventMetadata{
		ID:      ulid.Make().String(),
		Source:  path,
		Subject: path,
		Time:    resource.CreatedAt,
	}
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

	event := EventResendEvent{
		Event:       snapshot,
		ChannelIDs:  slices.Clone(channelIDs),
		RequestedAt: clock.Now(),
	}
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
	return metadata.GetEventName(metadata.EventType{
		Subsystem: EventEventSubsystem,
		Name:      EventResendEventName,
		Version:   "v1",
	})
}

func (e EventResendEvent) EventMetadata() metadata.EventMetadata {
	resource := e.Event
	path := metadata.ComposeResourcePath(resource.Namespace, "notification", "event", resource.ID)

	return metadata.EventMetadata{
		ID:      ulid.Make().String(),
		Source:  path,
		Subject: path,
		Time:    e.RequestedAt,
	}
}

func (e EventResendEvent) Validate() error {
	if e.Event == nil {
		return models.NewGenericValidationError(errors.New("event is required"))
	}

	var errs []error
	if err := (ResendEventInput{
		NamespacedID: e.Event.NamespacedID,
		ChannelIDs:   &e.ChannelIDs,
	}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if e.RequestedAt.IsZero() {
		errs = append(errs, errors.New("requested at is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
