package v4

import (
	"errors"
	"fmt"

	"github.com/brunoga/deep"
	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/pkg/models"
)

type LifecycleEventKind string

const (
	LifecycleEventKindChannel LifecycleEventKind = "channel"
	LifecycleEventKindRule    LifecycleEventKind = "rule"
	LifecycleEventKindEvent   LifecycleEventKind = "event"
)

// LifecycleEvent is an in-transaction mutation. Exactly one payload must match Kind.
// Hooks treat its snapshots as read-only. External effects belong after commit;
// the hook itself registers that callback on the transaction in its context.
// Channel snapshots include secrets and must not be logged or published.
type LifecycleEvent struct {
	Kind LifecycleEventKind

	Channel *ChannelLifecycleEvent
	Rule    *RuleLifecycleEvent
	Event   *EventLifecycleEvent
}

var _ models.Validator = LifecycleEvent{}

func (e LifecycleEvent) Validate() error {
	var errs []error
	count := 0
	if e.Channel != nil {
		count++
	}

	if e.Rule != nil {
		count++
	}

	if e.Event != nil {
		count++
	}

	if count != 1 {
		errs = append(errs, errors.New("exactly one lifecycle payload is required"))
	}

	switch e.Kind {
	case LifecycleEventKindChannel:
		if e.Channel == nil {
			errs = append(errs, errors.New("channel lifecycle payload is required"))
		} else {
			errs = append(errs, e.Channel.Validate())
		}
	case LifecycleEventKindRule:
		if e.Rule == nil {
			errs = append(errs, errors.New("rule lifecycle payload is required"))
		} else {
			errs = append(errs, e.Rule.Validate())
		}
	case LifecycleEventKindEvent:
		if e.Event == nil {
			errs = append(errs, errors.New("event lifecycle payload is required"))
		} else {
			errs = append(errs, e.Event.Validate())
		}
	default:
		errs = append(errs, fmt.Errorf("invalid lifecycle event kind: %q", e.Kind))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// Clone detaches nested state from persistence results and caller-owned data,
// preserving concrete Channel types. Uses the same copying support as Annotations.
func (e LifecycleEvent) Clone() (LifecycleEvent, error) {
	cloned, err := deep.Copy(e)
	if err != nil {
		return LifecycleEvent{}, fmt.Errorf("failed to clone lifecycle event: %w", err)
	}

	// Copy each Before independently: callers may reuse the same resource in
	// both states, but a snapshot must not share mutable data with its counterpart.
	switch {
	case e.Channel != nil:
		cloned.Channel.Before, err = deep.Copy(e.Channel.Before)
	case e.Rule != nil:
		cloned.Rule.Before, err = deep.Copy(e.Rule.Before)
	case e.Event != nil:
		cloned.Event.Before, err = deep.Copy(e.Event.Before)
	}

	if err != nil {
		return LifecycleEvent{}, fmt.Errorf("failed to clone lifecycle before state: %w", err)
	}

	return cloned, nil
}

type ChannelLifecycleOperation string

const (
	ChannelLifecycleOperationCreate ChannelLifecycleOperation = "create"
	ChannelLifecycleOperationUpdate ChannelLifecycleOperation = "update"
	ChannelLifecycleOperationDelete ChannelLifecycleOperation = "delete"
)

type ChannelLifecycleEvent struct {
	Operation ChannelLifecycleOperation
	Before    ManagedChannel
	After     ManagedChannel
}

var _ models.Validator = ChannelLifecycleEvent{}

func (e ChannelLifecycleEvent) Validate() error {
	var before, after *models.NamespacedID
	if !lo.IsNil(e.Before) {
		id := e.Before.ManagedFields().NamespacedID
		before = &id
	}

	if !lo.IsNil(e.After) {
		id := e.After.ManagedFields().NamespacedID
		after = &id
	}

	errs := []error{validateLifecycleIdentity(before, after)}
	if after != nil && e.Operation == ChannelLifecycleOperationDelete && e.After.ManagedFields().DeletedAt == nil {
		errs = append(errs, errors.New("deleted channel must have a deletion timestamp"))
	}

	switch e.Operation {
	case ChannelLifecycleOperationCreate:
		if before != nil {
			errs = append(errs, errors.New("create must not have before state"))
		}
	case ChannelLifecycleOperationUpdate, ChannelLifecycleOperationDelete:
		if before == nil {
			errs = append(errs, errors.New("before state is required"))
		}
	default:
		errs = append(errs, fmt.Errorf("invalid channel lifecycle operation: %q", e.Operation))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type RuleLifecycleOperation string

const (
	RuleLifecycleOperationCreate RuleLifecycleOperation = "create"
	RuleLifecycleOperationUpdate RuleLifecycleOperation = "update"
	RuleLifecycleOperationDelete RuleLifecycleOperation = "delete"
)

type RuleLifecycleEvent struct {
	Operation RuleLifecycleOperation
	Before    *Rule
	After     *Rule
}

var _ models.Validator = RuleLifecycleEvent{}

func (e RuleLifecycleEvent) Validate() error {
	var before, after *models.NamespacedID
	if e.Before != nil {
		before = &e.Before.NamespacedID
	}

	if e.After != nil {
		after = &e.After.NamespacedID
	}

	errs := []error{validateLifecycleIdentity(before, after)}
	if e.After != nil && e.Operation == RuleLifecycleOperationDelete && e.After.DeletedAt == nil {
		errs = append(errs, errors.New("deleted rule must have a deletion timestamp"))
	}

	switch e.Operation {
	case RuleLifecycleOperationCreate:
		if before != nil {
			errs = append(errs, errors.New("create must not have before state"))
		}
	case RuleLifecycleOperationUpdate, RuleLifecycleOperationDelete:
		if before == nil {
			errs = append(errs, errors.New("before state is required"))
		}
	default:
		errs = append(errs, fmt.Errorf("invalid rule lifecycle operation: %q", e.Operation))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// EventLifecycleState includes all initial destinations for create, and only the
// selected destinations for resend. Before and After use the same ordering.
type EventLifecycleState struct {
	Event *Event

	DeliveryStatuses []EventDeliveryStatus
}

var _ models.Validator = EventLifecycleState{}

func (s EventLifecycleState) Validate() error {
	var errs []error
	if s.Event == nil {
		return models.NewGenericValidationError(errors.New("event is required"))
	}

	errs = append(errs, (ResourceInput{NamespacedID: s.Event.NamespacedID}).Validate())
	seen := make(map[string]struct{}, len(s.DeliveryStatuses))
	for idx, status := range s.DeliveryStatuses {
		if err := (ResourceInput{NamespacedID: status.NamespacedID}).Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid delivery statuses[%d]: %w", idx, err))
		}

		if status.Namespace != s.Event.Namespace || status.EventID != s.Event.ID || status.ChannelID == "" {
			errs = append(errs, fmt.Errorf("invalid delivery statuses[%d]: destination must belong to the event", idx))
		}

		if _, ok := seen[status.ChannelID]; ok {
			errs = append(errs, errors.New("duplicate delivery destination"))
		}

		seen[status.ChannelID] = struct{}{}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type EventLifecycleOperation string

const (
	EventLifecycleOperationCreate EventLifecycleOperation = "create"
	EventLifecycleOperationResend EventLifecycleOperation = "resend"
)

type EventLifecycleEvent struct {
	Operation EventLifecycleOperation
	Before    *EventLifecycleState
	After     *EventLifecycleState
}

var _ models.Validator = EventLifecycleEvent{}

func (e EventLifecycleEvent) Validate() error {
	var errs []error
	if e.Before != nil {
		errs = append(errs, e.Before.Validate())
	}

	if e.After == nil {
		errs = append(errs, errors.New("after state is required"))
	} else {
		errs = append(errs, e.After.Validate())
	}

	switch e.Operation {
	case EventLifecycleOperationCreate:
		if e.Before != nil {
			errs = append(errs, errors.New("create must not have before state"))
		}
	case EventLifecycleOperationResend:
		if e.Before == nil {
			errs = append(errs, errors.New("resend requires before state"))
		}

		if e.Before != nil && e.After != nil && e.Before.Event != nil && e.After.Event != nil {
			if e.Before.Event.NamespacedID != e.After.Event.NamespacedID {
				errs = append(errs, errors.New("event identity must not change"))
			}

			if len(e.Before.DeliveryStatuses) == 0 || len(e.Before.DeliveryStatuses) != len(e.After.DeliveryStatuses) {
				errs = append(errs, errors.New("resend requires matching nonempty destinations"))
			} else {
				for idx, before := range e.Before.DeliveryStatuses {
					after := e.After.DeliveryStatuses[idx]
					if before.NamespacedID != after.NamespacedID || before.ChannelID != after.ChannelID {
						errs = append(errs, fmt.Errorf("resend destination[%d] must not change", idx))
					}
				}
			}
		}
	default:
		errs = append(errs, fmt.Errorf("invalid event lifecycle operation: %q", e.Operation))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// validateLifecycleIdentity checks state presence and stable identity without
// revalidating historical domain configuration against current registry rules.
func validateLifecycleIdentity(before, after *models.NamespacedID) error {
	var errs []error
	if after == nil {
		errs = append(errs, errors.New("after state is required"))
	} else {
		errs = append(errs, (ResourceInput{NamespacedID: *after}).Validate())
	}

	if before != nil {
		errs = append(errs, (ResourceInput{NamespacedID: *before}).Validate())
		if after != nil && *before != *after {
			errs = append(errs, errors.New("resource identity must not change"))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
