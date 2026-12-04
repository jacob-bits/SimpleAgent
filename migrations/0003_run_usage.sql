-- Usage is settled once, at the terminal transition. The ledger keeps the
-- billing record; this column keeps the run's own copy for reads.
ALTER TABLE runs ADD COLUMN usage_json jsonb;
