package factoryreport

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
)

func TestComputeBuildsScoreboardFromStoredFacts(t *testing.T) {
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	q := Query{Since: base, Until: base.Add(24 * time.Hour)}
	snapshot := Snapshot{
		Runs: []RunSample{
			{RunID: "coding-1", Kind: "coding", Status: "succeeded", Attempt: 1, LessonIDs: []string{"L-1", "L-2"}},
			{RunID: "coding-2", Kind: "coding", Status: "failed", Attempt: 1, LessonIDs: []string{"L-2"}},
			{RunID: "coding-3", Kind: "coding", Status: "succeeded", Attempt: 2},
			{RunID: "coding-4", Kind: "coding", Status: "succeeded", Attempt: 1, PRUpdate: true},
			{RunID: "coding-pending", Kind: "coding", Status: "running", Attempt: 1},
			{RunID: "verify-1", Kind: "verify", Status: "succeeded", Attempt: 1, VerificationResult: "pass"},
			{RunID: "verify-2", Kind: "verify", Status: "failed", Attempt: 1, VerificationResult: "fail"},
			{RunID: "verify-3", Kind: "verify", Status: "failed", Attempt: 2, VerificationResult: "fail"},
			{RunID: "verify-pending", Kind: "verify", Status: "running", Attempt: 1},
		},
		Decisions: []DecisionSample{
			{ID: "s-a", Kind: "stage_started", OccurredAt: base.Add(time.Minute), CardKey: "card-a", Outcome: map[string]any{"attempt": float64(1)}},
			{ID: "s-b", Kind: "stage_started", OccurredAt: base.Add(time.Minute), CardKey: "card-b", Outcome: map[string]any{"attempt": float64(2)}},
			{ID: "r-b", Kind: "rework_recorded", OccurredAt: base.Add(2 * time.Minute), CardKey: "card-b", Outcome: map[string]any{"stopped": false}},
			{ID: "r-c", Kind: "rework_recorded", OccurredAt: base.Add(3 * time.Minute), CardKey: "card-c", Outcome: map[string]any{"stopped": true}},

			{ID: "h-a", Kind: "handoff_recorded", OccurredAt: base.Add(10 * time.Second), CardKey: "card-a", Outcome: map[string]any{"column": "Review"}},
			{ID: "a-a", Kind: "approval_recorded", OccurredAt: base.Add(70 * time.Second), CardKey: "card-a", Outcome: map[string]any{"column": "Review"}},
			{ID: "h-b", Kind: "handoff_recorded", OccurredAt: base.Add(10 * time.Second), CardKey: "card-b", Outcome: map[string]any{"column": "Review"}},
			{ID: "a-b", Kind: "approval_recorded", OccurredAt: base.Add(130 * time.Second), CardKey: "card-b", Outcome: map[string]any{"column": "Review"}},
			{ID: "refused", Kind: "gate_refused", OccurredAt: base.Add(2 * time.Minute), CardKey: "card-b"},

			{ID: "open-1", Kind: "handoff_recorded", OccurredAt: base.Add(10 * time.Second), CardKey: "card-a",
				PullRequestRepo: "Owner/Repo", PullRequestNumber: 1, Outcome: map[string]any{"column": "Review"}},
			{ID: "open-1-followup", Kind: "handoff_recorded", OccurredAt: base.Add(20 * time.Second), CardKey: "card-a",
				PullRequestRepo: "Owner/Repo", PullRequestNumber: 1, Outcome: map[string]any{"column": "Review"}},
			{ID: "open-2", Kind: "handoff_recorded", OccurredAt: base.Add(30 * time.Second), CardKey: "card-a",
				PullRequestRepo: "owner/repo", PullRequestNumber: 2, Outcome: map[string]any{"column": "Review"}},
			{ID: "closed-2", Kind: "card_failed", OccurredAt: base.Add(5 * time.Minute), CardKey: "card-a",
				PullRequestRepo: "owner/repo", PullRequestNumber: 2, Outcome: map[string]any{"reason": "other reason"}},
			{ID: "open-3-before", Kind: "handoff_recorded", OccurredAt: base.Add(-time.Hour), CardKey: "card-b",
				PullRequestRepo: "owner/repo", PullRequestNumber: 3, Outcome: map[string]any{"column": "Review"}},
			{ID: "merge-1", Kind: "card_failed", OccurredAt: base.Add(110 * time.Second), CardKey: "card-a",
				PullRequestRepo: "owner/repo", PullRequestNumber: 1, Outcome: map[string]any{"reason": "PR was merged"}},
			{ID: "merge-3", Kind: "card_failed", OccurredAt: base.Add(60 * time.Second), CardKey: "card-b",
				PullRequestRepo: "owner/repo", PullRequestNumber: 3, Outcome: map[string]any{"reason": "PR was merged"}},
		},
	}

	report := Compute(q, snapshot)

	if report.Runs.Total != 9 {
		t.Fatalf("runs total = %d, want 9", report.Runs.Total)
	}
	if report.Runs.ByKind["coding"] != 5 || report.Runs.ByKind["verify"] != 4 {
		t.Fatalf("by kind = %v", report.Runs.ByKind)
	}
	if report.Runs.CodingFirstTryTotal != 2 || report.Runs.CodingFirstTrySucceeded != 1 {
		t.Fatalf("coding first try = %d/%d, want 1/2", report.Runs.CodingFirstTrySucceeded, report.Runs.CodingFirstTryTotal)
	}
	assertNear(t, "coding first-try rate", report.Runs.CodingFirstTrySuccessRate, 0.5)
	if report.Runs.FollowUpRuns != 1 {
		t.Fatalf("follow-up runs = %d, want 1", report.Runs.FollowUpRuns)
	}
	if report.Cards.Started != 2 || report.Cards.WithRework != 1 || report.Cards.ReworkEvents != 1 || report.Cards.ReworkStops != 1 {
		t.Fatalf("cards = %+v", report.Cards)
	}
	assertNear(t, "rework rate", report.Cards.ReworkRate, 0.5)
	assertNear(t, "mean attempts", report.Cards.MeanAttempts, 1.5)
	if report.Verification.Total != 4 || report.Verification.Passed != 1 || report.Verification.Failed != 2 || report.Verification.Pending != 1 {
		t.Fatalf("verification = %+v", report.Verification)
	}
	assertNear(t, "verification pass rate", report.Verification.PassRate, 1.0/3.0)
	if report.Verification.FirstTryTotal != 2 || report.Verification.FirstTryPassed != 1 {
		t.Fatalf("verification first try = %d/%d, want 1/2", report.Verification.FirstTryPassed, report.Verification.FirstTryTotal)
	}
	assertNear(t, "verification first-try rate", report.Verification.FirstTryPassRate, 0.5)
	if report.PullRequests.Opened != 2 || report.PullRequests.Merged != 2 {
		t.Fatalf("pull requests = %+v", report.PullRequests)
	}
	if report.PullRequests.MedianOpenToMergeSeconds == nil {
		t.Fatal("median open-to-merge is nil, want a median")
	}
	// PR 1 took 100s; PR 3 opened before the window at -1h and merged at +60s,
	// so its duration is 3660s. The median of the two is 1880s.
	assertNear(t, "median open-to-merge", *report.PullRequests.MedianOpenToMergeSeconds, 1880)
	if report.HumanGates.Approvals != 2 || report.HumanGates.Refusals != 1 {
		t.Fatalf("human gates = %+v", report.HumanGates)
	}
	if report.HumanGates.MedianWaitSeconds == nil {
		t.Fatal("median gate wait is nil, want a median")
	}
	// Card A's latest handoff into Review before its 70s approval is the PR
	// handoff at 30s, so its wait is 40s; card B's is 120s. Median 80s.
	assertNear(t, "median gate wait", *report.HumanGates.MedianWaitSeconds, 80)
	if report.Lessons.CitedRuns != 2 || report.Lessons.Citations != 3 || report.Lessons.Unique != 2 {
		t.Fatalf("lessons = %+v", report.Lessons)
	}
	if report.Lessons.ByLesson["L-1"] != 1 || report.Lessons.ByLesson["L-2"] != 2 {
		t.Fatalf("lesson by_lesson = %+v, want L-1:1 L-2:2", report.Lessons.ByLesson)
	}
}

