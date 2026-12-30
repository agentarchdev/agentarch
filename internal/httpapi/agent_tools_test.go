package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/checkstatus"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/prread"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

type fakeClaimStore struct {
	cardclaim.Store
	claim cardclaim.Claim
	found bool
	err   error
}

func (f *fakeClaimStore) FindClaim(context.Context, string) (cardclaim.Claim, bool, error) {
	return f.claim, f.found, f.err
}

type fakeCheckStore struct {
	checks []checkstatus.Check
	err    error
}

func (f *fakeCheckStore) Record(context.Context, checkstatus.Observation) error { return nil }

func (f *fakeCheckStore) List(context.Context, string, string) ([]checkstatus.Check, error) {
	return append([]checkstatus.Check(nil), f.checks...), f.err
}

type fakeBoard struct {
	items   map[string]board.WorkItem
	cards   map[string]board.Card
	columns map[string]string
	err     error
}

func (f *fakeBoard) Read(_ context.Context, ref board.ItemRef) (board.Item, error) {
	if f.err != nil {
		return board.Item{}, f.err
	}
	item, ok := f.items[ref.Item]
	if !ok {
		return board.Item{}, board.ErrItemAbsent
	}
	return board.Item{
		Ref: ref, Column: f.columns[ref.Item], HasComment: true,
		Draft: item.Draft, ContentID: item.ContentID,
	}, nil
}

func (f *fakeBoard) Move(context.Context, board.ItemRef, string) error { return nil }

func (f *fakeBoard) Comment(context.Context, board.ItemRef, string, string) error { return nil }

func (f *fakeBoard) ListItems(_ context.Context, _ string, boardID string, columns []string) ([]board.WorkItem, error) {
	if f.err != nil {
		return nil, f.err
	}
	wanted := map[string]bool{}
	for _, column := range columns {
		wanted[column] = true
	}
	var out []board.WorkItem
	for _, item := range f.items {
		if len(wanted) > 0 && !wanted[f.columns[item.Ref.Item]] {
			continue
		}
		item.Ref.Board = boardID
		out = append(out, item)
	}
	return out, nil
}

func (f *fakeBoard) ReadCard(_ context.Context, ref board.ItemRef) (board.Card, error) {
	if f.err != nil {
		return board.Card{}, f.err
	}
	card, ok := f.cards[ref.Item]
	if !ok {
		return board.Card{}, board.ErrItemAbsent
	}
	return card, nil
}

func newAgentToolsHarness(t *testing.T, mutate func(*httpapi.Deps)) *harness {
	t.Helper()
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.Workspaces = []string{"ws-1"}
		d.Repositories = map[string][]string{"ws-1": {"owner/repo"}}
		if mutate != nil {
			mutate(d)
		}
	})
	h.factory.snapshot.Workspace = "ws-1"
	h.factory.snapshot.Version = "version-1"
	h.factory.snapshot.Provenance = factory.Provenance{Repository: "https://github.com/owner/repo", Commit: "abcdef"}
	h.factory.snapshot.Settings.Checks = &factory.WorkspaceChecks{RequiredChecks: []string{"unit", "build"}}
	h.factory.snapshot.Agents = map[string]factory.SnapshotAgent{
		"coder": {
			Name: "coder", Runtime: "coding", Model: "deepseek-chat", Kind: "coding",
			Image:  "ghcr.io/agentarchdev/agentarch/coding-harness@sha256:deadbeef",
			Skills: []string{"go-testing"}, Instructions: "private instructions",
			Env: []factory.EnvVar{{Name: "API_KEY", Value: "literal-secret"}},
		},
	}
	h.factory.snapshot.Workflows = map[string]factory.Workflow{
		"security-review": {
			Name: "security-review", Agents: []string{"verifier"},
			Limits: factory.WorkflowLimits{TimeoutSeconds: 300, BudgetUSD: 0.5},
		},
	}
	h.factory.snapshot.Squad = &factory.Squad{
		Leader:  "coder",
		Members: []factory.SquadMember{{Role: "writer", Agent: "coder"}},
		Stages: []factory.SquadStage{
			{Column: "development", Action: factory.SquadActionAgent, Role: "writer"},
			{Column: "Review", Action: factory.SquadActionHuman, Approvers: []string{"alice"}},
		},
	}
	h.factory.snapshot.MCPServers = map[string]factory.MCPServer{
		"docs": {Endpoint: "https://mcp.example.test/docs", Transport: "http", Credential: "docs"},
	}
	now := time.Now().UTC()
	h.factory.snapshot.Lessons = []lesson.Lesson{
		{ID: "L-ACTIVE00001", Workspace: "ws-1", Role: "writer", Trigger: lesson.TriggerPRChangesRequested,
			Text: "Active lesson", CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour)},
		{ID: "L-EXPIRED0001", Workspace: "ws-1", Role: "writer", Trigger: lesson.TriggerPRChangesRequested,
			Text: "Expired lesson", CreatedAt: now.Add(-48 * time.Hour), ExpiresAt: now.Add(-time.Hour)},
	}
	return h
}

