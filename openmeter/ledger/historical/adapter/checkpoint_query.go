package adapter

import (
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"

	"github.com/openmeterio/openmeter/openmeter/ent/db/ledgerentry"
	"github.com/openmeterio/openmeter/openmeter/ent/db/ledgertransaction"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/checkpoint"
)

type accountBookingCoverageQuery struct {
	input checkpoint.AccountBookingCoverageInput
}

// Verify all candidate prefixes in one pass over the selected accounts. The
// earliest remaining booking is the next time their projection could change.
func (q accountBookingCoverageQuery) SQL() (string, []any) {
	d := sql.Dialect(dialect.Postgres)
	entries := d.Table(ledgerentry.Table)
	tx := d.Table(ledgertransaction.Table).As("tx")
	bookedAt := tx.C(ledgertransaction.FieldBookedAt)
	query := d.Select().From(entries).Join(tx).On(entries.C(ledgerentry.FieldTransactionID), tx.C(ledgertransaction.FieldID))
	for _, filter := range accountEntries(q.input.AccountEntryScope) {
		filter(query)
	}

	query.AppendSelect(sql.Count("*"))
	query.AppendSelectExpr(sql.ExprFunc(func(b *sql.Builder) {
		b.WriteString("MIN(").Ident(bookedAt).WriteString(") FILTER (WHERE ").Join(sql.GT(bookedAt, q.input.AsOf)).WriteByte(')')
	}))
	for _, at := range append([]time.Time{q.input.AsOf}, q.input.Earlier...) {
		query.AppendSelectExpr(sql.ExprFunc(func(b *sql.Builder) {
			b.WriteString("COUNT(*) FILTER (WHERE ").Join(sql.LTE(bookedAt, at)).WriteByte(')')
		}))
	}

	return query.Query()
}

type futureBookingsQuery struct {
	input checkpoint.FutureBookingsInput
}

func (q futureBookingsQuery) SQL() (string, []any, error) {
	predicates, err := (&sumEntriesQuery{query: ledger.Query{
		Namespace: q.input.AccountID.Namespace,
		Filters:   ledger.Filters{AccountID: &q.input.AccountID.ID, Route: q.input.Route},
	}}).entryPredicates()
	if err != nil {
		return "", nil, err
	}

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
	for _, predicate := range predicates {
		predicate(query)
	}

	statement, args := query.Query()

	return statement, args, nil
}
