-- The specialist result reconciler scans recent results to heal a missed card
-- signal; index the lookback by creation time.
CREATE INDEX workflow_results_recent ON workflow_results (created_at DESC, id);
