package adapter

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/ledger/checkpoint"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestAccountBookingCoverageQuery(t *testing.T) {
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	earlier := at.Add(-time.Hour)
	query, args := (accountBookingCoverageQuery{input: checkpoint.AccountBookingCoverageInput{
		AccountEntryScope: checkpoint.AccountEntryScope{Namespace: "ns", AccountIDs: []string{"fbo", "receivable"}},
		AsOf:              at, Earlier: []time.Time{earlier},
	}}).SQL()

	expected := `
SELECT COUNT(*), MIN("tx"."booked_at") FILTER (WHERE "tx"."booked_at" > $1),
       COUNT(*) FILTER (WHERE "tx"."booked_at" <= $2),
       COUNT(*) FILTER (WHERE "tx"."booked_at" <= $3)
FROM "ledger_entries"
JOIN "ledger_transactions" AS "tx" ON "ledger_entries"."transaction_id" = "tx"."id"
WHERE "ledger_entries"."namespace" = $4 AND EXISTS
(SELECT "ledger_sub_accounts"."id" FROM "ledger_sub_accounts"
 WHERE ("ledger_entries"."sub_account_id" = "ledger_sub_accounts"."id"
 AND "ledger_sub_accounts"."namespace" = $5) AND "ledger_sub_accounts"."account_id" IN ($6, $7))`
	require.Equal(t, strings.Join(strings.Fields(expected), " "), query)
	require.Equal(t, []any{at, at, earlier, "ns", "ns", "fbo", "receivable"}, args)
}

func TestFutureBookingsSQLTemplate(t *testing.T) {
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	query, args, err := (futureBookingsQuery{input: checkpoint.FutureBookingsInput{
		AccountID: models.NamespacedID{Namespace: "ns", ID: "fbo"},
		AsOf:      at,
	}}).SQL()
	require.NoError(t, err)

	expected := `
SELECT "ledger_entries"."sub_account_id", "ledger_entries"."source_charge_id",
       COUNT(*), MIN("tx"."booked_at")
FROM "ledger_entries"
JOIN "ledger_transactions" AS "tx" ON "ledger_entries"."transaction_id" = "tx"."id"
WHERE ("tx"."booked_at" > $1 AND "ledger_entries"."namespace" = $2) AND EXISTS
(SELECT "ledger_sub_accounts"."id" FROM "ledger_sub_accounts"
 WHERE ("ledger_entries"."sub_account_id" = "ledger_sub_accounts"."id"
 AND "ledger_sub_accounts"."account_id" = $3) AND "ledger_sub_accounts"."namespace" = $4)
GROUP BY "ledger_entries"."sub_account_id", "ledger_entries"."source_charge_id"`
	require.Equal(t, strings.Join(strings.Fields(expected), " "), query)
	require.Equal(t, []any{at, "ns", "fbo", "ns"}, args)
}
