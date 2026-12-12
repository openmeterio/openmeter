package enttx

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
)

type txCreator struct {
	db      *db.Client
	options sql.TxOptions
}

// Implements transaction.Creator via ent
func NewCreator(db *db.Client) transaction.Creator {
	return &txCreator{db: db}
}

// NewReadOnlySnapshotCreator makes all reads in a transaction see the same
// committed versions, even when a writer commits between statements.
func NewReadOnlySnapshotCreator(db *db.Client) transaction.Creator {
	return &txCreator{db: db, options: sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}}
}

func (t *txCreator) Tx(ctx context.Context) (context.Context, transaction.Driver, error) {
	txCtx, rawConfig, eDriver, err := t.db.HijackTx(ctx, &t.options)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to hijack transaction: %w", err)
	}

	return txCtx, entutils.NewTxDriver(eDriver, rawConfig), nil
}
