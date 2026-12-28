package factoryreport

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/agentarchdev/agentarch/internal/postgres"
)

// handoffLookback is how far before the report window the source reads
// handoff entries so an approval or merge early in the window can still be
// paired with the handoff that parked the card.
const handoffLookback = 30 * 24 * time.Hour

// lessonLookback keeps merged lesson events visible for recurrence even when
// the merge predates the report window (lessons expire within 365 days).
const lessonLookback = 365 * 24 * time.Hour

// PostgresSource reads report inputs from the control plane's runs and
// decisions tables.
type PostgresSource struct {
	db postgres.DB
}

// NewPostgresSource returns a source over the control-plane database.
func NewPostgresSource(db postgres.DB) *PostgresSource {
	return &PostgresSource{db: db}
}

// Snapshot implements Source.
func (s *PostgresSource) Snapshot(ctx context.Context, q Query) (Snapshot, error) {
	if s == nil || s.db == nil {
		return Snapshot{}, fmt.Errorf("factoryreport: database is not configured")
	}
	runs, err := s.runs(ctx, q)
	if err != nil {
		return Snapshot{}, err
	}
	decisions, err := s.decisions(ctx, q)
	if err != nil {
		return Snapshot{}, err
	}
	specialists, err := s.specialists(ctx, q)
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Runs: runs, Decisions: decisions, Specialists: specialists}, nil
}

func (s *PostgresSource) runs(ctx context.Context, q Query) ([]RunSample, error) {
	rows, err := s.db.Query(ctx, `
		SELECT r.run_id, r.workspace_id, r.kind, r.status,
		       COALESCE((r.payload->>'attempt')::int, 0),
		       COALESCE((r.payload->>'pr_update')::boolean, false),
		       COALESCE(r.payload->'verification'->>'result', ''),
		       COALESCE(r.payload->'lessons', '[]'::jsonb),
		       COALESCE(cr.card_key,
		           CASE WHEN r.payload->'external_ref' IS NOT NULL THEN
		               'card-' || r.workspace_id || '-' ||
		               COALESCE(r.payload->'external_ref'->>'board', '') || '-' ||
		               COALESCE(r.payload->'external_ref'->>'item', '')
		           ELSE '' END),
		       COALESCE((r.payload->>'budget_usd')::double precision, 0),
		       r.created_at
		FROM runs r
		LEFT JOIN claim_runs cr ON cr.run_id = r.run_id
		WHERE r.updated_at >= $1 AND r.updated_at < $2
		  AND ($3 = '' OR r.workspace_id = $3)
		ORDER BY r.updated_at, r.run_id`,
		q.Since, q.Until, q.Workspace,
	)
	if err != nil {
		return nil, fmt.Errorf("factoryreport: query runs: %w", err)
	}
	defer rows.Close()

	samples := make([]RunSample, 0)
	for rows.Next() {
		var sample RunSample
		var lessonsJSON []byte
		if err := rows.Scan(
			&sample.RunID, &sample.WorkspaceID, &sample.Kind, &sample.Status,
			&sample.Attempt, &sample.PRUpdate, &sample.VerificationResult, &lessonsJSON,
			&sample.CardKey, &sample.BudgetUSD, &sample.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("factoryreport: scan run: %w", err)
		}
		var refs []struct {
			ID string `json:"id"`
		}
		if len(lessonsJSON) > 0 {
			if err := json.Unmarshal(lessonsJSON, &refs); err != nil {
				return nil, fmt.Errorf("factoryreport: decode run lessons %s: %w", sample.RunID, err)
			}
		}
		for _, ref := range refs {
			if ref.ID != "" {
				sample.LessonIDs = append(sample.LessonIDs, ref.ID)
			}
		}
		samples = append(samples, sample)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("factoryreport: read runs: %w", err)
	}
	return samples, nil
}

