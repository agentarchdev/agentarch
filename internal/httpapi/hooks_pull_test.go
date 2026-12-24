package httpapi_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

type fakeHookCards struct {
	mu         sync.Mutex
	card       board.Card
	err        error
	workspaces []string
	refs       []board.ItemRef
}

func (f *fakeHookCards) ReadCard(_ context.Context, ref board.ItemRef) (board.Card, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs = append(f.refs, ref)
	if f.err != nil {
		return board.Card{}, f.err
	}
	return f.card, nil
}

func hookCardResolverFor(reader board.CardReader, err error) httpapi.CardResolver {
	return func(_ context.Context, workspace string) (board.CardReader, error) {
		if cards, ok := reader.(*fakeHookCards); ok {
			cards.mu.Lock()
			cards.workspaces = append(cards.workspaces, workspace)
			cards.mu.Unlock()
		}
		if err != nil {
			return nil, err
		}
		return reader, nil
	}
}

func (f *fakeHookCards) readRefs() []board.ItemRef {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]board.ItemRef(nil), f.refs...)
}

func (f *fakeHookCards) resolvedWorkspaces() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.workspaces...)
}

const (
	pullSecret    = "pull-hook-secret"
	pullRunID     = "11111111-1111-4111-8111-111111111111"
	pullRepo      = "agentarchdev/agentarch"
	pullHeadSHA   = "abcdef0123456789abcdef0123456789abcdef01"
	pullPRNumber  = 123
	pullReviewKey = pullRepo + "#review-456"
	pullPRKey     = pullRepo + "#pr-123"
)

type fakePullRejections struct {
	mu             sync.Mutex
	signals        map[string]rejection.Signal
	signalList     []rejection.Signal
	records        map[string]rejection.Record
	recordList     []rejection.Record
	actionRequests []string
	signalErr      error
	recordErr      error
}

func newFakePullRejections() *fakePullRejections {
	return &fakePullRejections{
		signals: map[string]rejection.Signal{},
		records: map[string]rejection.Record{},
	}
}

func (f *fakePullRejections) RecordSignal(_ context.Context, signal rejection.Signal) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.signalErr != nil {
		return false, f.signalErr
	}
	if err := signal.Validate(); err != nil {
		return false, err
	}
	key := signal.SignalKey()
	if existing, exists := f.signals[key]; exists {
		if existing.RejectionID != signal.RejectionID || existing.Disposition != signal.Disposition ||
			existing.ProviderEventKey != signal.ProviderEventKey || existing.RunID != signal.RunID {
			return false, fmt.Errorf("rejection: signal %q conflicts with existing event data", key)
		}
		return false, nil
	}
	f.signals[key] = signal
	f.signalList = append(f.signalList, signal)
	return true, nil
}

func (f *fakePullRejections) RecordRejection(_ context.Context, record rejection.Record) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recordErr != nil {
		return false, f.recordErr
	}
	if err := record.Validate(); err != nil {
		return false, err
	}
	if _, exists := f.records[record.ID]; exists {
		return false, nil
	}
	f.records[record.ID] = record
	f.recordList = append(f.recordList, record)
	return true, nil
}

func (f *fakePullRejections) GetSignal(_ context.Context, identifier string) (rejection.Signal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for key, signal := range f.signals {
		if key == identifier || signal.ConfigMapName() == identifier {
			return signal, nil
		}
	}
	var best rejection.Signal
	found := false
	for key, signal := range f.signals {
		if signal.RejectionID != identifier && signal.EventKey() != identifier && key != identifier {
			continue
		}
		if !found || signal.ReceivedAt.After(best.ReceivedAt) ||
			(signal.ReceivedAt.Equal(best.ReceivedAt) && signal.SignalKey() > best.SignalKey()) {
			best = signal
			found = true
		}
	}
	if !found {
		return rejection.Signal{}, rejection.ErrNotFound
	}
	return best, nil
}

func (f *fakePullRejections) GetSignalForAction(_ context.Context, eventKey, action string) (rejection.Signal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := rejection.SignalKey(eventKey, action)
	f.actionRequests = append(f.actionRequests, key)
	signal, ok := f.signals[key]
	if !ok {
		return rejection.Signal{}, rejection.ErrNotFound
	}
	return signal, nil
}

func (f *fakePullRejections) actionLookups() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.actionRequests...)
}

func (f *fakePullRejections) signalCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.signalList)
}

func (f *fakePullRejections) recordedSignals() []rejection.Signal {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rejection.Signal(nil), f.signalList...)
}

func (f *fakePullRejections) recordedRecords() []rejection.Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rejection.Record(nil), f.recordList...)
}

type fakeLessonStarter struct {
	mu          sync.Mutex
	lessonCalls []string
	retireCalls []string
	executions  map[string]int
	err         error
	retireErr   error
}

func newFakeLessonStarter() *fakeLessonStarter {
	return &fakeLessonStarter{executions: map[string]int{}}
}

func (f *fakeLessonStarter) StartLesson(_ context.Context, rejectionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	workflowID := httpapi.LessonWorkflowID(rejectionID)
	f.lessonCalls = append(f.lessonCalls, workflowID)
	if f.executions[workflowID] == 0 {
		f.executions[workflowID] = 1
	}
	return nil
}

func (f *fakeLessonStarter) StartRetire(_ context.Context, rejectionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.retireErr != nil {
		return f.retireErr
	}
	workflowID := httpapi.LessonRetireWorkflowID(rejectionID)
	f.retireCalls = append(f.retireCalls, workflowID)
	if f.executions[workflowID] == 0 {
		f.executions[workflowID] = 1
	}
	return nil
}

func (f *fakeLessonStarter) lesson() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lessonCalls...)
}

func (f *fakeLessonStarter) retire() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.retireCalls...)
}

func (f *fakeLessonStarter) executed(workflowID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.executions[workflowID]
}

// hookDecisions is a ledger fake with the real store's idempotence rule: the
// same id with the same digest is a duplicate, and the same id with different
// content is a conflict. A redelivery must produce the same digest.
type hookDecisions struct {
	mu      sync.Mutex
	entries []ledger.Entry
	digests map[string]string
}

func (f *hookDecisions) Append(_ context.Context, entry ledger.Entry) (ledger.AppendResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	digest, err := ledger.Digest(entry)
	if err != nil {
		return ledger.AppendResult{}, err
	}
	if f.digests == nil {
		f.digests = map[string]string{}
	}
	if existing, ok := f.digests[entry.ID]; ok {
		if existing != digest {
			return ledger.AppendResult{}, ledger.ErrConflict
		}
		return ledger.AppendResult{Entry: entry, Duplicate: true}, nil
	}
	f.entries = append(f.entries, entry)
	f.digests[entry.ID] = digest
	return ledger.AppendResult{Entry: entry}, nil
}

func (f *hookDecisions) List(_ context.Context, _ ledger.Filter) ([]ledger.Entry, string, error) {
	return nil, "", nil
}

func (f *hookDecisions) recorded() []ledger.Entry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ledger.Entry(nil), f.entries...)
}

