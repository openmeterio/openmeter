-- modify "rte_credit_balances" table
ALTER TABLE "rte_credit_balances" ADD COLUMN "checkpoints" jsonb NULL;
