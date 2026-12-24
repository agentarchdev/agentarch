package httpapi_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/boardroute"
	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/delivery"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/prread"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

const intakeSignalSecret = "intake-signal-secret"

type fakeCardCreator struct {
	mu     sync.Mutex
	items  map[string]board.CreatedCard
	calls  []board.CardDraft
	nextID int
}

func newFakeCardCreator() *fakeCardCreator {
	return &fakeCardCreator{items: map[string]board.CreatedCard{}}
}

func (f *fakeCardCreator) EnsureIssueCard(_ context.Context, draft board.CardDraft) (board.CreatedCard, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, draft)
	key := draft.Marker
	if draft.ExistingIssue != nil {
		key = "issue:" + draft.ExistingIssue.ID
	}
	if existing, ok := f.items[key]; ok {
		return existing, nil
	}
	f.nextID++
	created := board.CreatedCard{
		Ref:    board.ItemRef{Board: draft.Board, Item: fmt.Sprintf("PVTI_intake_%d", f.nextID)},
		Issue:  board.IssueRef{ID: fmt.Sprintf("I_intake_%d", f.nextID), Number: f.nextID, URL: fmt.Sprintf("https://example.invalid/%s/issues/%d", draft.Repository, f.nextID)},
		Column: draft.Column, Created: true,
	}
	f.items[key] = created
	return created, nil
}

func (f *fakeCardCreator) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeCardCreator) drafts() []board.CardDraft {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]board.CardDraft(nil), f.calls...)
}

type intakeDeliveries struct {
	mu       sync.Mutex
	intakes  map[string]delivery.Intake
	failNext error
}

func newIntakeDeliveries() *intakeDeliveries {
	return &intakeDeliveries{intakes: map[string]delivery.Intake{}}
}

func (f *intakeDeliveries) Record(ctx context.Context, id string) (bool, error) {
	return f.RecordIntake(ctx, delivery.Intake{DeliveryID: id})
}

func (f *intakeDeliveries) RecordIntake(_ context.Context, intake delivery.Intake) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext != nil {
		err := f.failNext
		f.failNext = nil
		return false, err
	}
	if _, exists := f.intakes[intake.DeliveryID]; exists {
		return false, nil
	}
	f.intakes[intake.DeliveryID] = intake
	return true, nil
}

func (f *intakeDeliveries) Handled(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.intakes[id]
	return ok, nil
}

func (f *intakeDeliveries) GetIntake(_ context.Context, id string) (delivery.Intake, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	intake, ok := f.intakes[id]
	return intake, ok, nil
}

func intakeRouteIndex(t *testing.T) *boardroute.Index {
	t.Helper()
	index, err := boardroute.Build("github", []factory.Snapshot{{
		Workspace: "ws-1", Version: "v-intake",
		Settings: factory.Settings{
			Board: &factory.BoardSettings{Provider: "github", ProjectNumber: "7", SuccessColumn: "Review", FailureColumn: "Blocked"},
		},
		Squad: &factory.Squad{
			Leader:  "lead",
			Members: []factory.SquadMember{{Role: "writer", Agent: "coder"}},
			Stages: []factory.SquadStage{
				{Column: "Todo", Action: factory.SquadActionAgent, Role: "writer"},
				{Column: "Review", Action: factory.SquadActionHuman},
			},
		},
		Members: &factory.MemberDirectory{Members: []factory.Member{{
			ID: "alice", DisplayName: "Alice", GitHubLogins: []string{"alice"},
		}}},
		Agents: map[string]factory.SnapshotAgent{
			"lead": {Name: "lead", Model: "deepseek-chat", Instructions: "plan"},
		},
	}})
	if err != nil {
		t.Fatalf("boardroute.Build: %v", err)
	}
	return index
}

