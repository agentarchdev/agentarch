CREATE TABLE card_claims (
    card_key text PRIMARY KEY,
    claim_id text NOT NULL,
    card_provider text NOT NULL,
    card_project text NOT NULL,
    card_item text NOT NULL,
    card_url text,
    holder_kind text NOT NULL,
    holder_id text NOT NULL,
    requester_kind text,
    requester_id text,
    requester_login text,
    requester_actor_type text,
    requester_resolution text,
    fencing_token bigint NOT NULL,
    state text NOT NULL CHECK (state IN ('active', 'released', 'expired')),
    acquired_at timestamptz NOT NULL,
    renewed_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    released_at timestamptz
);

CREATE TABLE claim_runs (
    run_id text PRIMARY KEY,
    card_key text NOT NULL REFERENCES card_claims(card_key),
    claim_id text NOT NULL,
    fencing_token bigint NOT NULL,
    stage text,
    role text,
    kind text,
    created_at timestamptz NOT NULL,
    ended_at timestamptz
);

CREATE INDEX claim_runs_card_live ON claim_runs (card_key) WHERE ended_at IS NULL;

CREATE TABLE claim_pull_requests (
    repo text NOT NULL,
    number bigint NOT NULL,
    card_key text NOT NULL REFERENCES card_claims(card_key),
    run_id text NOT NULL,
    url text NOT NULL,
    head_commit text,
    linked_at timestamptz NOT NULL,
    PRIMARY KEY (repo, number)
);

CREATE TABLE card_issues (
    issue_node_id text PRIMARY KEY,
    card_key text NOT NULL REFERENCES card_claims(card_key),
    provider text NOT NULL,
    project text NOT NULL,
    item text NOT NULL,
    repository text,
    issue_url text,
    created_at timestamptz NOT NULL
);
