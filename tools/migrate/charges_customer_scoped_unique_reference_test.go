package migrate_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/testutils"
)

const chargesCustomerScopedUniqueReferenceMigration = "20261210165245_charges_customer_scoped_unique_reference.up.sql"

func TestChargesCustomerScopedUniqueReferenceMigration(t *testing.T) {
	up := readMigration(t, chargesCustomerScopedUniqueReferenceMigration)

	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEmpty)
	defer testDB.PGDriver.Close()

	conn, err := testDB.PGDriver.DB().Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()

	createChargesCustomerScopedUniqueReferenceFixtures(t, conn)

	_, err = conn.ExecContext(t.Context(), up)
	require.NoError(t, err)

	t.Run("backfills customer_id from the per-type row", func(t *testing.T) {
		require.Equal(t, map[string]string{
			"flat-fee-a":           "customer-a",
			"usage-based-b":        "customer-b",
			"credit-purchase-a":    "customer-a",
			"deleted-flat-fee-b":   "customer-b",
			"other-namespace-c":    "customer-c",
			"already-registered-d": "customer-d",
		}, readChargeCustomerIDs(t, conn))
	})

	t.Run("allows the reference of another customer", func(t *testing.T) {
		_, err := conn.ExecContext(t.Context(), `
			INSERT INTO charges (id, namespace, type, customer_id, unique_reference_id)
			VALUES ('flat-fee-b', 'ns-1', 'flat_fee', 'customer-b', 'shared')
		`)
		require.NoError(t, err)
	})

	t.Run("rejects the reference of the same customer on another charge type", func(t *testing.T) {
		_, err := conn.ExecContext(t.Context(), `
			INSERT INTO charges (id, namespace, type, customer_id, unique_reference_id)
			VALUES ('usage-based-a', 'ns-1', 'usage_based', 'customer-a', 'shared')
		`)
		require.ErrorContains(t, err, "charge_namespace_customer_id_unique_reference_id")
	})
}

func createChargesCustomerScopedUniqueReferenceFixtures(t *testing.T, conn *sql.Conn) {
	t.Helper()

	_, err := conn.ExecContext(t.Context(), `
		CREATE TEMP TABLE charge_flat_fees (
			id text PRIMARY KEY,
			namespace text NOT NULL,
			customer_id character(26) NOT NULL
		);
		CREATE TEMP TABLE charge_usage_based (
			id text PRIMARY KEY,
			namespace text NOT NULL,
			customer_id character(26) NOT NULL
		);
		CREATE TEMP TABLE charge_credit_purchases (
			id text PRIMARY KEY,
			namespace text NOT NULL,
			customer_id character(26) NOT NULL
		);
		CREATE TEMP TABLE charges (
			id text PRIMARY KEY,
			namespace text NOT NULL,
			type text NOT NULL,
			customer_id character(26) NULL,
			unique_reference_id text NULL,
			deleted_at timestamptz NULL,
			charge_flat_fee_id text NULL,
			charge_usage_based_id text NULL,
			charge_credit_purchase_id text NULL
		);
		CREATE UNIQUE INDEX "charge_namespace_unique_reference_id" ON charges (namespace, unique_reference_id)
			WHERE ((unique_reference_id IS NOT NULL) AND (deleted_at IS NULL));

		INSERT INTO charge_flat_fees (id, namespace, customer_id) VALUES
			('flat-fee-a', 'ns-1', 'customer-a'),
			('deleted-flat-fee-b', 'ns-1', 'customer-b'),
			('other-namespace-c', 'ns-2', 'customer-c'),
			('already-registered-d', 'ns-1', 'customer-d');
		INSERT INTO charge_usage_based (id, namespace, customer_id) VALUES
			('usage-based-b', 'ns-1', 'customer-b');
		INSERT INTO charge_credit_purchases (id, namespace, customer_id) VALUES
			('credit-purchase-a', 'ns-1', 'customer-a');

		INSERT INTO charges (id, namespace, type, customer_id, unique_reference_id, deleted_at, charge_flat_fee_id, charge_usage_based_id, charge_credit_purchase_id) VALUES
			('flat-fee-a', 'ns-1', 'flat_fee', NULL, 'shared', NULL, 'flat-fee-a', NULL, NULL),
			('deleted-flat-fee-b', 'ns-1', 'flat_fee', NULL, 'shared', '2026-12-01T00:00:00Z', 'deleted-flat-fee-b', NULL, NULL),
			('other-namespace-c', 'ns-2', 'flat_fee', NULL, 'shared', NULL, 'other-namespace-c', NULL, NULL),
			('already-registered-d', 'ns-1', 'flat_fee', 'customer-d', 'registered', NULL, 'already-registered-d', NULL, NULL),
			('usage-based-b', 'ns-1', 'usage_based', NULL, 'usage', NULL, NULL, 'usage-based-b', NULL),
			('credit-purchase-a', 'ns-1', 'credit_purchase', NULL, NULL, NULL, NULL, NULL, 'credit-purchase-a');
	`)
	require.NoError(t, err)
}

func readChargeCustomerIDs(t *testing.T, conn *sql.Conn) map[string]string {
	t.Helper()

	// The char(26) column pads short fixture IDs; the text cast drops the padding.
	rows, err := conn.QueryContext(t.Context(), `SELECT id, COALESCE(customer_id::text, '') FROM charges`)
	require.NoError(t, err)
	defer rows.Close()

	customerIDs := map[string]string{}

	for rows.Next() {
		var chargeID, customerID string
		require.NoError(t, rows.Scan(&chargeID, &customerID))

		customerIDs[chargeID] = customerID
	}

	require.NoError(t, rows.Err())

	return customerIDs
}
