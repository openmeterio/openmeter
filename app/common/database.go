package common

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/XSAM/otelsql"
	"github.com/google/wire"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/openmeterio/openmeter/app/config"
	"github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/pkg/framework/entutils/entdriver"
	"github.com/openmeterio/openmeter/pkg/framework/lockr"
	"github.com/openmeterio/openmeter/pkg/framework/pgdriver"
	"github.com/openmeterio/openmeter/tools/migrate"
)

var Database = wire.NewSet(
	wire.Struct(new(Migrator), "*"),

	NewPostgresDriver,
	NewDB,
	NewEntPostgresDriver,
	NewEntClient,
)

// Migrator executes database migrations.
type Migrator struct {
	Config config.PostgresConfig
	Client *db.Client
	Logger *slog.Logger
}

func (m Migrator) Migrate(ctx context.Context) error {
	if !m.Config.AutoMigrate.Enabled() {
		m.Logger.Debug("auto migration is disabled")

		return nil
	}

	m.Logger.Info("running migrations", slog.String("strategy", string(m.Config.AutoMigrate)))

	unlock, err := m.lockMigrations(ctx)
	if err != nil {
		return fmt.Errorf("failed to acquire migration lock: %w", err)
	}
	defer unlock()

	migrator, err := migrate.New(migrate.MigrateOptions{
		ConnectionString: m.Config.AsURL(),
		Migrations:       migrate.OMMigrationsConfig,
		Logger:           m.Logger,
	})
	if err != nil {
		return fmt.Errorf("failed to create migrator: %w", err)
	}
	defer migrator.CloseOrLogError()

	switch m.Config.AutoMigrate {
	case config.AutoMigrateMigration:
		if err := migrator.Up(); err != nil {
			return fmt.Errorf("failed to migrate db: %w", err)
		}
	case config.AutoMigrateMigrationJob:
		// Reading the version takes no lock, so let a migrating process go first.
		unlock()

		if err := migrator.WaitForMigrationJob(ctx); err != nil {
			return fmt.Errorf("failed to wait for migration job: %w", err)
		}
	}

	m.Logger.Info("database initialized")

	return nil
}

// migrationLockScopes names an advisory lock that is held while a process works
// with golang-migrate. golang-migrate waits for its own lock with a blocking
// pg_advisory_lock, even when it only checks the version table. A session blocked
// there while another process runs a CREATE INDEX CONCURRENTLY migration makes the
// index build deadlock, and the schema is left dirty. Processes poll this lock with
// pg_try_advisory_lock instead, so they never wait inside the database.
var migrationLockScopes = []string{"openmeter", "migrate"}

const migrationLockPollInterval = time.Second

// lockMigrations blocks until this process holds the migration lock. The returned
// function releases it and may be called more than once.
func (m Migrator) lockMigrations(ctx context.Context) (func(), error) {
	driver, err := pgdriver.NewPostgresDriver(ctx, m.Config.AsURL())
	if err != nil {
		return nil, fmt.Errorf("open database for the migration lock: %w", err)
	}

	closeDriver := func() {
		// Driver.Close only closes the pgx pool, so close the database/sql handle too.
		if err := errors.Join(driver.DB().Close(), driver.Close()); err != nil {
			m.Logger.Error("failed to close migration lock driver", "error", err)
		}
	}

	locker, err := lockr.NewSessionLockr(lockr.SessionLockerConfig{
		Logger:         m.Logger,
		PostgresDriver: driver,
	})
	if err != nil {
		closeDriver()

		return nil, err
	}

	var once sync.Once
	unlock := func() {
		once.Do(func() {
			// Close releases every lock held by the session.
			locker.Close()
			closeDriver()
		})
	}

	if err := locker.Start(ctx); err != nil {
		unlock()

		return nil, err
	}

	logged := false

	for {
		_, err := locker.TryLockWithScopes(ctx, migrationLockScopes...)
		if err == nil {
			return unlock, nil
		}

		if !errors.Is(err, lockr.ErrNoLockAcquired) {
			unlock()

			return nil, err
		}

		if !logged {
			m.Logger.Info("waiting for another process to finish database migrations")
			logged = true
		}

		select {
		case <-ctx.Done():
			unlock()

			return nil, ctx.Err()
		case <-time.After(migrationLockPollInterval):
		}
	}
}

// AdoptLegacyEnt is the explicit upgrade-job entrypoint for databases previously managed by Ent.
func (m Migrator) AdoptLegacyEnt(ctx context.Context) error {
	driver, err := pgdriver.NewPostgresDriver(ctx, m.Config.AsURL())
	if err != nil {
		return fmt.Errorf("open database for legacy Ent adoption: %w", err)
	}
	defer driver.Close()

	return migrate.AdoptLegacyEnt(ctx, driver.DB(), m.Config.AsURL(), m.Logger)
}

func NewPostgresDriver(
	ctx context.Context,
	conf config.PostgresConfig,
	meterProvider metric.MeterProvider,
	meter metric.Meter,
	tracerProvider trace.TracerProvider,
	logger *slog.Logger,
) (*pgdriver.Driver, func(), error) {
	driver, err := pgdriver.NewPostgresDriver(
		ctx,
		conf.AsURL(),
		pgdriver.WithMetricMeter(meter),
		pgdriver.WithTracerProvider(tracerProvider),
		pgdriver.WithMeterProvider(meterProvider),
		pgdriver.WithSpanOptions(otelsql.SpanOptions{
			OmitConnPrepare:      true,
			OmitRows:             true,
			OmitConnectorConnect: true,
			SpanFilter:           hasParentSpan,
		}),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize postgres driver: %w", err)
	}

	return driver, func() {
		err := driver.Close()
		if err != nil {
			logger.ErrorContext(ctx, "failed to close postgres driver", "error", err)
		}
	}, nil
}

// Background loops run SQL outside any span. Without a parent, each statement would be exported as a trace of its own.
func hasParentSpan(ctx context.Context, _ otelsql.Method, _ string, _ []sqldriver.NamedValue) bool {
	return trace.SpanContextFromContext(ctx).IsValid()
}

// TODO: add closer function?
func NewDB(driver *pgdriver.Driver) *sql.DB {
	return driver.DB()
}

func NewEntPostgresDriver(db *sql.DB, logger *slog.Logger) (*entdriver.EntPostgresDriver, func()) {
	driver := entdriver.NewEntPostgresDriver(db)

	return driver, func() {
		err := driver.Close()
		if err != nil {
			logger.Error("failed to close ent driver", "error", err)
		}
	}
}

// TODO: add closer function?
func NewEntClient(driver *entdriver.EntPostgresDriver) *db.Client {
	return driver.Client()
}
