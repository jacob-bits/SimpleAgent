-- Retention keeps the run header and the billing ledger: the sweeper deletes
-- the event stream, clears the prose columns and stamps swept_at so a detail
-- lookup can answer 410 instead of pretending the run never existed.
ALTER TABLE runs ADD COLUMN swept_at timestamptz;
