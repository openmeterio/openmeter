package provider

import (
	"context"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/models"
)

// Provider manages remote Namespaces and Channels and delivers Events for one
// Channel configuration type. Notification owns desired state, persistence and
// reconciliation scheduling. Implementations must be safe for concurrent use.
//
// # Identity and retries
//
// Scope lookups to the supplied namespace. Keep Name and Capabilities stable for
// the lifetime of the instance. Use Notification IDs to recover remote resources
// when a previous call may have succeeded without returning a response.
//
// Validate inputs before making requests and propagate the caller's context.
// Make mutations idempotent. Honor a supplied idempotency key across retries of
// the same operation. If one call fans out into several requests, ensure their
// keys cannot suppress work for a different destination.
//
// # Provider data
//
// Notification passes only the data owned by Name(). Use unprefixed keys and
// keep secrets out of provider data. Return the complete provider-owned map for
// each updated resource. Notification replaces that entry on persistence, so
// omitted keys are lost. Preserve the metadata needed to observe future attempts.
//
// # Channel reconciliation
//
// CreateChannel and UpdateChannel receive the complete desired configuration.
// An empty Event type filter must prevent forwarding, even when the remote
// system treats an empty filter as a wildcard. Disabled Channels never forward.
// Report ChannelOperationStatePending while a remote change is in progress.
// GetChannel must return observed state so reconciliation can detect drift.
//
// # Delivery and errors
//
// Send and resend report acceptance. GetEvent observes delivery without sending.
// Use the stored Event snapshot. Preserve attempt history, but only use attempts
// from the requested dispatch generation to determine its outcome. A targeted
// resend must never reach unselected Channels.
//
// Return a method error when the entire result is unusable. Otherwise report
// one outcome per requested destination so successful outcomes survive partial
// failures. A failed delivery is a valid observation, not an error fetching it.
// Wrap remote failures in ProviderError and preserve the original cause. Keep
// cancellation and deadline errors detectable with errors.Is. A timeout alone
// cannot establish whether the remote system accepted a request.
type Provider[C v4.ChannelConfig] interface {
	// Name is the stable implementation identity used for persisted provider data.
	Name() v4.ProviderName

	// Capabilities describes initial routing and targeted resend support.
	// Registry construction reads it synchronously without a request context.
	Capabilities() Capabilities

	// GetNamespace retrieves the provider-side namespace by its Notification ID.
	GetNamespace(context.Context, GetNamespaceInput) (*GetNamespaceResult, error)

	// CreateNamespace provisions a provider-side namespace using the supplied ID,
	// name, and metadata. Retrying must not create a duplicate namespace.
	CreateNamespace(context.Context, CreateNamespaceInput) (*CreateNamespaceResult, error)

	// UpdateNamespace applies only supplied fields to an existing namespace.
	// Provided metadata replaces the complete map; omitted metadata is preserved.
	UpdateNamespace(context.Context, UpdateNamespaceInput) (*UpdateNamespaceResult, error)

	// DeleteNamespace removes the provider-side namespace. Repeated deletion of
	// an already absent namespace must succeed.
	DeleteNamespace(context.Context, DeleteNamespaceInput) error

	// GetChannel retrieves provider-side Channel operation state and operational
	// metadata without mutating the remote resource.
	GetChannel(context.Context, GetChannelInput) (*GetChannelResult, error)

	// CreateChannel provisions the desired provider-side Channel idempotently.
	// The result indicates whether provisioning is complete or still pending.
	CreateChannel(context.Context, CreateChannelInput[C]) (*CreateChannelResult, error)

	// UpdateChannel reconciles an existing Channel with the complete desired state.
	// Providers compare actual settings and avoid unnecessary mutations.
	// Empty collections clear the corresponding provider settings.
	UpdateChannel(context.Context, UpdateChannelInput[C]) (*UpdateChannelResult, error)

	// DeleteChannel removes the provider-side Channel. Repeated deletion of an
	// already absent Channel must succeed. Notification owns its local soft deletion.
	DeleteChannel(context.Context, DeleteChannelInput) error

	// GetEvent retrieves delivery state and attempts for the requested destinations
	// without initiating another send. Notification persists the returned observations.
	GetEvent(context.Context, GetEventInput) (*GetEventResult, error)

	// SendEvent submits the persisted Event for asynchronous delivery, using its ID
	// as the external identity where supported.
	// A nil destination Error means acceptance, not successful delivery.
	SendEvent(context.Context, SendEventInput) (*SendEventResult, error)

	// ResendEvent targets only the supplied destinations for their new dispatch
	// generations. A provider that cannot guarantee this must advertise
	// ProviderResendModeUnsupported and reject the call without sending.
	ResendEvent(context.Context, ResendEventInput) (*ResendEventResult, error)
}

