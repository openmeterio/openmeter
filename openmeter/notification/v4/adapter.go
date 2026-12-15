package v4

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/models"
)

// LockBehavior controls contention handling for FOR UPDATE reads.
// Its zero value waits until the row can be locked.
type LockBehavior int8

const (
	LockBehaviorWait LockBehavior = iota
	LockBehaviorNoWait
	LockBehaviorSkipLocked
)

var _ models.Validator = LockBehaviorWait

func (b LockBehavior) Validate() error {
	switch b {
	case LockBehaviorWait, LockBehaviorNoWait, LockBehaviorSkipLocked:
		return nil
	default:
		return models.NewGenericValidationError(fmt.Errorf("invalid lock behavior: %d", b))
	}
}

// GetChannelForUpdateInput selects a resource and its row-lock contention behavior.
type GetChannelForUpdateInput struct {
	GetChannelInput

	LockBehavior LockBehavior
}

var _ models.Validator = GetChannelForUpdateInput{}

func (i GetChannelForUpdateInput) Validate() error {
	return models.NewNillableGenericValidationError(errors.Join(
		i.GetChannelInput.Validate(),
		i.LockBehavior.Validate(),
	))
}

// GetRuleForUpdateInput selects a resource and its row-lock contention behavior.
type GetRuleForUpdateInput struct {
	GetRuleInput

	LockBehavior LockBehavior
}

var _ models.Validator = GetRuleForUpdateInput{}

func (i GetRuleForUpdateInput) Validate() error {
	return models.NewNillableGenericValidationError(errors.Join(
		i.GetRuleInput.Validate(),
		i.LockBehavior.Validate(),
	))
}

// GetEventForUpdateInput selects a resource and its row-lock contention behavior.
type GetEventForUpdateInput struct {
	GetEventInput

	LockBehavior LockBehavior
}

var _ models.Validator = GetEventForUpdateInput{}

func (i GetEventForUpdateInput) Validate() error {
	return models.NewNillableGenericValidationError(errors.Join(
		i.GetEventInput.Validate(),
		i.LockBehavior.Validate(),
	))
}

// GetEventDeliveryStatusForUpdateInput selects a resource and its row-lock contention behavior.
type GetEventDeliveryStatusForUpdateInput struct {
	GetEventDeliveryStatusInput

	LockBehavior LockBehavior
}

var _ models.Validator = GetEventDeliveryStatusForUpdateInput{}

func (i GetEventDeliveryStatusForUpdateInput) Validate() error {
	return models.NewNillableGenericValidationError(errors.Join(
		i.GetEventDeliveryStatusInput.Validate(),
		i.LockBehavior.Validate(),
	))
}

// GetResourcesForUpdateInput selects exact namespace–ID pairs across namespaces.
// IDs must be nonempty and unique as pairs. Missing rows are omitted.
type GetResourcesForUpdateInput struct {
	IDs          []models.NamespacedID
	LockBehavior LockBehavior
}

var _ models.Validator = GetResourcesForUpdateInput{}