func intakeHarness(t *testing.T, intake *factory.IntakeSettings) (*harness, *fakeStarter, *fakeCardCreator, *intakeDeliveries) {
	t.Helper()
	starter := &fakeStarter{}
	creator := newFakeCardCreator()
	deliveries := newIntakeDeliveries()
	index := intakeRouteIndex(t)
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.BoardRoutes = index
		d.CardStarter = starter
		d.Deliveries = deliveries
		d.Repositories = map[string][]string{"ws-1": {"o/r"}}
		d.IntakeCards = func(context.Context, string) (board.CardCreator, error) { return creator, nil }
		d.SignalSecret = []byte(intakeSignalSecret)
	})
	h.factory.mu.Lock()
	h.factory.snapshot.Workspace = "ws-1"
	h.factory.snapshot.Settings.Intake = intake
	h.factory.mu.Unlock()
	return h, starter, creator, deliveries
}

func issuePayload(action, repo, sender, senderType, title, body string, labels []string) string {
	labelJSON := make([]string, 0, len(labels))
	for _, label := range labels {
		labelJSON = append(labelJSON, fmt.Sprintf(`{"name":%q}`, label))
	}
	raw, _ := json.Marshal(map[string]any{
		"action": action,
		"issue": map[string]any{
			"node_id": "I_issue_1", "number": 12, "title": title, "body": body,
			"html_url": "https://github.com/o/r/issues/12",
			"labels":   json.RawMessage("[" + strings.Join(labelJSON, ",") + "]"),
		},
		"repository": map[string]any{"full_name": repo},
		"sender":     map[string]any{"login": sender, "type": senderType, "id": 7},
	})
	return string(raw)
}

func TestIssueHookIntakeCreatesOneCardAndSignalsWorkflow(t *testing.T) {
	h, starter, creator, _ := intakeHarness(t, &factory.IntakeSettings{
		Issues: &factory.IssueIntakeSettings{Labels: []string{"agentarch"}, Stage: "Todo"},
	})
	body := issuePayload("opened", "o/r", "alice", "User", "Fix the bug", "Details token=ghp_1234567890abcdefghijklmnopqrstuvwxyz", []string{"agentarch"})
	response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventIssues, "d-issue-1", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d body = %s, want 202", response.Code, response.Body.String())
	}
	if creator.callCount() != 1 || len(starter.events) != 1 {
		t.Fatalf("creator calls=%d events=%d, want one each", creator.callCount(), len(starter.events))
	}
	draft := creator.drafts()[0]
	if draft.ExistingIssue == nil || draft.ExistingIssue.ID != "I_issue_1" || draft.Column != "Todo" ||
		draft.Board != "7" || draft.Repository != "o/r" {
		t.Fatalf("draft = %+v", draft)
	}
	if strings.Contains(draft.Body, "ghp_1234567890") {
		t.Fatalf("draft body leaked credential-shaped text: %q", draft.Body)
	}
	event := starter.events[0]
	if event.Kind != cardworkflow.EventIntake || event.To != "Todo" || event.DeliveryID != "issue:d-issue-1" ||
		event.Principal.Kind != "member" || event.Principal.ID != "alice" {
		t.Fatalf("event = %+v, want member intake into Todo", event)
	}
	// Replay of the same delivery is a duplicate with no second card or signal.
	replay := unifiedHookDo(t, h.handler, hookSecret, webhook.EventIssues, "d-issue-1", body)
	if replay.Code != http.StatusAccepted || creator.callCount() != 1 || len(starter.events) != 1 {
		t.Fatalf("replay status=%d creator=%d events=%d, want duplicate no-op", replay.Code, creator.callCount(), len(starter.events))
	}
	// The same delivery id with another body is a conflict.
	changed := issuePayload("opened", "o/r", "alice", "User", "Different title", "Details", []string{"agentarch"})
	conflict := unifiedHookDo(t, h.handler, hookSecret, webhook.EventIssues, "d-issue-1", changed)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d body = %s, want 409", conflict.Code, conflict.Body.String())
	}
}