type ProviderType string

// Capabilities describes independent strategies for initial sends and resends.
type Capabilities struct {
	RoutingMode ProviderRoutingMode
	ResendMode  ProviderResendMode
}

var _ models.Validator = Capabilities{}

// Validate requires an explicit strategy for both operations.
func (c Capabilities) Validate() error {
	var errs []error

	if err := c.RoutingMode.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := c.ResendMode.Validate(); err != nil {
		errs = append(errs, err)
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// ProviderRoutingMode determines how SendEvent selects destinations.
// The zero value is invalid so providers must declare their routing strategy.
type ProviderRoutingMode int8

const (
	// ProviderRoutingModeExplicit sends only to the supplied destinations.
	ProviderRoutingModeExplicit ProviderRoutingMode = iota + 1

	// ProviderRoutingModeEventType delegates fan-out to remote subscriptions.
	// The supplied destinations cannot restrict the provider's routing.
	ProviderRoutingModeEventType
)

var (
	_ encoding.TextMarshaler   = ProviderRoutingMode(0)
	_ encoding.TextUnmarshaler = (*ProviderRoutingMode)(nil)
	_ fmt.Stringer             = ProviderRoutingMode(0)
	_ models.Validator         = ProviderRoutingMode(0)
)

// String returns the routing mode name or "unknown" for invalid values.
func (m ProviderRoutingMode) String() string {
	switch m {
	case ProviderRoutingModeExplicit:
		return "explicit"
	case ProviderRoutingModeEventType:
		return "event_type"
	default:
		return "unknown"
	}
}

// MarshalText encodes a valid routing mode using its canonical name.
func (m ProviderRoutingMode) MarshalText() ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}

	return []byte(m.String()), nil
}

// UnmarshalText accepts only canonical routing mode names.
func (m *ProviderRoutingMode) UnmarshalText(text []byte) error {
	switch string(text) {
	case ProviderRoutingModeExplicit.String():
		*m = ProviderRoutingModeExplicit
	case ProviderRoutingModeEventType.String():
		*m = ProviderRoutingModeEventType
	default:
		return models.NewGenericValidationError(fmt.Errorf("invalid provider routing mode: %s", text))
	}

	return nil
}

// Validate rejects missing or unknown routing modes.
func (m ProviderRoutingMode) Validate() error {
	switch m {
	case ProviderRoutingModeExplicit, ProviderRoutingModeEventType:
		return nil
	default:
		return models.NewGenericValidationError(fmt.Errorf("invalid provider routing mode: %s", m))
	}
}

// ProviderResendMode determines how ResendEvent targets selected destinations.
// The zero value is invalid so providers must declare their resend support.
type ProviderResendMode int8

const (
	// ProviderResendModeNative reuses the original remote message.
	ProviderResendModeNative ProviderResendMode = iota + 1

	// ProviderResendModeResubmit creates a new remote message for the selected
	// destinations. Keep its identity in delivery-specific provider data so
	// GetEvent can still observe the original message for other destinations.
	ProviderResendModeResubmit

	// ProviderResendModeUnsupported means targeted resend is unavailable.
	ProviderResendModeUnsupported
)

var (
	_ encoding.TextMarshaler   = ProviderResendMode(0)
	_ encoding.TextUnmarshaler = (*ProviderResendMode)(nil)
	_ fmt.Stringer             = ProviderResendMode(0)
	_ models.Validator         = ProviderResendMode(0)
)

