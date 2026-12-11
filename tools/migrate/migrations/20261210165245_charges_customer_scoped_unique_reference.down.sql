-- reverse: create index "charge_namespace_customer_id_unique_reference_id" to table: "charges"
DROP INDEX "charge_namespace_customer_id_unique_reference_id";
-- reverse: drop index "charge_namespace_unique_reference_id" from table: "charges"
CREATE UNIQUE INDEX "charge_namespace_unique_reference_id" ON "charges" ("namespace", "unique_reference_id") WHERE ((unique_reference_id IS NOT NULL) AND (deleted_at IS NULL));
