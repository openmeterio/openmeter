package common

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/openmeterio/openmeter/app/config"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/tools/migrate"
)

func TestPostgresDriverSpans(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEmpty)
	t.Cleanup(func() { testDB.Close(t) })

	recorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	meterProvider := metricnoop.NewMeterProvider()

	driver, closeDriver, err := NewPostgresDriver(
		t.Context(),
		config.PostgresConfig{URL: testDB.URL},
		meterProvider,
		meterProvider.Meter("test"),
		tracerProvider,
		slog.New(slog.DiscardHandler),
	)
	require.NoError(t, err)
	t.Cleanup(closeDriver)

	db := driver.DB()

	_, err = db.ExecContext(t.Context(), "SELECT 1")
	require.NoError(t, err)
	require.Empty(t, recorder.Ended(), "a statement outside a span must not emit a span")

	ctx, parent := tracerProvider.Tracer("test").Start(t.Context(), "parent")
	_, err = db.ExecContext(ctx, "SELECT 1")
	require.NoError(t, err)
	parent.End()

	execSpans := 0

	for _, span := range recorder.Ended() {
		if span.SpanContext().SpanID() == parent.SpanContext().SpanID() {
			continue
		}

		require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID(), "span %q must be a child of the caller's span", span.Name())

		if span.Name() == "sql.conn.exec" {
			execSpans++
		}
	}

	require.Equal(t, 1, execSpans, "one statement must emit exactly one exec span")
}

// Every OpenMeter binary runs the migrations at startup, so several processes
// start on the same empty database. One of the migrations builds an index with
// CREATE INDEX CONCURRENTLY, which deadlocks with a session that is blocked
// waiting for golang-migrate's advisory lock and leaves the schema dirty.
func TestMigratorConcurrentStart(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEmpty)
	t.Cleanup(func() { testDB.Close(t) })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	const processes = 4

	errs := make([]error, processes)

	var wg sync.WaitGroup
	for i := range processes {
		wg.Go(func() {
			errs[i] = Migrator{
				Config: config.PostgresConfig{
					URL:         testDB.URL,
					AutoMigrate: config.AutoMigrateMigration,
				},
				Logger: slog.New(slog.DiscardHandler),
			}.Migrate(ctx)
		})
	}

	done := make(chan struct{})

	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("migrations did not finish before the deadline")
	}

	for i, err := range errs {
		require.NoError(t, err, "process %d", i)
	}

	var dirty bool
	err := testDB.PGDriver.DB().QueryRowContext(ctx, "SELECT dirty FROM "+migrate.MigrationsTable).Scan(&dirty)
	require.NoError(t, err)
	require.False(t, dirty, "schema must not be left dirty")
}

// A process that only waits can start before the one that migrates. It must
// keep waiting while the version table it created is still empty.
func TestMigratorWaitStartsFirst(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEmpty)
	t.Cleanup(func() { testDB.Close(t) })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	newMigrator := func(mode config.AutoMigrate) Migrator {
		return Migrator{
			Config: config.PostgresConfig{
				URL:         testDB.URL,
				AutoMigrate: mode,
			},
			Logger: slog.New(slog.DiscardHandler),
		}
	}

	waitErr := make(chan error, 1)

	go func() {
		waitErr <- newMigrator(config.AutoMigrateMigrationJob).Migrate(ctx)
	}()

	// The waiting process creates the empty version table before it polls it.
	require.Eventually(t, func() bool {
		var exists bool

		err := testDB.PGDriver.DB().QueryRowContext(ctx, "SELECT to_regclass($1) IS NOT NULL", migrate.MigrationsTable).Scan(&exists)

		return err == nil && exists
	}, time.Minute, 10*time.Millisecond)

	// It keeps waiting while nothing has been migrated yet.
	require.Never(t, func() bool {
		return len(waitErr) > 0
	}, 2*time.Second, 50*time.Millisecond, "the waiting process returned before the migrations ran")

	require.NoError(t, newMigrator(config.AutoMigrateMigration).Migrate(ctx))

	select {
	case err := <-waitErr:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("the waiting process did not finish before the deadline")
	}
}

// Startup can be canceled while a process waits for the migration job.
func TestMigratorWaitStopsOnCancel(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEmpty)
	t.Cleanup(func() { testDB.Close(t) })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	time.AfterFunc(500*time.Millisecond, cancel)

	start := time.Now()

	err := Migrator{
		Config: config.PostgresConfig{
			URL:         testDB.URL,
			AutoMigrate: config.AutoMigrateMigrationJob,
		},
		Logger: slog.New(slog.DiscardHandler),
	}.Migrate(ctx)

	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, time.Since(start), 10*time.Second, "the wait must stop soon after cancellation")
}