func TestMCPWorkspaceAndLessonTools(t *testing.T) {
	h := newAgentToolsHarness(t, nil)
	server := httptest.NewServer(h.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/mcp", userToken)

	list, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_workspaces"})
	if err != nil {
		t.Fatalf("list_workspaces error: %v", err)
	}
	text := toolText(t, list)
	for _, want := range []string{`"workspace":"ws-1"`, `"version":"version-1"`, `"agents"`, `"workflows"`, `"squad"`, `"required_checks":["unit","build"]`} {
		if !strings.Contains(text, want) {
			t.Fatalf("list_workspaces missing %q:\n%s", want, text)
		}
	}
	for _, forbidden := range []string{"private instructions", "literal-secret"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("list_workspaces leaked %q:\n%s", forbidden, text)
		}
	}

	workspace, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_workspace", Arguments: map[string]any{"workspace": "ws-1"},
	})
	if err != nil {
		t.Fatalf("get_workspace error: %v", err)
	}
	if got := toolText(t, workspace); !strings.Contains(got, `"commit":"abcdef"`) || !strings.Contains(got, `"card"`) &&
		!strings.Contains(got, `"security-review"`) {
		t.Fatalf("get_workspace result = %s", got)
	}

	lessons, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_lessons", Arguments: map[string]any{"workspace": "ws-1"},
	})
	if err != nil {
		t.Fatalf("list_lessons error: %v", err)
	}
	text = toolText(t, lessons)
	if !strings.Contains(text, "L-ACTIVE00001") || strings.Contains(text, "L-EXPIRED0001") {
		t.Fatalf("list_lessons default = %s", text)
	}
	allLessons, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_lessons", Arguments: map[string]any{"workspace": "ws-1", "include_expired": true},
	})
	if err != nil {
		t.Fatalf("list_lessons include_expired error: %v", err)
	}
	if text := toolText(t, allLessons); !strings.Contains(text, "L-EXPIRED0001") {
		t.Fatalf("list_lessons include_expired = %s", text)
	}
	one, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_lesson", Arguments: map[string]any{"workspace": "ws-1", "lesson_id": "L-ACTIVE00001"},
	})
	if err != nil {
		t.Fatalf("get_lesson error: %v", err)
	}
	if text := toolText(t, one); !strings.Contains(text, "Active lesson") {
		t.Fatalf("get_lesson = %s", text)
	}
	missing, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_lesson", Arguments: map[string]any{"workspace": "ws-1", "lesson_id": "L-MISSING000"},
	})
	if err != nil || missing == nil || !missing.IsError {
		t.Fatalf("get_lesson missing = %+v err=%v, want tool error", missing, err)
	}
}

func TestMCPCardStatusTool(t *testing.T) {
	now := time.Now().UTC()
	specials := specialist.NewMemoryStore()
	if _, err := specials.Put(context.Background(), specialist.Record{
		Workspace: "ws-1", Workflow: "security-review", WorkflowVersion: "v1",
		Trigger: specialist.TriggerColumn, TriggerKey: "Review/1", CardKey: "card-ws-1-7-PVTI_1",
		Result: specialist.Result{Rubric: specialist.RubricVersion, Steps: []specialist.Step{{
			Agent: "verifier", RunID: "run-verify", Result: specialist.ResultPass,
			CheckedAndFine: []string{"checked"},
		}}},
	}); err != nil {
		t.Fatalf("specials.Put(): %v", err)
	}
	claims := &fakeClaimStore{
		claim: cardclaim.Claim{CardKey: "card-ws-1-7-PVTI_1", ClaimID: "claim-1", Project: "7", Item: "PVTI_1", State: cardclaim.StateActive},
		found: true,
	}
	decisions := &stubDecisions{entries: []ledger.Entry{{ID: "e1", Kind: "stage_started", CardKey: "card-ws-1-7-PVTI_1"}}}
	h := newAgentToolsHarness(t, func(d *httpapi.Deps) {
		d.Specialists = specials
		d.Claims = claims
		d.Decisions = decisions
	})
	seedListedRun(t, h, runs.Run{
		ID: "run-card", WorkspaceID: "ws-1", ProjectID: "7", SpecID: "PVTI_1",
		Agent: "coder", Repository: "owner/repo", Status: runs.StatusRunning,
		Definition: runs.AgentConfig{Name: "coder", Kind: "coding"}, CreatedAt: now,
	})
	server := httptest.NewServer(h.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/mcp", userToken)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_card_status", Arguments: map[string]any{"card_key": "card-ws-1-7-PVTI_1", "limit": 10},
	})
	if err != nil {
		t.Fatalf("get_card_status error: %v", err)
	}
	text := toolText(t, res)
	for _, want := range []string{`"run-card"`, `"security-review"`, `"stage_started"`, `"claim_id":"claim-1"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("get_card_status missing %q:\n%s", want, text)
		}
	}
	if decisions.filter.CardKey != "card-ws-1-7-PVTI_1" || decisions.filter.Limit != 10 {
		t.Fatalf("decisions filter = %+v", decisions.filter)
	}
	bad, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_card_status"})
	if err != nil || bad == nil || !bad.IsError {
		t.Fatalf("get_card_status without card_key = %+v err=%v, want tool error", bad, err)
	}
}

func TestMCPBoardToolsAndPendingGates(t *testing.T) {
	items := map[string]board.WorkItem{
		"PVTI_1": {Ref: board.ItemRef{Board: "7", Item: "PVTI_1"}, Column: "Review", Title: "Fix loader", URL: "https://github.com/owner/repo/issues/1", Repository: "owner/repo", Priority: "high", ContentID: "I_1"},
		"PVTI_2": {Ref: board.ItemRef{Board: "7", Item: "PVTI_2"}, Column: "development", Title: "Build feature", URL: "https://github.com/owner/repo/issues/2", Repository: "owner/repo"},
	}
	adapter := &fakeBoard{
		items:   items,
		columns: map[string]string{"PVTI_1": "Review", "PVTI_2": "development"},
		cards: map[string]board.Card{
			"PVTI_1": {Title: "Fix loader", Body: "Card body", URL: "https://github.com/owner/repo/issues/1", Repository: "owner/repo"},
		},
	}
	h := newAgentToolsHarness(t, func(d *httpapi.Deps) {
		d.Boards = func(context.Context, string) (board.Board, error) { return adapter, nil }
	})
	server := httptest.NewServer(h.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/mcp", userToken)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_cards", Arguments: map[string]any{"workspace": "ws-1", "columns": []string{"Review"}},
	})
	if err != nil {
		t.Fatalf("list_cards error: %v", err)
	}
	text := toolText(t, res)
	if !strings.Contains(text, `"PVTI_1"`) || strings.Contains(text, `"PVTI_2"`) ||
		!strings.Contains(text, `"card_key":"card-ws-1-7-PVTI_1"`) {
		t.Fatalf("list_cards = %s", text)
	}

	card, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_card", Arguments: map[string]any{"workspace": "ws-1", "card_key": "card-ws-1-7-PVTI_1"},
	})
	if err != nil {
		t.Fatalf("get_card error: %v", err)
	}
	text = toolText(t, card)
	for _, want := range []string{`"title":"Fix loader"`, `"body":"Card body"`, `"column":"Review"`, `"has_comment":true`} {
		if !strings.Contains(text, want) {
			t.Fatalf("get_card missing %q:\n%s", want, text)
		}
	}

	gates, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_pending_gates", Arguments: map[string]any{"workspace": "ws-1"},
	})
	if err != nil {
		t.Fatalf("list_pending_gates error: %v", err)
	}
	text = toolText(t, gates)
	for _, want := range []string{`"PVTI_1"`, `"alice"`, `"Review"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("list_pending_gates missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, `"PVTI_2"`) {
		t.Fatalf("list_pending_gates included non-gate card: %s", text)
	}

	adapter.err = errors.New("board unavailable")
	failed, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_cards", Arguments: map[string]any{"workspace": "ws-1"},
	})
	if err != nil || failed == nil || !failed.IsError {
		t.Fatalf("list_cards error = %+v err=%v, want tool error", failed, err)
	}
}