func TestIssueHookIntakeRejectsAndIgnoresUnroutedInputs(t *testing.T) {
	h, starter, creator, _ := intakeHarness(t, &factory.IntakeSettings{
		Issues: &factory.IssueIntakeSettings{Labels: []string{"agentarch"}, Stage: "Todo"},
	})
	tests := []struct {
		name   string
		body   string
		status int
	}{
		{"missing label", issuePayload("opened", "o/r", "alice", "User", "Title", "Body", []string{"bug"}), http.StatusAccepted},
		{"unrouted repository", issuePayload("opened", "o/other", "alice", "User", "Title", "Body", []string{"agentarch"}), http.StatusAccepted},
		{"bot sender", issuePayload("opened", "o/r", "agent[bot]", "Bot", "Title", "Body", []string{"agentarch"}), http.StatusForbidden},
		{"oversized body", issuePayload("opened", "o/r", "alice", "User", "Title", strings.Repeat("x", 8001), []string{"agentarch"}), http.StatusUnprocessableEntity},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventIssues, "d-"+tt.name, tt.body)
			if response.Code != tt.status {
				t.Fatalf("status = %d body = %s, want %d", response.Code, response.Body.String(), tt.status)
			}
		})
	}
	if creator.callCount() != 0 || len(starter.events) != 0 {
		t.Fatalf("rejected/ignored inputs created cards=%d events=%d", creator.callCount(), len(starter.events))
	}
}

func doSignal(h *harness, secret, key string, payload map[string]any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(payload)
	body := string(raw)
	request := httptest.NewRequest("POST", "/v1/intake/signal", strings.NewReader(body))
	if secret != "" {
		request.Header.Set(webhook.SignatureHeader, webhook.Sign([]byte(secret), []byte(body)))
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, request)
	return recorder
}

func TestSignalIntakeCreatesOneCardAndReplaysIdempotently(t *testing.T) {
	h, starter, creator, _ := intakeHarness(t, &factory.IntakeSettings{
		Signal: &factory.SignalIntakeSettings{Stage: "Todo"},
	})
	payload := map[string]any{
		"repository": "o/r", "title": "Alert: checkout failed", "body": "5xx spike in checkout",
		"source": "alertmanager", "url": "https://alerts.example.invalid/1",
	}
	response := doSignal(h, intakeSignalSecret, "idem-1", payload)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d body = %s, want 202", response.Code, response.Body.String())
	}
	if creator.callCount() != 1 || len(starter.events) != 1 {
		t.Fatalf("creator=%d events=%d, want one each", creator.callCount(), len(starter.events))
	}
	draft := creator.drafts()[0]
	if draft.Marker != "Intake-Key: "+intakeKeyHashForTest("idem-1") || draft.Column != "Todo" ||
		draft.Title != "Alert: checkout failed" || !strings.Contains(draft.Body, "Source: alertmanager") {
		t.Fatalf("draft = %+v", draft)
	}
	event := starter.events[0]
	if event.Kind != cardworkflow.EventIntake || event.To != "Todo" || event.DeliveryID != "signal:idem-1" ||
		event.Principal.Kind != "system" {
		t.Fatalf("event = %+v", event)
	}
	replay := doSignal(h, intakeSignalSecret, "idem-1", payload)
	if replay.Code != http.StatusAccepted || creator.callCount() != 1 || len(starter.events) != 1 {
		t.Fatalf("replay status=%d creator=%d events=%d, want duplicate no-op", replay.Code, creator.callCount(), len(starter.events))
	}
	conflictPayload := map[string]any{"repository": "o/r", "title": "Changed alert", "body": "other"}
	conflict := doSignal(h, intakeSignalSecret, "idem-1", conflictPayload)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d body = %s, want 409", conflict.Code, conflict.Body.String())
	}
}

