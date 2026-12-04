-- Phase 2 schema: runs, their event stream, tool audit, usage ledger and
-- idempotency keys. The event stream is the source of truth; runs is the
-- materialised current state.

CREATE TABLE runs (
    id               text PRIMARY KEY,
    tenant_id        text NOT NULL,
    principal_user   text NOT NULL DEFAULT '',
    principal_scopes jsonb NOT NULL DEFAULT '[]'::jsonb,
    status           text NOT NULL,
    question         text NOT NULL DEFAULT '',
    answer           text NOT NULL DEFAULT '',
    stop_reason      text NOT NULL DEFAULT '',
    steps            integer NOT NULL DEFAULT 0,
    duration_ms      bigint NOT NULL DEFAULT 0,
    failure_code     text NOT NULL DEFAULT '',
    failure_message  text NOT NULL DEFAULT '',
    worker_id        text NOT NULL DEFAULT '',
    heartbeat_at     timestamptz,
    created_at       timestamptz NOT NULL,
    started_at       timestamptz,
    finished_at      timestamptz
);

CREATE INDEX runs_queue_idx ON runs (created_at) WHERE status = 'queued';
CREATE INDEX runs_tenant_idx ON runs (tenant_id, created_at DESC);

CREATE TABLE run_events (
    run_id  text NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
    seq     bigint NOT NULL,
    at      timestamptz NOT NULL,
    kind    text NOT NULL,
    payload jsonb NOT NULL,
    PRIMARY KEY (run_id, seq)
);

CREATE TABLE tool_invocations (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id       text NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
    step         integer NOT NULL,
    tool         text NOT NULL,
    input_digest text NOT NULL,
    status       text NOT NULL,
    duration_ms  integer NOT NULL DEFAULT 0,
    cost_fen     bigint NOT NULL DEFAULT 0,
    error_code   text NOT NULL DEFAULT '',
    at           timestamptz NOT NULL
);

-- No foreign key on purpose: billing rows outlive the runs they describe.
CREATE TABLE usage_ledger (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id  text NOT NULL,
    run_id     text NOT NULL,
    kind       text NOT NULL,
    entry_type text NOT NULL DEFAULT 'settle',
    quantity   bigint NOT NULL,
    unit       text NOT NULL,
    cost_fen   bigint NOT NULL DEFAULT 0,
    at         timestamptz NOT NULL
);

CREATE INDEX usage_ledger_tenant_idx ON usage_ledger (tenant_id, at);

CREATE TABLE idempotency_keys (
    tenant_id    text NOT NULL,
    key          text NOT NULL,
    request_hash text NOT NULL,
    run_id       text NOT NULL,
    created_at   timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, key)
);
