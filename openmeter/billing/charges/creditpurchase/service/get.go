package service

import (
	"context"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/pagination"
)

func (s *service) GetByIDs(ctx context.Context, input creditpurchase.GetByIDsInput) ([]creditpurchase.Charge, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	if len(input.IDs) == 0 {
		return []creditpurchase.Charge{}, nil
	}

	return transaction.Run(ctx, s.adapter, func(ctx context.Context) ([]creditpurchase.Charge, error) {
		return s.adapter.GetByIDs(ctx, input)
	})
}

func (s *service) List(ctx context.Context, input creditpurchase.ListChargesInput) (pagination.Result[creditpurchase.Charge], error) {
	if err := input.Validate(); err != nil {
		return pagination.Result[creditpurchase.Charge]{}, err
	}

	return transaction.Run(ctx, s.adapter, func(ctx context.Context) (pagination.Result[creditpurchase.Charge], error) {
		return s.adapter.ListCharges(ctx, input)
	})
}
