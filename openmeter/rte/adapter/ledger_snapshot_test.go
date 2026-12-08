package adapter_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/rte"
	"github.com/openmeterio/openmeter/openmeter/rte/adapter"
	"github.com/openmeterio/openmeter/openmeter/rte/creditbalance"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestLedgerSnapshotKeepsOneViewAcrossReads(t *testing.T) {
	f := newDemandFixture(t)
	reader := adapter.NewLedgerSnapshotReader(f.client)
	ctx := t.Context()

	// Given an empty snapshot, commit a write on another connection between two reads.
	read, err := reader.ReadSnapshot(ctx, func(snapshotCtx context.Context) error {
		_, err := f.store.Get(snapshotCtx, f.key)
		require.True(t, models.IsGenericNotFoundError(err))

		_, err = f.store.Store(ctx, rte.StoreInput[creditbalance.Key, creditbalance.Balance]{
			Key:   f.key,
			State: rte.State[creditbalance.Balance]{CalculatedAt: time.Now()},
		})
		require.NoError(t, err)

		// The second read must use the same snapshot as the first one.
		_, err = f.store.Get(snapshotCtx, f.key)
		require.True(t, models.IsGenericNotFoundError(err))

		return nil
	})
	require.NoError(t, err)
	require.True(t, read)

	_, err = f.store.Get(ctx, f.key)
	require.NoError(t, err)
}

func TestLedgerSnapshotFallsBackWhenDemandHoldsTheLastConnection(t *testing.T) {
	f := newDemandFixture(t)
	f.pool.SetMaxOpenConns(1)
	reader := adapter.NewLedgerSnapshotReader(f.client)

	// A demand worker already owns a connection when it asks for ledger inputs.
	held, err := f.pool.Conn(t.Context())
	require.NoError(t, err)
	defer held.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	read := func(context.Context) error {
		t.Fatal("snapshot read started without a free connection")
		return nil
	}

	used, err := reader.ReadSnapshot(ctx, read)
	require.NoError(t, err)
	require.False(t, used)
	require.NoError(t, ctx.Err())

	// Caller cancellation still terminates the operation.
	cancel()
	_, err = reader.ReadSnapshot(ctx, read)
	require.ErrorIs(t, err, context.Canceled)
}
