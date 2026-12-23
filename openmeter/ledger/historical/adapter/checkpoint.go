package adapter

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/checkpoint"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
)

func (r *repo) GetAccountBookingCoverage(ctx context.Context, input checkpoint.AccountBookingCoverageInput) (checkpoint.AccountBookingCoverage, error) {
	if err := input.Validate(); err != nil {
		return checkpoint.AccountBookingCoverage{}, err
	}

	return entutils.TransactingRepo(ctx, r, func(ctx context.Context, tx *repo) (checkpoint.AccountBookingCoverage, error) {
		query, args, err := (accountBookingCoverageQuery{input: input}).SQL()
		if err != nil {
			return checkpoint.AccountBookingCoverage{}, err
		}

		rows, err := tx.db.QueryContext(ctx, query, args...)
		if err != nil {
			return checkpoint.AccountBookingCoverage{}, fmt.Errorf("query booking coverage: %w", err)
		}
		defer rows.Close()

		result := checkpoint.AccountBookingCoverage{EffectiveEarlier: make([]int, len(input.Earlier))}
		var total int
		dest := []any{&total, &result.EffectiveAtAsOf}
		for i := range result.EffectiveEarlier {
			dest = append(dest, &result.EffectiveEarlier[i])
		}

		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return checkpoint.AccountBookingCoverage{}, err
			}

			return checkpoint.AccountBookingCoverage{}, sql.ErrNoRows
		}

		if err := rows.Scan(dest...); err != nil {
			return checkpoint.AccountBookingCoverage{}, err
		}

		result.AllEffective = total == result.EffectiveAtAsOf

		return result, rows.Err()
	})
}

func (r *repo) ListFutureBookings(ctx context.Context, input checkpoint.FutureBookingsInput) (map[ledger.SourceKey]checkpoint.FutureBookings, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	return entutils.TransactingRepo(ctx, r, func(ctx context.Context, tx *repo) (map[ledger.SourceKey]checkpoint.FutureBookings, error) {
		query, args, err := futureBookingsQuery{input: input}.SQL()
		if err != nil {
			return nil, err
		}

		rows, err := tx.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("query future bookings: %w", err)
		}
		defer rows.Close()

		bookings := make(map[ledger.SourceKey]checkpoint.FutureBookings)
		for rows.Next() {
			var source ledger.SourceKey
			var charge sql.NullString
			var future checkpoint.FutureBookings
			if err := rows.Scan(&source.SubAccountID, &charge, &future.Count, &future.Next); err != nil {
				return nil, fmt.Errorf("scan future bookings: %w", err)
			}

			source.SourceChargeID = mo.TupleToOption(charge.String, charge.Valid)
			bookings[source] = future
		}

		return bookings, rows.Err()
	})
}
