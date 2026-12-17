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
	// GetAccountBookingCoverage counts entries booked on or before each
	// requested time. A count higher than the checkpoint recorded at that
	// time means a later write added an entry to that checkpoint's history.
	GetAccountBookingCoverage(ctx context.Context, input AccountBookingCoverageInput) (AccountBookingCoverage, error)

	// ListFutureBookings returns sources with entries booked strictly after AsOf.
	ListFutureBookings(ctx context.Context, input FutureBookingsInput) (map[ledger.SourceKey]FutureBookings, error)
}

// AccountBookingCoverage counts entries on the selected account and route.
type AccountBookingCoverage struct {
	EffectiveAtAsOf int
	// AllEffective means the ledger confirmed there are no entries after AsOf.
	AllEffective bool
	// EffectiveEarlier[i] counts entries with BookedAt <= Earlier[i].
	EffectiveEarlier []int
}

type AccountBookingCoverageInput struct {
	AccountID models.NamespacedID
	Route     ledger.RouteFilter
	AsOf      time.Time
	Earlier   []time.Time
}

func (i AccountBookingCoverageInput) Validate() error {
	var errs []error
	if err := i.AccountID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("account ID: %w", err))
	}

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
	Next  time.Time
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
