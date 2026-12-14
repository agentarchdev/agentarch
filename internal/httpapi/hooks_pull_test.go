package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

const (
	pullSecret   = "pull-hook-secret"
	pullRunID    = "11111111-1111-4111-8111-111111111111"
	pullRepo     = "agentarchdev/agentarch"
	pullHeadSHA  = "abcdef0123456789abcdef0123456789abcdef01"
	pullPRNumber = 123
)

type fakePullRejections struct {
	mu         sync.Mutex
	signals    map[string]rejection.Signal
	signalList []rejection.Signal
	records    map[string]rejection.Record
	recordList []rejection.Record
	signalErr  error
	recordErr  error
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
	key := signal.EventKey()
	if _, exists := f.signals[key]; exists {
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
		if key == identifier || signal.RejectionID == identifier {
			return signal, nil
		}
	}
	return rejection.Signal{}, rejection.ErrNotFound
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
		CardURL:       "https://github.com/agentarchdev/agentarch/issues/1",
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
    "head": {"ref": "{{BRANCH}}", "sha": "{{HEAD}}"},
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
	return strings.NewReplacer(
		"{{STATE}}", values["STATE"],
		"{{COMMIT}}", values["COMMIT"],
		"{{HEAD}}", values["HEAD"],
		"{{BRANCH}}", values["BRANCH"],
		"{{REPO}}", values["REPO"],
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
    "number": 123,
    "html_url": "https://github.com/agentarchdev/agentarch/pull/123",
    "body": "",
    "merged": {{MERGED}},
    "merged_at": {{MERGED_AT}},
    "head": {"ref": "agentarch/run-11111111-1111-4111-8111-111111111111", "sha": "{{HEAD}}"},
    "base": {"ref": "main", "sha": "base", "repo": {"full_name": "{{REPO}}"}}
  },
  "repository": {"full_name": "{{REPO}}"},
  "sender": {"login": "{{SENDER_LOGIN}}", "type": "{{SENDER_TYPE}}"}
}`

func minimalClosed(overrides map[string]string) string {
	values := map[string]string{
		"MERGED": "false", "MERGED_AT": "null", "HEAD": pullHeadSHA, "REPO": pullRepo,
		"SENDER_LOGIN": "alice", "SENDER_TYPE": "User",
	}
	for key, value := range overrides {
		values[key] = value
	}
	return strings.NewReplacer(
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
	wantID := rejection.ID(rejection.SourcePullRequestReview, "456")
	if signal.RejectionID != wantID || signal.Source != rejection.SourcePullRequestReview ||
		signal.ProviderEventKey != "456" || signal.DeliveryID != "delivery-review" ||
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
	wantID := rejection.ID(rejection.SourcePullRequest, "123")
	if signal.RejectionID != wantID || signal.Source != rejection.SourcePullRequest ||
		signal.ProviderEventKey != "123" || signal.ReviewID != 0 ||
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
	wantID := rejection.ID(rejection.SourcePullRequestReview, "456")
	if len(signals) != 1 || signals[0].RejectionID != wantID {
		t.Fatalf("signals = %+v, want the one submitted signal with id %s", signals, wantID)
	}
	if signals[0].Disposition != rejection.DispositionReviewChangesRequested || signals[0].DeliveryID != "delivery-submit" {
		t.Fatalf("first signal = %+v, want the submitted disposition preserved by the create-only guard", signals[0])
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
	wantID := rejection.ID(rejection.SourcePullRequestReview, "456")
	if len(signals) != 1 || signals[0].RejectionID != wantID ||
		signals[0].Disposition != rejection.DispositionReviewDismissed ||
		signals[0].DeliveryID != "delivery-dismiss-alone" {
		t.Fatalf("dismissal signals = %+v, want one review_dismissed signal %s", signals, wantID)
	}
	if len(starter.lesson()) != 0 || len(starter.retire()) != 1 || starter.retire()[0] != "lesson-retire-"+wantID {
		t.Fatalf("lesson=%v retire=%v, want only retire for %s", starter.lesson(), starter.retire(), wantID)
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
	if signals[0].RejectionID != rejection.ID(rejection.SourcePullRequestReview, "456") {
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
			h, rejections, starter := pullHarness(t, nil)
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
			wantID := rejection.ID(rejection.SourcePullRequestReview, "456")
			if record.ID != wantID || record.Status != rejection.StatusRoleUnresolved ||
				record.Source != rejection.SourcePullRequestReview || record.Trigger != rejection.TriggerPRChangesRequested ||
				record.Workspace != "ws-1" || record.RunID != pullRunID ||
				record.ClaimID != "claim-1" || record.Stage != "development" || record.Role != "" ||
				record.PullRequest != "https://github.com/agentarchdev/agentarch/pull/123" ||
				record.ReviewID != 456 || record.ReviewedBy != "alice" ||
				record.DeliveryID != "delivery-role-unresolved" || record.ReasonPresent ||
				record.Card != "https://github.com/agentarchdev/agentarch/issues/1" {
				t.Fatalf("role_unresolved record = %+v", record)
			}
			assertLogContains(t, h.logs.String(), "role_unresolved", wantID)
		})
	}
}

func TestPullHookDuplicateReplayKeepsOneSignalAndOneExecution(t *testing.T) {
	h, rejections, starter := pullHarness(t, nil)
	body := readPullJSON(t, "pull_request_review.submitted.json")
	for attempt := 0; attempt < 2; attempt++ {
		response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-review", body)
		if response.Code != http.StatusAccepted {
			t.Fatalf("attempt %d status = %d, want 202: %s", attempt, response.Code, response.Body.String())
		}
	}
	if rejections.signalCount() != 1 {
		t.Fatalf("signals after replay = %d, want 1", rejections.signalCount())
	}
	wantID := rejection.ID(rejection.SourcePullRequestReview, "456")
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
		wantID := rejection.ID(rejection.SourcePullRequestReview, "456")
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
		wantID := rejection.ID(rejection.SourcePullRequestReview, "456")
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