func TestComputeEmptySnapshotOmitsMediansAndReportsZeroRates(t *testing.T) {
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	report := Compute(Query{Since: base, Until: base.Add(time.Hour)}, Snapshot{})
	if report.Runs.Total != 0 || report.Cards.Started != 0 || report.Verification.Total != 0 {
		t.Fatalf("empty report carried counts: %+v", report)
	}
	if report.PullRequests.MedianOpenToMergeSeconds != nil || report.HumanGates.MedianWaitSeconds != nil {
		t.Fatal("empty report carried a median")
	}
	for name, value := range report.MetricValues() {
		if value != 0 {
			t.Fatalf("empty metric %q = %v, want 0", name, value)
		}
	}
}

func TestQueryNormalizeDefaultsAndRejectsInvertedWindow(t *testing.T) {
	now := time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC)
	q, err := (Query{Workspace: "  ws-1 "}).Normalize(now)
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if q.Workspace != "ws-1" || !q.Until.Equal(now) || !q.Since.Equal(now.Add(-DefaultWindow)) {
		t.Fatalf("normalized = %+v", q)
	}
	_, err = (Query{Since: now, Until: now.Add(-time.Minute)}).Normalize(now)
	if !errors.Is(err, ErrInvalidWindow) {
		t.Fatalf("inverted window error = %v, want ErrInvalidWindow", err)
	}
}

