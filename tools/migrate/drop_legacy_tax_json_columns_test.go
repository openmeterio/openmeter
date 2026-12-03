package migrate_test

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

const (
	dropLegacyTaxJSONColumnsPreviousVersion = 20261202144234
	dropLegacyTaxJSONColumnsVersion         = 20261202153603
)

// legacyTaxJSONRow is a seeded row that carries a legacy tax JSON value in the given column.
type legacyTaxJSONRow struct {
	table  string
	column string
	id     string
}

func TestDropLegacyTaxJSONColumnsMigration(t *testing.T) {
	db, migrator := newMigrationTestEnv(t)

	// given: a row in each affected table with the legacy JSON column set
	require.NoError(t, migrator.Migrate(dropLegacyTaxJSONColumnsPreviousVersion))

	rows := seedLegacyTaxJSONRows(t, db)

	for _, row := range rows {
		require.True(t, columnExists(t, db, row.table, row.column), "precondition: %s.%s exists", row.table, row.column)
		require.False(t, columnIsNull(t, db, row), "precondition: %s.%s is set", row.table, row.column)
	}

	// when: migrating up
	require.NoError(t, migrator.Migrate(dropLegacyTaxJSONColumnsVersion))

	// then: the columns are gone and the rows are still there
	for _, row := range rows {
		require.False(t, columnExists(t, db, row.table, row.column), "%s.%s is dropped", row.table, row.column)
		require.True(t, rowExists(t, db, row), "%s row survives", row.table)
	}

	// when: migrating back down
	require.NoError(t, migrator.Migrate(dropLegacyTaxJSONColumnsPreviousVersion))

	// then: the columns are back and empty, as the down migration restores no data
	for _, row := range rows {
		require.True(t, columnExists(t, db, row.table, row.column), "%s.%s is restored", row.table, row.column)
		require.True(t, rowExists(t, db, row), "%s row survives", row.table)
		require.True(t, columnIsNull(t, db, row), "%s.%s is NULL", row.table, row.column)
	}
}

