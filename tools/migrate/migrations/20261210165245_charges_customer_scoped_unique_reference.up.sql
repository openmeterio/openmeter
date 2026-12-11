-- Deploy order: run this migration only after every running instance writes charges.customer_id,
-- i.e. after the release that contains 20261210164123_charges_customer_id is fully rolled out.
-- An instance of an older release registers charges with customer_id NULL. Rows it writes after
-- the backfill below are not covered by the new index, so the same customer could get the same
-- unique_reference_id on two charge types.
-- drop index "charge_namespace_unique_reference_id" from table: "charges"
DROP INDEX "charge_namespace_unique_reference_id";
-- Copy customer_id from the per-type row each charges row points to. Rows registered since the
-- column exists already carry it and are skipped.
UPDATE "charges" AS charge
SET "customer_id" = flat_fee."customer_id"
FROM "charge_flat_fees" AS flat_fee
WHERE flat_fee."id" = charge."charge_flat_fee_id"
  AND flat_fee."namespace" = charge."namespace"
  AND charge."customer_id" IS NULL;

UPDATE "charges" AS charge
SET "customer_id" = usage_based."customer_id"
FROM "charge_usage_based" AS usage_based
WHERE usage_based."id" = charge."charge_usage_based_id"
  AND usage_based."namespace" = charge."namespace"
  AND charge."customer_id" IS NULL;

UPDATE "charges" AS charge
SET "customer_id" = credit_purchase."customer_id"
FROM "charge_credit_purchases" AS credit_purchase
WHERE credit_purchase."id" = charge."charge_credit_purchase_id"
  AND credit_purchase."namespace" = charge."namespace"
  AND charge."customer_id" IS NULL;
-- create index "charge_namespace_customer_id_unique_reference_id" to table: "charges"
-- The dropped index was unique on a subset of these columns, so existing rows cannot collide.
-- atlas:nolint MF101
CREATE UNIQUE INDEX "charge_namespace_customer_id_unique_reference_id" ON "charges" ("namespace", "customer_id", "unique_reference_id") WHERE ((unique_reference_id IS NOT NULL) AND (deleted_at IS NULL));