func (s *PostgresSource) specialists(ctx context.Context, q Query) ([]SpecialistSample, error) {
	rows, err := s.db.Query(ctx, `
		SELECT wr.id, wr.workspace, wr.workflow, wr.status, wr.created_at,
		       COALESCE(SUM(CASE WHEN d.run_id IS NOT NULL
		           AND COALESCE((d.outcome->>'spend_known')::boolean, false)
		           THEN COALESCE((d.outcome->>'spend_usd')::double precision, 0) ELSE 0 END), 0),
		       COUNT(DISTINCT step.run_id),
		       COUNT(DISTINCT d.run_id) FILTER (
		           WHERE d.run_id IS NOT NULL
		             AND COALESCE((d.outcome->>'spend_known')::boolean, false))
		FROM workflow_results wr
		LEFT JOIN LATERAL (
			SELECT elem->>'run_id' AS run_id
			FROM jsonb_array_elements(COALESCE(wr.result->'steps', '[]'::jsonb)) elem
		) step ON true
		LEFT JOIN decisions d ON d.run_id = step.run_id AND d.kind = 'run_spend_recorded'
		WHERE wr.created_at >= $1 AND wr.created_at < $2
		  AND ($3 = '' OR wr.workspace = $3)
		GROUP BY wr.id, wr.workspace, wr.workflow, wr.status, wr.created_at
		ORDER BY wr.created_at, wr.id`,
		q.Since, q.Until, q.Workspace,
	)
	if err != nil {
		return nil, fmt.Errorf("factoryreport: query specialist results: %w", err)
	}
	defer rows.Close()
	samples := make([]SpecialistSample, 0)
	for rows.Next() {
		var sample SpecialistSample
		var runs, knownRuns int
		if err := rows.Scan(&sample.ID, &sample.Workspace, &sample.Workflow, &sample.Status, &sample.CreatedAt,
			&sample.SpendUSD, &runs, &knownRuns); err != nil {
			return nil, fmt.Errorf("factoryreport: scan specialist result: %w", err)
		}
		sample.SpendKnown = runs > 0 && knownRuns == runs
		samples = append(samples, sample)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("factoryreport: read specialist results: %w", err)
	}
	return samples, nil
}

func (s *PostgresSource) decisions(ctx context.Context, q Query) ([]DecisionSample, error) {
	handoffSince := q.Since.Add(-handoffLookback)
	lessonSince := q.Since.Add(-lessonLookback)
	rows, err := s.db.Query(ctx, `
		SELECT d.id, d.kind, d.occurred_at,
		       COALESCE(d.card_key, ''), COALESCE(d.run_id, ''),
		       COALESCE(d.pull_request_repo, ''), COALESCE(d.pull_request_number, 0),
		       COALESCE(d.pull_request_url, ''),
		       COALESCE(d.outcome::text, '')
		FROM decisions d
		WHERE d.occurred_at < $2
		  AND (
		    (d.kind IN ('stage_started', 'rework_recorded', 'approval_recorded', 'gate_refused', 'gate_escalated', 'card_failed',
		                'run_spend_recorded', 'leader_turn_recorded', 'queue_dispatched', 'rejection_recorded')
		     AND d.occurred_at >= $1)
		    OR (d.kind IN ('handoff_recorded', 'gate_parked') AND d.occurred_at >= $3)
		    OR (d.kind = 'lesson_merged' AND d.occurred_at >= $5)
		  )
		  AND ($4 = '' OR
		       EXISTS (SELECT 1 FROM runs r
		               WHERE r.run_id = d.run_id AND r.workspace_id = $4)
		       OR EXISTS (SELECT 1 FROM claim_runs cr
		                  JOIN runs r ON r.run_id = cr.run_id
		                  WHERE cr.card_key = d.card_key AND r.workspace_id = $4)
		       OR ($4 <> '' AND d.card_key LIKE 'card-' || $4 || '-%')
		       OR ($4 <> '' AND COALESCE(d.outcome->>'workspace', '') = $4))
		ORDER BY d.occurred_at, d.id`,
		q.Since, q.Until, handoffSince, q.Workspace, lessonSince,
	)
	if err != nil {
		return nil, fmt.Errorf("factoryreport: query decisions: %w", err)
	}
	defer rows.Close()

	samples := make([]DecisionSample, 0)
	for rows.Next() {
		var sample DecisionSample
		var outcomeText string
		if err := rows.Scan(
			&sample.ID, &sample.Kind, &sample.OccurredAt,
			&sample.CardKey, &sample.RunID,
			&sample.PullRequestRepo, &sample.PullRequestNumber, &sample.PullRequestURL,
			&outcomeText,
		); err != nil {
			return nil, fmt.Errorf("factoryreport: scan decision: %w", err)
		}
		if outcomeText != "" {
			if err := json.Unmarshal([]byte(outcomeText), &sample.Outcome); err != nil {
				return nil, fmt.Errorf("factoryreport: decode decision %s outcome: %w", sample.ID, err)
			}
		}
		samples = append(samples, sample)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("factoryreport: read decisions: %w", err)
	}
	return samples, nil
}