func defaultRunMeta() runmeta.Record {
	return runmeta.Record{
		RunID:         pullRunID,
		Workspace:     "ws-1",
		Repository:    pullRepo,
		Agent:         "coder",
		Model:         "deepseek-chat",
		Stage:         "development",
		Role:          "writer",
		ClaimID:       "claim-1",
		Attempt:       1,
		CardProvider:  "github",
		CardProject:   "7",
		CardItem:      "PVTI_1",
		ConfigVersion: "abc123",
		CreatedAt:     time.Date(2026, 12, 13, 15, 1, 0, 0, time.UTC),
	}
}

func readPullJSON(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("../webhook/testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(raw)
}

func pullHarness(t *testing.T, mutate func(*httpapi.Deps)) (*harness, *fakePullRejections, *fakeLessonStarter) {
	t.Helper()
	rejections := newFakePullRejections()
	starter := newFakeLessonStarter()
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.PullHookSecret = []byte(pullSecret)
		d.Rejections = rejections
		d.LessonStarter = starter
		if mutate != nil {
			mutate(d)
		}
	})
	h.runMeta.set(defaultRunMeta())
	return h, rejections, starter
}

func pullDo(t *testing.T, handler http.Handler, secret, event, deliveryID, body string) *httptest.ResponseRecorder {
	t.Helper()
	return pullDoSigned(t, handler, secret, event, deliveryID, body, body)
}

func pullDoSigned(t *testing.T, handler http.Handler, secret, event, deliveryID, body, signedBody string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest("POST", "/v1/hooks/github/pull", strings.NewReader(body))
	if secret != "" {
		request.Header.Set(webhook.SignatureHeader, webhook.Sign([]byte(secret), []byte(signedBody)))
	}
	if event != "" {
		request.Header.Set(webhook.EventHeader, event)
	}
	if deliveryID != "" {
		request.Header.Set(webhook.DeliveryHeader, deliveryID)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

const minimalReviewTemplate = `{
  "action": "submitted",
  "review": {
    "id": 456,
    "state": "{{STATE}}",
    "commit_id": "{{COMMIT}}",
    "body": "fix the test",
    "html_url": "https://github.com/agentarchdev/agentarch/pull/123#pullrequestreview-456",
    "submitted_at": "2026-12-13T15:00:00Z",
    "user": {"login": "{{REVIEW_LOGIN}}", "type": "{{REVIEW_TYPE}}"}
  },
  "pull_request": {
    "number": 123,
    "html_url": "https://github.com/agentarchdev/agentarch/pull/123",
    "body": "{{BODY}}",
    "merged": false,
    "merged_at": null,
    "head": {"ref": "{{BRANCH}}", "sha": "{{HEAD}}", "repo": {"full_name": "{{HEAD_REPO}}"}},
    "base": {"ref": "main", "sha": "base", "repo": {"full_name": "{{REPO}}"}}
  },
  "repository": {"full_name": "{{REPO}}"},
  "sender": {"login": "{{SENDER_LOGIN}}", "type": "{{SENDER_TYPE}}"}
}`

func minimalReview(overrides map[string]string) string {
	values := map[string]string{
		"STATE": "CHANGES_REQUESTED", "COMMIT": pullHeadSHA, "HEAD": pullHeadSHA,
		"BRANCH": "agentarch/run-" + pullRunID, "REPO": pullRepo,
		"REVIEW_LOGIN": "alice", "REVIEW_TYPE": "User",
		"SENDER_LOGIN": "alice", "SENDER_TYPE": "User",
		"BODY": "",
	}
	for key, value := range overrides {
		values[key] = value
	}
	if _, ok := overrides["HEAD_REPO"]; !ok {
		values["HEAD_REPO"] = values["REPO"]
	}
	return strings.NewReplacer(
		"{{STATE}}", values["STATE"],
		"{{COMMIT}}", values["COMMIT"],
		"{{HEAD}}", values["HEAD"],
		"{{BRANCH}}", values["BRANCH"],
		"{{REPO}}", values["REPO"],
		"{{HEAD_REPO}}", values["HEAD_REPO"],
		"{{REVIEW_LOGIN}}", values["REVIEW_LOGIN"],
		"{{REVIEW_TYPE}}", values["REVIEW_TYPE"],
		"{{SENDER_LOGIN}}", values["SENDER_LOGIN"],
		"{{SENDER_TYPE}}", values["SENDER_TYPE"],
		"{{BODY}}", values["BODY"],
	).Replace(minimalReviewTemplate)
}

const minimalClosedTemplate = `{
  "action": "closed",
  "pull_request": {
    "number": {{NUMBER}},
    "title": "{{TITLE}}",
    "html_url": "{{URL}}",
    "body": "{{BODY}}",
    "merged": {{MERGED}},
    "merged_at": {{MERGED_AT}},
    "head": {"ref": "agentarch/run-11111111-1111-4111-8111-111111111111", "sha": "{{HEAD}}", "repo": {"full_name": "{{REPO}}"}},
    "base": {"ref": "main", "sha": "base", "repo": {"full_name": "{{REPO}}"}}
  },
  "repository": {"full_name": "{{REPO}}"},
  "sender": {"login": "{{SENDER_LOGIN}}", "type": "{{SENDER_TYPE}}"}
}`

func minimalClosed(overrides map[string]string) string {
	values := map[string]string{
		"NUMBER": "123", "TITLE": "Test pull request",
		"URL": "https://github.com/agentarchdev/agentarch/pull/123", "BODY": "",
		"MERGED": "false", "MERGED_AT": "null", "HEAD": pullHeadSHA, "REPO": pullRepo,
		"SENDER_LOGIN": "alice", "SENDER_TYPE": "User",
	}
	for key, value := range overrides {
		values[key] = value
	}
	return strings.NewReplacer(
		"{{NUMBER}}", values["NUMBER"],
		"{{TITLE}}", values["TITLE"],
		"{{URL}}", values["URL"],
		"{{BODY}}", values["BODY"],
		"{{MERGED}}", values["MERGED"],
		"{{MERGED_AT}}", values["MERGED_AT"],
		"{{HEAD}}", values["HEAD"],
		"{{REPO}}", values["REPO"],
		"{{SENDER_LOGIN}}", values["SENDER_LOGIN"],
		"{{SENDER_TYPE}}", values["SENDER_TYPE"],
	).Replace(minimalClosedTemplate)
}

func (f *fakeFactory) setSquad(squad *factory.Squad) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapshot.Squad = squad
}

func TestPullHookIsUnavailableWithoutASecret(t *testing.T) {
	h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) { d.PullHookSecret = nil })
	response := pullDo(t, h.handler, "", webhook.EventPullRequestReview, "delivery-1",
		readPullJSON(t, "pull_request_review.submitted.json"))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 || len(starter.retire()) != 0 {
		t.Fatalf("unconfigured hook did work: signals=%d lessons=%v retires=%v",
			rejections.signalCount(), starter.lesson(), starter.retire())
	}
}

