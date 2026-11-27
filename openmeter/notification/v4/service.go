package v4

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/oklog/ulid/v2"

	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
	"github.com/openmeterio/openmeter/pkg/sortx"
)

// Service is the Notification API boundary: Events, Rules and Channels in one
// namespace. HTTP adapters translate and authorize; they never call Providers.
//
// Lists are ordered by (created_at, id), both in the direction of the input
// Order: the id breaks ties between equal created_at values and keeps the order
// total, so pages never overlap or skip items. List methods return items in
// that order, also for a Before page. NextCursor is set only when items follow
// the last item in that order, PreviousCursor only when items precede the first
// one. Cursors are relative to the requested order.
type Service interface {
	EventService
	RuleService
	ChannelService
}

type EventService interface {
	// ListEvents returns Events by (created_at, id) in the requested order.
	ListEvents(ctx context.Context, input ListEventsInput) (pagination.Result[EventWithDeliverySummary], error)

	// GetEvent returns an Event with every delivery status. Unknown or
	// expired Events return a not found error.
	GetEvent(ctx context.Context, id models.NamespacedID) (*EventWithDeliveryStatuses, error)

	// ResendEvent resets the selected terminal delivery statuses and bumps their
	// dispatch generation. Selection is all-or-nothing: a missing status is not
	// found, a non-terminal one is a conflict.
	ResendEvent(ctx context.Context, input ResendEventInput) error

	// SendTestEvent creates an Event of the given type with a generated payload
	// and routes it like any other Event.
	SendTestEvent(ctx context.Context, input SendTestEventInput) (*EventWithDeliveryStatuses, error)
}

type RuleService interface {
	// ListRules returns Rules by (created_at, id) in the requested order.
	// Deleted Rules are excluded unless requested.
	ListRules(ctx context.Context, input ListRulesInput) (pagination.Result[Rule], error)

	CreateRule(ctx context.Context, input CreateRuleInput) (*Rule, error)

	// GetRule returns a not found error for unknown and deleted Rules.
	GetRule(ctx context.Context, id models.NamespacedID) (*Rule, error)

	// ReplaceRule replaces every mutable field and bumps the revision. Changing
	// the Event type and configuration together is how a Rule moves to a new
	// Event type version.
	ReplaceRule(ctx context.Context, input ReplaceRuleInput) (*Rule, error)

	// DeleteRule soft-deletes a Rule. It does not touch historical Events or
	// Channel filters.
	DeleteRule(ctx context.Context, id models.NamespacedID) error
}

type ChannelService interface {
	// ListChannels returns Channels by (created_at, id) in the requested order.
	// Deleted Channels are excluded unless requested.
	ListChannels(ctx context.Context, input ListChannelsInput) (pagination.Result[Channel], error)

	// CreateChannel stores the desired Channel; Provider provisioning happens
	// asynchronously and shows up in its status.
	CreateChannel(ctx context.Context, input CreateChannelInput) (*Channel, error)

	// GetChannel also returns deleted Channels; only unknown IDs are not found.
	GetChannel(ctx context.Context, id models.NamespacedID) (*Channel, error)

	// ReplaceChannel replaces the desired state and bumps the desired
	// generation. The type cannot change. Replacing a deleted Channel returns
	// ChannelDeletedError.
	ReplaceChannel(ctx context.Context, input ReplaceChannelInput) (*Channel, error)

	// DeleteChannel soft-deletes a Channel and returns it. DeletedAt is set
	// only once the Provider has confirmed the deletion; until then the state
	// is deleting. Repeating the call is safe.
	DeleteChannel(ctx context.Context, id models.NamespacedID) (*Channel, error)
}

// EventWithDeliverySummary is the list view of an Event: it counts delivery
// statuses instead of listing them, so pages stay bounded.
type EventWithDeliverySummary struct {
	Event

	DeliverySummary EventDeliverySummary
}

var _ pagination.Item = EventWithDeliverySummary{}

// Cursor is the position of the Event in a list ordered by (created_at, id).
func (e EventWithDeliverySummary) Cursor() pagination.Cursor {
	return pagination.NewCursor(e.CreatedAt, e.ID)
}

type EventWithDeliveryStatuses struct {
	Event

	DeliveryStatuses []EventDeliveryStatus
}

// ChannelDeletedError is returned when a deleted Channel is replaced. Return it
// as a pointer; the HTTP layer matches *ChannelDeletedError.
type ChannelDeletedError struct {
	ID models.NamespacedID
}

func (e *ChannelDeletedError) Error() string {
	return fmt.Sprintf("notification channel %s is deleted", e.ID.ID)
}

