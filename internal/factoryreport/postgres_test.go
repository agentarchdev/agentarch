package factoryreport

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

func TestPostgresSourceReadsRunsDecisionsAndWorkspaceFilter(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	seedRun := func(id, workspace, kind, status string, attempt int, prUpdate bool, result string, lessons []string, updated time.Time) {
		t.Helper()
		payload := map[string]any{
			"id":           id,
			"status":       status,
			"attempt":      attempt,
			"pr_update":    prUpdate,
			"lessons":      lessonRefs(lessons),
			"verification": map[string]any{"result": result},
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal run %s: %v", id, err)
		}
		if _, err := db.Pool.Exec(ctx, `
			INSERT INTO runs (run_id, workspace_id, kind, status, payload, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5::jsonb, $6, $6)`,
			id, workspace, kind, status, string(raw), updated,
		); err != nil {
			t.Fatalf("insert run %s: %v", id, err)
		}
	}
	seedRun("run-1", "ws-1", "coding", "succeeded", 1, false, "", []string{"L-1"}, base.Add(time.Hour))
	seedRun("run-2", "ws-1", "verify", "succeeded", 1, false, "pass", nil, base.Add(2*time.Hour))
	seedRun("run-3", "ws-2", "coding", "failed", 2, false, "", []string{"L-2"}, base.Add(time.Hour))
	seedRun("run-old", "ws-1", "coding", "succeeded", 1, false, "", nil, base.Add(-time.Hour))

	// Card claims and claim_runs give card-only decisions a workspace.
	for _, card := range []struct{ key, runID string }{{"card-a", "run-1"}, {"card-b", "run-2"}} {
		if _, err := db.Pool.Exec(ctx, `
			INSERT INTO card_claims (card_key, claim_id, card_provider, card_project, card_item,
			  holder_kind, holder_id, fencing_token, state, acquired_at, renewed_at, expires_at)
			VALUES ($1, $2, 'github', '1', $1, 'card', $2, 1, 'active', $3, $3, $4)`,
			card.key, "claim-"+card.key, base, base.Add(time.Hour),
		); err != nil {
			t.Fatalf("insert card claim %s: %v", card.key, err)
		}
		if _, err := db.Pool.Exec(ctx, `
			INSERT INTO claim_runs (run_id, card_key, claim_id, fencing_token, stage, role, kind, created_at)
			VALUES ($1, $2, $3, 1, 'Todo', 'implementer', 'coding', $4)`,
			card.runID, card.key, "claim-"+card.key, base,
		); err != nil {
			t.Fatalf("insert claim run %s: %v", card.runID, err)
		}
	}

	store := ledger.New(db.Pool)
	appendEntry := func(entry ledger.Entry) {
		t.Helper()
		if _, err := store.Append(ctx, entry); err != nil {
			t.Fatalf("append decision %s: %v", entry.ID, err)
		}
	}
	appendEntry(ledger.Entry{ID: "stage-1", Kind: "stage_started", OccurredAt: base.Add(time.Minute),
		CardKey: "card-a", RunID: "run-1", Outcome: map[string]any{"attempt": 1}})
	appendEntry(ledger.Entry{ID: "stage-2", Kind: "stage_started", OccurredAt: base.Add(time.Minute),
		CardKey: "card-ws-2-7-PVTI_w2", RunID: "run-3", Outcome: map[string]any{"attempt": 2}})
	appendEntry(ledger.Entry{ID: "rework-1", Kind: "rework_recorded", OccurredAt: base.Add(2 * time.Minute),
		CardKey: "card-b", Outcome: map[string]any{"stopped": false}})
	appendEntry(ledger.Entry{ID: "rework-2", Kind: "rework_recorded", OccurredAt: base.Add(2 * time.Minute),
		CardKey: "card-ws-2-7-PVTI_w2", Outcome: map[string]any{"stopped": true}})
	appendEntry(ledger.Entry{ID: "handoff-gate", Kind: "handoff_recorded", OccurredAt: base.Add(10 * time.Minute),
		CardKey: "card-a", RunID: "run-1", Outcome: map[string]any{"column": "Review"}})
	appendEntry(ledger.Entry{ID: "approval-1", Kind: "approval_recorded", OccurredAt: base.Add(11 * time.Minute),
		CardKey: "card-a", Outcome: map[string]any{"column": "Review"}})
	appendEntry(ledger.Entry{ID: "park-b", Kind: "gate_parked", OccurredAt: base.Add(30 * time.Second),
		CardKey: "card-b", Outcome: map[string]any{"column": "Review", "attempt": 1, "assignee": "alice"}})
	appendEntry(ledger.Entry{ID: "escalate-b", Kind: "gate_escalated", OccurredAt: base.Add(45 * time.Second),
		CardKey: "card-b", Outcome: map[string]any{"column": "Review", "attempt": 1}})
	appendEntry(ledger.Entry{ID: "handoff-pr", Kind: "handoff_recorded", OccurredAt: base.Add(20 * time.Second),
		CardKey: "card-a", RunID: "run-1", PullRequestRepo: "owner/repo", PullRequestNumber: 7,
		Outcome: map[string]any{"column": "Review"}})
	appendEntry(ledger.Entry{ID: "merged-7", Kind: "card_failed", OccurredAt: base.Add(120 * time.Second),
		CardKey: "card-a", RunID: "run-1", PullRequestRepo: "owner/repo", PullRequestNumber: 7,
		Outcome: map[string]any{"reason": "PR was merged"}})
	appendEntry(ledger.Entry{ID: "spend-1", Kind: "run_spend_recorded", OccurredAt: base.Add(90 * time.Second),
		CardKey: "card-a", RunID: "run-1",
		Outcome: map[string]any{"status": "succeeded", "spend_usd": 0.4, "spend_known": true, "spend_source": "key", "budget_usd": 1.0}})
	appendEntry(ledger.Entry{ID: "spend-2", Kind: "run_spend_recorded", OccurredAt: base.Add(90 * time.Second),
		CardKey: "card-b", RunID: "run-2",
		Outcome: map[string]any{"status": "succeeded", "spend_usd": 0.2, "spend_known": true, "spend_source": "key", "budget_usd": 1.0}})
	appendEntry(ledger.Entry{ID: "spend-3", Kind: "run_spend_recorded", OccurredAt: base.Add(90 * time.Second),
		RunID:   "run-3",
		Outcome: map[string]any{"status": "failed", "spend_usd": 0.1, "spend_known": true, "spend_source": "key", "budget_usd": 1.0}})
	appendEntry(ledger.Entry{ID: "leader-spend-a", Kind: "leader_turn_recorded", OccurredAt: base.Add(95 * time.Second),
		CardKey: "card-a", Outcome: map[string]any{"turn": 1, "stage": "intake", "spend_usd": 0.05, "spend_known": true, "spend_source": "spend_log"}})
	appendEntry(ledger.Entry{ID: "leader-spend-b", Kind: "leader_turn_recorded", OccurredAt: base.Add(95 * time.Second),
		CardKey: "card-b", Outcome: map[string]any{"turn": 1, "stage": "intake", "spend_usd": 0.0, "spend_known": true, "spend_source": "key"}})
	appendEntry(ledger.Entry{ID: "queue-1", Kind: "queue_dispatched", OccurredAt: base.Add(100 * time.Second),
		CardKey: "card-a", RunID: "run-1", Outcome: map[string]any{"wait_seconds": 12.5, "status": "pending"}})
	appendEntry(ledger.Entry{ID: "lesson-merge", Kind: "lesson_merged", OccurredAt: base.Add(110 * time.Second),
		PullRequestRepo: "owner/config", PullRequestNumber: 50,
		Outcome: map[string]any{"lesson_id": "L-PGTEST0001", "workspace": "ws-1", "role": "writer", "trigger": "pr_changes_requested"}})
	appendEntry(ledger.Entry{ID: "lesson-recurrence", Kind: "rejection_recorded", OccurredAt: base.Add(130 * time.Second),
		RunID: "run-1", PullRequestRepo: "owner/repo", PullRequestNumber: 9,
		Outcome: map[string]any{"workspace": "ws-1", "role": "writer", "trigger": "pr_changes_requested"}})

	source := NewPostgresSource(db.Pool)
	query := Query{Since: base, Until: base.Add(24 * time.Hour)}
	snapshot, err := source.Snapshot(ctx, query)
	if err != nil {
		t.Fatalf("Snapshot all: %v", err)
	}
	report := Compute(query, snapshot)
	if report.Runs.Total != 3 || report.Cards.Started != 2 || report.Cards.WithRework != 1 {
		t.Fatalf("all-workspace report = %+v", report)
	}
	if report.Verification.Passed != 1 || report.Verification.FirstTryPassed != 1 {
		t.Fatalf("verification = %+v", report.Verification)
	}
	if report.PullRequests.Opened != 1 || report.PullRequests.Merged != 1 ||
		report.PullRequests.MedianOpenToMergeSeconds == nil {
		t.Fatalf("pull requests = %+v", report.PullRequests)
	}
	assertNear(t, "open-to-merge", *report.PullRequests.MedianOpenToMergeSeconds, 100)
	if report.HumanGates.Approvals != 1 || report.HumanGates.MedianWaitSeconds == nil {
		t.Fatalf("human gates = %+v", report.HumanGates)
	}
	assertNear(t, "gate wait", *report.HumanGates.MedianWaitSeconds, 60)
	if report.HumanGates.Pending != 1 || report.HumanGates.Escalations != 1 {
		t.Fatalf("pending gates/escalations = %+v", report.HumanGates)
	}
	assertNear(t, "recorded spend", report.Cost.RecordedUSD, 0.75)
	if len(report.Cost.ByCard) != 2 || report.Cost.ByCard[0].CardKey != "card-a" ||
		report.Cost.ByCard[0].LeaderTurns != 1 || report.Cost.ByCard[0].Runs != 1 ||
		len(report.Cost.ByMergedPR) != 1 {
		t.Fatalf("cost = %+v", report.Cost)
	}
	assertNear(t, "card-a total", report.Cost.ByCard[0].TotalUSD, 0.45)
	assertNear(t, "merged PR total", report.Cost.ByMergedPR[0].TotalUSD, 0.45)
	if report.Queue.Dispatched != 1 || report.Queue.MedianWaitSeconds == nil {
		t.Fatalf("queue = %+v, want one dispatched run", report.Queue)
	}
	assertNear(t, "queue wait", *report.Queue.MedianWaitSeconds, 12.5)
	if report.Lessons.RecurrenceEvents != 1 || len(report.Lessons.Recurrences) != 1 ||
		report.Lessons.Recurrences[0].LessonID != "L-PGTEST0001" {
		t.Fatalf("lesson recurrences = %+v events=%d", report.Lessons.Recurrences, report.Lessons.RecurrenceEvents)
	}

	ws1Query := Query{Workspace: "ws-1", Since: base, Until: base.Add(24 * time.Hour)}
	ws1Snap, err := source.Snapshot(ctx, ws1Query)
	if err != nil {
		t.Fatalf("Snapshot ws-1: %v", err)
	}
	ws1 := Compute(ws1Query, ws1Snap)
	if ws1.Runs.Total != 2 || ws1.Cards.Started != 1 || ws1.Cards.ReworkEvents != 1 || ws1.Cards.ReworkStops != 0 {
		t.Fatalf("ws-1 report = %+v", ws1)
	}
	if ws1.Runs.CodingFirstTryTotal != 1 || ws1.Verification.Passed != 1 {
		t.Fatalf("ws-1 runs/verification = %+v %+v", ws1.Runs, ws1.Verification)
	}
	if ws1.HumanGates.Approvals != 1 || ws1.PullRequests.Merged != 1 {
		t.Fatalf("ws-1 gates/pull requests = %+v %+v", ws1.HumanGates, ws1.PullRequests)
	}
	assertNear(t, "ws-1 recorded spend", ws1.Cost.RecordedUSD, 0.65)
	if len(ws1.Cost.ByCard) != 2 || ws1.Cost.ByCard[0].CardKey != "card-a" ||
		ws1.Cost.ByCard[1].CardKey != "card-b" {
		t.Fatalf("ws-1 cost cards = %+v", ws1.Cost.ByCard)
	}

	ws2Query := Query{Workspace: "ws-2", Since: base, Until: base.Add(24 * time.Hour)}
	ws2Snap, err := source.Snapshot(ctx, ws2Query)
	if err != nil {
		t.Fatalf("Snapshot ws-2: %v", err)
	}
	ws2 := Compute(ws2Query, ws2Snap)
	if ws2.Runs.Total != 1 || ws2.Cards.Started != 1 || ws2.Cards.ReworkStops != 1 || ws2.Cards.ReworkEvents != 0 {
		t.Fatalf("ws-2 report = %+v", ws2)
	}
	if ws2.Verification.Total != 0 || ws2.PullRequests.Opened != 0 || ws2.HumanGates.Approvals != 0 {
		t.Fatalf("ws-2 leaked other-workspace decisions: %+v", ws2)
	}
	assertNear(t, "ws-2 recorded spend", ws2.Cost.RecordedUSD, 0.1)
	if len(ws2.Cost.ByCard) != 0 {
		t.Fatalf("ws-2 leaked other-workspace card cost: %+v", ws2.Cost.ByCard)
	}
}

