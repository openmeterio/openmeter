-- reverse: modify "subscription_items" table
ALTER TABLE "subscription_items" ADD COLUMN "tax_config" jsonb NULL;
-- reverse: modify "plan_rate_cards" table
ALTER TABLE "plan_rate_cards" ADD COLUMN "tax_config" jsonb NULL;
-- reverse: modify "billing_workflow_configs" table
ALTER TABLE "billing_workflow_configs" ADD COLUMN "invoice_default_tax_settings" jsonb NULL;
-- reverse: modify "billing_invoice_lines" table
ALTER TABLE "billing_invoice_lines" ADD COLUMN "tax_config" jsonb NULL;
-- reverse: modify "billing_gathering_invoice_lines" table
ALTER TABLE "billing_gathering_invoice_lines" ADD COLUMN "tax_config" jsonb NULL;
-- reverse: modify "billing_customer_overrides" table
ALTER TABLE "billing_customer_overrides" ADD COLUMN "invoice_default_tax_config" jsonb NULL;
-- reverse: modify "addon_rate_cards" table
ALTER TABLE "addon_rate_cards" ADD COLUMN "tax_config" jsonb NULL;