// validateListOrder requires an explicit direction: the list order is part of
// the cursor semantics, so no list picks a default for the caller.
func validateListOrder(order sortx.Order) error {
	if order != sortx.OrderAsc && order != sortx.OrderDesc {
		return fmt.Errorf("order must be %s or %s, got %q", sortx.OrderAsc, sortx.OrderDesc, order)
	}

	return nil
}

// validateListFilters checks the filters Channels and Rules list by.
func validateListFilters(id *filter.FilterULID, name *filter.FilterString, createdAt, updatedAt *filter.FilterTime) []error {
	var errs []error

	if id != nil {
		if err := id.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid id filter: %w", err))
		}
	}

	if name != nil {
		if err := name.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid name filter: %w", err))
		}
	}

	if createdAt != nil {
		if err := createdAt.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid created_at filter: %w", err))
		}
	}

	if updatedAt != nil {
		if err := updatedAt.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid updated_at filter: %w", err))
		}
	}

	return errs
}

var _ models.Validator = (*ListEventsInput)(nil)

type ListEventsInput struct {
	models.NamespacedModel

	Page pagination.CursorPage

	// Order is the direction of (created_at, id).
	Order sortx.Order

	// EventTypes keeps Events of any of these exact types. Empty keeps all.
	EventTypes []EventType
	CreatedAt  *filter.FilterTime

	// Delivery keeps Events with at least one delivery that matches all of its
	// conditions. Nil keeps all.
	Delivery *EventDeliveryFilter

	// CustomerIDs and FeatureIDs keep Events whose customer or feature annotation
	// is one of these IDs. Events without that annotation never match. Empty keeps
	// all.
	CustomerIDs []string
	FeatureIDs  []string
}

// EventDeliveryFilter selects Events by their deliveries. Its conditions apply
// to the same delivery: Channels and states together mean "a delivery to one of
// these Channels, in one of these states". An empty field does not constrain, so
// an empty filter keeps Events that have any delivery.
type EventDeliveryFilter struct {
	ChannelIDs []string
	States     []EventDeliveryStatusState
}

func (f EventDeliveryFilter) Validate() error {
	var errs []error

	errs = append(errs, validateULIDs("channel id", f.ChannelIDs)...)

	for idx, state := range f.States {
		switch state {
		case EventDeliveryStatusStatePending, EventDeliveryStatusStateSending, EventDeliveryStatusStateSuccess,
			EventDeliveryStatusStateFailed, EventDeliveryStatusStateResending:
		default:
			errs = append(errs, fmt.Errorf("invalid delivery state filter [%d]: unknown state %q", idx, state))
		}
	}

	return errors.Join(errs...)
}

func validateULIDs(name string, ids []string) []error {
	var errs []error

	for idx, id := range ids {
		if _, err := ulid.ParseStrict(id); err != nil {
			errs = append(errs, fmt.Errorf("invalid %s filter [%d]: %w", name, idx, err))
		}
	}

	return errs
}

func (i ListEventsInput) Validate() error {
	var errs []error

	if err := i.NamespacedModel.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := i.Page.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid page: %w", err))
	}

	if err := validateListOrder(i.Order); err != nil {
		errs = append(errs, err)
	}

	for idx, eventType := range i.EventTypes {
		if err := eventType.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid event type filter [%d]: %w", idx, err))
		}
	}

	if i.CreatedAt != nil {
		if err := i.CreatedAt.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid created_at filter: %w", err))
		}
	}

	if i.Delivery != nil {
		if err := i.Delivery.Validate(); err != nil {
			errs = append(errs, err)
		}
	}

	errs = append(errs, validateULIDs("customer id", i.CustomerIDs)...)
	errs = append(errs, validateULIDs("feature id", i.FeatureIDs)...)

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

var _ models.Validator = (*ResendEventInput)(nil)

type ResendEventInput struct {
	models.NamespacedID

	// ChannelIDs selects the delivery statuses to resend. Nil selects all; an
	// empty slice is invalid because it requests no work.
	ChannelIDs []string
}

