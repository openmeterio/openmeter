package migrate_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/tools/migrate"
)

func TestWaitForMigrationJobCanceled(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEmpty)
	t.Cleanup(func() { testDB.Close(t) })

	migrator, err := migrate.New(migrate.MigrateOptions{
		ConnectionString: testDB.URL,
		Migrations:       migrate.OMMigrationsConfig,
		Logger:           testutils.NewLogger(t),
	})
	require.NoError(t, err)

	defer migrator.CloseOrLogError()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Nothing migrates this database, so only cancellation or the timeout ends the wait.
	time.AfterFunc(500*time.Millisecond, cancel)

	start := time.Now()

	err = migrator.WaitForMigrationJob(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, time.Since(start), 10*time.Second, "the wait must stop soon after cancellation")
}
