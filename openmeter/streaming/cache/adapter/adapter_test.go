package adapter_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/stretchr/testify/require"

	cachedb "github.com/openmeterio/openmeter/openmeter/ent/db/streamingcache"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache/adapter"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
)

func TestAdapter(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEntMigrated)
	client := testDB.EntDriver.Client()
	t.Cleanup(func() {
		_ = client.Close()
		testDB.Close(t)
	})
	a, err := adapter.New(adapter.Config{Client: client, Logger: testutils.NewDiscardLogger(t)})
	require.NoError(t, err)

	from := time.Date(2025, 1, 1, 0, 0, 17, 0, time.UTC)
	input := cache.ReplaceInput{
		Entry: cache.Entry{
			Key: cache.Key{
				Namespace:  "test",
				Identifier: "entitlements/test",
				QueryHash:  strings.Repeat("a", 32),
				From:       from,
			},
			CachedEventTimeTo: from.Add(time.Hour),
			StoredAtCutoff:    from.Add(time.Hour),
			Value:             alpacadecimal.RequireFromString("9007199254740993.123456789"),
			Version:           1,
		},
	}

	// Given no cache entry, concurrent inserts must create only one active row.
	entry, err := a.Get(t.Context(), input.Key)
	require.NoError(t, err)
	require.Nil(t, entry)
	var winners atomic.Int32
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			replaced, err := a.Replace(t.Context(), input)
			if err != nil {
				t.Errorf("create prefix: %v", err)
				return
			}

			if replaced {
				winners.Add(1)
			}
		})
	}

	workers.Wait()
	require.Equal(t, int32(1), winners.Load())
	entry, err = a.Get(t.Context(), input.Key)
	require.NoError(t, err)
	require.Equal(t, "9007199254740993.123456789", entry.Value.String())
	require.Equal(t, int64(1), entry.Version)

	// When two writers replace the same version, only one replacement is saved.
	input.Entry = *entry
	input.ExpectedVersion = 1
	input.Version = 2
	input.Value = alpacadecimal.RequireFromString("-9007199254740993.000000001")
	input.CachedEventTimeTo = from.Add(2 * time.Hour)
	input.StoredAtCutoff = input.CachedEventTimeTo
	winners.Store(0)
	for range 8 {
		workers.Go(func() {
			replaced, err := a.Replace(t.Context(), input)
			if err != nil {
				t.Errorf("replace prefix: %v", err)
				return
			}

			if replaced {
				winners.Add(1)
			}
		})
	}

	workers.Wait()
	require.Equal(t, int32(1), winners.Load())
	updated, err := a.Get(t.Context(), input.Key)
	require.NoError(t, err)
	require.Equal(t, input.Entry, *updated)
	require.Equal(t, "-9007199254740993.000000001", updated.Value.String())

	// Then another namespace cannot read or overwrite that entry.
	otherKey := input.Key
	otherKey.Namespace = "other"
	missing, err := a.Get(t.Context(), otherKey)
	require.NoError(t, err)
	require.Nil(t, missing)
	otherUpdate := input
	otherUpdate.Key = otherKey
	otherUpdate.ExpectedVersion = 2
	otherUpdate.Version = 3
	replaced, err := a.Replace(t.Context(), otherUpdate)
	require.NoError(t, err)
	require.False(t, replaced)

	// A recreated row may reuse version one, but not the old row identity.
	err = client.StreamingCache.UpdateOneID(entry.ID).SetDeletedAt(time.Now()).Exec(t.Context())
	require.NoError(t, err)
	missing, err = a.Get(t.Context(), input.Key)
	require.NoError(t, err)
	require.Nil(t, missing)
	create := input
	create.ExpectedVersion = 0
	create.Version = 1
	create.ID = ""
	create.Value = alpacadecimal.NewFromInt(99)
	replaced, err = a.Replace(t.Context(), create)
	require.NoError(t, err)
	require.True(t, replaced)
	replaced, err = a.Replace(t.Context(), input)
	require.NoError(t, err)
	require.False(t, replaced)
	recreated, err := a.Get(t.Context(), input.Key)
	require.NoError(t, err)
	require.Equal(t, 99.0, recreated.Value.InexactFloat64())
	require.NotEqual(t, entry.ID, recreated.ID)
	count, err := client.StreamingCache.Query().Where(cachedb.DeletedAtIsNil()).Count(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

func TestAdapterTransactions(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEntMigrated)
	client := testDB.EntDriver.Client()
	t.Cleanup(func() {
		_ = client.Close()
		testDB.Close(t)
	})
	a, err := adapter.New(adapter.Config{Client: client, Logger: testutils.NewDiscardLogger(t)})
	require.NoError(t, err)

	for _, tc := range []struct {
		name           string
		transactionErr error
	}{
		{name: "commit"},
		{name: "rollback", transactionErr: errors.New("roll back cache changes")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given a caller-owned transaction, cache reads and writes must share it.
			from := time.Date(2025, 1, 1, 0, 0, 17, 0, time.UTC)
			input := cache.ReplaceInput{
				Entry: cache.Entry{
					Key: cache.Key{
						Namespace:  "transaction-test",
						Identifier: tc.name,
						QueryHash:  strings.Repeat("a", 32),
						From:       from,
					},
					CachedEventTimeTo: from.Add(time.Hour),
					StoredAtCutoff:    from.Add(time.Hour),
					Value:             alpacadecimal.NewFromInt(10),
					Version:           1,
				},
			}
			err := transaction.RunWithNoValue(t.Context(), a, func(ctx context.Context) error {
				created, err := a.Replace(ctx, input)
				require.NoError(t, err)
				require.True(t, created)
				entry, err := a.Get(ctx, input.Key)
				require.NoError(t, err)
				require.NotNil(t, entry)
				require.Equal(t, 10.0, entry.Value.InexactFloat64())

				outside, err := a.Get(t.Context(), input.Key)
				require.NoError(t, err)
				require.Nil(t, outside, "uncommitted cache entries must not escape the transaction")

				// When a competing insert loses, the transaction must still accept updates.
				created, err = a.Replace(ctx, input)
				require.NoError(t, err)
				require.False(t, created)
				update := cache.ReplaceInput{
					Entry:           *entry,
					ExpectedVersion: entry.Version,
				}
				update.Version++
				update.Value = alpacadecimal.NewFromInt(20)
				replaced, err := a.Replace(ctx, update)
				require.NoError(t, err)
				require.True(t, replaced)
				updated, err := a.Get(ctx, input.Key)
				require.NoError(t, err)
				require.Equal(t, 20.0, updated.Value.InexactFloat64())
				require.Equal(t, int64(2), updated.Version)

				return tc.transactionErr
			})

			// Then committing keeps both writes; rolling back removes them.
			if tc.transactionErr != nil {
				require.ErrorIs(t, err, tc.transactionErr)
			} else {
				require.NoError(t, err)
			}

			persisted, err := a.Get(t.Context(), input.Key)
			require.NoError(t, err)
			if tc.transactionErr != nil {
				require.Nil(t, persisted)
			} else {
				require.NotNil(t, persisted)
				require.Equal(t, 20.0, persisted.Value.InexactFloat64())
				require.Equal(t, int64(2), persisted.Version)
			}
		})
	}
}
