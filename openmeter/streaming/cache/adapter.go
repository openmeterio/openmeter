package cache

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/models"
)

type Adapter interface {
	entutils.TxCreator

	// Get returns nil for a missing or soft-deleted entry.
	Get(context.Context, Key) (*Entry, error)
	// Replace saves the cached total and its bounds together. False means another
	// writer changed the entry; reload it or query usage directly.
	// ExpectedVersion zero creates a row.
	Replace(context.Context, ReplaceInput) (bool, error)
}

type Key struct {
	Namespace string
	// Identifier identifies whose usage is cached, e.g. entitlements/<entitlement-id>.
	// Different entitlements have separate entries even when their queries match.
	// QueryHash changes with the customer's subjects, meter definition or filters;
	// From gives each phase start its own entry.
	Identifier string
	QueryHash  string
	From       time.Time
}

var _ models.Validator = Key{}

func (k Key) Validate() error {
	var errs []error
	if k.Namespace == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if k.Identifier == "" {
		errs = append(errs, errors.New("identifier is required"))
	}

	if hash, err := hex.DecodeString(k.QueryHash); err != nil || len(hash) != 16 {
		errs = append(errs, errors.New("query hash must be a XXH3-128 hex digest"))
	}

	if k.From.IsZero() || !k.From.Equal(k.From.Truncate(time.Second)) {
		errs = append(errs, errors.New("from must be a nonzero second boundary"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type Entry struct {
	Key
	ID string
	// CachedEventTimeTo excludes events at or after this time from the cached total.
	CachedEventTimeTo time.Time
	// StoredAtCutoff excludes events with stored_at at or after this time from
	// the cached total. Its age determines when the entry needs refreshing.
	StoredAtCutoff time.Time
	Value          alpacadecimal.Decimal
	Version        int64
}

type ReplaceInput struct {
	Entry
	ExpectedVersion int64
}

var _ models.Validator = ReplaceInput{}

func (i ReplaceInput) Validate() error {
	var errs []error
	if err := i.Key.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("key: %w", err))
	}

	if !i.CachedEventTimeTo.After(i.From) || !i.CachedEventTimeTo.Equal(i.CachedEventTimeTo.Truncate(time.Second)) {
		errs = append(errs, errors.New("cached event time to must be a second boundary after from"))
	}

	if i.StoredAtCutoff.IsZero() || !i.StoredAtCutoff.Equal(i.StoredAtCutoff.Truncate(time.Second)) || i.CachedEventTimeTo.After(i.StoredAtCutoff) {
		errs = append(errs, errors.New("stored at cutoff must be a second boundary at or after cached event time to"))
	}

	if i.ExpectedVersion < 0 || i.ExpectedVersion == math.MaxInt64 || i.Version != i.ExpectedVersion+1 {
		errs = append(errs, errors.New("version must increment the nonnegative expected version"))
	}

	if i.ExpectedVersion > 0 && i.ID == "" {
		errs = append(errs, errors.New("entry id is required when replacing an existing prefix"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
