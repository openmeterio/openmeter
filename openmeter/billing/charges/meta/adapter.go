package meta

import (
	"context"
	"errors"
	"fmt"

	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/models"
)

type Adapter interface {
	RegisterCharges(ctx context.Context, in RegisterChargesInput) error
	DeleteRegisteredCharge(ctx context.Context, in DeleteRegisteredChargeInput) error

	entutils.TxCreator
}

type RegisterChargesInput struct {
	Namespace string
	Type      ChargeType

	Charges []RegisteredCharge
}

func (i RegisterChargesInput) Validate() error {
	var errs []error
	if i.Namespace == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if err := i.Type.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("type: %w", err))
	}

	for idx, charge := range i.Charges {
		if charge.ID == "" {
			errs = append(errs, fmt.Errorf("charge [%d]: ID is required", idx))
		}

		if charge.CustomerID == "" {
			errs = append(errs, fmt.Errorf("charge [%d]: customer ID is required", idx))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// RegisteredCharge is the charges table row of a charge stored in its per-type table.
type RegisteredCharge struct {
	ID         string
	CustomerID string
	// UniqueReferenceID is unique per customer across all charge types.
	UniqueReferenceID *string
}

type DeleteRegisteredChargeInput = ChargeID