func TestPullHookRejectsUnsignedAndTamperedDeliveries(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	body := readPullJSON(t, "pull_request_review.submitted.json")
	for _, tt := range []struct {
		name       string
		secret     string
		body       string
		signedBody string
	}{
		{name: "no signature", body: body, signedBody: body},
		{name: "wrong secret", secret: "other-secret", body: body, signedBody: body},
		{name: "body changed after signing", secret: pullSecret, body: body + " ", signedBody: body},
	} {
		t.Run(tt.name, func(t *testing.T) {
			response := pullDoSigned(t, h.handler, tt.secret, webhook.EventPullRequestReview, "delivery-1", tt.body, tt.signedBody)
			if response.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", response.Code)
			}
		})
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
		t.Fatalf("unsigned delivery wrote state: signals=%d lessons=%v", rejections.signalCount(), starter.lesson())
	}
	if strings.Contains(h.logs.String(), pullSecret) {
		t.Fatal("logs leaked the webhook secret")
	}
}

func TestPullHookRequiresDeliveryIDAndRejectsMalformedPayloads(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	valid := readPullJSON(t, "pull_request_review.submitted.json")
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "", valid)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("missing delivery status = %d, want 400", response.Code)
	}
	response = pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-bad", `{"action":`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("malformed status = %d, want 400", response.Code)
	}
	badType := strings.Replace(valid, `"id": 456`, `"id": "456"`, 1)
	response = pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-bad", badType)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("wrong field type status = %d, want 400", response.Code)
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
		t.Fatalf("malformed delivery wrote state: signals=%d lessons=%v", rejections.signalCount(), starter.lesson())
	}
}

func TestPullHookCapsTheBodyAtOneMiB(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	body := strings.Repeat("x", (1<<20)+1)
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-big", body)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "1 MiB") {
		t.Fatalf("status = %d body = %s, want 400 1 MiB", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
		t.Fatalf("oversized delivery wrote state: signals=%d lessons=%v", rejections.signalCount(), starter.lesson())
	}
}

func TestPullHookAcceptsAndIgnoresEventsThatMustNotStartALesson(t *testing.T) {
	tests := []struct {
		name  string
		event string
		body  string
	}{
		{name: "ping", event: "ping", body: `{"zen":"Keep it logically awesome."}`},
		{name: "other pull request event", event: webhook.EventPullRequest,
			body: strings.Replace(readPullJSON(t, "pull_request.closed.json"), `"action": "closed"`, `"action": "opened"`, 1)},
		{name: "other review event", event: webhook.EventPullRequestReview,
			body: strings.Replace(readPullJSON(t, "pull_request_review.submitted.json"), `"action": "submitted"`, `"action": "edited"`, 1)},
		{name: "commented review", event: webhook.EventPullRequestReview,
			body: minimalReview(map[string]string{"STATE": "COMMENTED"})},
		{name: "approved review", event: webhook.EventPullRequestReview,
			body: minimalReview(map[string]string{"STATE": "APPROVED"})},
		{name: "bot review author", event: webhook.EventPullRequestReview,
			body: minimalReview(map[string]string{"REVIEW_LOGIN": "agent-helper[bot]", "REVIEW_TYPE": "Bot"})},
		{name: "organization review author", event: webhook.EventPullRequestReview,
			body: minimalReview(map[string]string{"REVIEW_LOGIN": "agentarchdev", "REVIEW_TYPE": "Organization"})},
		{name: "bot pull request sender", event: webhook.EventPullRequest,
			body: minimalClosed(map[string]string{"SENDER_LOGIN": "agent-helper[bot]", "SENDER_TYPE": "Bot"})},
		{name: "merged close", event: webhook.EventPullRequest,
			body: minimalClosed(map[string]string{"MERGED": "true", "MERGED_AT": `"2026-12-13T15:10:00Z"`})},
		{name: "merged flag only", event: webhook.EventPullRequest,
			body: minimalClosed(map[string]string{"MERGED": "true"})},
		{name: "merged_at only", event: webhook.EventPullRequest,
			body: minimalClosed(map[string]string{"MERGED_AT": `"2026-12-13T15:10:00Z"`})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, rejections, starter := pullHarness(t, nil)
			response := pullDo(t, h.handler, pullSecret, tt.event, "delivery-ignore", tt.body)
			if response.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
			}
			if rejections.signalCount() != 0 || len(starter.lesson()) != 0 || len(starter.retire()) != 0 {
				t.Fatalf("ignored delivery wrote state: signals=%d lessons=%v retires=%v",
					rejections.signalCount(), starter.lesson(), starter.retire())
			}
		})
	}
}

func TestPullHookChangesRequestedRecordsSignalAndStartsLesson(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-review",
		readPullJSON(t, "pull_request_review.submitted.json"))
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
	}
	signals := rejections.recordedSignals()
	if len(signals) != 1 {
		t.Fatalf("signals = %+v, want one", signals)
	}
	signal := signals[0]
	wantID := rejection.ID(rejection.SourcePullRequestReview, pullReviewKey)
	if signal.RejectionID != wantID || signal.Source != rejection.SourcePullRequestReview ||
		signal.ProviderEventKey != pullReviewKey || signal.DeliveryID != "delivery-review" ||
		signal.Workspace != "ws-1" || signal.RunID != pullRunID || signal.Repository != pullRepo ||
		signal.PullRequest != pullPRNumber ||
		signal.PullRequestURL != "https://github.com/agentarchdev/agentarch/pull/123" ||
		signal.ReviewID != 456 || signal.CommentID != 0 || signal.Reviewer != "alice" ||
		signal.Disposition != rejection.DispositionReviewChangesRequested || signal.ReceivedAt.IsZero() {
		t.Fatalf("signal = %+v, want the review changes-requested signal with id %s", signal, wantID)
	}
	lessonCalls := starter.lesson()
	if len(lessonCalls) != 1 || lessonCalls[0] != "lesson-"+wantID {
		t.Fatalf("lesson starts = %v, want [lesson-%s]", lessonCalls, wantID)
	}
	if len(starter.retire()) != 0 {
		t.Fatalf("retire starts = %v, want none", starter.retire())
	}
	if records := rejections.recordedRecords(); len(records) != 0 {
		t.Fatalf("rejection records = %+v, want none written by the handler for a resolved role", records)
	}
}

func TestPullHookMergedWithLessonsOnMergeRecordsOutcomeSignal(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	h.factory.mu.Lock()
	h.factory.snapshot.Settings.Lessons = &factory.LessonSettings{OnMerge: true}
	h.factory.mu.Unlock()
	body := minimalClosed(map[string]string{"MERGED": "true", "MERGED_AT": `"2026-12-13T15:10:00Z"`})
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequest, "delivery-merged-lesson", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
	}
	signals := rejections.recordedSignals()
	wantID := rejection.ID(rejection.SourcePullRequestMerged, pullPRKey)
	if len(signals) != 1 || signals[0].RejectionID != wantID ||
		signals[0].Source != rejection.SourcePullRequestMerged ||
		signals[0].Disposition != rejection.DispositionPRMerged ||
		signals[0].ProviderEventKey != pullPRKey || signals[0].Workspace != "ws-1" ||
		signals[0].RunID != pullRunID || signals[0].PullRequest != pullPRNumber ||
		signals[0].Reason == "" || signals[0].Reviewer != "alice" {
		t.Fatalf("signals = %+v, want merged outcome signal %s", signals, wantID)
	}
	if got := starter.lesson(); len(got) != 1 || got[0] != "lesson-"+wantID {
		t.Fatalf("lesson starts = %v, want [lesson-%s]", got, wantID)
	}
}