func TestMCPCheckReadinessAndRuntimeBuildTools(t *testing.T) {
	checks := &fakeCheckStore{checks: []checkstatus.Check{
		{Name: "unit", Status: "completed", Conclusion: "success"},
		{Name: "build", Status: "completed", Conclusion: "failure"},
	}}
	h := newAgentToolsHarness(t, func(d *httpapi.Deps) { d.Checks = checks })
	server := httptest.NewServer(h.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/mcp", userToken)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_check_readiness",
		Arguments: map[string]any{"workspace": "ws-1", "repository": "Owner/Repo", "head_sha": "ABCDEF"},
	})
	if err != nil {
		t.Fatalf("get_check_readiness error: %v", err)
	}
	text := toolText(t, res)
	for _, want := range []string{`"ready":false`, `"failed":["build"]`, `"repository":"owner/repo"`, `"head_sha":"abcdef"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("get_check_readiness missing %q:\n%s", want, text)
		}
	}

	builds, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_runtime_build", Arguments: map[string]any{"build_id": "rb_missing"},
	})
	if err != nil || builds == nil || !builds.IsError {
		t.Fatalf("get_runtime_build disabled = %+v err=%v, want tool error", builds, err)
	}
}

type fakeRejectionReader struct {
	records    []rejection.Record
	lifecycles []rejection.LessonLifecycle
	signal     *rejection.Signal
	outcome    *rejection.Outcome
	publish    *rejection.PublishOutcome
	retire     *rejection.RetireRecord
	filter     rejection.ListFilter
}

func (f *fakeRejectionReader) GetSignal(context.Context, string) (rejection.Signal, error) {
	if f.signal == nil {
		return rejection.Signal{}, rejection.ErrNotFound
	}
	return *f.signal, nil
}

func (f *fakeRejectionReader) GetRejection(_ context.Context, id string) (rejection.Record, error) {
	for _, record := range f.records {
		if record.ID == id {
			return record, nil
		}
	}
	return rejection.Record{}, rejection.ErrNotFound
}

func (f *fakeRejectionReader) GetOutcome(context.Context, string) (rejection.Outcome, error) {
	if f.outcome == nil {
		return rejection.Outcome{}, rejection.ErrNotFound
	}
	return *f.outcome, nil
}

func (f *fakeRejectionReader) GetPublishOutcome(context.Context, string) (rejection.PublishOutcome, error) {
	if f.publish == nil {
		return rejection.PublishOutcome{}, rejection.ErrNotFound
	}
	return *f.publish, nil
}

func (f *fakeRejectionReader) GetRetire(context.Context, string) (rejection.RetireRecord, error) {
	if f.retire == nil {
		return rejection.RetireRecord{}, rejection.ErrNotFound
	}
	return *f.retire, nil
}

func (f *fakeRejectionReader) List(_ context.Context, filter rejection.ListFilter) ([]rejection.Record, error) {
	f.filter = filter
	return f.records, nil
}

func (f *fakeRejectionReader) ListLifecycle(_ context.Context, filter rejection.ListFilter) ([]rejection.LessonLifecycle, error) {
	f.filter = filter
	return f.lifecycles, nil
}

func TestMCPRejectionAndLessonLifecycleTools(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	record := rejection.Record{
		ID: "R-ABC123", Workspace: "ws-1", Source: rejection.SourcePullRequestReview,
		Trigger: rejection.TriggerPRChangesRequested, Status: rejection.StatusRecorded,
		RunID: "run-1", ReviewedBy: "alice", CreatedAt: now,
	}
	outcome := rejection.Outcome{
		RejectionID: record.ID, Status: rejection.OutcomeCandidate,
		Candidate: map[string]any{"text": "Add a regression test."}, At: now.Add(time.Minute),
	}
	publish := rejection.PublishOutcome{
		RejectionID: record.ID, Status: rejection.PublishStatusPublished,
		Mode: rejection.PublishModeCreated, LessonID: "L-0123456789ABCDEF",
		PRURL: "https://github.com/agentarchdev/agentarch-config/pull/1", At: now.Add(2 * time.Minute),
	}
	reader := &fakeRejectionReader{
		records:    []rejection.Record{record},
		lifecycles: []rejection.LessonLifecycle{{Record: record, Outcome: &outcome, Publish: &publish}},
		outcome:    &outcome,
		publish:    &publish,
	}
	h := newAgentToolsHarness(t, func(d *httpapi.Deps) { d.RejectionReads = reader })
	server := httptest.NewServer(h.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/mcp", userToken)

	list, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_rejections",
		Arguments: map[string]any{
			"workspace": "ws-1", "source": rejection.SourcePullRequestReview,
			"status": rejection.StatusRecorded, "since": "2026-12-01T00:00:00Z", "limit": 10,
		},
	})
	if err != nil {
		t.Fatalf("list_rejections error: %v", err)
	}
	if text := toolText(t, list); !strings.Contains(text, `"R-ABC123"`) || !strings.Contains(text, `"workspace":"ws-1"`) {
		t.Fatalf("list_rejections = %s", text)
	}
	if reader.filter.Workspace != "ws-1" || reader.filter.Limit != 10 ||
		!reader.filter.Since.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("rejection filter = %+v", reader.filter)
	}

	detail, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_rejection", Arguments: map[string]any{"rejection_id": "R-ABC123"},
	})
	if err != nil {
		t.Fatalf("get_rejection error: %v", err)
	}
	text := toolText(t, detail)
	for _, want := range []string{`"R-ABC123"`, `"candidate"`, `"L-0123456789ABCDEF"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("get_rejection missing %q:\n%s", want, text)
		}
	}
	lifecycle, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_lesson_lifecycle", Arguments: map[string]any{"rejection_id": "R-ABC123"},
	})
	if err != nil || !strings.Contains(toolText(t, lifecycle), `"published"`) {
		t.Fatalf("get_lesson_lifecycle = %+v err=%v", lifecycle, err)
	}
	candidates, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_lesson_candidates", Arguments: map[string]any{"workspace": "ws-1"},
	})
	if err != nil || !strings.Contains(toolText(t, candidates), `"L-0123456789ABCDEF"`) {
		t.Fatalf("list_lesson_candidates = %+v err=%v", candidates, err)
	}
	missing, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_rejection", Arguments: map[string]any{"rejection_id": "R-MISSING"},
	})
	if err != nil || missing == nil || !missing.IsError {
		t.Fatalf("get_rejection missing = %+v err=%v, want tool error", missing, err)
	}
	invalid, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_rejections", Arguments: map[string]any{"since": "not-a-time"},
	})
	if err != nil || invalid == nil || !invalid.IsError {
		t.Fatalf("list_rejections invalid since = %+v err=%v, want tool error", invalid, err)
	}
}