func (i ResendEventInput) Validate() error {
	var errs []error

	if err := i.NamespacedID.Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.ChannelIDs != nil && len(i.ChannelIDs) == 0 {
		errs = append(errs, errors.New("channel IDs must not be empty when provided"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

var _ models.Validator = (*SendTestEventInput)(nil)

type SendTestEventInput struct {
	models.NamespacedModel

	EventType EventType
}

func (i SendTestEventInput) Validate() error {
	var errs []error

	if err := i.NamespacedModel.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := i.EventType.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid event type: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

var _ models.Validator = (*ListRulesInput)(nil)

type ListRulesInput struct {
	models.NamespacedModel

	Page pagination.CursorPage

	// Order is the direction of (created_at, id).
	Order sortx.Order

	ID   *filter.FilterULID
	Name *filter.FilterString
	// EventTypes keeps Rules of any of these exact types. Empty keeps all.
	EventTypes     []EventType
	Disabled       *bool
	CreatedAt      *filter.FilterTime
	UpdatedAt      *filter.FilterTime
	IncludeDeleted bool
}

func (i ListRulesInput) Validate() error {
	var errs []error

	if err := i.NamespacedModel.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := i.Page.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid page: %w", err))
	}

	if err := validateListOrder(i.Order); err != nil {
		errs = append(errs, err)
	}

	errs = append(errs, validateListFilters(i.ID, i.Name, i.CreatedAt, i.UpdatedAt)...)

	for idx, eventType := range i.EventTypes {
		if err := eventType.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid event type filter [%d]: %w", idx, err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

var _ models.Validator = (*CreateRuleInput)(nil)

type CreateRuleInput struct {
	models.NamespacedModel

	RuleSpec
}

func (i CreateRuleInput) Validate() error {
	var errs []error

	if err := i.NamespacedModel.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := i.RuleSpec.Validate(); err != nil {
		errs = append(errs, err)
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

var _ models.Validator = (*ReplaceRuleInput)(nil)

type ReplaceRuleInput struct {
	models.NamespacedID

	RuleSpec
}

func (i ReplaceRuleInput) Validate() error {
	var errs []error

	if err := i.NamespacedID.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := i.RuleSpec.Validate(); err != nil {
		errs = append(errs, err)
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

var _ models.Validator = (*ListChannelsInput)(nil)

type ListChannelsInput struct {
	models.NamespacedModel

	Page pagination.CursorPage

	// Order is the direction of (created_at, id).
	Order sortx.Order

	ID   *filter.FilterULID
	Name *filter.FilterString
	// Types keeps Channels of any of these types. Empty keeps all.
	Types          []ChannelType
	Disabled       *bool
	CreatedAt      *filter.FilterTime
	UpdatedAt      *filter.FilterTime
	IncludeDeleted bool
}

func (i ListChannelsInput) Validate() error {
	var errs []error

	if err := i.NamespacedModel.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := i.Page.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid page: %w", err))
	}

	if err := validateListOrder(i.Order); err != nil {
		errs = append(errs, err)
	}

	errs = append(errs, validateListFilters(i.ID, i.Name, i.CreatedAt, i.UpdatedAt)...)

	for idx, channelType := range i.Types {
		if strings.TrimSpace(string(channelType)) == "" {
			errs = append(errs, fmt.Errorf("invalid channel type filter [%d]: must not be blank", idx))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

var _ models.Validator = (*CreateChannelInput)(nil)

type CreateChannelInput struct {
	models.NamespacedModel

	ChannelSpec
}

func (i CreateChannelInput) Validate() error {
	var errs []error

	if err := i.NamespacedModel.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := i.ChannelSpec.Validate(); err != nil {
		errs = append(errs, err)
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

var _ models.Validator = (*ReplaceChannelInput)(nil)

// ReplaceChannelInput replaces a Channel. Every field is a full replace except
// write-only configuration values such as a webhook signing secret: the
// non-write-only config fields must always be supplied, while a nil write-only
// field keeps the stored value. This differs from CreateChannelInput, where an
// empty signing secret asks for one to be generated.
type ReplaceChannelInput struct {
	models.NamespacedID

	// Type is immutable and must match Config.
	Type     ChannelType
	Name     string
	Disabled bool
	Config   ChannelConfigUpdate

	// EventTypeFilter lists the exact Event types the Channel receives. It holds
	// no wildcards: clients resolve names through the Event type registry. It
	// must list at least one type.
	EventTypeFilter []EventType
	Metadata        models.Metadata
}

func (i ReplaceChannelInput) Validate() error {
	var errs []error

	if err := i.NamespacedID.Validate(); err != nil {
		errs = append(errs, err)
	}

	if strings.TrimSpace(string(i.Type)) == "" {
		errs = append(errs, errors.New("type is required"))
	}

	if strings.TrimSpace(i.Name) == "" {
		errs = append(errs, errors.New("name is required"))
	}

	if i.Config == nil {
		errs = append(errs, errors.New("config is required"))
	} else {
		if err := i.Config.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid config: %w", err))
		}

		if err := i.Config.validateReplace(); err != nil {
			errs = append(errs, fmt.Errorf("invalid config: %w", err))
		}
	}

	errs = append(errs, validateEventTypeFilter(i.EventTypeFilter)...)

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
