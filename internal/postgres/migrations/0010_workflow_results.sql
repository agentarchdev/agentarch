-- Bounded results published by team-defined specialist workflows. Rows are
-- immutable: the control plane inserts one per trigger identity and reads them
-- for card comments, PR comments and gate evidence.
CREATE TABLE workflow_results (
    id text PRIMARY KEY,
    workspace text NOT NULL,
    workflow text NOT NULL,
    workflow_version text NOT NULL,
    trigger text NOT NULL,
    trigger_key text NOT NULL,
    card_key text NOT NULL DEFAULT '',
    repository text NOT NULL DEFAULT '',
    pull_request_number integer NOT NULL DEFAULT 0,
    head_sha text NOT NULL DEFAULT '',
    status text NOT NULL CHECK (status IN ('pass', 'fail')),
    result jsonb NOT NULL,
    digest text NOT NULL,
    created_at timestamptz NOT NULL
);

CREATE INDEX workflow_results_card ON workflow_results (card_key, created_at DESC)
    WHERE card_key <> '';
CREATE INDEX workflow_results_head
    ON workflow_results (repository, pull_request_number, head_sha);
