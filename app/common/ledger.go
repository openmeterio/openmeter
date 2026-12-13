package common

import (
	"context"
	"log/slog"

	"github.com/google/wire"
	"go.opentelemetry.io/otel/metric"

	"github.com/openmeterio/openmeter/app/config"
	"github.com/openmeterio/openmeter/openmeter/customer"
	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	ledgeraccount "github.com/openmeterio/openmeter/openmeter/ledger/account"
	accountadapter "github.com/openmeterio/openmeter/openmeter/ledger/account/adapter"
	accountservice "github.com/openmeterio/openmeter/openmeter/ledger/account/service"
	"github.com/openmeterio/openmeter/openmeter/ledger/advance"
	advanceservice "github.com/openmeterio/openmeter/openmeter/ledger/advance/service"
	ledgerbreakage "github.com/openmeterio/openmeter/openmeter/ledger/breakage"
	"github.com/openmeterio/openmeter/openmeter/ledger/fbo"
	historical "github.com/openmeterio/openmeter/openmeter/ledger/historical"
	historicaladapter "github.com/openmeterio/openmeter/openmeter/ledger/historical/adapter"
	ledgernoop "github.com/openmeterio/openmeter/openmeter/ledger/noop"
	"github.com/openmeterio/openmeter/openmeter/ledger/resolvers"
	resolversadapter "github.com/openmeterio/openmeter/openmeter/ledger/resolvers/adapter"
	"github.com/openmeterio/openmeter/openmeter/ledger/routingrules"
	"github.com/openmeterio/openmeter/openmeter/ledger/transactions"
	"github.com/openmeterio/openmeter/openmeter/namespace"
	"github.com/openmeterio/openmeter/pkg/framework/lockr"
)

type ledgerReadWriter interface {
	ledger.Ledger
	ledger.BalanceQuerier
}

type customerLedgerProvisioner interface {
	ledger.AccountResolver
	CreateCustomerAccounts(ctx context.Context, customerID customer.CustomerID) (ledger.CustomerAccounts, error)
}

// LedgerStack is the full provider set for the ledger stack.
// Callers must provide *entdb.Client and *lockr.Locker (e.g. via common.Lockr).
var LedgerStack = wire.NewSet(
	NewLedgerRoutingValidator,
	NewLedgerAccountRepo,
	NewLedgerHistoricalRepo,
	NewLedgerResolversRepo,
	NewLedgerHistoricalLedgerWithSourceEvents,
	NewLedgerAccountService,
	NewLedgerAccountCatalog,
	NewLedgerAccountLocker,
	NewLedgerBalanceQuerier,
	NewLedgerAccountResolver,
	NewLedgerService,
	NewLedgerNamespaceHandler,
	NewLedgerResolversService,
)

func NewLedgerRoutingValidator() ledger.RoutingValidator {
	return routingrules.DefaultValidator
}

func NewLedgerAccountRepo(db *entdb.Client) ledgeraccount.Repo {
	return accountadapter.NewRepo(db)
}

func NewLedgerHistoricalRepo(db *entdb.Client) historical.Repo {
	return historicaladapter.NewRepo(db)
}

func NewLedgerResolversRepo(db *entdb.Client) resolvers.CustomerAccountRepo {
	return resolversadapter.NewRepo(db)
}

func NewLedgerAccountService(
	creditsConfig config.CreditsConfiguration,
	repo ledgeraccount.Repo,
	locker *lockr.Locker,
) ledgeraccount.Service {
	if !creditsConfig.Enabled {
		return ledgernoop.AccountService{}
	}

	return accountservice.New(repo, locker)
}

// NewLedgerHistoricalLedger is retained for callers without service metadata.
// Use NewLedgerHistoricalLedgerWithMetadata to stamp the writer's build.
func NewLedgerHistoricalLedger(
	creditsConfig config.CreditsConfiguration,
	repo historical.Repo,
	accountCatalog ledger.AccountCatalog,
	accountLocker ledger.AccountLocker,
	routingValidator ledger.RoutingValidator,
) ledgerReadWriter {
	return NewLedgerHistoricalLedgerWithMetadata(Metadata{}, creditsConfig, repo, accountCatalog, accountLocker, routingValidator)
}

