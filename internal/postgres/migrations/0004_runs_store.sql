-- Durable run records, virtual-key associations, idempotency outcomes, and
-- cross-replica create leases. The run payload carries the full record as
-- JSON; the key lives in a separate table so read queries never select it.
CREATE TABLE runs (
    run_id text PRIMARY KEY,
    workspace_id text NOT NULL,
    kind text NOT NULL DEFAULT '',
    status text NOT NULL,
    payload jsonb NOT NULL,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL
);

CREATE INDEX runs_workspace_kind ON runs (workspace_id, kind);

CREATE TABLE run_keys (
    run_id text PRIMARY KEY REFERENCES runs(run_id) ON DELETE CASCADE,
    key text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- One row per Idempotency-Key. A pending row reserves the key before the
-- virtual key is minted; a complete row records the stored outcome. The
-- owner_token and lease_expires_at let a later replica take over a pending
-- reservation left behind by a crashed process.
CREATE TABLE run_idempotency (
    idempotency_key text PRIMARY KEY,
    request_hash text NOT NULL,
    run_id text NOT NULL,
    state text NOT NULL CHECK (state IN ('pending', 'complete')),
    owner_token text,
    lease_expires_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX run_idempotency_run ON run_idempotency (run_id);

-- Short-lived database lease locks that serialize run creation across API
-- replicas: one key per Idempotency-Key and one per coding workspace. Rows
-- are deleted on release and taken over once their lease expires.
CREATE TABLE run_create_locks (
    lock_key text PRIMARY KEY,
    owner_token text NOT NULL,
    expires_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);