func (i GetResourcesForUpdateInput) Validate() error {
	var errs []error

	if len(i.IDs) == 0 {
		errs = append(errs, errors.New("resource ids are required"))
	}

	seen := make(map[models.NamespacedID]struct{}, len(i.IDs))
	for idx, id := range i.IDs {
		if err := (ResourceInput{NamespacedID: id}).Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid resource ids[%d]: %w", idx, err))
		}

		if _, ok := seen[id]; ok {
			errs = append(errs, fmt.Errorf("resource ids[%d] is duplicated", idx))
		}

		seen[id] = struct{}{}
	}

	if err := i.LockBehavior.Validate(); err != nil {
		errs = append(errs, err)
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// Adapter provides transactional persistence for Notification resources.
type Adapter interface {
	entutils.TxCreator

	ChannelAdapter
	RuleAdapter
	EventAdapter
	EventDeliveryStatusAdapter
}

type (
	GetChannelAdapterInput           = GetChannelInput
	ListChannelsAdapterInput         = ListChannelsInput
	GetChannelForUpdateAdapterInput  = GetChannelForUpdateInput
	GetChannelsForUpdateAdapterInput = GetResourcesForUpdateInput
)

// CreateChannelAdapterInput persists the initial reconciliation schedule with desired state.
type CreateChannelAdapterInput struct {
	CreateChannelInput

	Generation      int
	ReconcileStatus ChannelReconcileStatus
	ReconcileNextAt time.Time
}

var _ models.Validator = CreateChannelAdapterInput{}

func (i CreateChannelAdapterInput) Validate() error {
	errs := []error{i.CreateChannelInput.Validate()}

	if i.Generation < 1 || i.Generation > math.MaxInt32 {
		errs = append(errs, errors.New("generation must be between 1 and 2147483647"))
	}

	errs = append(errs, i.ReconcileStatus.Validate())

	if i.ReconcileNextAt.IsZero() {
		errs = append(errs, errors.New("reconciliation schedule is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// UpdateChannelAdapterInput preserves operational state unless the service supplies
// all three reconciliation fields to invalidate a changed desired state.
type UpdateChannelAdapterInput struct {
	UpdateChannelInput

	Generation      *int
	ReconcileStatus *ChannelReconcileStatus
	ReconcileNextAt *time.Time
}

var _ models.Validator = UpdateChannelAdapterInput{}

func (i UpdateChannelAdapterInput) Validate() error {
	errs := []error{i.UpdateChannelInput.Validate()}
	supplied := i.Generation != nil || i.ReconcileStatus != nil || i.ReconcileNextAt != nil
	if supplied && (i.Generation == nil || i.ReconcileStatus == nil || i.ReconcileNextAt == nil) {
		errs = append(errs, errors.New("generation, reconciliation status and schedule must be supplied together"))
	}

	if i.Generation != nil && (*i.Generation < 1 || *i.Generation > math.MaxInt32) {
		errs = append(errs, errors.New("generation must be between 1 and 2147483647"))
	}

	if i.ReconcileStatus != nil {
		errs = append(errs, i.ReconcileStatus.Validate())
	}

	if i.ReconcileNextAt != nil && i.ReconcileNextAt.IsZero() {
		errs = append(errs, errors.New("reconciliation schedule must not be zero"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// DeleteChannelAdapterInput schedules provider cleanup in the same write as soft deletion.
type DeleteChannelAdapterInput struct {
	DeleteChannelInput

	Generation      int
	ReconcileStatus ChannelReconcileStatus
	ReconcileNextAt time.Time
}

var _ models.Validator = DeleteChannelAdapterInput{}

func (i DeleteChannelAdapterInput) Validate() error {
	errs := []error{i.DeleteChannelInput.Validate()}

	if i.Generation < 1 || i.Generation > math.MaxInt32 {
		errs = append(errs, errors.New("generation must be between 1 and 2147483647"))
	}

	errs = append(errs, i.ReconcileStatus.Validate())

	if i.ReconcileNextAt.IsZero() {
		errs = append(errs, errors.New("reconciliation schedule is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// ChannelAdapter stores Channel state without contacting delivery providers.
type ChannelAdapter interface {
	// GetChannelsForUpdate locks matching rows in ID order in the caller's transaction.
	// Missing rows are omitted; SkipLocked also omits locked rows. NoWait returns
	// the database lock error.
	GetChannelsForUpdate(
		ctx context.Context,
		input GetChannelsForUpdateAdapterInput,
	) ([]ManagedChannel, error)

	// ListChannels applies the supplied filters, including Deleted, and cursor pagination.
	ListChannels(
		ctx context.Context,
		input ListChannelsAdapterInput,
	) (*ListChannelsResult, error)

	// GetChannel returns soft-deleted Channels so deletion differs from absence.
	GetChannel(
		ctx context.Context,
		input GetChannelAdapterInput,
	) (ManagedChannel, error)

	// GetChannelForUpdate locks the row in the caller's transaction before reading
	// eligibility, including when the transaction uses a repeatable-read snapshot.
	// An existing transaction is required. SkipLocked returns nil without error when
	// the row is absent or locked; NoWait preserves the database lock error.
	GetChannelForUpdate(
		ctx context.Context,
		input GetChannelForUpdateAdapterInput,
	) (ManagedChannel, error)

	// CreateChannel persists the desired state without provisioning it at the provider.
	CreateChannel(
		ctx context.Context,
		input CreateChannelAdapterInput,
	) (ManagedChannel, error)

	// UpdateChannel changes only supplied fields, including individual configuration
	// fields, and returns the updated Channel. Deleted Channels are returned unchanged.
	// The service validates the merged state
	// before calling this method in the same transaction and under the same resource lock.
	UpdateChannel(
		ctx context.Context,
		input UpdateChannelAdapterInput,
	) (ManagedChannel, error)

	// DeleteChannel soft-deletes the Channel. Repeated deletion succeeds;
	// an unknown ID returns a not-found error.
	DeleteChannel(
		ctx context.Context,
		input DeleteChannelAdapterInput,
	) error
}

// RuleAdapter stores Rule configuration and manages its persisted revision.
// The service validates configuration against the Registry before mutations.
type RuleAdapter interface {
	// GetRulesForUpdate locks matching rows in ID order in the caller's transaction.
	// Missing rows are omitted; SkipLocked also omits locked rows. NoWait returns
	// the database lock error.
	GetRulesForUpdate(
		ctx context.Context,
		input GetResourcesForUpdateInput,
	) ([]*Rule, error)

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
	// An existing transaction is required. SkipLocked returns nil without error when
	// the row is absent or locked; NoWait preserves the database lock error.
	GetRuleForUpdate(
		ctx context.Context,
		input GetRuleForUpdateInput,
	) (*Rule, error)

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
	// GetEventsForUpdate locks matching rows in ID order in the caller's transaction.
	// Missing rows are omitted; SkipLocked also omits locked rows. NoWait returns
	// the database lock error.
	GetEventsForUpdate(
		ctx context.Context,
		input GetResourcesForUpdateInput,
	) ([]*Event, error)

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
	// An existing transaction is required. SkipLocked returns nil without error when
	// the row is absent or locked; NoWait preserves the database lock error.
	GetEventForUpdate(ctx context.Context, input GetEventForUpdateInput) (*Event, error)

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
	// GetEventDeliveryStatusesForUpdate locks matching rows in ID order in the caller's transaction.
	// Missing rows are omitted; SkipLocked also omits locked rows. NoWait returns
	// the database lock error. Delivery statuses are selected by their own IDs.
	GetEventDeliveryStatusesForUpdate(
		ctx context.Context,
		input GetResourcesForUpdateInput,
	) ([]*EventDeliveryStatus, error)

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
	// An existing transaction is required. SkipLocked returns nil without error when
	// the row is absent or locked; NoWait preserves the database lock error.
	GetEventDeliveryStatusForUpdate(
		ctx context.Context,
		input GetEventDeliveryStatusForUpdateInput,
	) (*EventDeliveryStatus, error)

	// CreateEventDeliveryStatuses atomically inserts exactly the supplied destinations
	// with the supplied state and generation. No inputs is a no-op.
	// References must belong to the supplied namespace, and Event–Channel pairs must
	// be unique. The service includes this write in the Event creation transaction.
	CreateEventDeliveryStatuses(
		ctx context.Context,
		inputs ...CreateEventDeliveryStatusInput,
	) error

	// UpdateEventDeliveryStatus atomically applies supplied fields and returns the
	// updated status. Omitted fields, including the dispatch generation, are preserved.
	// Event and Channel identities cannot be changed.
	UpdateEventDeliveryStatus(
		ctx context.Context,
		input UpdateEventDeliveryStatusInput,
	) (*EventDeliveryStatus, error)
}

type CreateEventDeliveryStatusInput struct {
	Namespace string
	EventID   string
	ChannelID string

	State              EventDeliveryStatusState
	Reason             string
	DispatchGeneration int
	DispatchQueuedAt   time.Time
}

var _ models.Validator = (*CreateEventDeliveryStatusInput)(nil)

func (i CreateEventDeliveryStatusInput) Validate() error {
	var errs []error

	if i.DispatchQueuedAt.IsZero() {
		errs = append(errs, errors.New("dispatch queued at is required"))
	}

	if strings.TrimSpace(i.Namespace) == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if strings.TrimSpace(i.EventID) == "" {
		errs = append(errs, errors.New("event id is required"))
	}

	if strings.TrimSpace(i.ChannelID) == "" {
		errs = append(errs, errors.New("channel id is required"))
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
	DispatchQueuedAt   *time.Time

	// ClearNextAttempt makes the delivery immediately eligible without changing its dispatch window.
	ClearNextAttempt bool

	// Supplied collections replace the stored values; nil or empty collections
	// behind a non-nil pointer clear them. The caller merges provider data first
	// to preserve keys owned by other providers.
	Attempts     *[]EventDeliveryAttempt
	ProviderData *ProviderDataCollection
	Annotations  *models.Annotations
}

var _ models.Validator = (*UpdateEventDeliveryStatusInput)(nil)

func (i UpdateEventDeliveryStatusInput) Validate() error {
	var errs []error

	if i.DispatchQueuedAt != nil && i.DispatchQueuedAt.IsZero() {
		errs = append(errs, errors.New("dispatch queued at must not be zero"))
	}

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
		i.DispatchQueuedAt == nil && !i.ClearNextAttempt &&
		i.Attempts == nil && i.ProviderData == nil && i.Annotations == nil {
		errs = append(errs, errors.New("at least one field must be provided"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
