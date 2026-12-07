package v4

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openmeterio/openmeter/pkg/models"
)

// namePattern matches <resource>.<operation> or <subsystem>.<resource>.<operation>
// with lowercase snake_case segments. Keep it in sync with the @eventType check
// in api/spec/packages/typespec-notification-events.
var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)

var versionPattern = regexp.MustCompile(`^v[1-9][0-9]*$`)

var _ models.Validator = (*EventType)(nil)

// EventType is a versioned Event type. Its canonical string form,
// v<version>.<name>, crosses API, Kafka, persistence and Provider boundaries.
// Versions have no compatibility guarantee: a changed contract is a new
// version.
type EventType struct {
	Name    string
	Version int
}

// String returns the canonical form, e.g. v1.billing.invoice.created.
func (t EventType) String() string {
	return fmt.Sprintf("v%d.%s", t.Version, t.Name)
}

// Compare orders Event types by numeric version, then name. It matches the
// canonical string order except that v10 follows v2.
func (t EventType) Compare(other EventType) int {
	return cmp.Or(cmp.Compare(t.Version, other.Version), strings.Compare(t.Name, other.Name))
}

// ParseEventType parses the canonical form produced by String.
func ParseEventType(s string) (EventType, error) {
	version, name, err := splitCanonicalEventType(s)
	if err != nil {
		return EventType{}, err
	}

	t := EventType{
		Name:    name,
		Version: version,
	}
	if err := t.Validate(); err != nil {
		return EventType{}, fmt.Errorf("invalid event type %q: %w", s, err)
	}

	return t, nil
}

// splitCanonicalEventType splits v<version>.<rest>. The version must have no
// sign or leading zeros, so that parsing and String round-trip.
func splitCanonicalEventType(s string) (int, string, error) {
	version, rest, ok := strings.Cut(s, ".")
	if !ok || !versionPattern.MatchString(version) {
		return 0, "", models.NewGenericValidationError(fmt.Errorf("invalid event type %q: must have the form v<version>.<name>", s))
	}

	v, err := strconv.Atoi(version[1:])
	if err != nil {
		return 0, "", models.NewGenericValidationError(fmt.Errorf("invalid event type %q: %w", s, err))
	}

	return v, rest, nil
}

func (t EventType) Validate() error {
	var errs []error

	if !namePattern.MatchString(t.Name) {
		errs = append(errs, fmt.Errorf("name %q must have at least two lowercase snake_case segments", t.Name))
	}

	if t.Version < 1 {
		errs = append(errs, fmt.Errorf("version must be positive, got %d", t.Version))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// Event is the persisted snapshot passed unchanged to a Provider. Providers must
// not resolve its payload or type through live domain resources or a local Registry.
type Event struct {
	models.NamespacedID

	EventType    EventType
	CreatedAt    time.Time
	Payload      json.RawMessage
	Annotations  models.Annotations
	RuleSnapshot *RuleSnapshot
	ProviderData map[string]string
}

func (e Event) String() string {
	return fmt.Sprintf("event:%s (id=%s namespace=%s)", e.EventType, e.NamespacedID.ID, e.NamespacedID.Namespace)
}

// RuleSnapshot captures evaluated conditions without referring to a live Rule
// or its Channels. System and test Events omit it.
type RuleSnapshot struct {
	models.NamespacedID

	Name          string
	EventType     EventType
	Revision      int
	Configuration json.RawMessage
}

func (s RuleSnapshot) String() string {
	return fmt.Sprintf("rule_snapshot:%s (event_type=%s id=%s namespace=%s)", s.Name, s.EventType, s.NamespacedID.ID, s.NamespacedID.Namespace)
}

// Validate checks the evaluated snapshot without consulting the current Rule.
func (s RuleSnapshot) Validate() error {
	var errs []error

	if strings.TrimSpace(s.Name) == "" {
		errs = append(errs, errors.New("name is required"))
	}

	if err := s.EventType.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("invalid event type: %w", err))
	}

	if s.Revision < 1 || s.Revision > math.MaxInt32 {
		errs = append(errs, errors.New("revision must be between 1 and 2147483647"))
	}

	if !json.Valid(s.Configuration) {
		errs = append(errs, errors.New("configuration must be valid JSON"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

var _ models.Validator = (*RuleSnapshot)(nil)