func TestServiceUsesClockAndSourceErrors(t *testing.T) {
	now := time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC)
	source := &fakeSource{}
	service := &Service{Source: source, Now: func() time.Time { return now }}
	report, err := service.Report(context.Background(), Query{})
	if err != nil {
		t.Fatalf("Report: %v", err)
	}
	if !source.q.Since.Equal(now.Add(-DefaultWindow)) || !source.q.Until.Equal(now) {
		t.Fatalf("source query = %+v", source.q)
	}
	if !report.Since.Equal(now.Add(-DefaultWindow)) || report.Runs.Total != 1 {
		t.Fatalf("report = %+v", report)
	}
	source.err = errors.New("boom")
	if _, err := service.Report(context.Background(), Query{}); err == nil {
		t.Fatal("source error was not returned")
	}
	if _, err := (&Service{}).Report(context.Background(), Query{}); err == nil {
		t.Fatal("missing source was not refused")
	}
}

type fakeSource struct {
	q   Query
	err error
}

func (f *fakeSource) Snapshot(_ context.Context, q Query) (Snapshot, error) {
	f.q = q
	if f.err != nil {
		return Snapshot{}, f.err
	}
	return Snapshot{Runs: []RunSample{{RunID: "run-1", Kind: "shell", Status: "succeeded"}}}, nil
}

func assertNear(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("%s = %v, want %v", name, got, want)
	}
}