func TestMCPQuestionsTool(t *testing.T) {
	decisions := &stubDecisions{
		entries: []ledger.Entry{{ID: "e1", Kind: "stage_started"}},
		questions: []ledger.Question{{
			EntryID: "question:claim-a/q-1", CardKey: "card-ws-1-7-PVTI_1",
			QuestionID: "q-1", Prompt: "Which target?", AskedBy: "leader",
		}},
	}
	h := newAgentToolsHarness(t, func(d *httpapi.Deps) { d.Decisions = decisions })
	server := httptest.NewServer(h.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/mcp", userToken)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_questions",
		Arguments: map[string]any{
			"workspace": "ws-1", "run_id": "run-1", "since": "2026-12-01T00:00:00Z", "limit": 5,
		},
	})
	if err != nil {
		t.Fatalf("list_questions error: %v", err)
	}
	text := toolText(t, res)
	if !strings.Contains(text, `"Which target?"`) || !strings.Contains(text, `"question_id":"q-1"`) {
		t.Fatalf("list_questions = %s", text)
	}
	if decisions.questionFilter.CardKeyPrefix != "card-ws-1-" ||
		decisions.questionFilter.RunID != "run-1" ||
		decisions.questionFilter.Status != ledger.QuestionStatusOpen ||
		decisions.questionFilter.Limit != 5 ||
		!decisions.questionFilter.Since.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("question filter = %+v", decisions.questionFilter)
	}
	answered, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_questions", Arguments: map[string]any{"status": "answered"},
	})
	if err != nil {
		t.Fatalf("list_questions answered error: %v", err)
	}
	if text := toolText(t, answered); !strings.Contains(text, `"questions"`) {
		t.Fatalf("list_questions answered = %s", text)
	}
	if decisions.questionFilter.Status != ledger.QuestionStatusAnswered {
		t.Fatalf("status filter = %q", decisions.questionFilter.Status)
	}
	invalid, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_questions", Arguments: map[string]any{"status": "bogus"},
	})
	if err != nil || invalid == nil || !invalid.IsError {
		t.Fatalf("list_questions invalid status = %+v err=%v, want tool error", invalid, err)
	}
}

func TestMCPSystemStatusTool(t *testing.T) {
	h := newAgentToolsHarness(t, func(d *httpapi.Deps) {
		d.Version = "0.10.0"
		d.StartedAt = time.Now().UTC().Add(-time.Hour)
		d.StatusChecks = []httpapi.ReadinessCheck{
			{Name: "postgres", Check: func(context.Context) error { return nil }},
		}
	})
	server := httptest.NewServer(h.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/mcp", userToken)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "system_status"})
	if err != nil {
		t.Fatalf("system_status error: %v", err)
	}
	text := toolText(t, res)
	for _, want := range []string{
		`"service":"control-plane"`, `"version":"0.10.0"`, `"status":"ready"`,
		`"workspace":"ws-1"`, `"version":"version-1"`, `"commit":"abcdef"`,
		`"dependencies":[{"name":"postgres","ready":true}]`, `"uptime_seconds"`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("system_status missing %q:\n%s", want, text)
		}
	}

	failing := newAgentToolsHarness(t, func(d *httpapi.Deps) {
		d.Version = "0.10.0"
		d.StatusChecks = []httpapi.ReadinessCheck{
			{Name: "temporal", Check: func(context.Context) error { return errors.New("unavailable") }},
		}
	})
	failServer := httptest.NewServer(failing.handler)
	defer failServer.Close()
	failSession := mcpSession(t, failServer.URL+"/mcp", userToken)
	failed, err := failSession.CallTool(context.Background(), &mcp.CallToolParams{Name: "system_status"})
	if err != nil {
		t.Fatalf("system_status failing error: %v", err)
	}
	text = toolText(t, failed)
	if !strings.Contains(text, `"status":"not_ready"`) || !strings.Contains(text, `"temporal: unavailable"`) {
		t.Fatalf("failing system_status = %s", text)
	}
}

type fakeRunLogs struct {
	head, tail       handoff.LogChunk
	headLimit        int64
	tailLimit        int64
	headPod, tailPod string
}

