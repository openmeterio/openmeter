package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
)

func (r *repo) ListSourceBookings(ctx context.Context, input ledger.SourceBookingsInput) ([]ledger.SourceBooking, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	return entutils.TransactingRepo(ctx, r, func(ctx context.Context, tx *repo) ([]ledger.SourceBooking, error) {
		statement, args, err := (sourceBookingsQuery{input: input}).SQL()
		if err != nil {
			return nil, err
		}

		rows, err := tx.db.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, fmt.Errorf("query source bookings: %w", err)
		}
		defer rows.Close()

		var bookings []ledger.SourceBooking
		for rows.Next() {
			var source ledger.SourceBooking
			var chargeID, amount sql.NullString
			var priority sql.NullInt64
			var filters []byte
			if err := rows.Scan(&source.SubAccountID, &chargeID, &amount, &source.FutureCount, &source.ExpiresAt, &priority, &filters); err != nil {
				return nil, fmt.Errorf("scan source booking: %w", err)
			}

			source.SourceChargeID = mo.TupleToOption(chargeID.String, chargeID.Valid)
			source.Priority = nullableIntValue(priority)
			source.Booked, err = decimalFromNullString(amount)
			if err != nil {
				return nil, fmt.Errorf("decode source booking amount: %w", err)
			}

			if err := json.Unmarshal(filters, &source.Filters); err != nil {
				return nil, fmt.Errorf("decode source booking filters: %w", err)
			}

			bookings = append(bookings, source)
		}

		return bookings, rows.Err()
	})
}

func (r *repo) GetSourceDrawdowns(ctx context.Context, input ledger.SourceDrawdownsInput) (map[ledger.SourceKey]alpacadecimal.Decimal, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	return entutils.TransactingRepo(ctx, r, func(ctx context.Context, tx *repo) (map[ledger.SourceKey]alpacadecimal.Decimal, error) {
		drawdowns := make(map[ledger.SourceKey]alpacadecimal.Decimal, len(input.Sources))

		// Limit the number of source predicates in any one PostgreSQL statement.
		for batch := range slices.Chunk(input.Sources, 256) {
			input.Sources = batch
			if err := tx.readSourceDrawdowns(ctx, input, drawdowns); err != nil {
				return nil, err
			}
		}

		return drawdowns, nil
	})
}

func (r *repo) readSourceDrawdowns(ctx context.Context, input ledger.SourceDrawdownsInput, drawdowns map[ledger.SourceKey]alpacadecimal.Decimal) error {
	statement, args, err := (sourceDrawdownsQuery{input: input}).SQL()
	if err != nil {
		return err
	}

	rows, err := r.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("query source drawdowns: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var key ledger.SourceKey
		var chargeID sql.NullString
		var minimum alpacadecimal.Decimal
		if err := rows.Scan(&key.SubAccountID, &chargeID, &minimum); err != nil {
			return fmt.Errorf("scan source drawdown: %w", err)
		}

		key.SourceChargeID = mo.TupleToOption(chargeID.String, chargeID.Valid)
		drawdowns[key] = alpacadecimal.Zero
		if minimum.IsNegative() {
			drawdowns[key] = minimum.Neg()
		}
	}

	return rows.Err()
}
