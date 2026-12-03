package calculator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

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

type ledgerRead struct {
	input   customerbalance.CalculateBalanceFromLedgerInput
	opening *fboCheckpoint
	use     rte.CheckpointUse
}

func (c *incrementalCalculator) CalculateIncremental(ctx context.Context, input rte.CalculateInput[creditbalance.Key], history []rte.Checkpoint) (rte.IncrementalResult[creditbalance.Balance], error) {
	var result rte.IncrementalResult[creditbalance.Balance]
	if err := input.Validate(); err != nil {
		return result, err
	}

	var journal ledgerRead
	read, err := c.config.Snapshot.ReadSnapshot(ctx, func(ctx context.Context) error {
		var err error
		journal, err = c.readLedger(ctx, input, history)

		return err
	})
	if err != nil {
		return result, fmt.Errorf("read credit ledger snapshot: %w", err)
	}

	if !read {
		result.Value, err = c.Calculate(ctx, input)
		return result, err
	}

	// Charge state and usage follow the same current-read semantics as GetBalance.
	// The booking cutoff belongs only to the ledger reads above.
	balance, err := c.config.Projector.CalculateBalanceFromLedger(ctx, journal.input)
	if err != nil {
		return result, err
	}

	result.Value = mapBalance(balance)
	result.Use = journal.use
	if journal.opening != nil {
		data, err := json.Marshal(journal.opening)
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
	read, err := c.readFBO(ctx, request, scope, input.At, history)
	if err != nil {
		return ledgerRead{}, err
	}

	read.input.Advance, err = c.config.Balances.GetAccountBalance(ctx, accounts.ReceivableAccount, request.AdvanceRoute(), ledger.BalanceQuery{AsOf: &input.At})
	if err != nil {
		return ledgerRead{}, fmt.Errorf("get advance balance: %w", err)
	}

	return read, nil
}

// readFBO checks the saved booked amounts and future draws independently.
// A backdated posting changes the opening balance but can leave future draws intact.
func (c *incrementalCalculator) readFBO(ctx context.Context, request customerbalance.GetBalanceServiceInput, scope checkpointScope, at time.Time, history []rte.Checkpoint) (ledgerRead, error) {
	candidates := decodeCheckpoints(history, scope, at)
	coverageInput := checkpoint.AccountBookingCoverageInput{
		AccountID: scope.Account, Route: request.BookedRoute(), AsOf: at,
	}
	for _, candidate := range candidates {
		coverageInput.Earlier = append(coverageInput.Earlier, candidate.At)
	}

	coverage, err := c.config.Bookings.GetAccountBookingCoverage(ctx, coverageInput)
	if err != nil {
		return ledgerRead{}, fmt.Errorf("get booked entry counts: %w", err)
	}

	future, err := c.config.Bookings.ListFutureBookings(ctx, checkpoint.FutureBookingsInput{
		AccountID: scope.Account, Route: coverageInput.Route, AsOf: at,
	})
	if err != nil {
		return ledgerRead{}, fmt.Errorf("get future bookings: %w", err)
	}

	// An equal count through the original cutoff proves no backdated posting
	// was added to the opening. Candidates arrive newest first.
	var previous *fboCheckpoint
	for i, count := range coverage.EffectiveEarlier {
		if candidates[i].BookedCount == count {
			previous = &candidates[i]
			break
		}
	}

	perSource := ledger.BalanceBucketQuery{
		Namespace: scope.Account.Namespace,
		Filters:   ledger.Filters{AccountID: &scope.Account.ID, Route: coverageInput.Route, AsOf: &at},
		GroupBy:   []string{ledger.BalanceBucketGroupBySourceChargeID},
	}

	var read ledgerRead
	if previous != nil && previous.BookedCount == coverage.EffectiveAtAsOf && previous.sameSchedules(at, future) {
		input, _ := previous.ledgerInputs(request)
		return ledgerRead{input: input, use: rte.CheckpointUseReused}, nil
	}

	next := fboCheckpoint{
		Version: checkpointVersion, Scope: scope, At: at, BookedCount: coverage.EffectiveAtAsOf,
	}
	next.Sources, err = c.readSources(ctx, perSource, previous, candidates, future, coverage.EffectiveAtAsOf)
	if err != nil {
		return ledgerRead{}, err
	}

	read.opening = &next
	var negative bool
	read.input, negative = next.ledgerInputs(request)
	if previous != nil {
		read.use = rte.CheckpointUseAdvanced
	}

	if negative {
		// A rebuilt overdrawn source needs FBO's normal spendability read.
		// It reports the signed minimum before excluding the source.
		buckets, err := c.config.FBO.GetSpendableBalanceBuckets(ctx, fbo.SpendableBalanceBucketQuery{
			Namespace: perSource.Namespace, Filters: perSource.Filters,
		})
		if err != nil {
			return ledgerRead{}, fmt.Errorf("get spendable credit: %w", err)
		}

		read.input.SpendableSources = nil
		for _, bucket := range buckets {
			route := bucket.Address.Route().Route()
			read.input.SpendableSources = append(read.input.SpendableSources, customerbalance.SpendableSource{
				SubAccountID: bucket.Address.SubAccountID(), Amount: bucket.SettledAmount,
				Filters: route.Filters, CreditPriority: route.CreditPriority,
			})
		}
	}

	return read, nil
}
