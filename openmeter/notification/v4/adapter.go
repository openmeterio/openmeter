package v4

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/models"
)

// Adapter provides transactional persistence for Notification resources.
type Adapter interface {
	entutils.TxCreator

	ChannelAdapter
	RuleAdapter
	EventAdapter
	EventDeliveryStatusAdapter
}

// ChannelAdapter stores Channel state without contacting delivery providers.
type ChannelAdapter interface {
	// ListChannels applies the supplied filters, including Deleted, and cursor pagination.
	ListChannels(
		ctx context.Context,
		input ListChannelsInput,
	) (*ListChannelsResult, error)

	// GetChannel returns soft-deleted Channels so deletion differs from absence.
	GetChannel(
		ctx context.Context,
		input GetChannelInput,
	) (ManagedChannel, error)

	// GetChannelForUpdate locks the row in the caller's transaction before reading
	// eligibility, including when the transaction uses a repeatable-read snapshot.
	// An existing transaction is required.
	GetChannelForUpdate(
		ctx context.Context,
		input GetChannelInput,
	) (ManagedChannel, error)

	// CreateChannel persists the desired state without provisioning it at the provider.
	CreateChannel(
		ctx context.Context,
		input CreateChannelInput,
	) (ManagedChannel, error)

	// UpdateChannel changes only supplied fields, including individual configuration
	// fields, and returns the updated Channel. Deleted Channels are returned unchanged.
	// The service validates the merged state
	// before calling this method in the same transaction and under the same resource lock.
	UpdateChannel(
		ctx context.Context,
		input UpdateChannelInput,
	) (ManagedChannel, error)

	// DeleteChannel soft-deletes the Channel. Repeated deletion succeeds;
	// an unknown ID returns a not-found error.
	DeleteChannel(
		ctx context.Context,
		input DeleteChannelInput,
	) error
}

// RuleAdapter stores Rule configuration and manages its persisted revision.
// The service validates configuration against the Registry before mutations.
type RuleAdapter interface {
	// ListRules applies the supplied filters, including Deleted, and cursor pagination.
	ListRules(
		ctx context.Context,
		input ListRulesInput,
	) (*ListRulesResult, error)

	// GetRule returns soft-deleted Rules so deletion differs from absence.
	GetRule(
		ctx context.Context,
		input GetRuleInput,
	) (*Rule, error)

	// GetRuleForUpdate locks the row until the caller's transaction ends.
	// An existing transaction is required.
	GetRuleForUpdate(ctx context.Context, input GetRuleInput) (*Rule, error)

	// CreateRule persists the supplied configuration with revision 1.
	CreateRule(
		ctx context.Context,
		input CreateRuleInput,
	) (*Rule, error)

	// UpdateRule changes only supplied fields and increments the revision in the
	// same database operation. Empty updates fail validation. The returned Rule
	// contains the persisted revision. Deleted Rules are returned unchanged.
	UpdateRule(
		ctx context.Context,
		input UpdateRuleInput,
	) (*Rule, error)

	// DeleteRule soft-deletes the Rule without changing existing Events or snapshots.
	// Repeated deletion succeeds; an unknown ID returns a not-found error.
	DeleteRule(
		ctx context.Context,
		input DeleteRuleInput,
	) error
}

// EventAdapter persists Events without resolving live Rules or contacting providers.
// Producers must deduplicate before creating an Event.
type EventAdapter interface {
	// ListEvents applies filters and cursor pagination to persisted Events.
	ListEvents(
		ctx context.Context,
		input ListEventsInput,
	) (*ListEventsResult, error)

	// GetEvent returns the persisted Event, including its captured Rule snapshot.
	GetEvent(
		ctx context.Context,
		input GetEventInput,
	) (*Event, error)

	// GetEventForUpdate locks the row until the caller's transaction ends.
	// An existing transaction is required.
	GetEventForUpdate(ctx context.Context, input GetEventInput) (*Event, error)

	// CreateEvent inserts a new Event. The caller owns the transaction that also
	// creates its delivery statuses and must roll it back if either operation fails.
	CreateEvent(
		ctx context.Context,
		input CreateEventInput,
	) (*Event, error)
}