func (f *fakeRunLogs) Head(_ context.Context, pod string, limit int64) (handoff.LogChunk, error) {
	f.headPod = pod
	f.headLimit = limit
	return f.head, nil
}

func (f *fakeRunLogs) Tail(_ context.Context, pod string, limit int64) (handoff.LogChunk, error) {
	f.tailPod = pod
	f.tailLimit = limit
	return f.tail, nil
}

type fakePRReader struct {
	pr      prread.PullRequest
	reviews []prread.Review
	err     error
}

func (f *fakePRReader) PullRequest(_ context.Context, _, _ string, _ int) (prread.PullRequest, error) {
	if f.err != nil {
		return prread.PullRequest{}, f.err
	}
	return f.pr, nil
}

func (f *fakePRReader) Reviews(_ context.Context, _, _ string, _ int) ([]prread.Review, error) {
	return f.reviews, nil
}

type fakeVersionProvider struct {
	*fakeFactory
	versions  []factory.SnapshotVersion
	snapshots map[string]factory.Snapshot
}

func (f *fakeVersionProvider) ListVersions(context.Context, string) ([]factory.SnapshotVersion, error) {
	return f.versions, nil
}

func (f *fakeVersionProvider) ByVersion(_ context.Context, _ string, version string) (factory.Snapshot, error) {
	snapshot, ok := f.snapshots[version]
	if !ok {
		return factory.Snapshot{}, factory.ErrNotConfigured
	}
	return snapshot, nil
}

func TestMCPRunLogsAndCostTools(t *testing.T) {
	logs := &fakeRunLogs{
		tail: handoff.LogChunk{Text: "line one token ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\nline two", Truncated: true},
		head: handoff.LogChunk{Text: "agentarch-run: trace-id abcdef"},
	}
	decisions := &stubDecisions{entries: []ledger.Entry{{
		ID: "spend-1", Kind: "run_spend_recorded", OccurredAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
		RunID: "run-1", Outcome: map[string]any{"spend_usd": 0.42, "spend_known": true, "spend_source": "key"},
	}}}
	h := newAgentToolsHarness(t, func(d *httpapi.Deps) {
		d.RunLogs = logs
		d.Decisions = decisions
	})
	seedListedRun(t, h, runs.Run{
		ID: "run-1", WorkspaceID: "ws-1", ProjectID: "7", SpecID: "PVTI_1",
		Agent: "coder", Repository: "owner/repo", Status: runs.StatusFailed,
		PodName: "run-pod-1", BudgetUSD: 2.5, Definition: runs.AgentConfig{Name: "coder", Kind: "coding"},
		CreatedAt: time.Now().UTC(),
	})
	server := httptest.NewServer(h.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/mcp", userToken)

	tail, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_run_logs", Arguments: map[string]any{"run_id": "run-1", "limit_bytes": 1024},
	})
	if err != nil {
		t.Fatalf("get_run_logs error: %v", err)
	}
	text := toolText(t, tail)
	if !strings.Contains(text, `"pod_name":"run-pod-1"`) || strings.Contains(text, "ghp_") ||
		!strings.Contains(text, `"truncated":true`) || !strings.Contains(text, "line two") {
		t.Fatalf("get_run_logs = %s", text)
	}
	if logs.tailLimit != 1024 || logs.tailPod != "run-pod-1" {
		t.Fatalf("tail call = pod %q limit %d", logs.tailPod, logs.tailLimit)
	}
	head, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_run_logs", Arguments: map[string]any{"run_id": "run-1", "mode": "head"},
	})
	if err != nil || !strings.Contains(toolText(t, head), "trace-id abcdef") {
		t.Fatalf("get_run_logs head = %+v err=%v", head, err)
	}
	if logs.headLimit != 65536 {
		t.Fatalf("head limit = %d, want default", logs.headLimit)
	}

	cost, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_run_cost", Arguments: map[string]any{"run_id": "run-1"},
	})
	if err != nil {
		t.Fatalf("get_run_cost error: %v", err)
	}
	text = toolText(t, cost)
	for _, want := range []string{`"spend_usd":0.42`, `"spend_known":true`, `"budget_usd":2.5`, `"status":"failed"`, `"ledger_entry_id":"spend-1"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("get_run_cost missing %q:\n%s", want, text)
		}
	}
	missing, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_run_cost", Arguments: map[string]any{"run_id": "missing"},
	})
	if err != nil || missing == nil || !missing.IsError {
		t.Fatalf("get_run_cost missing = %+v err=%v, want tool error", missing, err)
	}
}

func TestMCPPullRequestAndWorkspaceVersionsTools(t *testing.T) {
	pr := prread.PullRequest{
		Number: 7, Title: "Fix loader", State: "open", HTMLURL: "https://github.com/owner/repo/pull/7",
		Merged: false, MergeableState: "clean", User: prread.User{Login: "alice"},
	}
	pr.Head.Ref = "feature"
	pr.Head.SHA = "abcdef"
	pr.Base.Ref = "main"
	pr.Base.SHA = "123456"
	reader := &fakePRReader{
		pr: pr,
		reviews: []prread.Review{{
			ID: 55, State: "CHANGES_REQUESTED", User: prread.User{Login: "bob"},
			Body: "needs a test; token ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CommitID: "abcdef",
			SubmittedAt: "2026-12-01T12:00:00Z", HTMLURL: "https://github.com/owner/repo/pull/7#r55",
		}},
	}
	decisions := &stubDecisions{entries: []ledger.Entry{{
		ID: "stage-1", Kind: "stage_started", CardKey: "card-ws-1-7-PVTI_1",
		PullRequestRepo: "owner/repo", PullRequestNumber: 7,
	}}}
	versionProvider := &fakeVersionProvider{
		fakeFactory: newFakeFactory(),
		versions: []factory.SnapshotVersion{{
			Version: "v2", ConfigMap: "snap-v2", Current: true,
			CreatedAt:  time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
			Provenance: factory.Provenance{Repository: "https://github.com/owner/repo", Commit: "abcdef"},
		}, {
			Version: "v1", ConfigMap: "snap-v1",
			CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		}},
	}
	h := newAgentToolsHarness(t, func(d *httpapi.Deps) {
		d.PRRead = reader
		d.Decisions = decisions
		d.Factory = versionProvider
	})
	versionProvider.fakeFactory.snapshot.Workspace = "ws-1"
	server := httptest.NewServer(h.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/mcp", userToken)

	prResult, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_pull_request",
		Arguments: map[string]any{
			"workspace": "ws-1", "repository": "Owner/Repo", "pull_request_number": 7,
		},
	})
	if err != nil {
		t.Fatalf("get_pull_request error: %v", err)
	}
	text := toolText(t, prResult)
	for _, want := range []string{`"title":"Fix loader"`, `"state":"open"`, `"head_sha":"abcdef"`, `"state":"CHANGES_REQUESTED"`, `"card_keys":["card-ws-1-7-PVTI_1"]`} {
		if !strings.Contains(text, want) {
			t.Fatalf("get_pull_request missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "ghp_") {
		t.Fatalf("get_pull_request leaked credential: %s", text)
	}
	denied, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_pull_request",
		Arguments: map[string]any{
			"workspace": "ws-1", "repository": "other/repo", "pull_request_number": 7,
		},
	})
	if err != nil || denied == nil || !denied.IsError {
		t.Fatalf("get_pull_request not allowlisted = %+v err=%v, want tool error", denied, err)
	}

	versions, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_workspace_versions", Arguments: map[string]any{"workspace": "ws-1"},
	})
	if err != nil {
		t.Fatalf("list_workspace_versions error: %v", err)
	}
	text = toolText(t, versions)
	for _, want := range []string{`"version":"v2"`, `"current":true`, `"version":"v1"`, `"commit":"abcdef"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("list_workspace_versions missing %q:\n%s", want, text)
		}
	}
}