func TestPullHookClosedUnmergedRecordsSignalAndStartsLesson(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequest, "delivery-close",
		readPullJSON(t, "pull_request.closed.json"))
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
	}
	signals := rejections.recordedSignals()
	if len(signals) != 1 {
		t.Fatalf("signals = %+v, want one", signals)
	}
	signal := signals[0]
	wantID := rejection.ID(rejection.SourcePullRequest, pullPRKey)
	if signal.RejectionID != wantID || signal.Source != rejection.SourcePullRequest ||
		signal.ProviderEventKey != pullPRKey || signal.ReviewID != 0 ||
		signal.Reviewer != "alice" || signal.Disposition != rejection.DispositionPRClosedUnmerged {
		t.Fatalf("signal = %+v, want closed-unmerged signal with id %s", signal, wantID)
	}
	lessonCalls := starter.lesson()
	if len(lessonCalls) != 1 || lessonCalls[0] != "lesson-"+wantID {
		t.Fatalf("lesson starts = %v, want [lesson-%s]", lessonCalls, wantID)
	}
}

func TestPullHookDismissedReviewStartsRetireWithSharedRejectionID(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	submitted := readPullJSON(t, "pull_request_review.submitted.json")
	dismissed := readPullJSON(t, "pull_request_review.dismissed.json")
	if response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-submit", submitted); response.Code != http.StatusAccepted {
		t.Fatalf("submitted status = %d", response.Code)
	}
	if response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-dismiss", dismissed); response.Code != http.StatusAccepted {
		t.Fatalf("dismissed status = %d: %s", response.Code, response.Body.String())
	}
	signals := rejections.recordedSignals()
	wantID := rejection.ID(rejection.SourcePullRequestReview, pullReviewKey)
	if len(signals) != 2 {
		t.Fatalf("signals = %+v, want submitted and dismissed signals sharing id %s", signals, wantID)
	}
	byAction := map[string]rejection.Signal{}
	for _, signal := range signals {
		if signal.RejectionID != wantID {
			t.Fatalf("signal = %+v, want shared rejection id %s", signal, wantID)
		}
		byAction[signal.Action()] = signal
	}
	if byAction[rejection.SignalActionSubmitted].Disposition != rejection.DispositionReviewChangesRequested ||
		byAction[rejection.SignalActionSubmitted].DeliveryID != "delivery-submit" {
		t.Fatalf("submitted signal = %+v, want the submitted delivery", byAction[rejection.SignalActionSubmitted])
	}
	if byAction[rejection.SignalActionDismissed].Disposition != rejection.DispositionReviewDismissed ||
		byAction[rejection.SignalActionDismissed].DeliveryID != "delivery-dismiss" {
		t.Fatalf("dismissed signal = %+v, want the dismissed delivery", byAction[rejection.SignalActionDismissed])
	}
	if signals[0].SignalKey() == signals[1].SignalKey() || signals[0].ConfigMapName() == signals[1].ConfigMapName() {
		t.Fatalf("signals share an action-scoped key: %+v", signals)
	}
	if records := rejections.recordedRecords(); len(records) != 0 {
		t.Fatalf("dismissal wrote rejection records = %+v, want none", records)
	}
	if lessons := starter.lesson(); len(lessons) != 1 || lessons[0] != "lesson-"+wantID {
		t.Fatalf("lesson starts = %v, want one for %s", lessons, wantID)
	}
	if retires := starter.retire(); len(retires) != 1 || retires[0] != "lesson-retire-"+wantID {
		t.Fatalf("retire starts = %v, want [lesson-retire-%s]", retires, wantID)
	}
}

func TestPullHookDismissalAloneRecordsReviewDismissedSignal(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-dismiss-alone",
		readPullJSON(t, "pull_request_review.dismissed.json"))
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
	}
	signals := rejections.recordedSignals()
	wantID := rejection.ID(rejection.SourcePullRequestReview, pullReviewKey)
	if len(signals) != 1 || signals[0].RejectionID != wantID ||
		signals[0].ProviderEventKey != pullReviewKey ||
		signals[0].Disposition != rejection.DispositionReviewDismissed ||
		signals[0].DeliveryID != "delivery-dismiss-alone" {
		t.Fatalf("dismissal signals = %+v, want one review_dismissed signal %s", signals, wantID)
	}
	if len(starter.lesson()) != 0 || len(starter.retire()) != 1 || starter.retire()[0] != "lesson-retire-"+wantID {
		t.Fatalf("lesson=%v retire=%v, want only retire for %s", starter.lesson(), starter.retire(), wantID)
	}
}

func TestPullHookDismissalBeforeSubmissionDoesNotStartLesson(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	dismissed := readPullJSON(t, "pull_request_review.dismissed.json")
	submitted := readPullJSON(t, "pull_request_review.submitted.json")
	if response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-dismiss-first", dismissed); response.Code != http.StatusAccepted {
		t.Fatalf("dismissed status = %d: %s", response.Code, response.Body.String())
	}
	if response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-submit-second", submitted); response.Code != http.StatusAccepted {
		t.Fatalf("submitted status = %d: %s", response.Code, response.Body.String())
	}
	wantID := rejection.ID(rejection.SourcePullRequestReview, pullReviewKey)
	signals := rejections.recordedSignals()
	if len(signals) != 2 {
		t.Fatalf("signals = %+v, want dismissed and submitted action-scoped signals", signals)
	}
	for _, signal := range signals {
		if signal.RejectionID != wantID {
			t.Fatalf("signal = %+v, want shared rejection id %s", signal, wantID)
		}
	}
	if got := starter.lesson(); len(got) != 0 {
		t.Fatalf("dismissal-first started lesson workflows: %v", got)
	}
	if got := starter.retire(); len(got) != 1 || got[0] != "lesson-retire-"+wantID {
		t.Fatalf("retire starts = %v, want only [lesson-retire-%s]", got, wantID)
	}
}

func TestPullHookDismissalRecordsSenderAsReviewer(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	body := strings.Replace(
		minimalReview(map[string]string{
			"STATE": "DISMISSED", "REVIEW_LOGIN": "alice", "REVIEW_TYPE": "User",
			"SENDER_LOGIN": "bob", "SENDER_TYPE": "User",
		}),
		`"action": "submitted"`, `"action": "dismissed"`, 1)
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-dismiss-bob", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
	}
	signals := rejections.recordedSignals()
	if len(signals) != 1 || signals[0].Reviewer != "bob" ||
		signals[0].Disposition != rejection.DispositionReviewDismissed {
		t.Fatalf("dismissal signals = %+v, want reviewer bob on the dismissal signal", signals)
	}
	wantID := rejection.ID(rejection.SourcePullRequestReview, pullReviewKey)
	if got := starter.retire(); len(got) != 1 || got[0] != "lesson-retire-"+wantID {
		t.Fatalf("retire starts = %v, want [lesson-retire-%s]", got, wantID)
	}
}

