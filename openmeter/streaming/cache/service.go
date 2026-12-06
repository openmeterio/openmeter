package cache

import (
	"context"
	"errors"
	"fmt"

	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/pkg/models"
)

type Service interface {
	QueryMeter(context.Context, QueryMeterInput) ([]meter.MeterQueryRow, error)
}

// MeterQuerier queries the source usage data used to build and complete cached totals.
type MeterQuerier interface {
	QueryMeter(context.Context, string, meter.Meter, streaming.QueryParams) ([]meter.MeterQueryRow, error)
}

type CachePolicy string

const (
	DisabledCachePolicy CachePolicy = ""
	// EnabledCachePolicy permits cache reads, creation and refresh. Calculations
	// that save balances require every event with stored_at before the cutoff
	// to be visible when the cached total is calculated.
	EnabledCachePolicy CachePolicy = "enabled"
	// ReadOnlyCachePolicy reuses compatible entries without creating or refreshing them.
	// Missing entries query usage directly. Old entries are reused with queries
	// for late events and events after the cached range.
	ReadOnlyCachePolicy CachePolicy = "read_only"
)

type QueryMeterInput struct {
	Namespace string
	// Identifier supplies Key.Identifier. Use the same identifier for an entitlement
	// across reads; the cache key already includes its subjects and query start.
	Identifier string
	Meter      meter.Meter
	Params     streaming.QueryParams
	Policy     CachePolicy
}

var _ models.Validator = QueryMeterInput{}

func (i QueryMeterInput) Validate() error {
	var errs []error
	if i.Namespace == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if i.Identifier == "" {
		errs = append(errs, errors.New("identifier is required"))
	}

	if i.Policy != DisabledCachePolicy && i.Policy != EnabledCachePolicy && i.Policy != ReadOnlyCachePolicy {
		errs = append(errs, errors.New("invalid cache policy"))
	}

	if err := i.Params.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("query params: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
