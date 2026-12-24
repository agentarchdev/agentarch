-- Admission control counts non-terminal runs for a workspace on every new
-- create; index the live-run filter by workspace and status.
CREATE INDEX runs_workspace_status ON runs (workspace_id, status);
