-- Observed check_run status per repository, head commit, and check name. The
-- required-check readiness report reads the latest row for each required name;
-- check_run deliveries may arrive with or without a pull request link.
CREATE TABLE check_statuses (
    repository text NOT NULL,
    head_sha text NOT NULL,
    name text NOT NULL,
    status text NOT NULL,
    conclusion text NOT NULL DEFAULT '',
    app text NOT NULL DEFAULT '',
    observed_at timestamptz NOT NULL,
    delivery_id text NOT NULL DEFAULT '',
    PRIMARY KEY (repository, head_sha, name)
);

CREATE INDEX check_statuses_head ON check_statuses (repository, head_sha);
