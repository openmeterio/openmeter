package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	entsql "entgo.io/ent/dialect/sql"

	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/openmeter/ent/db/predicate"
	cachedb "github.com/openmeterio/openmeter/openmeter/ent/db/streamingcache"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
)

type Config struct {
	Client *entdb.Client
	Logger *slog.Logger
}

func (c Config) Validate() error {
	var errs []error
	if c.Client == nil {
		errs = append(errs, errors.New("ent client is required"))
	}

	if c.Logger == nil {
		errs = append(errs, errors.New("logger is required"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func New(config Config) (cache.Adapter, error) {
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("usage cache adapter config: %w", err)
	}

	return &adapter{
		db:     config.Client,
		logger: config.Logger,
	}, nil
}

type adapter struct {
	db     *entdb.Client
	logger *slog.Logger
}

var _ cache.Adapter = (*adapter)(nil)

func (a *adapter) Tx(ctx context.Context) (context.Context, transaction.Driver, error) {
	txCtx, rawConfig, driver, err := a.db.HijackTx(ctx, &sql.TxOptions{
		ReadOnly: false,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to hijack transaction: %w", err)
	}

	return txCtx, entutils.NewTxDriver(driver, rawConfig), nil
}

func (a *adapter) WithTx(ctx context.Context, tx *entutils.TxDriver) *adapter {
	txDB := entdb.NewTxClientFromRawConfig(ctx, *tx.GetConfig())

	return &adapter{
		db:     txDB.Client(),
		logger: a.logger,
	}
}

func (a *adapter) Self() *adapter {
	return a
}

func (a *adapter) Get(ctx context.Context, key cache.Key) (*cache.Entry, error) {
	if err := key.Validate(); err != nil {
		return nil, fmt.Errorf("get usage cache entry: %w", err)
	}

	return entutils.TransactingRepo(ctx, a, func(ctx context.Context, repo *adapter) (*cache.Entry, error) {
		row, err := repo.db.StreamingCache.Query().Where(keyPredicates(key)...).Only(ctx)
		if entdb.IsNotFound(err) {
			return nil, nil
		}

		if err != nil {
			return nil, fmt.Errorf("get usage cache entry: %w", err)
		}

		return &cache.Entry{
			Key:               key,
			ID:                row.ID,
			CachedEventTimeTo: row.CachedEventTimeTo.UTC(),
			StoredAtCutoff:    row.StoredAtCutoff.UTC(),
			Value:             row.Value,
			Version:           row.Version,
		}, nil
	})
}

func (a *adapter) Replace(ctx context.Context, input cache.ReplaceInput) (bool, error) {
	if err := input.Validate(); err != nil {
		return false, fmt.Errorf("replace usage cache entry: %w", err)
	}

	return entutils.TransactingRepo(ctx, a, func(ctx context.Context, repo *adapter) (bool, error) {
		if input.ExpectedVersion == 0 {
			// A competing insert must leave the caller's transaction usable.
			err := repo.db.StreamingCache.Create().
				SetNamespace(input.Namespace).
				SetIdentifier(input.Identifier).
				SetQueryHash(input.QueryHash).
				SetFrom(input.From).
				SetCachedEventTimeTo(input.CachedEventTimeTo).
				SetStoredAtCutoff(input.StoredAtCutoff).
				SetValue(input.Value).
				SetVersion(input.Version).
				OnConflict(
					entsql.ConflictColumns(cachedb.FieldNamespace, cachedb.FieldIdentifier, cachedb.FieldQueryHash, cachedb.FieldFrom),
					entsql.ConflictWhere(entsql.IsNull(cachedb.FieldDeletedAt)),
					entsql.DoNothing(),
				).
				Exec(ctx)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}

			if err != nil {
				return false, fmt.Errorf("create usage cache entry: %w", err)
			}

			return true, nil
		}

		// Row identity also guards against a deleted entry being recreated with
		// version one while an earlier refresh is still querying ClickHouse.
		updated, err := repo.db.StreamingCache.Update().
			Where(keyPredicates(input.Key)...).
			Where(cachedb.IDEQ(input.ID), cachedb.VersionEQ(input.ExpectedVersion)).
			SetCachedEventTimeTo(input.CachedEventTimeTo).
			SetStoredAtCutoff(input.StoredAtCutoff).
			SetValue(input.Value).
			SetVersion(input.Version).
			Save(ctx)
		if err != nil {
			return false, fmt.Errorf("replace usage cache entry: %w", err)
		}

		return updated == 1, nil
	})
}

func keyPredicates(key cache.Key) []predicate.StreamingCache {
	return []predicate.StreamingCache{
		cachedb.NamespaceEQ(key.Namespace),
		cachedb.IdentifierEQ(key.Identifier),
		cachedb.QueryHashEQ(key.QueryHash),
		cachedb.FromEQ(key.From),
		cachedb.DeletedAtIsNil(),
	}
}
