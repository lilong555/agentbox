CREATE TABLE IF NOT EXISTS tasks (
    id text PRIMARY KEY,
    subject text NOT NULL,
    dataset text NOT NULL,
    token_hash text NOT NULL,
    policy_hash text NOT NULL,
    input_hash text NOT NULL,
    expires_at timestamptz NOT NULL,
    state text NOT NULL CHECK (state IN ('open','verified','pending','approved','rejected','revoked')),
    report bytea,
    report_digest text NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS tool_calls (
    operation_id text PRIMARY KEY,
    task_id text NOT NULL REFERENCES tasks(id),
    tool_call_id text NOT NULL,
    tool text NOT NULL,
    args_hash text NOT NULL,
    attempt integer NOT NULL DEFAULT 1,
    started_at timestamptz NOT NULL DEFAULT now(),
    sandbox_id text NOT NULL DEFAULT '',
    session_id text NOT NULL DEFAULT '',
    exit_reason text NOT NULL DEFAULT '',
    http_status integer NOT NULL DEFAULT 0,
    result bytea,
    UNIQUE (task_id,tool_call_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS active_tool_per_task ON tool_calls(task_id) WHERE http_status=0;
CREATE TABLE IF NOT EXISTS task_audit (
    id bigserial PRIMARY KEY,
    task_id text NOT NULL REFERENCES tasks(id),
    created_at timestamptz NOT NULL DEFAULT now(),
    actor text NOT NULL,
    action text NOT NULL,
    detail text NOT NULL
);
CREATE TABLE IF NOT EXISTS delivery_outbox (
    delivery_id text PRIMARY KEY,
    task_id text NOT NULL UNIQUE REFERENCES tasks(id),
    digest text NOT NULL,
    state text NOT NULL CHECK (state IN ('queued','sending','outcome_unknown','sent','blocked')),
    claimed_at timestamptz,
    receipt text NOT NULL DEFAULT ''
);
