package httpapi_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/checkstatus"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/lesson"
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
