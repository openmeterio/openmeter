package v4

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"

	"github.com/openmeterio/openmeter/pkg/models"
)

// Rule stores configuration for a domain-owned evaluator. It has no Channel assignments.
type Rule struct {
	models.NamespacedID
	models.ManagedModel

	Name        string
	EventType   EventType
	Config      json.RawMessage
	Disabled    bool
	Revision    int
	Metadata    models.Metadata
	Annotations models.Annotations
}

// Clone returns an independently owned snapshot, including nested annotations.
func (r *Rule) Clone() (*Rule, error) {
	if r == nil {
		return nil, nil
	}

	cloned := *r
	cloned.Config = bytes.Clone(r.Config)
	cloned.Metadata = maps.Clone(r.Metadata)
	var err error
	cloned.Annotations, err = r.Annotations.Clone()
	if err != nil {
		return nil, fmt.Errorf("failed to clone rule annotations: %w", err)
	}

	if r.DeletedAt != nil {
		cloned.DeletedAt = new(*r.DeletedAt)
	}

	return &cloned, nil
}

// ValidateRuleConfig runs the Event type's validator when provided, preserving its error classification.
// The callback receives a copy so it cannot modify caller-owned or persisted configuration.
func ValidateRuleConfig(ctx context.Context, registry EventRegistryService, eventType EventType, namespace string) models.ValidatorFunc[json.RawMessage] {
	return func(config json.RawMessage) error {
		validator, err := registry.RuleConfigValidator(eventType)
		if err != nil {
			return fmt.Errorf("failed to resolve rule configuration validator [event_type=%s]: %w", eventType, err)
		}

		if validator == nil {
			return nil
		}

		if err := validator(ctx, namespace, bytes.Clone(config)); err != nil {
			return fmt.Errorf("invalid rule configuration [event_type=%s]: %w", eventType, err)
		}

		return nil
	}
}