func TestSignalIntakeRejectsBadInputs(t *testing.T) {
	h, starter, creator, _ := intakeHarness(t, &factory.IntakeSettings{
		Signal: &factory.SignalIntakeSettings{Stage: "Todo"},
	})
	valid := map[string]any{"repository": "o/r", "title": "Alert", "body": "Body"}
	cases := []struct {
		name   string
		secret string
		key    string
		body   map[string]any
		status int
	}{
		{"bad signature", "wrong", "idem-bad", valid, http.StatusUnauthorized},
		{"missing key", intakeSignalSecret, "", valid, http.StatusUnprocessableEntity},
		{"unknown workspace", intakeSignalSecret, "idem-ws", map[string]any{"workspace": "other", "repository": "o/r", "title": "Alert"}, http.StatusUnprocessableEntity},
		{"disallowed repository", intakeSignalSecret, "idem-repo", map[string]any{"repository": "o/other", "title": "Alert"}, http.StatusUnprocessableEntity},
		{"missing title", intakeSignalSecret, "idem-title", map[string]any{"repository": "o/r", "body": "Body"}, http.StatusUnprocessableEntity},
		{"oversized body", intakeSignalSecret, "idem-body", map[string]any{"repository": "o/r", "title": "Alert", "body": strings.Repeat("x", 8001)}, http.StatusUnprocessableEntity},
		{"unknown field", intakeSignalSecret, "idem-extra", map[string]any{"repository": "o/r", "title": "Alert", "extra": true}, http.StatusUnprocessableEntity},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			response := doSignal(h, tt.secret, tt.key, tt.body)
			if response.Code != tt.status {
				t.Fatalf("status = %d body = %s, want %d", response.Code, response.Body.String(), tt.status)
			}
		})
	}
	if creator.callCount() != 0 || len(starter.events) != 0 {
		t.Fatalf("invalid signals created cards=%d events=%d", creator.callCount(), len(starter.events))
	}
}

func TestSignalIntakeRequiresConfiguredSecret(t *testing.T) {
	h := newHarnessWithDeps(t, nil)
	request := httptest.NewRequest("POST", "/v1/intake/signal", strings.NewReader(`{}`))
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body = %s, want 503", recorder.Code, recorder.Body.String())
	}
}

func intakeKeyHashForTest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:8])
}