func TestPullHookConfiguredBoardLoginIsNotAReviewer(t *testing.T) {
	h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) {
		d.BoardLogins = []string{"agentarch-board"}
	})
	boardBody := minimalReview(map[string]string{
		"REVIEW_LOGIN": "agentarch-board", "REVIEW_TYPE": "User",
		"SENDER_LOGIN": "alice", "SENDER_TYPE": "User",
	})
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-board-review", boardBody)
	if response.Code != http.StatusAccepted {
		t.Fatalf("board review status = %d, want 202: %s", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 || len(starter.retire()) != 0 {
		t.Fatalf("board login review wrote state: signals=%d lessons=%v retires=%v",
			rejections.signalCount(), starter.lesson(), starter.retire())
	}
	// An ordinary User is still accepted.
	userBody := minimalReview(map[string]string{
		"REVIEW_LOGIN": "alice", "REVIEW_TYPE": "User",
		"SENDER_LOGIN": "alice", "SENDER_TYPE": "User",
	})
	response = pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-human-review", userBody)
	if response.Code != http.StatusAccepted {
		t.Fatalf("human review status = %d, want 202: %s", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 1 || len(starter.lesson()) != 1 {
		t.Fatalf("human review signals=%d lessons=%v, want one each", rejections.signalCount(), starter.lesson())
	}
}

func TestPullHookSeparatesSamePRNumberAcrossRepositories(t *testing.T) {
	const (
		runB   = "22222222-2222-4222-8222-222222222222"
		repoB  = "org/repo-b"
		repoA  = "org/repo-a"
		keyAID = "org/repo-a#pr-123"
		keyBID = "org/repo-b#pr-123"
	)
	h, rejections, starter := pullHarness(t, nil)
	metaA := defaultRunMeta()
	metaA.RunID = pullRunID
	metaA.Repository = repoA
	h.runMeta.set(metaA)
	metaB := defaultRunMeta()
	metaB.RunID = runB
	metaB.Repository = repoB
	h.runMeta.set(metaB)

	bodyA := strings.ReplaceAll(strings.ReplaceAll(readPullJSON(t, "pull_request.closed.json"), pullRepo, repoA), "agentarchdev/agentarch", repoA)
	bodyB := strings.ReplaceAll(minimalClosed(map[string]string{"REPO": repoB}), pullRunID, runB)
	bodyB = strings.ReplaceAll(bodyB, pullRepo, repoB)

	if response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequest, "delivery-a", bodyA); response.Code != http.StatusAccepted {
		t.Fatalf("repo A status = %d: %s", response.Code, response.Body.String())
	}
	if response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequest, "delivery-b", bodyB); response.Code != http.StatusAccepted {
		t.Fatalf("repo B status = %d: %s", response.Code, response.Body.String())
	}
	signals := rejections.recordedSignals()
	if len(signals) != 2 {
		t.Fatalf("signals = %+v, want one per repository", signals)
	}
	idA := rejection.ID(rejection.SourcePullRequest, keyAID)
	idB := rejection.ID(rejection.SourcePullRequest, keyBID)
	if idA == idB {
		t.Fatalf("repositories share rejection id %s", idA)
	}
	seenIDs := map[string]string{}
	seenNames := map[string]bool{}
	for _, signal := range signals {
		seenIDs[signal.RejectionID] = signal.Repository
		if seenNames[signal.ConfigMapName()] {
			t.Fatalf("repositories share signal ConfigMap name %q", signal.ConfigMapName())
		}
		seenNames[signal.ConfigMapName()] = true
	}
	if seenIDs[idA] != repoA || seenIDs[idB] != repoB {
		t.Fatalf("signal ids = %v, want repo A id %s and repo B id %s", seenIDs, idA, idB)
	}
	starts := starter.lesson()
	if len(starts) != 2 || starts[0] == starts[1] ||
		starts[0] != "lesson-"+idA || starts[1] != "lesson-"+idB {
		t.Fatalf("lesson starts = %v, want lesson-%s and lesson-%s", starts, idA, idB)
	}
	if starter.executed("lesson-"+idA) != 1 || starter.executed("lesson-"+idB) != 1 {
		t.Fatalf("executions = %v, want one execution for each repository workflow", starter.executions)
	}
}

func TestPullHookUnknownOrUnlinkedRunIsAcceptedWithoutSignal(t *testing.T) {
	t.Run("branch has no run id and body has none", func(t *testing.T) {
		h, rejections, starter := pullHarness(t, nil)
		body := readPullJSON(t, "pull_request_review.submitted.json")
		body = strings.ReplaceAll(body, "agentarch/run-"+pullRunID, "feature/no-run")
		body = strings.ReplaceAll(body, "run-"+pullRunID, "run-renamed-by-human")
		response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-unlinked", body)
		if response.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", response.Code)
		}
		if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
			t.Fatalf("unlinked PR wrote state: signals=%d lessons=%v", rejections.signalCount(), starter.lesson())
		}
		assertLogContains(t, h.logs.String(), "pr_not_linked", "123")
	})
	t.Run("run metadata missing", func(t *testing.T) {
		h, rejections, starter := pullHarness(t, nil)
		body := readPullJSON(t, "pull_request_review.submitted.json")
		body = strings.ReplaceAll(body, pullRunID, "99999999-9999-4999-8999-999999999999")
		response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-unknown", body)
		if response.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", response.Code)
		}
		if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
			t.Fatalf("unknown run wrote state: signals=%d lessons=%v", rejections.signalCount(), starter.lesson())
		}
		assertLogContains(t, h.logs.String(), "pr_not_linked", "123")
	})
	t.Run("repository mismatch", func(t *testing.T) {
		h, rejections, starter := pullHarness(t, nil)
		meta := defaultRunMeta()
		meta.Repository = "someone-else/agentarch"
		h.runMeta.set(meta)
		response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-mismatch",
			readPullJSON(t, "pull_request_review.submitted.json"))
		if response.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", response.Code)
		}
		if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
			t.Fatalf("repository mismatch wrote state: signals=%d lessons=%v", rejections.signalCount(), starter.lesson())
		}
		assertLogContains(t, h.logs.String(), "pr_not_linked", "123")
	})
	t.Run("workspace is not configured", func(t *testing.T) {
		h, rejections, starter := pullHarness(t, nil)
		h.factory.setError(factory.ErrNotConfigured)
		response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-no-workspace",
			readPullJSON(t, "pull_request_review.submitted.json"))
		if response.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", response.Code)
		}
		if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
			t.Fatalf("missing workspace wrote state: signals=%d lessons=%v", rejections.signalCount(), starter.lesson())
		}
		assertLogContains(t, h.logs.String(), "pr_not_linked", "123")
	})
}

