package calculator

import (
	"context"
	"errors"
	"log/slog"

	"github.com/openmeterio/openmeter/openmeter/ledger/customerbalance"
	"github.com/openmeterio/openmeter/openmeter/rte"
	"github.com/openmeterio/openmeter/openmeter/rte/creditbalance"
	"github.com/openmeterio/openmeter/pkg/models"
)

type Source interface {
	GetBalance(context.Context, customerbalance.GetBalanceServiceInput) (customerbalance.Balance, error)
}

type Config struct {
	Source      Source
	Logger      *slog.Logger
	Incremental *IncrementalConfig
}

func (c Config) Validate() error {
	var errs []error

	if c.Source == nil {
		errs = append(errs, errors.New("source is required"))
	}

	if c.Logger == nil {
		errs = append(errs, errors.New("logger is required"))
	}

	if c.Incremental != nil {
		errs = append(errs, c.Incremental.Validate())
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func New(config Config) (rte.Calculator[creditbalance.Key, creditbalance.Balance], error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}

	full := &calculator{source: config.Source}
	if config.Incremental == nil {
		return full, nil
	}

	return &incrementalCalculator{calculator: full, config: *config.Incremental}, nil
}

type calculator struct {
	source Source
}

func (c *calculator) Calculate(ctx context.Context, input rte.CalculateInput[creditbalance.Key]) (creditbalance.Balance, error) {
	if err := input.Validate(); err != nil {
		return creditbalance.Balance{}, err
	}

	// Leave AsOf unset: historical queries intentionally omit live usage.
	balance, err := c.source.GetBalance(ctx, customerbalance.GetBalanceServiceInput{
		CustomerID:    input.Key.CustomerID,
		Currency:      input.Key.Currency,
		FeatureFilter: input.Key.FeatureFilter,
	})
	if err != nil {
		return creditbalance.Balance{}, err
	}

	return mapBalance(balance), nil
}

func mapBalance(balance customerbalance.Balance) creditbalance.Balance {
	return creditbalance.Balance{
		Booked:    balance.Booked(),
		Spendable: balance.Spendable(),
		Live:      balance.Live(),
		Pending:   balance.Pending(),
	}
}