func NewLedgerHistoricalLedgerWithMetadata(
	metadata Metadata,
	creditsConfig config.CreditsConfiguration,
	repo historical.Repo,
	accountCatalog ledger.AccountCatalog,
	accountLocker ledger.AccountLocker,
	routingValidator ledger.RoutingValidator,
) ledgerReadWriter {
	return NewLedgerHistoricalLedgerWithSourceEvents(metadata, creditsConfig, repo, accountCatalog, accountLocker, routingValidator, RTESourcePublisherWithMetrics{})
}

func NewLedgerHistoricalLedgerWithSourceEvents(
	metadata Metadata,
	creditsConfig config.CreditsConfiguration,
	repo historical.Repo,
	accountCatalog ledger.AccountCatalog,
	accountLocker ledger.AccountLocker,
	routingValidator ledger.RoutingValidator,
	rteSourcePublisherWithMetrics RTESourcePublisherWithMetrics,
) ledgerReadWriter {
	if !creditsConfig.Enabled {
		return ledgernoop.Ledger{}
	}

	var options []historical.Option
	if rteSourcePublisherWithMetrics.EnqueueAfterCommit != nil {
		options = append(options, historical.WithRTESourcePublisher(rteSourcePublisherWithMetrics.EnqueueAfterCommit))
	}

	return historical.NewLedgerWithWriterBuild(repo, accountCatalog, accountLocker, routingValidator, historical.WriterBuild{
		CommitSHA: metadata.Revision,
		Version:   metadata.Version,
	}, options...)
}

func NewLedgerBalanceQuerier(historicalLedger ledgerReadWriter) ledger.BalanceQuerier {
	return historicalLedger
}

func NewLedgerAccountCatalog(accountSvc ledgeraccount.Service) ledger.AccountCatalog {
	return accountSvc
}

func NewLedgerAccountLocker(accountSvc ledgeraccount.Service) ledger.AccountLocker {
	return accountSvc
}

func NewLedgerResolversService(
	creditsConfig config.CreditsConfiguration,
	accountSvc ledgeraccount.Service,
	repo resolvers.CustomerAccountRepo,
	locker *lockr.Locker,
) customerLedgerProvisioner {
	if !creditsConfig.Enabled {
		return ledgernoop.AccountResolver{}
	}

	return resolvers.NewAccountResolver(resolvers.AccountResolverConfig{
		AccountService: accountSvc,
		Repo:           repo,
		Locker:         locker,
	})
}

func NewLedgerAccountResolver(accountResolver customerLedgerProvisioner) ledger.AccountResolver {
	return accountResolver
}

func NewLedgerService(historicalLedger ledgerReadWriter) ledger.Ledger {
	return historicalLedger
}

func NewLedgerNamespaceHandler(accountResolver ledger.AccountResolver) namespace.Handler {
	if _, ok := accountResolver.(ledgernoop.AccountResolver); ok {
		return ledgernoop.NamespaceHandler{}
	}

	return resolvers.NewNamespaceHandler(accountResolver)
}

func NewLedgerFBOService(
	creditsConfig config.CreditsConfiguration,
	logger *slog.Logger,
	meter metric.Meter,
	historicalLedger ledger.Ledger,
	balanceQuerier ledger.BalanceQuerier,
	accountResolver ledger.AccountResolver,
	accountService ledgeraccount.Service,
	breakageService ledgerbreakage.Service,
) (fbo.Service, error) {
	if !creditsConfig.Enabled {
		return nil, nil
	}

	advanceService, err := NewLedgerAdvanceService(logger, historicalLedger, balanceQuerier, accountResolver, accountService, breakageService)
	if err != nil {
		return nil, err
	}

	return fbo.NewService(fbo.Config{
		Logger:        logger,
		Meter:         meter,
		Advance:       advanceService,
		Breakage:      breakageService,
		AccountLocker: accountService,
		Dependencies: transactions.ResolverDependencies{
			AccountService: accountResolver,
			AccountCatalog: accountService,
			BalanceQuerier: balanceQuerier,
		},
	})
}

func NewLedgerAdvanceService(
	logger *slog.Logger,
	ledgerService ledger.Ledger,
	balanceQuerier ledger.BalanceQuerier,
	accountResolver ledger.AccountResolver,
	accountCatalog ledger.AccountCatalog,
	breakageService ledgerbreakage.Service,
) (advance.Service, error) {
	return advanceservice.New(advanceservice.Config{
		Logger:          logger.With("subsystem", "ledger.advance"),
		Ledger:          ledgerService,
		BalanceQuerier:  balanceQuerier,
		AccountResolver: accountResolver,
		AccountCatalog:  accountCatalog,
		Breakage:        breakageService,
	})
}
