package rte

import (
	"errors"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/pkg/models"
)

// ShadowSamplePercentOverrides selects a percentage of keys for each balance kind.
// An omitted override inherits the producer default. Zero skips every key of that kind.
type ShadowSamplePercentOverrides struct {
	CreditBalance      *int
	MeteredEntitlement *int
}

func (o ShadowSamplePercentOverrides) Validate() error {
	var errs []error

	if p := o.CreditBalance; p != nil && (*p < 0 || *p > 100) {
		errs = append(errs, errors.New("credit balance shadow sample percent must be between 0 and 100"))
	}

	if p := o.MeteredEntitlement; p != nil && (*p < 0 || *p > 100) {
		errs = append(errs, errors.New("metered entitlement shadow sample percent must be between 0 and 100"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (o ShadowSamplePercentOverrides) PercentFor(kind CalculationKind, fallback int) int {
	switch kind {
	case CalculationKindCreditBalance:
		return lo.FromPtrOr(o.CreditBalance, fallback)
	case CalculationKindMeteredEntitlement:
		return lo.FromPtrOr(o.MeteredEntitlement, fallback)
	default:
		return fallback
	}
}