func TestMCPRejectionSignalAndLiveWorkflowState(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	record := rejection.Record{
		ID: "R-ABC123", Workspace: "ws-1", Source: rejection.SourcePullRequestReview,
		Trigger: rejection.TriggerPRChangesRequested, Status: rejection.StatusRecorded,
		RunID: "run-1", CreatedAt: now,
	}
	signal := &rejection.Signal{
		RejectionID: record.ID, Source: rejection.SourcePullRequestReview,
		ProviderEventKey: "owner/repo#7", DeliveryID: "d1", Workspace: "ws-1", RunID: "run-1",
		Repository: "owner/repo", PullRequest: 7, Reviewer: "alice", ReceivedAt: now,
		Disposition: rejection.DispositionReviewChangesRequested,
	}
	reader := &fakeRejectionReader{records: []rejection.Record{record}, signal: signal}
	h := newAgentToolsHarness(t, func(d *httpapi.Deps) {
		d.RejectionReads = reader
		d.LessonWorkflowRunning = func(context.Context, string) (bool, error) { return true, nil }
	})
	server := httptest.NewServer(h.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/mcp", userToken)

	sig, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_rejection_signal", Arguments: map[string]any{"rejection_id": "R-ABC123"},
	})
	if err != nil {
		t.Fatalf("get_rejection_signal error: %v", err)
	}
	if text := toolText(t, sig); !strings.Contains(text, `"provider_event_key":"owner/repo#7"`) || !strings.Contains(text, `"reviewer":"alice"`) {
		t.Fatalf("get_rejection_signal = %s", text)
	}
	detail, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_lesson_lifecycle", Arguments: map[string]any{"rejection_id": "R-ABC123"},
	})
	if err != nil {
		t.Fatalf("get_lesson_lifecycle error: %v", err)
	}
	text := toolText(t, detail)
	if !strings.Contains(text, `"lesson_workflow_running":true`) || !strings.Contains(text, `"reviewer":"alice"`) {
		t.Fatalf("get_lesson_lifecycle = %s", text)
	}
}

