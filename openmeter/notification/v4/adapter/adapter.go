package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	entsql "entgo.io/ent/dialect/sql"
	"go.opentelemetry.io/otel/trace"

	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
)

// Config supplies the database and telemetry dependencies for persistence.
type Config struct {
	Client *entdb.Client
	Logger *slog.Logger
	Tracer trace.Tracer
}

// Validate checks that persistence and telemetry dependencies are provided.
func (c Config) Validate() error {
	var errs []error

	if c.Client == nil {
		errs = append(errs, errors.New("postgres client is required"))
	}

	if c.Logger == nil {
		errs = append(errs, errors.New("logger is required"))
	}

	if c.Tracer == nil {
		errs = append(errs, errors.New("tracer is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// New constructs an adapter without opening a transaction.
func New(config Config) (*adapter, error) {
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("invalid adapter configuration: %w", err)
	}

	return &adapter{
		db:     config.Client,
		logger: config.Logger,
		tracer: config.Tracer,
	}, nil
}

var (
	_ v4.Adapter         = (*adapter)(nil)
	_ v4.RuleAdapter     = (*adapter)(nil)
	_ v4.EventAdapter    = (*adapter)(nil)
	_ v4.ChannelAdapter  = (*adapter)(nil)
	_ entutils.TxCreator = (*adapter)(nil)
)

type adapter struct {
	db     *entdb.Client
	logger *slog.Logger
	tracer trace.Tracer
}

// Tx starts a transaction that can be shared with the service layer.
func (a *adapter) Tx(ctx context.Context) (context.Context, transaction.Driver, error) {
	ctx, config, driver, err := a.db.HijackTx(ctx, &sql.TxOptions{ReadOnly: false})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to hijack transaction: %w", err)
	}

	return ctx, entutils.NewTxDriver(driver, config), nil
}

// WithTx binds persistence to the caller's transaction and retains telemetry.
func (a *adapter) WithTx(ctx context.Context, tx *entutils.TxDriver) *adapter {
	client := entdb.NewTxClientFromRawConfig(ctx, *tx.GetConfig())

	return &adapter{
		db:     client.Client(),
		logger: a.logger,
		tracer: a.tracer,
	}
}

// Self supplies the adapter when no transaction is attached to the context.
func (a *adapter) Self() *adapter {
	return a
}

// toLockOptions keeps the default wait behavior free of SQL modifiers.
func toLockOptions(behavior v4.LockBehavior) []entsql.LockOption {
	switch behavior {
	case v4.LockBehaviorNoWait:
		return []entsql.LockOption{entsql.WithLockAction(entsql.NoWait)}
	case v4.LockBehaviorSkipLocked:
		return []entsql.LockOption{entsql.WithLockAction(entsql.SkipLocked)}
	default:
		return nil
	}
}
