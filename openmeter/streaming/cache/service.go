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

// MeterQuerier is the streaming operation used by meter usage queries.
type MeterQuerier interface {
	QueryMeter(context.Context, string, meter.Meter, streaming.QueryParams) ([]meter.MeterQueryRow, error)
}

type CachePolicy string

const (
	DisabledCachePolicy CachePolicy = ""
	// EnabledCachePolicy must not supply usage contributing to durable credit
	// checkpoints or resets: rebuilding this cache cannot repair those balances.
	EnabledCachePolicy CachePolicy = "enabled"
	// ReadOnlyCachePolicy reuses fresh entries without creating or refreshing them.
	// Missing or expired entries query the source. Like EnabledCachePolicy, its
	// results must not contribute to durable credit checkpoints or resets.
	ReadOnlyCachePolicy CachePolicy = "read_only"
)

type QueryMeterInput struct {
	Namespace string
	// Identifier supplies Key.Identifier. Keep it stable across queries for the
	// same entity and attribution phase so advancing To can reuse cached usage.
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
