package v4

import (
	"errors"
	"fmt"
	"slices"

	"github.com/openmeterio/openmeter/pkg/models"
)

type ChannelType string

// Channel exposes the identity of a concrete channel type.
type Channel interface {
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

	// IsEmpty reports whether no configuration attributes were supplied.
	IsEmpty() bool

	isChannelConfigUpdate()
}

type channel[C ChannelConfig] struct {
	models.NamespacedID
	models.ManagedModel

	Metadata        models.Metadata    `json:"metadata,omitempty"`
	Annotations     models.Annotations `json:"annotations,omitempty"`
	EventTypeFilter EventTypeFilter    `json:"event_type_filter,omitempty"`
	ProviderData    map[string]string  `json:"-"`

	// Name is the user provided name of the Channel.
	Name string `json:"name"`

	// Disabled defines whether the Channel is disabled or not.
	Disabled bool `json:"disabled"`

	// Config stores the actual Channel configuration specific to the Type.
	Config C `json:"config"`
}

// EventTypeFilter contains resolved, canonical versioned Event types.
// An empty filter does not select any Events.
type EventTypeFilter []string

var _ models.Validator = (*EventTypeFilter)(nil)

func (f EventTypeFilter) Validate() error {
	var errs []error

	for idx, name := range f {
		if _, err := ParseEventType(name); err != nil {
			errs = append(errs, fmt.Errorf("invalid event type filter[%d]: %w", idx, err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// Matches applies routing filters to a canonical versioned Event type.
func (f EventTypeFilter) Matches(eventType EventType) bool {
	return slices.Contains(f, eventType.String())
}
