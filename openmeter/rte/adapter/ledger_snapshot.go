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

var errSnapshotBusy = errors.New("no connection available for a ledger snapshot")

// ReadSnapshot returns false when a demand calculation should use the connection
// it already holds. Bound the wait for a second connection so a busy pool can
// still make progress. Once acquired, reads use the caller's full deadline.
func (s *ledgerSnapshotReader) ReadSnapshot(ctx context.Context, read func(context.Context) error) (bool, error) {
	snapshotCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	timer := time.AfterFunc(100*time.Millisecond, func() { cancel(errSnapshotBusy) })
	defer timer.Stop()

	_, err := transaction.RunInNewTransaction(snapshotCtx, s, func(txCtx context.Context) (struct{}, error) {
		if !timer.Stop() {
			return struct{}{}, errSnapshotBusy
		}

		return struct{}{}, read(txCtx)
	})

	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	if errors.Is(context.Cause(snapshotCtx), errSnapshotBusy) || errors.Is(err, errSnapshotBusy) {
		return false, nil
	}

	return err == nil, err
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
