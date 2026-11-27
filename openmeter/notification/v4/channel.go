package v4

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
)

type ChannelType string

// TypedChannel exposes the identity of a concrete channel type.
type TypedChannel interface {
	ChannelType() ChannelType
}

// ChannelConfig defines validation shared by providers of a channel type.
type ChannelConfig interface {
	models.Validator

	isInternal()
}

// ChannelConfigUpdate validates only explicitly supplied configuration fields.
type ChannelConfigUpdate interface {
	models.Validator

	// validateReplace checks the fields a replace must always supply.
	validateReplace() error

	isChannelConfigUpdate()
}

type channel[C ChannelConfig] struct {
	// Name is the user provided name of the Channel.
	Name string `json:"name"`

	// Disabled defines whether the Channel is disabled or not.
	Disabled bool `json:"disabled"`

	// Config stores the actual Channel configuration specific to the Type.
	Config C `json:"config"`
}

// Channel is a destination that receives every Event whose type matches its
// filter. It holds the desired state; Status reports how far the Provider has
// caught up with it.
type Channel struct {
	models.NamespacedID
	models.ManagedModel

	ChannelSpec

	Annotations models.Annotations
	Status      ChannelStatus
}

var _ pagination.Item = Channel{}

// Cursor is the position of the Channel in a list ordered by (created_at, id).
func (c Channel) Cursor() pagination.Cursor {
	return pagination.NewCursor(c.CreatedAt, c.ID)
}

var _ models.Validator = (*ChannelSpec)(nil)

// ChannelSpec holds the user-supplied fields of a Channel. A replace supplies
// all of them; omitted values are cleared, except write-only configuration
// values such as a webhook signing secret, which keep their stored value.
type ChannelSpec struct {
	// Type is immutable after creation and must match Config.
	Type     ChannelType
	Name     string
	Disabled bool
	Config   ChannelConfig

	// EventTypeFilter lists the exact Event types the Channel receives. It holds
	// no wildcards: clients resolve names through the Event type registry. Writes
	// must list at least one type. Legacy Channels may be stored with an empty
	// list; the Provider delivers every Event type to them.
	EventTypeFilter []EventType
	Metadata        models.Metadata
}

func (s ChannelSpec) Validate() error {
	var errs []error

	if strings.TrimSpace(string(s.Type)) == "" {
		errs = append(errs, errors.New("type is required"))
	}

	if strings.TrimSpace(s.Name) == "" {
		errs = append(errs, errors.New("name is required"))
	}

	if s.Config == nil {
		errs = append(errs, errors.New("config is required"))
	} else if err := s.Config.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid config: %w", err))
	}

	errs = append(errs, validateEventTypeFilter(s.EventTypeFilter)...)

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func validateEventTypeFilter(eventTypes []EventType) []error {
	if len(eventTypes) == 0 {
		return []error{errors.New("event_type_filter must list at least one event type")}
	}

	var errs []error

	seen := make(map[EventType]struct{}, len(eventTypes))
	for idx, eventType := range eventTypes {
		if err := eventType.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid event_type_filter[%d]: %w", idx, err))

			continue
		}

		if _, ok := seen[eventType]; ok {
			errs = append(errs, fmt.Errorf("invalid event_type_filter[%d]: duplicate event type %s", idx, eventType))
		}

		seen[eventType] = struct{}{}
	}

	return errs
}

type ChannelState string

const (
	ChannelStatePending   ChannelState = "pending"
	ChannelStateInSync    ChannelState = "in_sync"
	ChannelStateOutOfSync ChannelState = "out_of_sync"
	ChannelStateFailed    ChannelState = "failed"
	ChannelStateDeleting  ChannelState = "deleting"
)

// ChannelStatus is read-only reconciliation state. Every desired change bumps
// DesiredGeneration; ObservedGeneration only advances when the Provider
// confirms that exact generation, and only then is the state in_sync.
type ChannelStatus struct {
	State              ChannelState
	DesiredGeneration  uint64
	ObservedGeneration uint64
	LastReconciledAt   *time.Time
	NextReconcileAt    *time.Time
	Error              *StatusError
}

// StatusError is a sanitized, Provider-neutral failure shown on Channel and
// delivery statuses. Raw Provider errors stay internal.
type StatusError struct {
	Code    string
	Message string
}