func TestComputeCostRollsUpRunsCardsLeaderTurnsAndMergedPRs(t *testing.T) {
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	q := Query{Since: base, Until: base.Add(24 * time.Hour)}
	snapshot := Snapshot{
		Runs: []RunSample{
			{RunID: "run-1", Kind: "coding", Status: "succeeded", CardKey: "card-a", BudgetUSD: 2},
			{RunID: "run-2", Kind: "coding", Status: "succeeded", CardKey: "card-a", BudgetUSD: 1},
			{RunID: "run-3", Kind: "shell", Status: "succeeded", BudgetUSD: 1},
			{RunID: "run-4", Kind: "verify", Status: "failed", CardKey: "card-b", BudgetUSD: 1.5},
			{RunID: "run-pending", Kind: "coding", Status: "pending", CardKey: "card-a", BudgetUSD: 1},
		},
		Decisions: []DecisionSample{
			{ID: "run:run-1:spend", Kind: "run_spend_recorded", OccurredAt: base.Add(time.Minute),
				CardKey: "card-a", RunID: "run-1",
				Outcome: map[string]any{"status": "succeeded", "spend_usd": 0.4, "spend_known": true, "spend_source": "key", "budget_usd": 2.0}},
			{ID: "run:run-2:spend", Kind: "run_spend_recorded", OccurredAt: base.Add(time.Minute),
				CardKey: "card-a", RunID: "run-2",
				Outcome: map[string]any{"status": "succeeded", "spend_usd": 0.2, "spend_known": true, "spend_source": "key"}},
			{ID: "run:run-3:spend", Kind: "run_spend_recorded", OccurredAt: base.Add(time.Minute),
				RunID:   "run-3",
				Outcome: map[string]any{"status": "succeeded", "spend_usd": 0.0, "spend_known": false, "spend_source": "missing_key"}},
			{ID: "leader-turn:card-a:1", Kind: "leader_turn_recorded", OccurredAt: base.Add(2 * time.Minute),
				CardKey: "card-a",
				Outcome: map[string]any{"turn": 1.0, "stage": "intake", "spend_usd": 0.05, "spend_known": true, "spend_source": "key"}},
			{ID: "leader-turn:card-b:1", Kind: "leader_turn_recorded", OccurredAt: base.Add(2 * time.Minute),
				CardKey: "card-b",
				Outcome: map[string]any{"turn": 2.0, "stage": "intake", "spend_usd": 0.02, "spend_known": false, "spend_source": "spend_log"}},
			{ID: "open-1", Kind: "handoff_recorded", OccurredAt: base.Add(3 * time.Minute),
				CardKey: "card-a", RunID: "run-1", PullRequestRepo: "owner/repo", PullRequestNumber: 7,
				Outcome: map[string]any{"column": "Review"}},
			{ID: "merge-7", Kind: "card_failed", OccurredAt: base.Add(10 * time.Minute),
				CardKey: "card-a", RunID: "run-1", PullRequestRepo: "owner/repo", PullRequestNumber: 7,
				Outcome: map[string]any{"reason": "PR was merged"}},
		},
	}

	report := Compute(q, snapshot)
	cost := report.Cost
	assertNear(t, "recorded USD", cost.RecordedUSD, 0.65)
	assertNear(t, "budgeted USD", cost.BudgetedUSD, 5.5)
	if cost.KnownRuns != 2 || cost.NotReportedRuns != 2 ||
		cost.KnownLeaderTurns != 1 || cost.NotReportedLeaderTurns != 1 {
		t.Fatalf("cost counts = %+v", cost)
	}
	if len(cost.ByRun) != 4 {
		t.Fatalf("by_run = %+v, want four terminal runs", cost.ByRun)
	}
	if cost.ByRun[0].RunID != "run-1" || !cost.ByRun[0].SpendKnown || cost.ByRun[0].SpendUSD != 0.4 ||
		cost.ByRun[0].SpendSource != "key" || cost.ByRun[0].CardKey != "card-a" {
		t.Fatalf("run-1 cost = %+v", cost.ByRun[0])
	}
	if cost.ByRun[2].RunID != "run-3" || cost.ByRun[2].SpendKnown {
		t.Fatalf("run-3 cost = %+v, want unreported spend", cost.ByRun[2])
	}
	if len(cost.ByCard) != 2 {
		t.Fatalf("by_card = %+v, want two cards", cost.ByCard)
	}
	cardA := cost.ByCard[0]
	if cardA.CardKey != "card-a" || cardA.Runs != 2 || cardA.LeaderTurns != 1 || !cardA.SpendKnown {
		t.Fatalf("card-a cost = %+v", cardA)
	}
	assertNear(t, "card-a run spend", cardA.RunSpendUSD, 0.6)
	assertNear(t, "card-a leader spend", cardA.LeaderSpendUSD, 0.05)
	assertNear(t, "card-a total", cardA.TotalUSD, 0.65)
	cardB := cost.ByCard[1]
	if cardB.CardKey != "card-b" || cardB.Runs != 1 || cardB.LeaderTurns != 1 ||
		cardB.TotalUSD != 0 || cardB.SpendKnown {
		t.Fatalf("card-b cost = %+v, want unknown spend surfaced", cardB)
	}
	if len(cost.ByMergedPR) != 1 {
		t.Fatalf("by_merged_pr = %+v, want one merged PR", cost.ByMergedPR)
	}
	merged := cost.ByMergedPR[0]
	if merged.Repository != "owner/repo" || merged.Number != 7 || merged.CardKey != "card-a" || !merged.SpendKnown {
		t.Fatalf("merged PR cost = %+v", merged)
	}
	assertNear(t, "merged PR total", merged.TotalUSD, 0.65)
	if cost.CostPerMergedPRUSD == nil {
		t.Fatal("cost per merged PR is nil, want 0.65")
	}
	assertNear(t, "cost per merged PR", *cost.CostPerMergedPRUSD, 0.65)
	if len(cost.SpendNotReported) != 3 {
		t.Fatalf("spend_not_reported = %+v, want three rows", cost.SpendNotReported)
	}
	for _, row := range cost.SpendNotReported {
		if row.Note != "spend not yet reported" {
			t.Fatalf("unreported row note = %q", row.Note)
		}
	}
	values := report.MetricValues()
	assertNear(t, "recorded metric", values["cost_recorded_usd"], 0.65)
	assertNear(t, "not reported metric", values["cost_not_reported_rows"], 3)
	assertNear(t, "per merged PR metric", values["cost_per_merged_pr_usd"], 0.65)
}