func TestPullHookMetadataReadFailureIsRetryable(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	h.runMeta.setError(errors.New("apiserver down"))
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-meta-fail",
		readPullJSON(t, "pull_request_review.submitted.json"))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", response.Code)
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
		t.Fatalf("metadata failure wrote state: signals=%d lessons=%v", rejections.signalCount(), starter.lesson())
	}
	h.runMeta.setError(nil)
	response = pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-meta-fail",
		readPullJSON(t, "pull_request_review.submitted.json"))
	if response.Code != http.StatusAccepted {
		t.Fatalf("retry status = %d, want 202: %s", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 1 || len(starter.lesson()) != 1 {
		t.Fatalf("retry signals=%d lessons=%v, want one each", rejections.signalCount(), starter.lesson())
	}
}

func TestPullHookStaleReviewRecordsStaleSignalAndNoLesson(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	oldCommit := "0000000000000000000000000000000000000000"
	body := minimalReview(map[string]string{"COMMIT": oldCommit, "HEAD": pullHeadSHA})
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-stale", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
	}
	signals := rejections.recordedSignals()
	if len(signals) != 1 || signals[0].Disposition != rejection.DispositionStale {
		t.Fatalf("stale signals = %+v, want one stale signal", signals)
	}
	if signals[0].RejectionID != rejection.ID(rejection.SourcePullRequestReview, pullReviewKey) {
		t.Fatalf("stale signal id = %q, want the review-derived id", signals[0].RejectionID)
	}
	if len(starter.lesson()) != 0 || len(starter.retire()) != 0 {
		t.Fatalf("stale review started work: lessons=%v retires=%v", starter.lesson(), starter.retire())
	}
	if records := rejections.recordedRecords(); len(records) != 0 {
		t.Fatalf("stale review wrote rejection records = %+v", records)
	}
	wantLog := "review 456 targets commit " + oldCommit + ", the pull request head is " + pullHeadSHA + "; no lesson"
	if !strings.Contains(h.logs.String(), wantLog) {
		t.Fatalf("logs = %s, want stale message %q", h.logs.String(), wantLog)
	}
}

func TestPullHookStaleRedeliveryAfterSubmissionDoesNotConflict(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	if response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-submit",
		minimalReview(nil)); response.Code != http.StatusAccepted {
		t.Fatalf("submitted status = %d, want 202: %s", response.Code, response.Body.String())
	}
	// The same review id arrives classified stale (for example after the PR
	// head moved). It shares the rejection id but has its own action scope, so
	// the create-only signal write must not conflict with the submitted one.
	staleBody := minimalReview(map[string]string{"COMMIT": "0000000000000000000000000000000000000000"})
	if response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-stale-after",
		staleBody); response.Code != http.StatusAccepted {
		t.Fatalf("stale status = %d, want 202 (not 500 conflict): %s", response.Code, response.Body.String())
	}
	// A redelivery of the stale event is also accepted as a duplicate.
	if response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-stale-after",
		staleBody); response.Code != http.StatusAccepted {
		t.Fatalf("stale replay status = %d, want 202: %s", response.Code, response.Body.String())
	}
	signals := rejections.recordedSignals()
	wantID := rejection.ID(rejection.SourcePullRequestReview, pullReviewKey)
	if len(signals) != 2 {
		t.Fatalf("signals = %+v, want submitted and stale signals", signals)
	}
	byAction := map[string]rejection.Signal{}
	for _, signal := range signals {
		if signal.RejectionID != wantID {
			t.Fatalf("signal id = %q, want shared %s", signal.RejectionID, wantID)
		}
		byAction[signal.Action()] = signal
	}
	if byAction[rejection.SignalActionSubmitted].Disposition != rejection.DispositionReviewChangesRequested ||
		byAction[rejection.SignalActionStale].Disposition != rejection.DispositionStale {
		t.Fatalf("signals by action = %+v", byAction)
	}
	if byAction[rejection.SignalActionSubmitted].SignalKey() == byAction[rejection.SignalActionStale].SignalKey() {
		t.Fatalf("stale and submitted share a signal key: %+v", byAction)
	}
	if got := starter.lesson(); len(got) != 1 || got[0] != "lesson-"+wantID {
		t.Fatalf("lesson starts = %v, want one from the submitted delivery", got)
	}
}

func TestPullHookDismissalChecksTheExplicitDismissalAction(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	// Dismissal first, then a later submitted delivery: the submitted signal is
	// the most recent for the shared rejection id, so the hook must ask for the
	// dismissal action explicitly and suppress the lesson.
	if response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-dismiss-first",
		readPullJSON(t, "pull_request_review.dismissed.json")); response.Code != http.StatusAccepted {
		t.Fatalf("dismissed status = %d: %s", response.Code, response.Body.String())
	}
	if response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-submit-second",
		readPullJSON(t, "pull_request_review.submitted.json")); response.Code != http.StatusAccepted {
		t.Fatalf("submitted status = %d: %s", response.Code, response.Body.String())
	}
	wantKey := rejection.SignalKey(
		rejection.EventKey(rejection.SourcePullRequestReview, pullReviewKey),
		rejection.SignalActionDismissed,
	)
	found := false
	for _, key := range rejections.actionLookups() {
		if key == wantKey {
			found = true
		}
	}
	if !found {
		t.Fatalf("dismissal lookups = %v, want explicit %q", rejections.actionLookups(), wantKey)
	}
	if got := starter.lesson(); len(got) != 0 {
		t.Fatalf("submitted after dismissal started lessons: %v", got)
	}
	if got := starter.retire(); len(got) != 1 {
		t.Fatalf("retire starts = %v, want one from the dismissal", got)
	}
}

func TestPullHookStaleReviewEmptyHeadOrCommitIsAcceptedAsCurrent(t *testing.T) {
	for _, overrides := range []map[string]string{
		{"COMMIT": "", "HEAD": pullHeadSHA},
		{"COMMIT": oldPullSHA(), "HEAD": ""},
	} {
		h, _, starter := pullHarness(t, nil)
		response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-empty-commit",
			minimalReview(overrides))
		if response.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", response.Code)
		}
		if len(starter.lesson()) != 1 {
			t.Fatalf("lesson starts = %v, want one when commit/head is empty", starter.lesson())
		}
	}
}

func oldPullSHA() string { return "ffffffffffffffffffffffffffffffffffffffff" }

func TestPullHookResolvesRoleFromSquadWhenMetadataOmitsIt(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	meta := defaultRunMeta()
	meta.Role = ""
	h.runMeta.set(meta)
	h.factory.setSquad(&factory.Squad{
		Leader: "lead",
		Members: []factory.SquadMember{
			{Role: "writer", Agent: "coder"},
			{Role: "reviewer", Agent: "reviewer-agent"},
		},
	})
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-role-fallback",
		readPullJSON(t, "pull_request_review.submitted.json"))
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 1 || len(starter.lesson()) != 1 {
		t.Fatalf("signals=%d lessons=%v, want one each", rejections.signalCount(), starter.lesson())
	}
	if records := rejections.recordedRecords(); len(records) != 0 {
		t.Fatalf("resolved role wrote rejection records = %+v", records)
	}
}

