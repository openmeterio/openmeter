package adapter

import (
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"

	"github.com/openmeterio/openmeter/openmeter/ent/db/ledgerentry"
	"github.com/openmeterio/openmeter/openmeter/ent/db/ledgertransaction"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/checkpoint"
	"github.com/openmeterio/openmeter/pkg/models"
)

type accountBookingCoverageQuery struct {
	input checkpoint.AccountBookingCoverageInput
}

// Read each candidate's count from the same statement so all cutoffs see the same postings.
func (q accountBookingCoverageQuery) SQL() (string, []any, error) {
	d := sql.Dialect(dialect.Postgres)
	entries := d.Table(ledgerentry.Table)
	tx := d.Table(ledgertransaction.Table).As("tx")
	bookedAt := tx.C(ledgertransaction.FieldBookedAt)
	query := d.Select(sql.Count("*")).From(entries).
		Join(tx).On(entries.C(ledgerentry.FieldTransactionID), tx.C(ledgertransaction.FieldID))
	if err := filterAccountBookings(query, q.input.AccountID, q.input.Route); err != nil {
		return "", nil, err
	}

	// Compare the total with the count through AsOf to avoid a second scan
	// for schedules on accounts without any future bookings.
	countThrough := func(at time.Time) sql.Querier {
		return sql.ExprFunc(func(b *sql.Builder) {
			b.WriteString("COUNT(*) FILTER (WHERE ").Join(sql.LTE(bookedAt, at)).WriteByte(')')
		})
	}

	query.AppendSelectExpr(countThrough(q.input.AsOf))
	for _, at := range q.input.Earlier {
		query.AppendSelectExpr(countThrough(at))
	}

	statement, args := query.Query()

	return statement, args, nil
}

type futureBookingsQuery struct {
	input checkpoint.FutureBookingsInput
}

func (q futureBookingsQuery) SQL() (string, []any, error) {
	d := sql.Dialect(dialect.Postgres)
	entries := d.Table(ledgerentry.Table)
	tx := d.Table(ledgertransaction.Table).As("tx")
	bookedAt := tx.C(ledgertransaction.FieldBookedAt)
	subAccount := entries.C(ledgerentry.FieldSubAccountID)
	sourceCharge := entries.C(ledgerentry.FieldSourceChargeID)
	query := d.Select(subAccount, sourceCharge, sql.Count("*"), sql.Min(bookedAt)).
		From(entries).Join(tx).On(entries.C(ledgerentry.FieldTransactionID), tx.C(ledgertransaction.FieldID)).
		Where(sql.GT(bookedAt, q.input.AsOf)).
		GroupBy(subAccount, sourceCharge)
	if err := filterAccountBookings(query, q.input.AccountID, q.input.Route); err != nil {
		return "", nil, err
	}

	statement, args := query.Query()

	return statement, args, nil
}

func filterAccountBookings(query *sql.Selector, accountID models.NamespacedID, route ledger.RouteFilter) error {
	predicates, err := (&sumEntriesQuery{query: ledger.Query{
		Namespace: accountID.Namespace,
		Filters:   ledger.Filters{AccountID: &accountID.ID, Route: route},
	}}).entryPredicates()
	if err != nil {
		return err
	}

	for _, predicate := range predicates {
		predicate(query)
	}

	return nil
}
