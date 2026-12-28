-- Specialist results can request the existing bounded PR-feedback follow-up;
-- keep the linked branch and implementing run id on the immutable result.
ALTER TABLE workflow_results
    ADD COLUMN branch text NOT NULL DEFAULT '',
    ADD COLUMN original_run_id text NOT NULL DEFAULT '';