// seedLegacyTaxJSONRows inserts one row per table that has a legacy tax JSON column, each in its
// own namespace so the parent rows do not collide.
func seedLegacyTaxJSONRows(t *testing.T, db *sql.DB) []legacyTaxJSONRow {
	t.Helper()

	const legacyJSON = `{"behavior": "inclusive"}`

	var rows []legacyTaxJSONRow

	// plan_rate_cards
	namespace := "drop_legacy_tax_plan"
	phaseID := ulid.Make().String()
	seedPlan(t, db, namespace, phaseID)
	id := ulid.Make().String()
	seedPlanRateCard(t, db, namespace, phaseID, id, "rate-card", nil, nil, legacyJSON)
	rows = append(rows, legacyTaxJSONRow{table: "plan_rate_cards", column: "tax_config", id: id})

	// addon_rate_cards
	namespace = "drop_legacy_tax_addon"
	addonID := ulid.Make().String()
	seedAddon(t, db, namespace, addonID)
	id = ulid.Make().String()
	seedAddonRateCard(t, db, namespace, addonID, id, "rate-card", nil, nil, legacyJSON)
	rows = append(rows, legacyTaxJSONRow{table: "addon_rate_cards", column: "tax_config", id: id})

	// subscription_items
	namespace = "drop_legacy_tax_subscription"
	phaseID = ulid.Make().String()
	seedSubscription(t, db, namespace, phaseID)
	id = ulid.Make().String()
	seedSubscriptionItem(t, db, namespace, phaseID, id, "item", nil, nil, legacyJSON)
	rows = append(rows, legacyTaxJSONRow{table: "subscription_items", column: "tax_config", id: id})

	// billing_workflow_configs
	namespace = "drop_legacy_tax_workflow"
	id = ulid.Make().String()
	seedBillingWorkflowConfig(t, db, namespace, id, nil, nil, legacyJSON)
	rows = append(rows, legacyTaxJSONRow{table: "billing_workflow_configs", column: "invoice_default_tax_settings", id: id})

	// billing_invoice_lines and billing_gathering_invoice_lines
	namespace = "drop_legacy_tax_lines"
	gatheringInvoiceID, standardInvoiceID := seedGatheringInvoiceLineTaxParents(t, db, namespace)

	id = ulid.Make().String()
	seedGatheringInvoiceLine(t, db, namespace, standardInvoiceID, id, nil, nil, legacyJSON)
	rows = append(rows, legacyTaxJSONRow{table: "billing_invoice_lines", column: "tax_config", id: id})

	id = ulid.Make().String()
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO billing_gathering_invoice_lines (
			id, namespace, created_at, updated_at,
			name, currency, service_period_start, service_period_end,
			price_type, price, invoice_at, managed_by,
			invoice_id, tax_config
		) VALUES (
			$1, $2, NOW(), NOW(),
			'Tax migration line', 'USD', '2024-01-01 00:00:00', '2024-02-01 00:00:00',
			'flat', '{}'::jsonb, '2024-02-01 00:00:00', 'manual',
			$3, $4::jsonb
		)
	`, id, namespace, gatheringInvoiceID, legacyJSON)
	require.NoError(t, err)
	rows = append(rows, legacyTaxJSONRow{table: "billing_gathering_invoice_lines", column: "tax_config", id: id})

	// billing_customer_overrides
	namespace = "drop_legacy_tax_override"
	customerID := ulid.Make().String()
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO customers (
			id, namespace, created_at, updated_at, key, name, currency
		) VALUES (
			$1, $2, NOW(), NOW(), 'tax-migration-customer', 'Tax migration customer', 'USD'
		)
	`, customerID, namespace)
	require.NoError(t, err)

	id = ulid.Make().String()
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO billing_customer_overrides (
			id, namespace, created_at, updated_at,
			customer_id, invoice_default_tax_config
		) VALUES (
			$1, $2, NOW(), NOW(),
			$3, $4::jsonb
		)
	`, id, namespace, customerID, legacyJSON)
	require.NoError(t, err)
	rows = append(rows, legacyTaxJSONRow{table: "billing_customer_overrides", column: "invoice_default_tax_config", id: id})

	return rows
}

func columnExists(t *testing.T, db *sql.DB, table, column string) bool {
	t.Helper()

	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT count(*)
		FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2
	`, table, column).Scan(&count))

	return count > 0
}

func rowExists(t *testing.T, db *sql.DB, row legacyTaxJSONRow) bool {
	t.Helper()

	var count int
	require.NoError(t, db.QueryRowContext(t.Context(),
		fmt.Sprintf(`SELECT count(*) FROM %s WHERE id = $1`, row.table), row.id).Scan(&count))

	return count == 1
}

func columnIsNull(t *testing.T, db *sql.DB, row legacyTaxJSONRow) bool {
	t.Helper()

	var isNull bool
	require.NoError(t, db.QueryRowContext(t.Context(),
		fmt.Sprintf(`SELECT %s IS NULL FROM %s WHERE id = $1`, row.column, row.table), row.id).Scan(&isNull))

	return isNull
}

// assertTaxColumns checks the tax_code_id and tax_behavior columns of a row.
func assertTaxColumns(t *testing.T, db *sql.DB, table, id, wantTaxCodeID, wantBehavior string) {
	t.Helper()

	var taxCodeID, behavior sql.NullString
	require.NoError(t, db.QueryRowContext(t.Context(),
		fmt.Sprintf(`SELECT tax_code_id, tax_behavior FROM %s WHERE id = $1`, table), id).Scan(&taxCodeID, &behavior))
	require.Equal(t, wantTaxCodeID, taxCodeID.String)
	require.Equal(t, wantBehavior, behavior.String)
}
