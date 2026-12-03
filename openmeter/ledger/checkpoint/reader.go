// Package checkpoint exposes booking counts and times from the ledger's append-only history.
package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/pkg/models"
)

// Reader supplies the entry counts a caller can compare with a saved balance.
type Reader interface {
	// CountAccountEntries includes postings at all booking times, even future ones.
	CountAccountEntries(ctx context.Context, scope AccountEntryScope) (int, error)

	// GetAccountBookingCoverage counts entries booked on or before each
	// requested time. A count higher than the checkpoint recorded at that
	// time means a later write added an entry to that checkpoint's history.
	GetAccountBookingCoverage(ctx context.Context, input AccountBookingCoverageInput) (AccountBookingCoverage, error)

	// ListFutureBookings returns sources with entries booked strictly after AsOf.
	ListFutureBookings(ctx context.Context, input FutureBookingsInput) (map[ledger.SourceKey]FutureBookings, error)
}

// AccountEntryScope selects every entry on the accounts behind a saved balance.
type AccountEntryScope struct {
	Namespace  string
	AccountIDs []string
}

func (s AccountEntryScope) Validate() error {
	var errs []error
	if s.Namespace == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if len(s.AccountIDs) == 0 {
		errs = append(errs, errors.New("account IDs are required"))
	}

	for _, id := range s.AccountIDs {
		if id == "" {
			errs = append(errs, errors.New("account ID must not be empty"))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// AccountBookingCoverage describes entries on the selected accounts.
type AccountBookingCoverage struct {
	// EntryCount includes future bookings.
	EntryCount      int
	EffectiveAtAsOf int
	// EffectiveEarlier[i] counts entries with BookedAt <= Earlier[i].
	EffectiveEarlier []int
	// NextBooking is the earliest BookedAt after AsOf, or nil if all entries are effective.
	NextBooking *time.Time
}

type AccountBookingCoverageInput struct {
	AccountEntryScope
	AsOf    time.Time
	Earlier []time.Time
}

func (i AccountBookingCoverageInput) Validate() error {
	var errs []error
	errs = append(errs, i.AccountEntryScope.Validate())
	if i.AsOf.IsZero() {
		errs = append(errs, errors.New("as of is required"))
	}

	for _, at := range i.Earlier {
		if at.IsZero() || at.After(i.AsOf) {
			errs = append(errs, errors.New("earlier boundary must be at or before as of"))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// FutureBookings counts source entries, including entries netting to zero or excluded
// from spending. Before Next, an unchanged count proves no booking joined the schedule.
type FutureBookings struct {
	Count int
	Next  *time.Time
}

type FutureBookingsInput struct {
	AccountID models.NamespacedID
	Route     ledger.RouteFilter
	AsOf      time.Time
}

func (i FutureBookingsInput) Validate() error {
	var errs []error
	if err := i.AccountID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("account ID: %w", err))
	}

	if i.AsOf.IsZero() {
		errs = append(errs, errors.New("booking cutoff is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
