package adapter

import (
	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"

	"github.com/openmeterio/openmeter/openmeter/ent/db/ledgerentry"
	"github.com/openmeterio/openmeter/openmeter/ent/db/ledgersubaccount"
	"github.com/openmeterio/openmeter/openmeter/ent/db/ledgersubaccountroute"
	"github.com/openmeterio/openmeter/openmeter/ent/db/ledgertransaction"
	"github.com/openmeterio/openmeter/openmeter/ledger"
)

func sourceBuckets(input ledger.SourceBookingsInput) minimumBalanceBucketsQuery {
	return minimumBalanceBucketsQuery{query: ledger.MinimumBalanceBucketQuery{
		BalanceBucketQuery: ledger.BalanceBucketQuery{
			Namespace: input.AccountID.Namespace,
			Filters:   ledger.Filters{AccountID: &input.AccountID.ID, Route: input.Route, AsOf: &input.AsOf},
			GroupBy:   []string{ledger.BalanceBucketGroupBySourceChargeID},
		},
	}}
}

type sourceBookingsQuery struct {
	input ledger.SourceBookingsInput
}

func (q sourceBookingsQuery) SQL() (string, []any, error) {
	scoped := sourceBuckets(q.input)
	entries, err := scoped.scopedEntries()
	if err != nil {
		return "", nil, err
	}

	d := sql.Dialect(dialect.Postgres)
	tx := d.Table(ledgertransaction.Table).As("transactions")
	bookedAt := tx.C(ledgertransaction.FieldBookedAt)
	if q.input.After != nil {
		entries.Where(sql.GT(bookedAt, *q.input.After))
	}

	// Sum effective movements before joining the immutable route metadata.
	// Keep future-only sources in the inventory so their first booking can expire.
	amount := d.Table(ledgerentry.Table).C(ledgerentry.FieldAmount)
	group := scoped.entryBucketColumns()
	bookings := entries.Select(group...).GroupBy(group...).
		AppendSelectExprAs(filteredAggregate(sql.Sum(amount), sql.LTE(bookedAt, q.input.AsOf)), "booked").
		AppendSelectExprAs(filteredAggregate(sql.Count("*"), sql.GT(bookedAt, q.input.AsOf)), "future_count").
		AppendSelectExprAs(filteredAggregate(sql.Min(bookedAt), sql.GT(bookedAt, q.input.AsOf)), "expires_at").As("bookings")

	subs := d.Table(ledgersubaccount.Table).As("sub_accounts")
	routes := d.Table(ledgersubaccountroute.Table).As("routes")
	query := d.Select(bookings.C(ledgerentry.FieldSubAccountID), bookings.C(ledgerentry.FieldSourceChargeID),
		bookings.C("booked"), bookings.C("future_count"), bookings.C("expires_at"),
		routes.C(ledgersubaccountroute.FieldCreditPriority), routes.C(ledgersubaccountroute.FieldFilters)).
		From(bookings).
		Join(subs).On(bookings.C(ledgerentry.FieldSubAccountID), subs.C(ledgersubaccount.FieldID)).
		Join(routes).On(subs.C(ledgersubaccount.FieldRouteID), routes.C(ledgersubaccountroute.FieldID)).
		OrderBy(bookings.C(ledgerentry.FieldSubAccountID), bookings.C(ledgerentry.FieldSourceChargeID))

	statement, args := query.Query()

	return statement, args, nil
}

func filteredAggregate(aggregate string, predicate *sql.Predicate) sql.Querier {
	return sql.ExprFunc(func(b *sql.Builder) {
		b.Ident(aggregate).WriteString(" FILTER (WHERE ").Join(predicate).WriteByte(')')
	})
}

type sourceDrawdownsQuery struct {
	input ledger.SourceDrawdownsInput
}

func (q sourceDrawdownsQuery) SQL() (string, []any, error) {
	scoped := sourceBuckets(q.input.SourceBookingsInput)
	scoped.query.ExcludeFutureAnnotationFilters = q.input.ExcludeFutureAnnotationFilters
	entries, err := scoped.scopedEntries()
	if err != nil {
		return "", nil, err
	}

	d := sql.Dialect(dialect.Postgres)
	e := d.Table(ledgerentry.Table)
	sources := make([]*sql.Predicate, 0, len(q.input.Sources))
	for _, key := range q.input.Sources {
		source := sql.IsNull(e.C(ledgerentry.FieldSourceChargeID))
		if charge, ok := key.SourceChargeID.Get(); ok {
			source = sql.EQ(e.C(ledgerentry.FieldSourceChargeID), charge)
		}

		sources = append(sources, sql.And(sql.EQ(e.C(ledgerentry.FieldSubAccountID), key.SubAccountID), source))
	}

	entries.Where(sql.Or(sources...))

	// Start at zero and use the same timeline as GetMinimumBalanceBuckets:
	// net simultaneous movements first, then take the lowest running sum.
	ctes := d.With("movements").As(scoped.futureMovements(entries)).
		With("running_balances").As(scoped.runningBalances())
	columns := scoped.bucketColumns()
	query := d.Select(columns...).AppendSelect(sql.Min("balance")).
		From(d.Table("running_balances")).GroupBy(columns...).Prefix(ctes)
	statement, args := query.Query()

	return statement, args, nil
}
