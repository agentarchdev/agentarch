-- A linked pull request records the server-generated run branch and the
-- original run that opened it. PR feedback requires this positive proof: a
-- fork or branch-collision pull request whose head merely parses as
-- agentarch/run-<id> is not a linked run pull request.
ALTER TABLE claim_pull_requests
    ADD COLUMN branch text NOT NULL DEFAULT '',
    ADD COLUMN original_run_id text NOT NULL DEFAULT '';

CREATE INDEX claim_pull_requests_card ON claim_pull_requests (card_key);