func TestMergedRevertCreatesOptionalFixCard(t *testing.T) {
	reader := &fakePullReader{pr: prread.PullRequest{
		Number: pullPRNumber, HTMLURL: "https://github.com/agentarchdev/agentarch/pull/123", Title: "Fix checkout",
	}}
	reader.pr.Head.Ref = "agentarch/run-" + pullRunID
	reader.pr.Base.Repo.FullName = pullRepo
	creator := newFakeCardCreator()
	cardStarter := &fakeStarter{}
	deliveries := &fakeDeliveries{}
	h, rejections, lessonStarter := pullHarness(t, func(d *httpapi.Deps) {
		d.Repositories = map[string][]string{"ws-1": {pullRepo}}
		d.PRRead = reader
		d.IntakeCards = func(context.Context, string) (board.CardCreator, error) { return creator, nil }
		d.CardStarter = cardStarter
		d.BoardRoutes = intakeRouteIndex(t)
		d.Deliveries = deliveries
	})
	h.factory.mu.Lock()
	h.factory.snapshot.Settings.Intake = &factory.IntakeSettings{Revert: &factory.RevertIntakeSettings{Stage: "Todo"}}
	h.factory.mu.Unlock()
	body := minimalClosed(map[string]string{
		"NUMBER": "200",
		"TITLE":  `Revert \"Fix checkout\"`,
		"URL":    "https://github.com/agentarchdev/agentarch/pull/200",
		"BODY":   `Reverts agentarchdev/agentarch#123\n\nProduction checkout failed.`,
		"MERGED": "true", "MERGED_AT": `"2026-12-13T15:10:00Z"`,
	})
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequest, "delivery-revert-fix", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d body = %s, want 202", response.Code, response.Body.String())
	}
	if creator.callCount() != 1 || len(cardStarter.events) != 1 {
		t.Fatalf("creator calls=%d card events=%d, want one each", creator.callCount(), len(cardStarter.events))
	}
	draft := creator.drafts()[0]
	if draft.Column != "Todo" || draft.Repository != pullRepo || !strings.HasPrefix(draft.Title, "Revert fix: ") ||
		!strings.Contains(draft.Body, "Original pull request: https://github.com/agentarchdev/agentarch/pull/123") ||
		!strings.HasPrefix(draft.Marker, "Revert-Key: ") {
		t.Fatalf("revert draft = %+v", draft)
	}
	event := cardStarter.events[0]
	if event.Kind != cardworkflow.EventIntake || event.To != "Todo" || event.Principal.Kind != "system" ||
		!strings.HasPrefix(event.DeliveryID, "revert-fix:") {
		t.Fatalf("revert event = %+v", event)
	}
	if rejections.signalCount() != 1 || len(lessonStarter.lesson()) != 1 {
		t.Fatalf("revert signal/lesson changed: signals=%d lessons=%v", rejections.signalCount(), lessonStarter.lesson())
	}
	replay := pullDo(t, h.handler, pullSecret, webhook.EventPullRequest, "delivery-revert-fix", body)
	if replay.Code != http.StatusAccepted {
		t.Fatalf("replay status = %d, want 202", replay.Code)
	}
	if creator.callCount() != 1 || len(cardStarter.events) != 1 {
		t.Fatalf("replay created another revert card: creator calls=%d card events=%d", creator.callCount(), len(cardStarter.events))
	}
}

func TestMergedLessonPullRequestRecordsRecurrenceDecisionIdempotently(t *testing.T) {
	decisions := &hookDecisions{}
	h, _, _ := pullHarness(t, func(d *httpapi.Deps) {
		d.Decisions = decisions
	})
	payload, _ := json.Marshal(map[string]any{
		"action": "closed",
		"pull_request": map[string]any{
			"number": 300,
			"title":  "lesson: add a rule",
			"body": "- Workspace: ws-1\n- Role: writer\n- Trigger: pr_changes_requested\n" +
				"- Lesson: L-01J9Z6K3Q8\n- Rejection: R-ABC\n",
			"html_url":  "https://github.com/agentarchdev/agentarch-config/pull/300",
			"merged":    true,
			"merged_at": "2026-12-13T15:10:00Z",
			"head": map[string]any{"ref": "agentarch/lesson-R-ABC", "sha": "abc",
				"repo": map[string]any{"full_name": "agentarchdev/agentarch-config"}},
			"base": map[string]any{"ref": "main", "sha": "base",
				"repo": map[string]any{"full_name": "agentarchdev/agentarch-config"}},
		},
		"repository": map[string]any{"full_name": "agentarchdev/agentarch-config"},
		"sender":     map[string]any{"login": "alice", "type": "User"},
	})
	body := string(payload)
	for i := 0; i < 2; i++ {
		response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequest, "d-lesson-merge", body)
		if response.Code != http.StatusAccepted {
			t.Fatalf("status = %d body = %s, want 202", response.Code, response.Body.String())
		}
	}
	entries := decisions.recorded()
	if len(entries) != 1 || entries[0].Kind != "lesson_merged" {
		t.Fatalf("decisions = %+v, want one lesson_merged", entries)
	}
	outcome, _ := entries[0].Outcome.(map[string]any)
	if outcome["lesson_id"] != "L-01J9Z6K3Q8" || outcome["workspace"] != "ws-1" ||
		outcome["role"] != "writer" || outcome["trigger"] != "pr_changes_requested" {
		t.Fatalf("lesson_merged outcome = %+v", outcome)
	}
}
