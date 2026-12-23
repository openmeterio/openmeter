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
func NewCreator(db *db.Client) transaction.ConfigurableCreator {
	return &txCreator{db: db}
}

func (t txCreator) WithOptions(options sql.TxOptions) transaction.Creator {
	t.options = options
	return &t
}

func (t *txCreator) Tx(ctx context.Context) (context.Context, transaction.Driver, error) {
	txCtx, rawConfig, eDriver, err := t.db.HijackTx(ctx, &t.options)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to hijack transaction: %w", err)
	}

	return txCtx, entutils.NewTxDriver(eDriver, rawConfig), nil
}