func TestComputeCostPerMergedPROmitsAverageWhenAnySpendIsUnreported(t *testing.T) {
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	q := Query{Since: base, Until: base.Add(time.Hour)}
	snapshot := Snapshot{
		Runs: []RunSample{{RunID: "run-1", Kind: "coding", Status: "failed", CardKey: "card-a", BudgetUSD: 1}},
		Decisions: []DecisionSample{
			{ID: "merge", Kind: "card_failed", OccurredAt: base.Add(time.Minute),
				CardKey: "card-a", RunID: "run-1", PullRequestRepo: "owner/repo", PullRequestNumber: 9,
				Outcome: map[string]any{"reason": "PR was merged"}},
		},
	}
	report := Compute(q, snapshot)
	if len(report.Cost.ByMergedPR) != 1 || report.Cost.ByMergedPR[0].SpendKnown {
		t.Fatalf("merged PR = %+v, want unknown spend surfaced", report.Cost.ByMergedPR)
	}
	if report.Cost.CostPerMergedPRUSD != nil {
		t.Fatalf("cost per merged PR = %v, want omitted while spend is unreported", *report.Cost.CostPerMergedPRUSD)
	}
}

func TestComputeQueueReportsDepthDispatchedAndWait(t *testing.T) {
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	q := Query{Since: base, Until: base.Add(2 * time.Hour)}
	snapshot := Snapshot{
		Runs: []RunSample{
			{RunID: "run-queued", Kind: "coding", Status: "queued", CreatedAt: base.Add(time.Hour)},
			{RunID: "run-running", Kind: "coding", Status: "running", CreatedAt: base.Add(30 * time.Minute)},
		},
		Decisions: []DecisionSample{
			{ID: "dispatch-1", Kind: "queue_dispatched", OccurredAt: base.Add(30 * time.Second), RunID: "run-1",
				Outcome: map[string]any{"wait_seconds": 45.0, "status": "pending"}},
			{ID: "dispatch-old", Kind: "queue_dispatched", OccurredAt: base.Add(-time.Minute), RunID: "run-old",
				Outcome: map[string]any{"wait_seconds": 5.0, "status": "pending"}},
		},
	}
	report := Compute(q, snapshot)
	if report.Queue.Queued != 1 || report.Queue.Dispatched != 1 {
		t.Fatalf("queue = %+v, want one queued and one dispatched", report.Queue)
	}
	if report.Queue.MedianWaitSeconds == nil {
		t.Fatal("queue median wait is nil, want 45s")
	}
	assertNear(t, "queue median wait", *report.Queue.MedianWaitSeconds, 45)
	if report.Queue.OldestQueuedSeconds == nil {
		t.Fatal("oldest queued age is nil, want 3600s")
	}
	assertNear(t, "oldest queued age", *report.Queue.OldestQueuedSeconds, 3600)
	values := report.MetricValues()
	assertNear(t, "queue queued metric", values["queue_queued"], 1)
	assertNear(t, "queue dispatched metric", values["queue_dispatched"], 1)
	assertNear(t, "queue median metric", values["queue_median_wait_seconds"], 45)
	assertNear(t, "queue oldest metric", values["queue_oldest_queued_age_seconds"], 3600)
}