func TestMCPWhoAmIAndWorkspaceVersionAndSearchCardsTools(t *testing.T) {
	issuer := newOIDCTestIssuer(t)
	snapshot := factory.Snapshot{
		Workspace: "ws-1", Version: "v1-old",
		Provenance: factory.Provenance{Repository: "https://github.com/owner/repo", Commit: "oldcommit"},
		Settings:   factory.Settings{Runtime: "stub-shell", Model: "deepseek-chat"},
		Agents: map[string]factory.SnapshotAgent{
			"coder": {Name: "coder", Runtime: "stub-shell", Model: "deepseek-chat", Instructions: "old private"},
		},
	}
	versionProvider := &fakeVersionProvider{
		fakeFactory: newFakeFactory(),
		snapshots:   map[string]factory.Snapshot{"v1-old": snapshot},
		versions: []factory.SnapshotVersion{{
			Version: "v1-old", ConfigMap: "snap-old", Current: true,
			CreatedAt:  time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
			Provenance: snapshot.Provenance,
		}},
	}
	items := map[string]board.WorkItem{
		"PVTI_1": {Ref: board.ItemRef{Board: "7", Item: "PVTI_1"}, Column: "Review", Title: "Fix loader", URL: "https://github.com/owner/repo/issues/1", Repository: "owner/repo", Priority: "high"},
		"PVTI_2": {Ref: board.ItemRef{Board: "7", Item: "PVTI_2"}, Column: "development", Title: "Build feature", URL: "https://github.com/owner/repo/issues/2", Repository: "owner/repo"},
	}
	adapter := &fakeBoard{items: items, columns: map[string]string{"PVTI_1": "Review", "PVTI_2": "development"}}
	h := newAgentToolsHarness(t, func(d *httpapi.Deps) {
		d.UserAuth = issuer.verifier(t)
		d.WriteAuth = httpapi.WriteAuth{Scopes: []string{"agentarch:write"}, Roles: []string{"agentarch-writer"}}
		d.Factory = versionProvider
		d.Boards = func(context.Context, string) (board.Board, error) { return adapter, nil }
	})
	versionProvider.fakeFactory.snapshot.Workspace = "ws-1"
	server := httptest.NewServer(h.handler)
	defer server.Close()

	claims := issuer.claims()
	claims["scope"] = "openid agentarch:read"
	claims["groups"] = []any{"agentarch-writer"}
	token := issuer.sign(t, issuer.kid, issuer.key, claims)
	session := mcpSession(t, server.URL+"/mcp", token)

	who, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "whoami"})
	if err != nil {
		t.Fatalf("whoami error: %v", err)
	}
	text := toolText(t, who)
	for _, want := range []string{
		`"login":"alice"`, `"scopes":["openid","agentarch:read"]`,
		`"roles":["agentarch-writer"]`, `"write_allowed":true`,
		`"required_write_scopes":["agentarch:write"]`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("whoami missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, token) {
		t.Fatal("whoami leaked the bearer token")
	}

	noGrants := issuer.claims()
	noSession := mcpSession(t, server.URL+"/mcp", issuer.sign(t, issuer.kid, issuer.key, noGrants))
	denied, err := noSession.CallTool(context.Background(), &mcp.CallToolParams{Name: "whoami"})
	if err != nil {
		t.Fatalf("whoami no grants error: %v", err)
	}
	if text := toolText(t, denied); !strings.Contains(text, `"write_allowed":false`) {
		t.Fatalf("whoami no grants = %s", text)
	}

	old, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_workspace_version",
		Arguments: map[string]any{"workspace": "ws-1", "version": "v1-old"},
	})
	if err != nil {
		t.Fatalf("get_workspace_version error: %v", err)
	}
	text = toolText(t, old)
	for _, want := range []string{`"version":"v1-old"`, `"commit":"oldcommit"`, `"coder"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("get_workspace_version missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "old private") {
		t.Fatalf("get_workspace_version leaked instructions: %s", text)
	}
	missing, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_workspace_version",
		Arguments: map[string]any{"workspace": "ws-1", "version": "pruned"},
	})
	if err != nil || missing == nil || !missing.IsError {
		t.Fatalf("get_workspace_version missing = %+v err=%v, want tool error", missing, err)
	}

	search, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search_cards",
		Arguments: map[string]any{"workspace": "ws-1", "query": "LOADER", "column": "review"},
	})
	if err != nil {
		t.Fatalf("search_cards error: %v", err)
	}
	text = toolText(t, search)
	if !strings.Contains(text, `"PVTI_1"`) || strings.Contains(text, `"PVTI_2"`) {
		t.Fatalf("search_cards = %s", text)
	}
	byRepo, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search_cards",
		Arguments: map[string]any{"workspace": "ws-1", "repository": "owner/repo", "limit": 1},
	})
	if err != nil {
		t.Fatalf("search_cards repo error: %v", err)
	}
	if text := toolText(t, byRepo); !strings.Contains(text, `"truncated":true`) || !strings.Contains(text, `"cards"`) {
		t.Fatalf("search_cards repo limit = %s", text)
	}
	empty, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "search_cards", Arguments: map[string]any{"workspace": "ws-1"},
	})
	if err != nil || empty == nil || !empty.IsError {
		t.Fatalf("search_cards without filters = %+v err=%v, want tool error", empty, err)
	}
}

func TestMCPRunTraceTool(t *testing.T) {
	tempo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/traces/abcdef123456" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"batches": [{
				"resource": {"attributes": [{"key":"service.name","value":{"stringValue":"agentarch-runner"}}]},
				"scopeSpans": [{"spans": [
					{
						"traceId":"abcdef123456","spanId":"span-1","name":"agentarch.run",
						"startTimeUnixNano":"1000000000","endTimeUnixNano":"2500000000",
						"status":{"code":"STATUS_CODE_OK"},
						"attributes":[
							{"key":"gen_ai.request.model","value":{"stringValue":"deepseek-chat"}},
							{"key":"gen_ai.prompt","value":{"stringValue":"secret prompt"}},
							{"key":"error.message","value":{"stringValue":"failed token ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}
						]
					},
					{
						"traceId":"abcdef123456","spanId":"span-2","parentSpanId":"span-1","name":"chat",
						"startTimeUnixNano":"2600000000","endTimeUnixNano":"3600000000",
						"status":{"code":"STATUS_CODE_ERROR","message":"model failed"},
						"attributes":[]
					}
				]}]
			}]
		}`))
	}))
	defer tempo.Close()
	h := newAgentToolsHarness(t, func(d *httpapi.Deps) { d.TempoURL = tempo.URL })
	seedListedRun(t, h, runs.Run{
		ID: "run-trace", WorkspaceID: "ws-1", ProjectID: "7", SpecID: "PVTI_1",
		Agent: "coder", Repository: "owner/repo", Status: runs.StatusFailed,
		TraceID: "abcdef123456", Definition: runs.AgentConfig{Name: "coder", Kind: "coding"},
		CreatedAt: time.Now().UTC(),
	})
	server := httptest.NewServer(h.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/mcp", userToken)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_run_trace", Arguments: map[string]any{"run_id": "run-trace"},
	})
	if err != nil {
		t.Fatalf("get_run_trace error: %v", err)
	}
	text := toolText(t, res)
	for _, want := range []string{
		`"found":true`, `"span_count":2`, `"name":"agentarch.run"`,
		`"service":"agentarch-runner"`, `"status":"error"`, `"status_message":"model failed"`,
		`"gen_ai.request.model":"deepseek-chat"`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("get_run_trace missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "secret prompt") || strings.Contains(text, "ghp_") {
		t.Fatalf("get_run_trace leaked sensitive data: %s", text)
	}

	notIndexed := newAgentToolsHarness(t, func(d *httpapi.Deps) { d.TempoURL = tempo.URL })
	seedListedRun(t, notIndexed, runs.Run{
		ID: "run-missing-trace", WorkspaceID: "ws-1", ProjectID: "7", SpecID: "PVTI_1",
		Agent: "coder", Repository: "owner/repo", Status: runs.StatusRunning,
		TraceID: "notfound", Definition: runs.AgentConfig{Name: "coder", Kind: "coding"},
		CreatedAt: time.Now().UTC(),
	})
	ns := httptest.NewServer(notIndexed.handler)
	defer ns.Close()
	nsSession := mcpSession(t, ns.URL+"/mcp", userToken)
	missing, err := nsSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_run_trace", Arguments: map[string]any{"run_id": "run-missing-trace"},
	})
	if err != nil || !strings.Contains(toolText(t, missing), `"found":false`) {
		t.Fatalf("get_run_trace not found = %+v err=%v", missing, err)
	}

	noTempo := newAgentToolsHarness(t, nil)
	seedListedRun(t, noTempo, runs.Run{
		ID: "run-no-tempo", WorkspaceID: "ws-1", ProjectID: "7", SpecID: "PVTI_1",
		Agent: "coder", Repository: "owner/repo", Status: runs.StatusRunning,
		TraceID: "abcdef123456", Definition: runs.AgentConfig{Name: "coder", Kind: "coding"},
		CreatedAt: time.Now().UTC(),
	})
	nt := httptest.NewServer(noTempo.handler)
	defer nt.Close()
	ntSession := mcpSession(t, nt.URL+"/mcp", userToken)
	unconfigured, err := ntSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_run_trace", Arguments: map[string]any{"run_id": "run-no-tempo"},
	})
	if err != nil || unconfigured == nil || !unconfigured.IsError {
		t.Fatalf("get_run_trace unconfigured = %+v err=%v, want tool error", unconfigured, err)
	}
}

