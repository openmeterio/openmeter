package v4

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
)

// Rule tells a domain worker when to emit Events of one Event type. It has no
// Channels: Channels subscribe to Event types through their filters.
// Configuration is opaque to Notification and validated through the Event
// Registry.
type Rule struct {
	models.NamespacedID
	models.ManagedModel

	RuleSpec

	// Revision increases on every replace, so Rule snapshots on Events can
	// tell which configuration produced them.
	Revision    uint64
	Annotations models.Annotations
}

var _ pagination.Item = Rule{}

// Cursor is the position of the Rule in a list ordered by (created_at, id).
func (r Rule) Cursor() pagination.Cursor {
	return pagination.NewCursor(r.CreatedAt, r.ID)
}

var _ models.Validator = (*RuleSpec)(nil)

// RuleSpec holds the user-supplied fields of a Rule. A replace supplies all of
// them; omitted values are cleared, not merged.
type RuleSpec struct {
	EventType     EventType
	Name          string
	Disabled      bool
	Configuration json.RawMessage
	Metadata      models.Metadata
}

// Validate checks the fields that do not need the Event Registry. Whether the
// Event type is registered and the configuration matches its schema is checked
// by the service.
func (s RuleSpec) Validate() error {
	var errs []error

	if err := s.EventType.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid event type: %w", err))
	}

	if strings.TrimSpace(s.Name) == "" {
		errs = append(errs, errors.New("name is required"))
	}

	if len(s.Configuration) > 0 && !json.Valid(s.Configuration) {
		errs = append(errs, errors.New("configuration must be valid JSON"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
