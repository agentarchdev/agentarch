CREATE TABLE decisions (
    id text PRIMARY KEY,
    kind text NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    occurred_at timestamptz NOT NULL,
    card_key text,
    card_provider text,
    card_project text,
    card_item text,
    run_id text,
    pull_request_repo text,
    pull_request_number bigint,
    pull_request_url text,
    actor_kind text,
    actor_id text,
    actor_login text,
    actor_type text,
    actor_resolution text,
    outcome jsonb,
    why text,
    options jsonb,
    source_delivery_id text,
    source_run_id text,
    source_turn_id text,
    digest text NOT NULL
);

CREATE INDEX decisions_card_recorded ON decisions (card_key, recorded_at);
CREATE INDEX decisions_run_recorded ON decisions (run_id, recorded_at);
CREATE INDEX decisions_pull_request_recorded ON decisions (pull_request_repo, pull_request_number, recorded_at);