// String returns the resend mode name or "unknown" for invalid values.
func (m ProviderResendMode) String() string {
	switch m {
	case ProviderResendModeNative:
		return "native"
	case ProviderResendModeResubmit:
		return "resubmit"
	case ProviderResendModeUnsupported:
		return "unsupported"
	default:
		return "unknown"
	}
}

// MarshalText encodes a valid resend mode using its canonical name.
func (m ProviderResendMode) MarshalText() ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}

	return []byte(m.String()), nil
}

// UnmarshalText accepts only canonical resend mode names.
func (m *ProviderResendMode) UnmarshalText(text []byte) error {
	switch string(text) {
	case ProviderResendModeNative.String():
		*m = ProviderResendModeNative
	case ProviderResendModeResubmit.String():
		*m = ProviderResendModeResubmit
	case ProviderResendModeUnsupported.String():
		*m = ProviderResendModeUnsupported
	default:
		return models.NewGenericValidationError(fmt.Errorf("invalid provider resend mode: %s", text))
	}

	return nil
}

// Validate rejects missing or unknown resend modes.
func (m ProviderResendMode) Validate() error {
	switch m {
	case ProviderResendModeNative, ProviderResendModeResubmit, ProviderResendModeUnsupported:
		return nil
	default:
		return models.NewGenericValidationError(fmt.Errorf("invalid provider resend mode: %s", m))
	}
}

type Namespace struct {
	ID           string
	Name         string
	Metadata     models.Metadata
	ProviderData map[string]string
}

var _ models.Validator = Namespace{}