func TestPullHookUnresolvedRoleRecordsRejectionAndStartsNoLesson(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*harness)
	}{
		{name: "no metadata role and no squad", mutate: func(h *harness) {
			meta := defaultRunMeta()
			meta.Role = ""
			h.runMeta.set(meta)
		}},
		{name: "ambiguous squad role", mutate: func(h *harness) {
			meta := defaultRunMeta()
			meta.Role = ""
			h.runMeta.set(meta)
			h.factory.setSquad(&factory.Squad{
				Leader: "lead",
				Members: []factory.SquadMember{
					{Role: "writer", Agent: "coder"},
					{Role: "reviewer", Agent: "coder"},
				},
			})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cards := &fakeHookCards{card: board.Card{URL: "https://github.com/agentarchdev/agentarch/issues/42"}}
			h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) {
				d.Cards = hookCardResolverFor(cards, nil)
			})
			tt.mutate(h)
			response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-role-unresolved",
				readPullJSON(t, "pull_request_review.submitted.json"))
			if response.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
			}
			if rejections.signalCount() != 1 {
				t.Fatalf("signals = %+v, want one", rejections.recordedSignals())
			}
			if len(starter.lesson()) != 0 || len(starter.retire()) != 0 {
				t.Fatalf("unresolved role started work: lessons=%v retires=%v", starter.lesson(), starter.retire())
			}
			records := rejections.recordedRecords()
			if len(records) != 1 {
				t.Fatalf("rejection records = %+v, want one role_unresolved record", records)
			}
			record := records[0]
			wantID := rejection.ID(rejection.SourcePullRequestReview, pullReviewKey)
			if record.ID != wantID || record.Status != rejection.StatusRoleUnresolved ||
				record.Source != rejection.SourcePullRequestReview || record.Trigger != rejection.TriggerPRChangesRequested ||
				record.Workspace != "ws-1" || record.RunID != pullRunID ||
				record.ClaimID != "claim-1" || record.Stage != "development" || record.Role != "" ||
				record.PullRequest != "https://github.com/agentarchdev/agentarch/pull/123" ||
				record.ReviewID != 456 || record.ReviewedBy != "alice" ||
				record.DeliveryID != "delivery-role-unresolved" || record.ReasonPresent ||
				record.Card != cards.card.URL {
				t.Fatalf("role_unresolved record = %+v, want card %q", record, cards.card.URL)
			}
			if refs := cards.readRefs(); len(refs) != 1 || refs[0] != (board.ItemRef{Board: "7", Item: "PVTI_1"}) {
				t.Fatalf("card refs read = %+v, want the metadata refs", refs)
			}
			if workspaces := cards.resolvedWorkspaces(); len(workspaces) != 1 || workspaces[0] != "ws-1" {
				t.Fatalf("card workspaces resolved = %v, want [ws-1]", workspaces)
			}
			assertLogContains(t, h.logs.String(), "role_unresolved", wantID)
		})
	}
}

func TestPullHookDuplicateReplayKeepsOneSignalAndOneExecution(t *testing.T) {
	decisions := &hookDecisions{}
	h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) {
		d.Decisions = decisions
	})
	body := readPullJSON(t, "pull_request_review.submitted.json")
	for attempt := 0; attempt < 2; attempt++ {
		response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-review", body)
		if response.Code != http.StatusAccepted {
			t.Fatalf("attempt %d status = %d, want 202: %s", attempt, response.Code, response.Body.String())
		}
		// Let the handler's receive time move between deliveries. The ledger
		// entry must not depend on it.
		time.Sleep(2 * time.Millisecond)
	}
	if rejections.signalCount() != 1 {
		t.Fatalf("signals after replay = %d, want 1", rejections.signalCount())
	}
	entries := decisions.recorded()
	if len(entries) != 1 {
		t.Fatalf("decision entries after replay = %+v, want one", entries)
	}
	wantID := rejection.ID(rejection.SourcePullRequestReview, pullReviewKey)
	if entries[0].Kind != "rejection_recorded" || entries[0].ID != "rejection:"+wantID+":submitted" {
		t.Fatalf("decision entry = %+v, want one rejection_recorded for %s", entries[0], wantID)
	}
	if want := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC); !entries[0].OccurredAt.Equal(want) {
		t.Fatalf("occurred_at = %s, want payload submitted_at %s", entries[0].OccurredAt, want)
	}
	if calls := starter.lesson(); len(calls) != 2 || calls[0] != "lesson-"+wantID || calls[1] != "lesson-"+wantID {
		t.Fatalf("lesson calls = %v, want two idempotent starts with lesson-%s", calls, wantID)
	}
	if got := starter.executed("lesson-" + wantID); got != 1 {
		t.Fatalf("executions for lesson-%s = %d, want 1", wantID, got)
	}
}

func TestPullHookStartFailureIsRetryableAndHeals(t *testing.T) {
	t.Run("lesson", func(t *testing.T) {
		h, rejections, starter := pullHarness(t, nil)
		starter.err = errors.New("temporal unavailable")
		body := readPullJSON(t, "pull_request_review.submitted.json")
		response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-start-fail", body)
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("first status = %d, want 500", response.Code)
		}
		if rejections.signalCount() != 1 {
			t.Fatalf("signals after failed start = %d, want the durable signal", rejections.signalCount())
		}
		if got := len(starter.lesson()); got != 0 {
			t.Fatalf("successful lesson calls after failed start = %d, want 0", got)
		}
		starter.err = nil
		response = pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-start-fail", body)
		if response.Code != http.StatusAccepted {
			t.Fatalf("retry status = %d, want 202: %s", response.Code, response.Body.String())
		}
		wantID := rejection.ID(rejection.SourcePullRequestReview, pullReviewKey)
		if rejections.signalCount() != 1 {
			t.Fatalf("signals after retry = %d, want still one", rejections.signalCount())
		}
		if calls := starter.lesson(); len(calls) != 1 || calls[0] != "lesson-"+wantID {
			t.Fatalf("lesson calls after retry = %v, want [lesson-%s]", calls, wantID)
		}
		if starter.executed("lesson-"+wantID) != 1 {
			t.Fatalf("executions = %d, want 1", starter.executed("lesson-"+wantID))
		}
	})
	t.Run("retire", func(t *testing.T) {
		h, rejections, starter := pullHarness(t, nil)
		starter.retireErr = errors.New("temporal unavailable")
		body := readPullJSON(t, "pull_request_review.dismissed.json")
		response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-retire-fail", body)
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("first status = %d, want 500", response.Code)
		}
		if rejections.signalCount() != 1 || len(starter.retire()) != 0 {
			t.Fatalf("after failed retire: signals=%d retires=%v", rejections.signalCount(), starter.retire())
		}
		starter.retireErr = nil
		response = pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-retire-fail", body)
		if response.Code != http.StatusAccepted {
			t.Fatalf("retry status = %d, want 202", response.Code)
		}
		wantID := rejection.ID(rejection.SourcePullRequestReview, pullReviewKey)
		if rejections.signalCount() != 1 || len(starter.retire()) != 1 || starter.retire()[0] != "lesson-retire-"+wantID {
			t.Fatalf("after retry: signals=%d retires=%v", rejections.signalCount(), starter.retire())
		}
	})
}

func TestPullHookSignalFailureIsRetryableAndDoesNotStartWork(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	rejections.signalErr = errors.New("apiserver down")
	body := readPullJSON(t, "pull_request_review.submitted.json")
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-signal-fail", body)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", response.Code)
	}
	if len(starter.lesson()) != 0 {
		t.Fatalf("lesson started after signal failure: %v", starter.lesson())
	}
	rejections.signalErr = nil
	response = pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-signal-fail", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("retry status = %d, want 202", response.Code)
	}
	if rejections.signalCount() != 1 || len(starter.lesson()) != 1 {
		t.Fatalf("retry signals=%d lessons=%v, want one each", rejections.signalCount(), starter.lesson())
	}
}

