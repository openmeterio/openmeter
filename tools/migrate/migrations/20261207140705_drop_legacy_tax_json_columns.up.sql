-- modify "addon_rate_cards" table
ALTER TABLE "addon_rate_cards" DROP COLUMN "tax_config";
-- modify "billing_customer_overrides" table
ALTER TABLE "billing_customer_overrides" DROP COLUMN "invoice_default_tax_config";
-- modify "billing_gathering_invoice_lines" table
ALTER TABLE "billing_gathering_invoice_lines" DROP COLUMN "tax_config";
-- modify "billing_invoice_lines" table
ALTER TABLE "billing_invoice_lines" DROP COLUMN "tax_config";
-- modify "billing_workflow_configs" table
ALTER TABLE "billing_workflow_configs" DROP COLUMN "invoice_default_tax_settings";
-- modify "plan_rate_cards" table
ALTER TABLE "plan_rate_cards" DROP COLUMN "tax_config";
-- modify "subscription_items" table
ALTER TABLE "subscription_items" DROP COLUMN "tax_config";