func (n Namespace) Validate() error {
	var errs []error

	if err := (GetNamespaceInput{ID: n.ID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if strings.TrimSpace(n.Name) == "" {
		errs = append(errs, errors.New("namespace name is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type GetNamespaceInput struct {
	ID string
}

var _ models.Validator = GetNamespaceInput{}

func (i GetNamespaceInput) Validate() error {
	var errs []error

	if strings.TrimSpace(i.ID) == "" {
		errs = append(errs, errors.New("namespace ID is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type CreateNamespaceInput struct {
	Namespace

	// IdempotencyKey identifies the same logical creation across retries.
	// Nil selects the provider default; a supplied key must be nonblank.
	IdempotencyKey *string
}

var _ models.Validator = CreateNamespaceInput{}

func (i CreateNamespaceInput) Validate() error {
	var errs []error

	if err := i.Namespace.Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.IdempotencyKey != nil && strings.TrimSpace(*i.IdempotencyKey) == "" {
		errs = append(errs, errors.New("idempotency key must not be blank when provided"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type UpdateNamespaceInput struct {
	ID   string
	Name *string

	// Metadata replaces the complete map when provided. A pointer to a nil or
	// empty map clears existing metadata; nil preserves it.
	Metadata *models.Metadata

	ProviderData map[string]string
}

var _ models.Validator = UpdateNamespaceInput{}

func (i UpdateNamespaceInput) Validate() error {
	var errs []error

	if err := (GetNamespaceInput{ID: i.ID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.Name != nil && strings.TrimSpace(*i.Name) == "" {
		errs = append(errs, errors.New("invalid namespace name: must not be blank when provided"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type (
	DeleteNamespaceInput = GetNamespaceInput

	GetNamespaceResult    = Namespace
	CreateNamespaceResult = Namespace
	UpdateNamespaceResult = Namespace
)

type ChannelOperationState string

const (
	ChannelOperationStatePending ChannelOperationState = "pending"
	ChannelOperationStateInSync  ChannelOperationState = "in_sync"
)

type CreateChannelInput[C v4.ChannelConfig] struct {
	Namespace string
	ChannelID string
	Name      string
	Config    C

	// Disabled is independent of the Event-type filter.
	Disabled bool

	// EventTypes contains concrete types; Providers do not expand wildcards.
	// Nil or empty means no forwarding. Disabled takes precedence over filtering.
	EventTypes   []v4.EventType
	ProviderData map[string]string

	// IdempotencyKey identifies the same logical creation across retries.
	// Nil selects the provider default; a supplied key must be nonblank.
	IdempotencyKey *string
}

var _ models.Validator = CreateChannelInput[v4.ChannelConfig]{}

func (i CreateChannelInput[C]) Validate() error {
	var errs []error

	if err := (GetChannelInput{Namespace: i.Namespace, ChannelID: i.ChannelID}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if strings.TrimSpace(i.Name) == "" {
		errs = append(errs, errors.New("channel name is required"))
	}

	if err := i.Config.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid channel configuration: %w", err))
	}

	for idx, eventType := range i.EventTypes {
		if err := eventType.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid eventTypes[%d]: %w", idx, err))
		}
	}

	if i.IdempotencyKey != nil && strings.TrimSpace(*i.IdempotencyKey) == "" {
		errs = append(errs, errors.New("idempotency key must not be blank when provided"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type UpdateChannelInput[C v4.ChannelConfig] struct {
	Namespace string
	ChannelID string
	Name      string
	Disabled  bool
	Config    C

	// EventTypes is the complete subscription set. Nil or empty means no forwarding.
	EventTypes   []v4.EventType
	ProviderData map[string]string
}

var _ models.Validator = UpdateChannelInput[v4.WebhookConfig]{}

func (i UpdateChannelInput[C]) Validate() error {
	var errs []error

	identity := GetChannelInput{
		Namespace: i.Namespace,
		ChannelID: i.ChannelID,
	}
	if err := identity.Validate(); err != nil {
		errs = append(errs, err)
	}

	if strings.TrimSpace(i.Name) == "" {
		errs = append(errs, errors.New("channel name is required"))
	}

	if err := i.Config.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid channel configuration: %w", err))
	}

	for idx, eventType := range i.EventTypes {
		if err := eventType.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid eventTypes[%d]: %w", idx, err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type GetChannelInput struct {
	Namespace    string
	ChannelID    string
	ProviderData map[string]string
}

var _ models.Validator = GetChannelInput{}

func (i GetChannelInput) Validate() error {
	var errs []error

	if strings.TrimSpace(i.Namespace) == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if strings.TrimSpace(i.ChannelID) == "" {
		errs = append(errs, errors.New("channel ID is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type DeleteChannelInput = GetChannelInput

// ChannelOperationResult reports convergence.
type ChannelOperationResult struct {
	State             ChannelOperationState
	ProviderData      map[string]string
	NextObservationAt *time.Time
}

type (
	GetChannelResult    = ChannelOperationResult
	CreateChannelResult = ChannelOperationResult
	UpdateChannelResult = ChannelOperationResult
)

type SendEventInput struct {
	Event        Event
	Destinations []EventDestination

	// IdempotencyKey identifies the same logical send across retries, not its external identity.
	// Nil selects the provider default; a supplied key must be nonblank.
	IdempotencyKey *string
}

var _ models.Validator = SendEventInput{}

func (i SendEventInput) Validate() error {
	var errs []error

	destinations := make([]GetEventDestination, 0, len(i.Destinations))

	for _, destination := range i.Destinations {
		destinations = append(destinations, GetEventDestination{
			ChannelID:          destination.ChannelID,
			DispatchGeneration: 1,
		})
	}

	if err := (GetEventInput{Event: i.Event, Destinations: destinations}).Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := i.Event.EventType.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid event type: %w", err))
	}

	if i.Event.CreatedAt.IsZero() {
		errs = append(errs, errors.New("event creation time is required"))
	}

	if !json.Valid(i.Event.Payload) {
		errs = append(errs, errors.New("event payload must be valid JSON"))
	}

	if i.IdempotencyKey != nil && strings.TrimSpace(*i.IdempotencyKey) == "" {
		errs = append(errs, errors.New("idempotency key must not be blank when provided"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// EventDestination identifies a persisted delivery destination. For event_type
// routing, it defines tracking and result cardinality, not explicit targeting.
type EventDestination struct {
	ChannelID           string
	ChannelProviderData map[string]string
}

// SendEventResult must include every requested destination exactly once.
// Destination errors permit partial acceptance; a method-level error means
// Notification must not apply any part of the result.
type SendEventResult struct {
	EventProviderData map[string]string
	Destinations      []SendEventDestinationResult
}

type SendEventDestinationResult struct {
	ChannelID                       string
	Error                           error
	EventDeliveryStatusProviderData map[string]string
	NextObservationAt               *time.Time
}

type GetEventDestination struct {
	ChannelID                       string
	ChannelProviderData             map[string]string
	EventDeliveryStatusProviderData map[string]string
	// DispatchGeneration is 1 for initial dispatch and increments only on an
	// explicit resend, never for automatic retries or Provider attempts.
	DispatchGeneration int
}

type ResendEventInput struct {
	Event        Event
	Destinations []GetEventDestination

	// IdempotencyKey identifies the same logical resend across retries.
	// Nil selects the provider default; a supplied key must be nonblank.
	IdempotencyKey *string
}

var _ models.Validator = ResendEventInput{}

func (i ResendEventInput) Validate() error {
	var errs []error

	if i.IdempotencyKey != nil && strings.TrimSpace(*i.IdempotencyKey) == "" {
		errs = append(errs, errors.New("idempotency key must not be blank when provided"))
	}

	if err := (GetEventInput{Event: i.Event, Destinations: i.Destinations}).Validate(); err != nil {
		errs = append(errs, err)
	}

	for idx, destination := range i.Destinations {
		if destination.DispatchGeneration < 2 {
			errs = append(errs, fmt.Errorf("destinations[%d]: resend dispatch generation must be at least 2", idx))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type ResendEventResult struct {
	EventProviderData map[string]string
	Destinations      []ResendEventDestinationResult
}

type ResendEventDestinationResult = SendEventDestinationResult

type GetEventInput struct {
	Event        Event
	Destinations []GetEventDestination
}

var _ models.Validator = GetEventInput{}

func (i GetEventInput) Validate() error {
	var errs []error

	if strings.TrimSpace(i.Event.Namespace) == "" {
		errs = append(errs, errors.New("event namespace is required"))
	}

	if strings.TrimSpace(i.Event.ID) == "" {
		errs = append(errs, errors.New("event ID is required"))
	}

	if len(i.Destinations) == 0 {
		errs = append(errs, errors.New("at least one destination is required"))
	}

	seen := make(map[string]struct{}, len(i.Destinations))

	for idx, destination := range i.Destinations {
		if strings.TrimSpace(destination.ChannelID) == "" {
			errs = append(errs, fmt.Errorf("destinations[%d]: channel ID is required", idx))
		}

		if _, ok := seen[destination.ChannelID]; ok {
			errs = append(errs, fmt.Errorf("destinations[%d]: duplicate channel ID", idx))
		}

		seen[destination.ChannelID] = struct{}{}

		if destination.DispatchGeneration < 1 || destination.DispatchGeneration > math.MaxInt32 {
			errs = append(errs, fmt.Errorf("destinations[%d]: dispatch generation must be positive and at most 2147483647", idx))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// GetEventResult follows the same destination completeness and partial-error
// contract as SendEventResult. Retrieval does not initiate another send.
type GetEventResult struct {
	EventProviderData map[string]string
	Destinations      []GetEventDestinationResult
}

type GetEventDestinationResult struct {
	ChannelID                       string
	Error                           error
	State                           v4.EventDeliveryStatusState
	EventDeliveryStatusProviderData map[string]string
	Attempts                        []EventDeliveryAttempt
	NextObservationAt               *time.Time
}

// Event is the persisted snapshot with only the selected provider's operational data.
// Providers must not resolve its payload through live domain resources.
type Event struct {
	models.NamespacedID

	EventType    v4.EventType
	CreatedAt    time.Time
	Payload      json.RawMessage
	Annotations  models.Annotations
	RuleSnapshot *v4.RuleSnapshot
	ProviderData map[string]string
}

// EventDeliveryAttempt carries one provider's observation and unprefixed metadata.
type EventDeliveryAttempt struct {
	State        v4.EventDeliveryStatusState
	Timestamp    time.Time
	Response     json.RawMessage
	ProviderData map[string]string
}

var _ models.Validator = EventDeliveryAttempt{}

func (a EventDeliveryAttempt) Validate() error {
	return (&v4.EventDeliveryAttempt{
		State:     a.State,
		Timestamp: a.Timestamp,
		Response:  a.Response,
	}).Validate()
}