func TestPullHookRoleUnresolvedRecordFailureIsRetryable(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	meta := defaultRunMeta()
	meta.Role = ""
	h.runMeta.set(meta)
	rejections.recordErr = errors.New("apiserver down")
	body := readPullJSON(t, "pull_request_review.submitted.json")
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-record-fail", body)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("first status = %d, want 500", response.Code)
	}
	if rejections.signalCount() != 1 || len(starter.lesson()) != 0 {
		t.Fatalf("after record failure: signals=%d lessons=%v", rejections.signalCount(), starter.lesson())
	}
	rejections.recordErr = nil
	response = pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-record-fail", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("retry status = %d, want 202: %s", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 1 || len(rejections.recordedRecords()) != 1 || len(starter.lesson()) != 0 {
		t.Fatalf("after retry: signals=%d records=%d lessons=%v",
			rejections.signalCount(), len(rejections.recordedRecords()), starter.lesson())
	}
}

func TestPullHookMissingDependenciesReport500(t *testing.T) {
	t.Run("signal store", func(t *testing.T) {
		h, _, _ := pullHarness(t, func(d *httpapi.Deps) { d.Rejections = nil })
		response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-nil-signals",
			readPullJSON(t, "pull_request_review.submitted.json"))
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", response.Code)
		}
	})
	t.Run("starter", func(t *testing.T) {
		h, rejections, _ := pullHarness(t, func(d *httpapi.Deps) { d.LessonStarter = nil })
		response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-nil-starter",
			readPullJSON(t, "pull_request_review.submitted.json"))
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", response.Code)
		}
		if rejections.signalCount() != 1 {
			t.Fatalf("signals = %d, want the durable signal left for retry", rejections.signalCount())
		}
	})
}

func TestPullHookDismissalStartsRetireEvenWhenRoleCannotResolve(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	meta := defaultRunMeta()
	meta.Role = ""
	h.runMeta.set(meta)
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-dismiss-norole",
		readPullJSON(t, "pull_request_review.dismissed.json"))
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 1 || len(starter.retire()) != 1 || len(starter.lesson()) != 0 {
		t.Fatalf("dismissal: signals=%d retires=%v lessons=%v", rejections.signalCount(), starter.retire(), starter.lesson())
	}
}

func TestPullHookRejectsOversizedAndKeepsEmptyEventAccepted(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	response := pullDo(t, h.handler, pullSecret, "", "delivery-no-event", `{"action":"closed"}`)
	if response.Code != http.StatusAccepted {
		t.Fatalf("missing event status = %d, want 202", response.Code)
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
		t.Fatalf("missing event wrote state: signals=%d lessons=%v", rejections.signalCount(), starter.lesson())
	}
}

func assertLogContains(t *testing.T, logs string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(logs, part) {
			t.Fatalf("logs = %s, want %q", logs, part)
		}
	}
}

func TestPullHookUnresolvedRoleCardReadFailureStillRecords(t *testing.T) {
	cases := []struct {
		name      string
		configure func(*httpapi.Deps)
	}{
		{
			name: "card read error",
			configure: func(d *httpapi.Deps) {
				d.Cards = hookCardResolverFor(
					&fakeHookCards{err: errors.New("card reader unavailable")}, nil)
			},
		},
		{
			name: "card resolver error",
			configure: func(d *httpapi.Deps) {
				d.Cards = hookCardResolverFor(nil, errors.New("board config unavailable"))
			},
		},
		{
			name: "missing card resolver",
			configure: func(d *httpapi.Deps) {
				d.Cards = nil
			},
		},
		{
			name: "resolved card has no URL",
			configure: func(d *httpapi.Deps) {
				d.Cards = hookCardResolverFor(&fakeHookCards{}, nil)
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			h, rejections, starter := pullHarness(t, tt.configure)
			meta := defaultRunMeta()
			meta.Role = ""
			h.runMeta.set(meta)

			response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-role-unresolved",
				readPullJSON(t, "pull_request_review.submitted.json"))
			if response.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
			}
			if rejections.signalCount() != 1 {
				t.Fatalf("signals = %+v, want one", rejections.recordedSignals())
			}
			if len(starter.lesson()) != 0 || len(starter.retire()) != 0 {
				t.Fatalf("unresolved role started work: lessons=%v retires=%v", starter.lesson(), starter.retire())
			}
			records := rejections.recordedRecords()
			if len(records) != 1 {
				t.Fatalf("rejection records = %+v, want one role_unresolved record", records)
			}
			record := records[0]
			if record.Status != rejection.StatusRoleUnresolved || record.Card != "" {
				t.Fatalf("record = %+v, want role_unresolved with no fabricated card URL", record)
			}
			if err := record.Validate(); err != nil {
				t.Fatalf("record.Validate() = %v", err)
			}
			wantID := rejection.ID(rejection.SourcePullRequestReview, pullReviewKey)
			assertLogContains(t, h.logs.String(), "role_unresolved", wantID)
		})
	}
}

func TestPullHookUnresolvedRoleCardURLIsRedactedAndBounded(t *testing.T) {
	secret := "ghp_" + strings.Repeat("a", 36)
	longURL := "https://example.invalid/cards/" + strings.Repeat("x", 2000)

	cases := []struct {
		name     string
		metaURL  string
		cardURL  string
		nilCards bool
		check    func(t *testing.T, got string)
	}{
		{
			name:    "credential-shaped reader URL is redacted",
			cardURL: "https://github.com/agentarchdev/agentarch/issues/42?token=" + secret,
			check: func(t *testing.T, got string) {
				if strings.Contains(got, secret) || !strings.Contains(got, "[redacted]") {
					t.Fatalf("card URL = %q, want credential redacted", got)
				}
			},
		},
		{
			name:    "oversized reader URL is bounded",
			cardURL: longURL,
			check: func(t *testing.T, got string) {
				if utf8.RuneCountInString(got) > rejection.MaxURLChars {
					t.Fatalf("card URL length = %d, want <= %d", utf8.RuneCountInString(got), rejection.MaxURLChars)
				}
			},
		},
		{
			name:     "metadata fallback URL is redacted without a reader",
			metaURL:  "https://github.com/agentarchdev/agentarch/issues/42?token=" + secret,
			nilCards: true,
			check: func(t *testing.T, got string) {
				if strings.Contains(got, secret) || !strings.Contains(got, "[redacted]") {
					t.Fatalf("fallback card URL = %q, want credential redacted", got)
				}
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) {
				if tt.nilCards {
					d.Cards = nil
					return
				}
				d.Cards = hookCardResolverFor(&fakeHookCards{card: board.Card{URL: tt.cardURL}}, nil)
			})
			meta := defaultRunMeta()
			meta.Role = ""
			meta.CardURL = tt.metaURL
			h.runMeta.set(meta)

			response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-role-unresolved",
				readPullJSON(t, "pull_request_review.submitted.json"))
			if response.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
			}
			if len(starter.lesson()) != 0 || len(starter.retire()) != 0 {
				t.Fatalf("unresolved role started work: lessons=%v retires=%v", starter.lesson(), starter.retire())
			}
			records := rejections.recordedRecords()
			if len(records) != 1 {
				t.Fatalf("rejection records = %+v, want one role_unresolved record", records)
			}
			record := records[0]
			tt.check(t, record.Card)
			if err := record.Validate(); err != nil {
				t.Fatalf("record.Validate() = %v", err)
			}
		})
	}
}