func TestComputePendingGateWaitAndEscalations(t *testing.T) {
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	q := Query{Since: base, Until: base.Add(2 * time.Hour)}
	snapshot := Snapshot{Decisions: []DecisionSample{
		{ID: "park-a", Kind: "gate_parked", OccurredAt: base.Add(10 * time.Minute), CardKey: "card-a",
			Outcome: map[string]any{"column": "Review", "attempt": float64(1), "assignee": "alice"}},
		{ID: "approve-a", Kind: "approval_recorded", OccurredAt: base.Add(20 * time.Minute), CardKey: "card-a",
			Outcome: map[string]any{"column": "Review", "attempt": float64(1)}},
		{ID: "park-b", Kind: "gate_parked", OccurredAt: base.Add(30 * time.Minute), CardKey: "card-b",
			Outcome: map[string]any{"column": "Review", "attempt": float64(1), "assignee": "bob"}},
		{ID: "escalate-b", Kind: "gate_escalated", OccurredAt: base.Add(50 * time.Minute), CardKey: "card-b",
			Outcome: map[string]any{"column": "Review", "attempt": float64(1), "assignee": "bob"}},
		{ID: "park-old", Kind: "gate_parked", OccurredAt: base.Add(-5 * time.Minute), CardKey: "card-c",
			Outcome: map[string]any{"column": "Review", "attempt": float64(1)}},
	}}
	report := Compute(q, snapshot)
	if report.HumanGates.Approvals != 1 || report.HumanGates.Escalations != 1 || report.HumanGates.Pending != 2 {
		t.Fatalf("human gates = %+v, want 1 approval, 1 escalation, 2 pending", report.HumanGates)
	}
	if report.HumanGates.MedianPendingWaitSeconds == nil {
		t.Fatal("median pending wait is nil")
	}
	// card-b waited 90m and card-c 125m; median of two is 107.5m = 6450s.
	assertNear(t, "median pending wait", *report.HumanGates.MedianPendingWaitSeconds, 6450)
	values := report.MetricValues()
	assertNear(t, "escalations metric", values["human_gate_escalations"], 1)
	assertNear(t, "pending metric", values["human_gate_pending"], 2)
	assertNear(t, "pending median metric", values["human_gate_pending_wait_median_seconds"], 6450)
}

func TestComputeLessonRecurrenceAndCurationWarnings(t *testing.T) {
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	until := base.Add(30 * 24 * time.Hour)
	q := Query{Since: base, Until: until}
	snapshot := Snapshot{
		Runs: []RunSample{
			{RunID: "run-cited", Kind: "coding", Status: "succeeded", Attempt: 1, LessonIDs: []string{"L-CITED00001"}},
		},
		Lessons: []LessonObservation{
			{ID: "L-NEAR000001", Workspace: "ws", Role: "writer", ExpiresAt: until.Add(LessonNearExpiryWindow), CreatedAt: until.Add(-24 * time.Hour)},
			{ID: "L-FAR0000001", Workspace: "ws", Role: "writer", ExpiresAt: until.Add(LessonNearExpiryWindow + time.Second), CreatedAt: until.Add(-24 * time.Hour)},
			{ID: "L-EXPIRD0001", Workspace: "ws", Role: "writer", ExpiresAt: until, CreatedAt: until.Add(-24 * time.Hour)},
			{ID: "L-UNCITD0001", Workspace: "ws", Role: "writer", ExpiresAt: until.Add(90 * 24 * time.Hour), CreatedAt: until.Add(-LessonUncitedStaleAfter)},
			{ID: "L-CITED00001", Workspace: "ws", Role: "writer", ExpiresAt: until.Add(90 * 24 * time.Hour), CreatedAt: until.Add(-LessonUncitedStaleAfter)},
		},
		Decisions: []DecisionSample{
			{ID: "merge-L", Kind: "lesson_merged", OccurredAt: base.Add(time.Hour),
				Outcome: map[string]any{"lesson_id": "L-MERGED0001", "workspace": "ws", "role": "writer", "trigger": "pr_changes_requested"}},
			{ID: "rej-before", Kind: "rejection_recorded", OccurredAt: base.Add(30 * time.Minute),
				Outcome: map[string]any{"workspace": "ws", "role": "writer", "trigger": "pr_changes_requested"}},
			{ID: "rej-1", Kind: "rejection_recorded", OccurredAt: base.Add(2 * time.Hour),
				Outcome: map[string]any{"workspace": "ws", "role": "writer", "trigger": "pr_changes_requested"}},
			{ID: "rej-2", Kind: "rejection_recorded", OccurredAt: base.Add(3 * time.Hour),
				Outcome: map[string]any{"workspace": "ws", "role": "writer", "trigger": "pr_changes_requested"}},
			{ID: "rej-other", Kind: "rejection_recorded", OccurredAt: base.Add(4 * time.Hour),
				Outcome: map[string]any{"workspace": "ws", "role": "writer", "trigger": "verify_failed"}},
			{ID: "rej-wrong-ws", Kind: "rejection_recorded", OccurredAt: base.Add(5 * time.Hour),
				Outcome: map[string]any{"workspace": "other", "role": "writer", "trigger": "pr_changes_requested"}},
		},
	}
	report := Compute(q, snapshot)
	lessons := report.Lessons
	if lessons.NearExpiry != 1 || lessons.Expired != 1 || lessons.Uncited != 1 {
		t.Fatalf("lesson warnings = %+v, want near=1 expired=1 uncited=1", lessons)
	}
	warningFor := func(kind string) LessonWarning {
		for _, warning := range lessons.Warnings {
			if warning.Kind == kind {
				return warning
			}
		}
		t.Fatalf("warning %q missing from %+v", kind, lessons.Warnings)
		return LessonWarning{}
	}
	if got := warningFor(LessonWarningNearExpiry).LessonID; got != "L-NEAR000001" {
		t.Fatalf("near warning lesson = %q", got)
	}
	if got := warningFor(LessonWarningExpired).LessonID; got != "L-EXPIRD0001" {
		t.Fatalf("expired warning lesson = %q", got)
	}
	if got := warningFor(LessonWarningUncited).LessonID; got != "L-UNCITD0001" {
		t.Fatalf("uncited warning lesson = %q", got)
	}
	if lessons.RecurrenceEvents != 2 || len(lessons.Recurrences) != 1 {
		t.Fatalf("recurrences = %+v events=%d, want 2", lessons.Recurrences, lessons.RecurrenceEvents)
	}
	rec := lessons.Recurrences[0]
	if rec.LessonID != "L-MERGED0001" || rec.Recurrences != 2 || rec.Trigger != "pr_changes_requested" ||
		rec.LastOccurredAt == nil || !rec.LastOccurredAt.Equal(base.Add(3*time.Hour)) {
		t.Fatalf("recurrence = %+v", rec)
	}
	values := report.MetricValues()
	assertNear(t, "near expiry metric", values["lessons_near_expiry"], 1)
	assertNear(t, "expired metric", values["lessons_expired"], 1)
	assertNear(t, "uncited metric", values["lessons_uncited"], 1)
	assertNear(t, "recurrence metric", values["lessons_recurrence_events"], 2)
}

