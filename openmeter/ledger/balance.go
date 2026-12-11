package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/pkg/models"
)

const (
	BalanceBucketGroupByCollectionOriginID = "collection_origin_id"
	BalanceBucketGroupBySourceChargeID     = "source_charge_id"
	BalanceBucketGroupBySpendChargeID      = "spend_charge_id"
)

type BalanceQuery struct {
	After *TransactionCursor
	AsOf  *time.Time
}

type BalanceBucketQuery struct {
	Namespace string
	Filters   Filters
	GroupBy   []string

	// BookedAfter selects movements since an opening balance. Postings at the
	// opening are already counted; postings exactly at Filters.AsOf are included.
	BookedAfter *time.Time

	// ExcludeAnnotationFilters excludes entries whose transaction annotations
	// contain any given key-value pair.
	ExcludeAnnotationFilters map[string]string
}

func (q BalanceBucketQuery) Validate() error {
	if err := (Query{
		Namespace: q.Namespace,
		Filters:   q.Filters,
	}).Validate(); err != nil {
		return err
	}

	if q.BookedAfter != nil && (q.BookedAfter.IsZero() || q.Filters.AsOf == nil || q.BookedAfter.After(*q.Filters.AsOf)) {
		return ErrLedgerQueryInvalid.WithAttrs(models.Attributes{
			"reason": "booked_after_invalid",
			"error":  errors.New("booked after requires a nonzero opening at or before as of"),
		})
	}

	for _, groupBy := range q.GroupBy {
		switch groupBy {
		case BalanceBucketGroupBySourceChargeID, BalanceBucketGroupBySpendChargeID, BalanceBucketGroupByCollectionOriginID:
		default:
			return ErrLedgerQueryInvalid.WithAttrs(models.Attributes{
				"reason":   "group_by_invalid",
				"group_by": groupBy,
				"error":    errors.New("unsupported balance bucket group by dimension"),
			})
		}
	}

	if len(lo.Uniq(q.GroupBy)) != len(q.GroupBy) {
		return ErrLedgerQueryInvalid.WithAttrs(models.Attributes{
			"reason": "group_by_duplicate",
			"error":  errors.New("duplicate balance bucket group by dimension"),
		})
	}

	return nil
}

type BalanceBucket struct {
	OldestMatchingEntryCreatedAt time.Time
	Address                      PostingAddress
	GroupByValues                map[string]*string
	SettledAmount                alpacadecimal.Decimal
	PendingAmount                alpacadecimal.Decimal
}

// SourceKey identifies a funding source within a subaccount. Entries without
// a source charge belong to the same source on that subaccount.
type SourceKey struct {
	SubAccountID   string            `json:"subAccountId"`
	SourceChargeID mo.Option[string] `json:"sourceChargeId"`
}

// SourceKey identifies the source of a bucket grouped by source_charge_id.
func (b BalanceBucket) SourceKey() SourceKey {
	return SourceKey{
		SubAccountID:   b.Address.SubAccountID(),
		SourceChargeID: mo.PointerToOption(b.GroupByValues[BalanceBucketGroupBySourceChargeID]),
	}
}

// MinimumBalanceBucketQuery returns each bucket's lowest balance from AsOf
// through all recorded future postings. AsOf is inclusive; simultaneous postings
// are netted before comparing balances. A future-only bucket starts at zero.
type MinimumBalanceBucketQuery struct {
	BalanceBucketQuery

	// Sources restricts the complete posting histories used in the minimum.
	// A nil slice includes all sources. An empty slice selects none.
	Sources []SourceKey

	// ExcludeFutureAnnotationFilters omits matching movements strictly after
	// AsOf. The opening balance still includes them.
	ExcludeFutureAnnotationFilters map[string]string
}

var _ models.Validator = MinimumBalanceBucketQuery{}

func (q MinimumBalanceBucketQuery) Validate() error {
	var errs []error
	if err := q.BalanceBucketQuery.Validate(); err != nil {
		errs = append(errs, err)
	}

	if q.Filters.AsOf == nil {
		errs = append(errs, errors.New("as of is required"))
	}

	if q.Filters.After != nil || q.Filters.BookedAtPeriod != nil || q.BookedAfter != nil {
		errs = append(errs, errors.New("minimum balance cannot truncate the posting history"))
	}

	for _, key := range q.Sources {
		if key.SubAccountID == "" {
			errs = append(errs, errors.New("source subaccount ID is required"))
		}

		if id, ok := key.SourceChargeID.Get(); ok && id == "" {
			errs = append(errs, errors.New("source charge ID must not be empty"))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// GetBalancesAtBoundariesInput describes independent persisted balance boundaries.
// Results follow Queries order, including zero balances for empty scopes.
type GetBalancesAtBoundariesInput struct {
	Queries []Query
}

func (i GetBalancesAtBoundariesInput) Validate() error {
	var errs []error
	if len(i.Queries) == 0 {
		errs = append(errs, errors.New("at least one balance boundary is required"))
	}

	for idx, query := range i.Queries {
		if err := query.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("boundary %d: %w", idx, err))
		}

		if query.Filters.After == nil && query.Filters.AsOf == nil {
			errs = append(errs, fmt.Errorf("boundary %d: cursor or asOf is required", idx))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type BalanceQuerier interface {
	GetBalancesAtBoundaries(ctx context.Context, input GetBalancesAtBoundariesInput) ([]Balance, error)
	GetAccountBalance(ctx context.Context, account Account, route RouteFilter, query BalanceQuery) (Balance, error)
	GetSubAccountBalance(ctx context.Context, subAccount SubAccount, query BalanceQuery) (Balance, error)
	GetBalanceBuckets(ctx context.Context, query BalanceBucketQuery) ([]BalanceBucket, error)
	GetMinimumBalanceBuckets(ctx context.Context, query MinimumBalanceBucketQuery) ([]BalanceBucket, error)
}
