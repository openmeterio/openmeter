package calculator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/checkpoint"
	"github.com/openmeterio/openmeter/openmeter/ledger/customerbalance"
	"github.com/openmeterio/openmeter/openmeter/ledger/fbo"
	"github.com/openmeterio/openmeter/openmeter/rte"
	"github.com/openmeterio/openmeter/openmeter/rte/creditbalance"
	"github.com/openmeterio/openmeter/pkg/models"
)

type SnapshotReader interface {
	// ReadSnapshot calls read with a consistent view of the committed ledger.
	// It returns false when the caller should use the ordinary calculation.
	ReadSnapshot(ctx context.Context, read func(context.Context) error) (bool, error)
}

type BalanceProjector interface {
	CalculateBalanceFromLedger(context.Context, customerbalance.CalculateBalanceFromLedgerInput) (customerbalance.Balance, error)
}

type IncrementalConfig struct {
	Accounts  ledger.AccountResolver
	Balances  ledger.BalanceQuerier
	Bookings  checkpoint.Reader
	FBO       fbo.Service
	Snapshot  SnapshotReader
	Projector BalanceProjector
}

func (c IncrementalConfig) Validate() error {
	var errs []error
	if c.Accounts == nil {
		errs = append(errs, errors.New("account resolver is required"))
	}

	if c.Balances == nil {
		errs = append(errs, errors.New("balance querier is required"))
	}

	if c.Bookings == nil {
		errs = append(errs, errors.New("booking reader is required"))
	}

	if c.FBO == nil {
		errs = append(errs, errors.New("FBO service is required"))
	}

	if c.Snapshot == nil {
		errs = append(errs, errors.New("ledger snapshot reader is required"))
	}

	if c.Projector == nil {
		errs = append(errs, errors.New("customer balance projector is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type incrementalCalculator struct {
	*calculator
	config IncrementalConfig
}

// ledgerRead is what one pass over the ledger produced.
type ledgerRead struct {
	input customerbalance.CalculateBalanceFromLedgerInput

	// checkpoint is set when the read produced amounts worth saving.
	checkpoint *fboCheckpoint
	use        rte.CheckpointUse
}

func (c *incrementalCalculator) CalculateIncremental(ctx context.Context, input rte.CalculateInput[creditbalance.Key], history []rte.Checkpoint) (rte.IncrementalResult[creditbalance.Balance], error) {
	var result rte.IncrementalResult[creditbalance.Balance]
	if err := input.Validate(); err != nil {
		return result, err
	}

	var read ledgerRead
	usedSnapshot, err := c.config.Snapshot.ReadSnapshot(ctx, func(ctx context.Context) error {
		var err error
		read, err = c.readLedger(ctx, input, history)

		return err
	})
	if err != nil {
		return result, fmt.Errorf("read credit ledger snapshot: %w", err)
	}

	if !usedSnapshot {
		result.Value, err = c.Calculate(ctx, input)
		return result, err
	}

	// Charge state and usage follow the same current-read semantics as GetBalance.
	// The booking cutoff belongs only to the ledger reads above.
	balance, err := c.config.Projector.CalculateBalanceFromLedger(ctx, read.input)
	if err != nil {
		return result, err
	}

	result.Value = mapBalance(balance)
	result.Use = read.use
	if read.checkpoint != nil {
		data, err := json.Marshal(read.checkpoint)
		if err != nil {
			return result, fmt.Errorf("encode credit ledger checkpoint: %w", err)
		}

		result.Checkpoint = &rte.Checkpoint{At: input.At, Data: data}
	}

	return result, nil
}

func (c *incrementalCalculator) readLedger(ctx context.Context, input rte.CalculateInput[creditbalance.Key], history []rte.Checkpoint) (ledgerRead, error) {
	accounts, err := c.config.Accounts.GetCustomerAccounts(ctx, input.Key.CustomerID)
	if err != nil {
		return ledgerRead{}, fmt.Errorf("get customer accounts: %w", err)
	}

	scope, err := newCheckpointScope(input.Key, accounts.FBOAccount.ID())
	if err != nil {
		return ledgerRead{}, fmt.Errorf("get checkpoint scope: %w", err)
	}

	request := customerbalance.GetBalanceServiceInput{
		CustomerID:    input.Key.CustomerID,
		Currency:      input.Key.Currency,
		FeatureFilter: input.Key.FeatureFilter,
	}
	read, err := c.readFBO(ctx, request, scope, input.At, decodeCheckpoints(history, scope, input.At))
	if err != nil {
		return ledgerRead{}, err
	}

	// Advance debt isn't part of the checkpoint. Read it every time.
	read.input.Advance, err = c.config.Balances.GetAccountBalance(ctx, accounts.ReceivableAccount, request.AdvanceRoute(), ledger.BalanceQuery{AsOf: &input.At})
	if err != nil {
		return ledgerRead{}, fmt.Errorf("get advance balance: %w", err)
	}

	return read, nil
}

// readFBO returns the FBO amounts at the cutoff, reusing as much of the saved
// checkpoints as the ledger still agrees with. Candidates arrive newest first.
//
// Booked amounts and future drawdowns are checked separately: a backdated
// posting changes what was booked but can leave the future bookings as they were.
func (c *incrementalCalculator) readFBO(ctx context.Context, request customerbalance.GetBalanceServiceInput, scope checkpointScope, at time.Time, candidates []fboCheckpoint) (ledgerRead, error) {
	route := request.BookedRoute()

	coverage, err := c.config.Bookings.GetAccountBookingCoverage(ctx, checkpoint.AccountBookingCoverageInput{
		AccountID: scope.Account,
		Route:     route,
		AsOf:      at,
		Earlier:   lo.Map(candidates, func(cp fboCheckpoint, _ int) time.Time { return cp.At }),
	})
	if err != nil {
		return ledgerRead{}, fmt.Errorf("get booked entry counts: %w", err)
	}

	var future map[ledger.SourceKey]checkpoint.FutureBookings
	if !coverage.AllEffective {
		future, err = c.config.Bookings.ListFutureBookings(ctx, checkpoint.FutureBookingsInput{
			AccountID: scope.Account,
			Route:     route,
			AsOf:      at,
		})
		if err != nil {
			return ledgerRead{}, fmt.Errorf("get future bookings: %w", err)
		}
	}

	// The opening is the newest checkpoint whose booked amounts still hold. If
	// the ledger counts the same entries through its cutoff as it saved, nothing
	// was backdated into it.
	var opening *fboCheckpoint
	for i, count := range coverage.EffectiveEarlier {
		if candidates[i].BookedCount == count {
			opening = &candidates[i]
			break
		}
	}

	// Nothing was booked since the opening and no future booking changed, so
	// every saved amount is still correct.
	if opening != nil && opening.BookedCount == coverage.EffectiveAtAsOf && opening.sameSchedules(at, future) {
		return ledgerRead{input: opening.ledgerInput(request), use: rte.CheckpointUseReused}, nil
	}

	perSource := ledger.BalanceBucketQuery{
		Namespace: scope.Account.Namespace,
		Filters:   ledger.Filters{AccountID: &scope.Account.ID, Route: route, AsOf: &at},
		GroupBy:   []string{ledger.BalanceBucketGroupBySourceChargeID},
	}
	newest, _ := lo.First(candidates)
	sources, err := c.readSources(ctx, readSourcesInput{
		Query:       perSource,
		Opening:     opening,
		Newest:      newest,
		BookedCount: coverage.EffectiveAtAsOf,
		Future:      future,
	})
	if err != nil {
		return ledgerRead{}, err
	}

	next := fboCheckpoint{
		Version:     checkpointVersion,
		Scope:       scope,
		At:          at,
		BookedCount: coverage.EffectiveAtAsOf,
		Sources:     sources,
	}
	read := ledgerRead{input: next.ledgerInput(request), checkpoint: &next}
	if opening != nil {
		read.use = rte.CheckpointUseAdvanced
	}

	if next.hasOverdrawnSource() {
		// FBO's own read logs and counts an overdrawn source before leaving it
		// out. Use it here so a rebuilt overdraft is reported the usual way.
		read.input.SpendableSources, err = c.readSpendableSources(ctx, perSource)
		if err != nil {
			return ledgerRead{}, err
		}
	}

	return read, nil
}

func (c *incrementalCalculator) readSpendableSources(ctx context.Context, query ledger.BalanceBucketQuery) ([]customerbalance.SpendableSource, error) {
	buckets, err := c.config.FBO.GetSpendableBalanceBuckets(ctx, fbo.SpendableBalanceBucketQuery{
		Namespace: query.Namespace,
		Filters:   query.Filters,
	})
	if err != nil {
		return nil, fmt.Errorf("get spendable credit: %w", err)
	}

	var sources []customerbalance.SpendableSource
	for _, bucket := range buckets {
		route := bucket.Address.Route().Route()
		sources = append(sources, customerbalance.SpendableSource{
			SubAccountID:   bucket.Address.SubAccountID(),
			Filters:        route.Filters,
			CreditPriority: route.CreditPriority,
			Amount:         bucket.SettledAmount,
		})
	}

	return sources, nil
}