// EventDeliveryStatusAdapter persists the destinations and state supplied by
// the service. It does not select Channels or decide delivery state transitions.
type EventDeliveryStatusAdapter interface {
	// ListEventDeliveryStatuses applies the supplied filters and cursor pagination.
	ListEventDeliveryStatuses(
		ctx context.Context,
		input ListEventDeliveryStatusesInput,
	) (*ListEventDeliveryStatusesResult, error)

	// GetEventDeliveryStatus reads the persisted status for an Event–Channel pair.
	GetEventDeliveryStatus(
		ctx context.Context,
		input GetEventDeliveryStatusInput,
	) (*EventDeliveryStatus, error)

	// GetEventDeliveryStatusForUpdate locks the row until the caller's transaction ends.
	// An existing transaction is required.
	GetEventDeliveryStatusForUpdate(
		ctx context.Context,
		input GetEventDeliveryStatusInput,
	) (*EventDeliveryStatus, error)

	// CreateEventDeliveryStatuses atomically inserts exactly the supplied destinations
	// with the supplied state and generation. An empty ChannelIDs list is a no-op.
	// References must belong to the supplied namespace, and Event–Channel pairs must
	// be unique. The service includes this write in the Event creation transaction.
	CreateEventDeliveryStatuses(
		ctx context.Context,
		input CreateEventDeliveryStatusesInput,
	) error

	// UpdateEventDeliveryStatus atomically applies supplied fields and returns the
	// updated status. Omitted fields, including the dispatch generation, are preserved.
	// Event and Channel identities cannot be changed.
	UpdateEventDeliveryStatus(
		ctx context.Context,
		input UpdateEventDeliveryStatusInput,
	) (*EventDeliveryStatus, error)
}

type CreateEventDeliveryStatusesInput struct {
	Namespace  string
	EventID    string
	ChannelIDs []string

	State              EventDeliveryStatusState
	DispatchGeneration int
}

var _ models.Validator = (*CreateEventDeliveryStatusesInput)(nil)

func (i CreateEventDeliveryStatusesInput) Validate() error {
	var errs []error

	if strings.TrimSpace(i.Namespace) == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if strings.TrimSpace(i.EventID) == "" {
		errs = append(errs, errors.New("event id is required"))
	}

	seen := make(map[string]struct{}, len(i.ChannelIDs))
	for idx, id := range i.ChannelIDs {
		if strings.TrimSpace(id) == "" {
			errs = append(errs, fmt.Errorf("channel ids[%d] must not be blank", idx))
		}

		if _, ok := seen[id]; ok {
			errs = append(errs, fmt.Errorf("channel ids[%d] is duplicated", idx))
		}

		seen[id] = struct{}{}
	}

	if err := i.State.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid state: %w", err))
	}

	if i.DispatchGeneration < 1 || i.DispatchGeneration > math.MaxInt32 {
		errs = append(errs, errors.New("dispatch generation must be positive and at most 2147483647"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type UpdateEventDeliveryStatusInput struct {
	models.NamespacedID

	State              *EventDeliveryStatusState
	Reason             *string
	DispatchGeneration *int

	// Supplied collections replace the stored values; nil or empty collections
	// behind a non-nil pointer clear them. The caller merges provider data first
	// to preserve keys owned by other providers.
	Attempts     *[]EventDeliveryAttempt
	ProviderData *map[string]string
	Annotations  *models.Annotations
}

var _ models.Validator = (*UpdateEventDeliveryStatusInput)(nil)

func (i UpdateEventDeliveryStatusInput) Validate() error {
	var errs []error

	if err := (ResourceInput{NamespacedID: i.NamespacedID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.State != nil {
		if err := i.State.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid state: %w", err))
		}
	}

	if i.DispatchGeneration != nil && (*i.DispatchGeneration < 1 || *i.DispatchGeneration > math.MaxInt32) {
		errs = append(errs, errors.New("dispatch generation must be positive and at most 2147483647"))
	}

	if i.Attempts != nil {
		for idx, attempt := range *i.Attempts {
			if err := attempt.Validate(); err != nil {
				errs = append(errs, fmt.Errorf("invalid attempts[%d]: %w", idx, err))
			}
		}
	}

	if i.Annotations != nil {
		if _, err := json.Marshal(*i.Annotations); err != nil {
			errs = append(errs, fmt.Errorf("invalid annotations: %w", err))
		}
	}

	if i.State == nil && i.Reason == nil && i.DispatchGeneration == nil &&
		i.Attempts == nil && i.ProviderData == nil && i.Annotations == nil {
		errs = append(errs, errors.New("at least one field must be provided"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