func TestMCPQueryMetricsTool(t *testing.T) {
	var lastPath string
	var lastForm url.Values
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm(): %v", err)
		}
		lastPath = r.URL.Path
		lastForm = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		if r.PostForm.Get("query") == "bad_metric" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"status":"error","errorType":"bad_data","error":"invalid expression"}`))
			return
		}
		switch r.URL.Path {
		case "/api/v1/query":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[
				{"metric":{"__name__":"up","job":"agentarch"},"value":[1700000000,"1"]},
				{"metric":{"__name__":"up","job":"temporal"},"value":[1700000000,"0"]}
			]},"warnings":["partial result"]}`))
		case "/api/v1/query_range":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[
				{"metric":{"__name__":"up"},"values":[[1700000000,"1"],[1700000060,"1"]]}
			]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer prom.Close()
	h := newAgentToolsHarness(t, func(d *httpapi.Deps) { d.PrometheusURL = prom.URL })
	server := httptest.NewServer(h.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/mcp", userToken)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "query_metrics",
		Arguments: map[string]any{
			"query": "agentarch_factory_report_value", "time": "2026-12-01T12:00:00Z", "limit": 1,
		},
	})
	if err != nil {
		t.Fatalf("query_metrics error: %v", err)
	}
	text := toolText(t, res)
	for _, want := range []string{
		`"mode":"instant"`, `"result_type":"vector"`, `"series_count":2`, `"returned":1`,
		`"truncated":true`, `"job":"agentarch"`, `"value":"1"`, `"partial result"`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("query_metrics missing %q:\n%s", want, text)
		}
	}
	if lastPath != "/api/v1/query" || lastForm.Get("query") != "agentarch_factory_report_value" ||
		lastForm.Get("time") != "2026-12-01T12:00:00Z" || lastForm.Get("timeout") == "" {
		t.Fatalf("instant request = path %q form %v", lastPath, lastForm)
	}

	rangeRes, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "query_metrics",
		Arguments: map[string]any{
			"query": "up", "start": "2026-12-01T12:00:00Z", "end": "2026-12-01T12:10:00Z", "step": "1m",
		},
	})
	if err != nil {
		t.Fatalf("query_metrics range error: %v", err)
	}
	text = toolText(t, rangeRes)
	if !strings.Contains(text, `"mode":"range"`) || !strings.Contains(text, `"result_type":"matrix"`) ||
		!strings.Contains(text, `"timestamp":1700000000`) || !strings.Contains(text, `"timestamp":1700000060`) {
		t.Fatalf("query_metrics range = %s", text)
	}
	if lastPath != "/api/v1/query_range" || lastForm.Get("step") != "60" ||
		lastForm.Get("start") != "2026-12-01T12:00:00Z" || lastForm.Get("end") != "2026-12-01T12:10:00Z" {
		t.Fatalf("range request = path %q form %v", lastPath, lastForm)
	}

	refused, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "query_metrics", Arguments: map[string]any{"query": "bad_metric"},
	})
	if err != nil || refused == nil || !refused.IsError ||
		!strings.Contains(toolText(t, refused), "invalid expression") {
		t.Fatalf("query_metrics refused = %+v err=%v", refused, err)
	}
	for _, args := range []map[string]any{
		{},
		{"query": "up", "start": "2026-12-01T12:00:00Z"},
		{"query": "up", "start": "2026-12-01T12:00:00Z", "end": "2026-12-01T11:00:00Z", "step": "1m"},
		{"query": "up", "start": "2026-12-01T00:00:00Z", "end": "2026-12-10T00:00:00Z", "step": "1m"},
		{"query": "up", "start": "2026-12-01T12:00:00Z", "end": "2026-12-01T12:10:00Z", "step": "0s"},
		{"query": "up", "limit": 501},
	} {
		bad, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "query_metrics", Arguments: args})
		if err != nil || bad == nil || !bad.IsError {
			t.Fatalf("query_metrics invalid args %v = %+v err=%v, want tool error", args, bad, err)
		}
	}

	unconfigured := newAgentToolsHarness(t, nil)
	unServer := httptest.NewServer(unconfigured.handler)
	defer unServer.Close()
	unSession := mcpSession(t, unServer.URL+"/mcp", userToken)
	none, err := unSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "query_metrics", Arguments: map[string]any{"query": "up"},
	})
	if err != nil || none == nil || !none.IsError || !strings.Contains(toolText(t, none), "PROMETHEUS_URL") {
		t.Fatalf("query_metrics unconfigured = %+v err=%v", none, err)
	}
}
