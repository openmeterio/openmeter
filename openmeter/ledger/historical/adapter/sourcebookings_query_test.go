package adapter

import (
	"strings"
	"testing"
	"time"

	"github.com/samber/mo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestSourceBookingsSQLTemplate(t *testing.T) {
	after := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	at := after.Add(time.Hour)
	query, args, err := (sourceBookingsQuery{input: ledger.SourceBookingsInput{
		AccountID: models.NamespacedID{Namespace: "ns", ID: "fbo"},
		AsOf:      at, After: &after,
	}}).SQL()
	require.NoError(t, err)

	expected := `
SELECT "bookings"."sub_account_id", "bookings"."source_charge_id", "bookings"."booked",
       "bookings"."future_count", "bookings"."expires_at",
       "routes"."credit_priority", "routes"."filters"
FROM (SELECT "ledger_entries"."sub_account_id", "ledger_entries"."source_charge_id",
             (SUM("ledger_entries"."amount") FILTER (WHERE "transactions"."booked_at" <= $1)) AS "booked",
             (COUNT(*) FILTER (WHERE "transactions"."booked_at" > $2)) AS "future_count",
             (MIN("transactions"."booked_at") FILTER (WHERE "transactions"."booked_at" > $3)) AS "expires_at"
      FROM "ledger_entries"
      JOIN "ledger_transactions" AS "transactions" ON "ledger_entries"."transaction_id" = "transactions"."id"
      WHERE ("ledger_entries"."namespace" = $4 AND EXISTS (SELECT "ledger_sub_accounts"."id" FROM "ledger_sub_accounts"
      WHERE ("ledger_entries"."sub_account_id" = "ledger_sub_accounts"."id"
      AND "ledger_sub_accounts"."account_id" = $5) AND "ledger_sub_accounts"."namespace" = $6))
      AND "transactions"."booked_at" > $7
      GROUP BY "ledger_entries"."sub_account_id", "ledger_entries"."source_charge_id") AS "bookings"
JOIN "ledger_sub_accounts" AS "sub_accounts" ON "bookings"."sub_account_id" = "sub_accounts"."id"
JOIN "ledger_sub_account_routes" AS "routes" ON "sub_accounts"."route_id" = "routes"."id"
ORDER BY "bookings"."sub_account_id", "bookings"."source_charge_id"`
	require.Equal(t, strings.Join(strings.Fields(expected), " "), query)
	require.Equal(t, []any{at, at, at, "ns", "fbo", "ns", after}, args)
}

func TestSourceDrawdownsSQLTemplate(t *testing.T) {
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	query, args, err := (sourceDrawdownsQuery{input: ledger.SourceDrawdownsInput{
		SourceBookingsInput: ledger.SourceBookingsInput{AccountID: models.NamespacedID{Namespace: "ns", ID: "fbo"}, AsOf: at},
		Sources: []ledger.SourceKey{
			{SubAccountID: "sub"},
			{SubAccountID: "sub", SourceChargeID: mo.Some("purchase")},
		},
		ExcludeFutureAnnotationFilters: map[string]string{"movement": "breakage"},
	}}).SQL()
	require.NoError(t, err)

	expected := `
WITH "movements" AS (SELECT "ledger_entries"."sub_account_id", "ledger_entries"."source_charge_id",
       "transactions"."booked_at" AS "effective_at",
       (SUM(CASE WHEN (NOT ("transactions"."annotations"->'movement' IS NOT NULL))
           OR "transactions"."annotations"->>'movement' <> $1 THEN "ledger_entries"."amount" ELSE 0 END)) AS "amount",
       MIN("ledger_entries"."created_at") AS "oldest_matching_entry_created_at"
    FROM "ledger_entries"
    JOIN "ledger_transactions" AS "transactions" ON "ledger_entries"."transaction_id" = "transactions"."id"
    WHERE ("ledger_entries"."namespace" = $2 AND EXISTS (SELECT "ledger_sub_accounts"."id" FROM "ledger_sub_accounts"
    WHERE ("ledger_entries"."sub_account_id" = "ledger_sub_accounts"."id"
    AND "ledger_sub_accounts"."account_id" = $3) AND "ledger_sub_accounts"."namespace" = $4))
    AND (("ledger_entries"."sub_account_id" = $5 AND "ledger_entries"."source_charge_id" IS NULL)
    OR ("ledger_entries"."sub_account_id" = $6 AND "ledger_entries"."source_charge_id" = $7))
    AND "transactions"."booked_at" > $8
    GROUP BY "ledger_entries"."sub_account_id", "ledger_entries"."source_charge_id", "transactions"."booked_at"),
"running_balances" AS (SELECT "sub_account_id", "source_charge_id", "effective_at", "oldest_matching_entry_created_at",
    (SUM("amount") OVER (PARTITION BY "sub_account_id", "source_charge_id" ORDER BY "effective_at")) AS "balance"
    FROM "movements")
SELECT "sub_account_id", "source_charge_id", MIN("balance") FROM "running_balances"
GROUP BY "sub_account_id", "source_charge_id"`
	require.Equal(t, strings.Join(strings.Fields(expected), " "), query)
	require.Equal(t, []any{"breakage", "ns", "fbo", "ns", "sub", "sub", "purchase", at}, args)
}
