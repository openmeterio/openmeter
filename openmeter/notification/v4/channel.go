package v4

import (
	"errors"
	"fmt"
	"slices"

	"github.com/openmeterio/openmeter/pkg/models"
)

type ChannelType string

// ChannelMeta contains attributes shared by every Channel type.
// Config and provider-owned state belong to the concrete Channel resource.
type ChannelMeta struct {
	Type            ChannelType        `json:"type"`
	Name            string             `json:"name"`
	Disabled        bool               `json:"disabled"`
	EventTypeFilter EventTypeFilter    `json:"event_type_filter,omitempty"`
	Metadata        models.Metadata    `json:"metadata,omitempty"`
	Annotations     models.Annotations `json:"annotations,omitempty"`
}

// Channel exposes common metadata independently of delivery configuration.
type Channel interface {
	// AsMeta returns a read-only view. Maps and slices share the resource's data;
	// callers must clone them before mutation or retaining an event snapshot.
	AsMeta() ChannelMeta
}

// ChannelManagedFields identifies a persisted Channel and its lifecycle state.
type ChannelManagedFields struct {
	models.NamespacedID
	models.ManagedModel
}

// ManagedChannel exposes persisted state independently of the delivery type.
type ManagedChannel interface {
	Channel

	ManagedFields() ChannelManagedFields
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
	ChannelMeta

	ProviderData ProviderDataCollection `json:"-"`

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