func lessonRefs(ids []string) []map[string]any {
	if len(ids) == 0 {
		return nil
	}
	refs := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		refs = append(refs, map[string]any{"id": id, "digest": "d-" + id, "source_url": "https://example.invalid/" + id})
	}
	return refs
}

func TestPostgresSourceReadsSpecialistResults(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO workflow_results (
			id, workspace, workflow, workflow_version, trigger, trigger_key,
			status, result, digest, created_at
		) VALUES
			('spec-1', 'ws-1', 'security-review', 'v1', 'column', 'review/1', 'pass', '{}'::jsonb, 'd1', $1),
			('spec-2', 'ws-2', 'security-review', 'v1', 'column', 'review/1', 'fail', '{}'::jsonb, 'd2', $1),
			('spec-old', 'ws-1', 'security-review', 'v1', 'column', 'review/1', 'pass', '{}'::jsonb, 'd3', $2)`,
		base.Add(time.Hour), base.Add(-time.Hour),
	); err != nil {
		t.Fatalf("insert specialist results: %v", err)
	}
	source := NewPostgresSource(db.Pool)
	snapshot, err := source.Snapshot(ctx, Query{Workspace: "ws-1", Since: base, Until: base.Add(24 * time.Hour)})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snapshot.Specialists) != 1 || snapshot.Specialists[0].ID != "spec-1" ||
		snapshot.Specialists[0].Workflow != "security-review" || snapshot.Specialists[0].Status != "pass" {
		t.Fatalf("specialists = %+v", snapshot.Specialists)
	}
}
