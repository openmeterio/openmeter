-- modify "balance_snapshots" table
ALTER TABLE "balance_snapshots" ADD COLUMN "grant_changes_applied_at_snapshot_time" boolean NULL;