func TestComputeSummarizesSpecialistResults(t *testing.T) {
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	report := Compute(Query{Since: base, Until: base.Add(time.Hour)}, Snapshot{
		Specialists: []SpecialistSample{
			{ID: "s1", Workspace: "ws", Workflow: "security-review", Status: "pass", SpendUSD: 0.25, SpendKnown: true, CreatedAt: base},
			{ID: "s2", Workspace: "ws", Workflow: "security-review", Status: "fail", SpendUSD: 0.10, SpendKnown: true, CreatedAt: base},
			{ID: "s3", Workspace: "ws", Workflow: "qa-review", Status: "pass", CreatedAt: base},
		},
	})
	if report.Specialists.Total != 3 || report.Specialists.Passed != 2 || report.Specialists.Failed != 1 {
		t.Fatalf("specialists = %+v", report.Specialists)
	}
	assertNear(t, "specialist pass rate", report.Specialists.PassRate, 2.0/3.0)
	sec := report.Specialists.ByWorkflow["security-review"]
	if sec.Total != 2 || sec.Passed != 1 || sec.Failed != 1 || !sec.SpendKnown {
		t.Fatalf("security-review = %+v", sec)
	}
	assertNear(t, "security-review pass rate", sec.PassRate, 0.5)
	assertNear(t, "security-review spend", sec.SpendUSD, 0.35)
	if report.Specialists.RecordedUSD != 0.35 || report.Specialists.UnknownSpend != 1 {
		t.Fatalf("specialist spend summary = %+v", report.Specialists)
	}
	qa := report.Specialists.ByWorkflow["qa-review"]
	if qa.Total != 1 || qa.Passed != 1 || qa.Failed != 0 || qa.SpendKnown {
		t.Fatalf("qa-review = %+v", qa)
	}
	assertNear(t, "qa-review pass rate", qa.PassRate, 1)
	metrics := report.MetricValues()
	if metrics["specialists_total"] != 3 || metrics["specialists_pass_rate"] != report.Specialists.PassRate {
		t.Fatalf("specialist metrics = %+v", metrics)
	}
}
