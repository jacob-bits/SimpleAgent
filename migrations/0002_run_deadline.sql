-- A queued run that waits too long is not worth executing: the claim path
-- compares deadline_at with now() and closes the run instead of running it.
ALTER TABLE runs ADD COLUMN deadline_at timestamptz NOT NULL DEFAULT now() + interval '600 seconds';
