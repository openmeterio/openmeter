package ledger

import (
	"context"
	"errors"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/pkg/models"
)

// JournalReader verifies when a balance projection can reuse earlier ledger reads.
type JournalReader interface {
	// CountAccountEntries includes postings at all booking times, even future ones.
	CountAccountEntries(ctx context.Context, scope AccountEntryScope) (int, error)
	GetAccountBookingCoverage(ctx context.Context, input AccountBookingCoverageInput) (AccountBookingCoverage, error)
	SumAccountMovement(ctx context.Context, input AccountMovementInput) (Balance, error)
	ListSourceBookings(context.Context, SourceBookingsInput) ([]SourceBooking, error)
	GetSourceDrawdowns(context.Context, SourceDrawdownsInput) (map[SourceKey]alpacadecimal.Decimal, error)
}

// SourceKey identifies the posting bucket whose future movements can reserve
// capacity. Entries without a source charge share one bucket per subaccount.
type SourceKey struct {
	SubAccountID   string            `json:"subAccountId"`
	SourceChargeID mo.Option[string] `json:"sourceChargeId"`
}

type SourceBooking struct {
	SourceKey
	Booked alpacadecimal.Decimal `json:"booked"`
	// FutureCount includes postings at all later booking times. Until ExpiresAt,
	// an unchanged count means no append changed this source's future schedule.
	FutureCount int           `json:"futureCount"`
	ExpiresAt   *time.Time    `json:"expiresAt,omitempty"`
	Priority    *int          `json:"priority,omitempty"`
	Filters     CreditFilters `json:"filters"`
}

// After selects only movements booked strictly after a verified opening.
// FutureCount and ExpiresAt always describe the schedule strictly after AsOf.
type SourceBookingsInput struct {
	AccountID models.NamespacedID
	Route     RouteFilter
	AsOf      time.Time
	After     *time.Time
}

func (i SourceBookingsInput) Validate() error {
	var errs []error
	errs = append(errs, i.AccountID.Validate())
	if i.AsOf.IsZero() {
		errs = append(errs, errors.New("booking cutoff is required"))
	}

	if i.After != nil && (i.After.IsZero() || i.After.After(i.AsOf)) {
		errs = append(errs, errors.New("opening must be at or before the booking cutoff"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type SourceDrawdownsInput struct {
	SourceBookingsInput
	Sources []SourceKey
	// Exclusions apply only to future movements. The caller owns the spending policy.
	ExcludeFutureAnnotationFilters map[string]string
}

func (i SourceDrawdownsInput) Validate() error {
	var errs []error
	errs = append(errs, i.SourceBookingsInput.Validate())
	for _, key := range i.Sources {
		if key.SubAccountID == "" {
			errs = append(errs, errors.New("subaccount is required for each source"))
			break
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// AccountBookingCoverage counts effective postings at several boundaries in one
// read. Earlier counts correspond to Earlier in the input.
type AccountBookingCoverage struct {
	EntryCount       int
	EffectiveAtAsOf  int
	EffectiveEarlier []int
	NextBooking      *time.Time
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

// AccountMovementInput selects (After, Through]. A posting exactly at After
// is already included in the opening account balance.
type AccountMovementInput struct {
	AccountID models.NamespacedID
	Route     RouteFilter
	After     time.Time
	Through   time.Time
}

func (i AccountMovementInput) Validate() error {
	var errs []error
	errs = append(errs, i.AccountID.Validate())
	if i.After.IsZero() || i.Through.IsZero() || i.After.After(i.Through) {
		errs = append(errs, errors.New("a valid movement interval is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// AccountEntryScope selects the journals whose postings can affect a projection.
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
