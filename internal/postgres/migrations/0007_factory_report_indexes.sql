-- Read-side indexes for the factory outcome scoreboard. The report scans runs
-- by update time and decisions by occurrence time, and resolves card-only
-- decisions' workspace through claim_runs.
CREATE INDEX decisions_occurred ON decisions (occurred_at, kind);
CREATE INDEX runs_updated ON runs (updated_at);
CREATE INDEX claim_runs_card_run ON claim_runs (card_key, run_id);
