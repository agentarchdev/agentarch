-- Durable platform-hosted runtime builds, their pin proposals, and the
-- single-row platform base state that lets the worker detect a harness base
-- change exactly once.
CREATE TABLE runtime_builds (
    id text PRIMARY KEY,
    idempotency_key text NOT NULL UNIQUE,
    request_hash text NOT NULL,
    content_key text NOT NULL UNIQUE,
    repository text NOT NULL,
    recipe_commit text NOT NULL,
    recipe_path text NOT NULL,
    runtime_name text NOT NULL,
    recipe_digest text NOT NULL,
    recipe_yaml text NOT NULL,
    base_image text NOT NULL,
    base_digest text NOT NULL,
    requested_platforms jsonb NOT NULL DEFAULT '[]'::jsonb,
    trigger text NOT NULL CHECK (trigger IN ('request', 'base_update')),
    previous_base_digest text NOT NULL DEFAULT '',
    requested_by_subject text NOT NULL DEFAULT '',
    requested_by_login text NOT NULL DEFAULT '',
    status text NOT NULL CHECK (status IN ('queued', 'dispatching', 'building', 'pinning', 'succeeded', 'failed', 'canceled')),
    stage text NOT NULL DEFAULT 'queued',
    stage_history jsonb NOT NULL DEFAULT '[]'::jsonb,
    failure_stage text,
    failure_reason text,
    failure_step integer,
    failure_platform text,
    failure_message text,
    image_repository text NOT NULL DEFAULT '',
    image_digest text NOT NULL DEFAULT '',
    platform_digests jsonb NOT NULL DEFAULT '{}'::jsonb,
    image_ref text NOT NULL DEFAULT '',
    provenance_ref text NOT NULL DEFAULT '',
    sbom_ref text NOT NULL DEFAULT '',
    signature_status text NOT NULL DEFAULT '',
    signature_ref text NOT NULL DEFAULT '',
    workflow_run_id bigint,
    workflow_run_url text NOT NULL DEFAULT '',
    workflow_job_id bigint,
    artifact_id bigint,
    dispatch_started_at timestamptz,
    built_at timestamptz,
    poll_after timestamptz,
    poll_failures integer NOT NULL DEFAULT 0,
    lease_owner text NOT NULL DEFAULT '',
    lease_until timestamptz,
    cancel_pending boolean NOT NULL DEFAULT false,
    pin_state text NOT NULL DEFAULT 'none' CHECK (pin_state IN ('none', 'pending', 'open', 'merged', 'superseded', 'failed', 'closed')),
    pin_repository text NOT NULL DEFAULT '',
    pin_branch text NOT NULL DEFAULT '',
    pin_pr_url text NOT NULL DEFAULT '',
    pin_pr_number integer,
    pin_error text NOT NULL DEFAULT '',
    log_text text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    terminal_at timestamptz
);

-- One active build per configuration repository and runtime so the worker
-- serializes dispatch and pin proposals per runtime.
CREATE UNIQUE INDEX runtime_builds_active_runtime
    ON runtime_builds (repository, runtime_name)
    WHERE status IN ('queued', 'dispatching', 'building', 'pinning');

CREATE INDEX runtime_builds_created ON runtime_builds (created_at DESC, id DESC);
CREATE INDEX runtime_builds_runtime_status ON runtime_builds (runtime_name, status);

-- Every Idempotency-Key that resolved to a build, including content-duplicate
-- keys that returned an existing record. A later reuse of any such key with a
-- different request body is a conflict instead of creating a new build.
CREATE TABLE runtime_build_idempotency (
    idempotency_key text PRIMARY KEY,
    build_id text NOT NULL REFERENCES runtime_builds(id) ON DELETE CASCADE,
    request_hash text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX runtime_build_idempotency_build ON runtime_build_idempotency (build_id);

-- Single-row platform harness base state. last_seen_digest is the configured
-- base the last sweep observed; applied_at records when current_base_digest
-- was accepted, so a base change triggers exactly one sweep across restarts.
CREATE TABLE runtime_base_state (
    id boolean PRIMARY KEY DEFAULT true CHECK (id),
    current_base_digest text NOT NULL DEFAULT '',
    last_seen_digest text NOT NULL DEFAULT '',
    applied_at timestamptz,
    sweep_lease_owner text NOT NULL DEFAULT '',
    sweep_lease_until timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now()
);

INSERT INTO runtime_base_state (id) VALUES (true) ON CONFLICT (id) DO NOTHING;
