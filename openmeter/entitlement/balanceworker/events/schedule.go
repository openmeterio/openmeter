package events

import (
	"errors"
	"fmt"
	"hash/crc32"
	"time"

	"github.com/openmeterio/openmeter/openmeter/event/metadata"
	"github.com/openmeterio/openmeter/openmeter/watermill/marshaler"
	"github.com/openmeterio/openmeter/pkg/models"
)

const ScheduleRecalculationEventName metadata.EventName = "scheduleEntitlementRecalculation"

const secondsPerDay = 24 * 60 * 60

var (
	_ marshaler.Event  = ScheduleRecalculationEvent{}
	_ models.Validator = ScheduleRecalculationInput{}

	scheduleRecalculationEventName = metadata.GetEventName(metadata.EventType{
		Subsystem: EventSubsystem,
		Name:      ScheduleRecalculationEventName,
		// Keep the balance-worker version/subsystem prefix used by event-bus routing.
		Version: "v2",
	})
)

// ScheduleRecalculationEvent seeds one execution, not a recurring schedule.
// RecalculateAt is the due time; delayed delivery must not move it to tomorrow.
type ScheduleRecalculationEvent struct {
	Entitlement   models.NamespacedID `json:"entitlement"`
	RecalculateAt time.Time           `json:"recalculateAt"`
}

type ScheduleRecalculationInput struct {
	Entitlement models.NamespacedID
	Now         time.Time
}

func (i ScheduleRecalculationInput) Validate() error {
	var errs []error
	if err := i.Entitlement.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("entitlement: %w", err))
	}

	if i.Now.IsZero() {
		errs = append(errs, errors.New("now is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// NewScheduleRecalculationEvent spreads periodic recalculations across UTC days.
// An entitlement keeps the same second each day, independent of the seed run time.
func NewScheduleRecalculationEvent(input ScheduleRecalculationInput) (ScheduleRecalculationEvent, error) {
	if err := input.Validate(); err != nil {
		return ScheduleRecalculationEvent{}, fmt.Errorf("schedule recalculation: %w", err)
	}

	now := input.Now.UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	offset := time.Duration(crc32.ChecksumIEEE([]byte(input.Entitlement.ID))%secondsPerDay) * time.Second
	recalculateAt := day.Add(offset)
	if recalculateAt.Before(now) {
		recalculateAt = recalculateAt.AddDate(0, 0, 1)
	}

	return ScheduleRecalculationEvent{
		Entitlement:   input.Entitlement,
		RecalculateAt: recalculateAt,
	}, nil
}

func (e ScheduleRecalculationEvent) EventName() string {
	return scheduleRecalculationEventName
}

func (e ScheduleRecalculationEvent) EventMetadata() metadata.EventMetadata {
	return metadata.EventMetadata{
		Source: metadata.ComposeResourcePath(e.Entitlement.Namespace, "recalculation-job"),
		// The subject is also the Kafka key for ordinary entitlement recalculations.
		Subject: metadata.ComposeResourcePath(e.Entitlement.Namespace, metadata.EntityEntitlement, e.Entitlement.ID),
	}
}

func (e ScheduleRecalculationEvent) Validate() error {
	var errs []error
	if err := e.Entitlement.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("entitlement: %w", err))
	}

	if e.RecalculateAt.IsZero() {
		errs = append(errs, errors.New("recalculateAt is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
