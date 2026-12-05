package adapter

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
)

type ledgerSnapshotReader struct {
	client *db.Client
}

// NewLedgerSnapshotReader gives checkpoint reads one view of the committed ledger.
func NewLedgerSnapshotReader(client *db.Client) *ledgerSnapshotReader {
	return &ledgerSnapshotReader{client: client}
}

// A demand calculation already holds one connection. Don't let it wait long
// for a second one when the pool is busy.
const snapshotAcquireTimeout = 100 * time.Millisecond

var errSnapshotBusy = errors.New("no connection available for a ledger snapshot")

// ReadSnapshot runs read in its own read-only transaction. It returns false
// without calling read when no connection was free in time, so the caller can
// calculate on the connection it already holds.
func (s *ledgerSnapshotReader) ReadSnapshot(ctx context.Context, read func(context.Context) error) (bool, error) {
	// The transaction lives on the context it was started with, so a plain
	// timeout would also cut the reads short. Cancel only while we wait for the
	// connection. After that the reads have the caller's full deadline.
	snapshotCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	acquireTimer := time.AfterFunc(snapshotAcquireTimeout, func() { cancel(errSnapshotBusy) })
	defer acquireTimer.Stop()

	_, err := transaction.RunInNewTransaction(snapshotCtx, s, func(txCtx context.Context) (struct{}, error) {
		// Stop reports false when the timer already fired.
		if acquiredInTime := acquireTimer.Stop(); !acquiredInTime {
			return struct{}{}, errSnapshotBusy
		}

		return struct{}{}, read(txCtx)
	})

	switch {
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.Is(err, errSnapshotBusy), errors.Is(context.Cause(snapshotCtx), errSnapshotBusy):
		return false, nil
	case err != nil:
		return false, err
	default:
		return true, nil
	}
}

func (s *ledgerSnapshotReader) Tx(ctx context.Context) (context.Context, transaction.Driver, error) {
	ctx, config, driver, err := s.client.HijackTx(ctx, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		return nil, nil, err
	}

	return ctx, entutils.NewTxDriver(driver, config), nil
}
