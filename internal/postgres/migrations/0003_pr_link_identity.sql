-- A linked pull request records the server-generated run branch and the
-- original run that opened it. PR feedback requires this positive proof: a
-- fork or branch-collision pull request whose head merely parses as
-- agentarch/run-<id> is not a linked run pull request.
ALTER TABLE claim_pull_requests
    ADD COLUMN branch text NOT NULL DEFAULT '',
    ADD COLUMN original_run_id text NOT NULL DEFAULT '';

-- Existing links predate the recorded branch/original-run identity. Every
-- linked run opened its pull request from the server-generated
-- agentarch/run-<run_id> branch, so backfill that identity in place; upgrades
-- keep resolving pre-existing linked pull requests instead of ignoring them.
UPDATE claim_pull_requests
SET original_run_id = run_id,
    branch = 'agentarch/run-' || run_id
WHERE original_run_id = '' OR branch = '';

CREATE INDEX claim_pull_requests_card ON claim_pull_requests (card_key);
