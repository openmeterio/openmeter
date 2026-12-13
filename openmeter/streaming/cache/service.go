package cache

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/samber/lo"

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
	CachePolicyDisabled CachePolicy = ""
	// CachePolicyEnabled permits cache reads, creation and refresh. Calculations
	// that save balances require every event with stored_at before the cutoff
	// to be visible when the cached total is calculated.
	CachePolicyEnabled CachePolicy = "enabled"
	// CachePolicyReadOnly reuses compatible entries without creating or refreshing them.
	// Missing entries query usage directly. Old entries are reused with queries
	// for late events and events after the cached range.
	CachePolicyReadOnly CachePolicy = "read_only"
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

// Clone copies query parameters and meter query fields and snapshots customer
// attribution, keeping the cache key, live queries and queued refreshes consistent.
// Meter resource metadata is not used by queries and remains shared.
func (input QueryMeterInput) Clone() QueryMeterInput {
	input.Params = input.Params.Clone()
	input.Meter.GroupBy = maps.Clone(input.Meter.GroupBy)
	if input.Meter.EventFrom != nil {
		input.Meter.EventFrom = lo.ToPtr(*input.Meter.EventFrom)
	}

	if input.Meter.ValueProperty != nil {
		input.Meter.ValueProperty = lo.ToPtr(*input.Meter.ValueProperty)
	}

	if input.Params.FilterCustomer != nil {
		input.Params.FilterCustomer = lo.Map(input.Params.FilterCustomer, func(customer streaming.Customer, _ int) streaming.Customer {
			return queryCustomer(customer.GetUsageAttribution().Clone())
		})
	}

	return input
}

// queryCustomer adapts cloned attribution to the existing streaming query interface.
type queryCustomer streaming.CustomerUsageAttribution

func (c queryCustomer) GetUsageAttribution() streaming.CustomerUsageAttribution {
	return streaming.CustomerUsageAttribution(c)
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

	if i.Policy != CachePolicyDisabled && i.Policy != CachePolicyEnabled && i.Policy != CachePolicyReadOnly {
		errs = append(errs, errors.New("invalid cache policy"))
	}

	if err := i.Params.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("query params: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
