package httpapi_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/prread"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

type fakePullReader struct {
	mu    sync.Mutex
	pr    prread.PullRequest
	err   error
	calls []string
}

func (f *fakePullReader) PullRequest(_ context.Context, workspace, repository string, number int) (prread.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, workspace+" "+repository+"#"+string(rune('0'+number%10)))
	if f.err != nil {
		return prread.PullRequest{}, f.err
	}
	return f.pr, nil
}

func TestRevertPullHookRecordsAndStartsLessonFromMergedRevert(t *testing.T) {
	reader := &fakePullReader{pr: prread.PullRequest{
		Number:  pullPRNumber,
		HTMLURL: "https://github.com/agentarchdev/agentarch/pull/123",
		Title:   "Fix checkout",
	}}
	reader.pr.Head.Ref = "agentarch/run-" + pullRunID
	reader.pr.Base.Repo.FullName = pullRepo
	decisions := &hookDecisions{}
	h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) {
		d.Repositories = map[string][]string{"ws-1": {pullRepo}}
		d.PRRead = reader
		d.Decisions = decisions
	})
	body := minimalClosed(map[string]string{
		"NUMBER": "200",
		"TITLE":  `Revert \"Fix checkout\"`,
		"URL":    "https://github.com/agentarchdev/agentarch/pull/200",
		"BODY":   `Reverts agentarchdev/agentarch#123\n\nProduction checkout failed.`,
		"MERGED": "true", "MERGED_AT": `"2026-12-13T15:10:00Z"`,
	})
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequest, "delivery-revert-merged", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
	}
	signals := rejections.recordedSignals()
	wantID := rejection.ID(rejection.SourceRevert, pullRepo+"#revert-pr-200")
	if len(signals) != 1 {
		t.Fatalf("signals = %+v, want one revert signal", signals)
	}
	signal := signals[0]
	if signal.RejectionID != wantID || signal.Source != rejection.SourceRevert ||
		signal.Disposition != rejection.DispositionPRReverted ||
		signal.ProviderEventKey != pullRepo+"#revert-pr-200" ||
		signal.Workspace != "ws-1" || signal.RunID != pullRunID ||
		signal.PullRequest != pullPRNumber ||
		signal.PullRequestURL != "https://github.com/agentarchdev/agentarch/pull/123" ||
		signal.Reviewer != "alice" ||
		!strings.Contains(signal.Reason, "Reverted by https://github.com/agentarchdev/agentarch/pull/200") ||
		!strings.Contains(signal.Reason, `Revert "Fix checkout"`) ||
		!strings.Contains(signal.Reason, "Production checkout failed.") {
		t.Fatalf("signal = %+v", signal)
	}
	if got := starter.lesson(); len(got) != 1 || got[0] != "lesson-"+wantID {
		t.Fatalf("lesson starts = %v, want [lesson-%s]", got, wantID)
	}
	if starter.executed("lesson-"+wantID) != 1 {
		t.Fatalf("revert lesson executions = %d, want 1", starter.executed("lesson-"+wantID))
	}
	if len(decisions.entries) != 1 || decisions.entries[0].Kind != "rejection_recorded" ||
		decisions.entries[0].PullRequestNumber != pullPRNumber {
		t.Fatalf("decisions = %+v, want one rejection_recorded for the original PR", decisions.entries)
	}
}

func TestRevertPullHookIgnoresUnlinkedTarget(t *testing.T) {
	var reader *fakePullReader
	h, rejections, _ := pullHarness(t, func(d *httpapi.Deps) {
		reader = &fakePullReader{pr: prread.PullRequest{Number: pullPRNumber}}
		reader.pr.Head.Ref = "feature/not-a-run"
		d.Repositories = map[string][]string{"ws-1": {pullRepo}}
		d.PRRead = reader
	})
	body := minimalClosed(map[string]string{
		"NUMBER": "201",
		"BODY":   `Reverts agentarchdev/agentarch#123`,
		"MERGED": "true", "MERGED_AT": `"2026-12-13T15:10:00Z"`,
	})
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequest, "delivery-revert-unlinked", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 0 {
		t.Fatalf("signals = %+v, want none for an unlinked revert target", rejections.recordedSignals())
	}
}

func TestProductionFailureIntakeRecordsSignalStartsLessonAndIsIdempotent(t *testing.T) {
	h := productionHarness(t)
	path := "/v1/runs/" + pullRunID + "/production-failure"
	body := `{"reason":"Checkout failed after deploy at 14:05 UTC.","pull_request":"https://github.com/agentarchdev/agentarch/pull/123"}`
	first := h.do(t, http.MethodPost, path, userToken, body, "incident-1")
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d: %s", first.Code, first.Body.String())
	}
	rejections := h.rejections
	starter := h.starter
	signals := rejections.recordedSignals()
	if len(signals) != 1 {
		t.Fatalf("signals = %+v, want one", signals)
	}
	signal := signals[0]
	wantID := rejection.ID(rejection.SourceProduction,
		strings.ToLower(pullRepo)+"#run-"+pullRunID+"#incident-"+intakeHash("incident-1"))
	if signal.RejectionID != wantID || signal.Source != rejection.SourceProduction ||
		signal.Disposition != rejection.DispositionProductionFailed ||
		signal.ProviderEventKey != strings.ToLower(pullRepo)+"#run-"+pullRunID+"#incident-"+intakeHash("incident-1") ||
		signal.Workspace != "ws-1" || signal.RunID != pullRunID ||
		signal.Repository != pullRepo || signal.PullRequest != pullPRNumber ||
		signal.PullRequestURL != "https://github.com/agentarchdev/agentarch/pull/123" ||
		signal.Reviewer != "api-user" || signal.Reason != "Checkout failed after deploy at 14:05 UTC." ||
		signal.Action() != rejection.SignalActionReported {
		t.Fatalf("signal = %+v", signal)
	}
	if starter.executed("lesson-"+wantID) != 1 {
		t.Fatalf("lesson executions = %d, want 1", starter.executed("lesson-"+wantID))
	}
	if got := string(first.Body.Bytes()); !strings.Contains(got, `"rejection_id":"`+wantID+`"`) ||
		!strings.Contains(got, `"run_id":"`+pullRunID+`"`) {
		t.Fatalf("response = %s, want rejection_id and run_id", got)
	}
	replay := h.do(t, http.MethodPost, path, userToken, body, "incident-1")
	if replay.Code != http.StatusAccepted {
		t.Fatalf("replay status = %d: %s", replay.Code, replay.Body.String())
	}
	if rejections.signalCount() != 1 || starter.executed("lesson-"+wantID) != 1 {
		t.Fatalf("replay wrote duplicate signal or execution: signals=%d executions=%d",
			rejections.signalCount(), starter.executed("lesson-"+wantID))
	}
	conflict := h.do(t, http.MethodPost, path, userToken,
		`{"reason":"A different report.","pull_request":"https://github.com/agentarchdev/agentarch/pull/123"}`, "incident-1")
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409: %s", conflict.Code, conflict.Body.String())
	}
}

func TestProductionFailureIntakeValidation(t *testing.T) {
	h := productionHarness(t)
	path := "/v1/runs/" + pullRunID + "/production-failure"
	cases := []struct {
		name string
		path string
		body string
		key  string
		code int
	}{
		{name: "missing idempotency key", path: path, body: `{"reason":"x","pull_request":"https://github.com/agentarchdev/agentarch/pull/123"}`, code: http.StatusUnprocessableEntity},
		{name: "missing reason", path: path, body: `{"reason":"  ","pull_request":"https://github.com/agentarchdev/agentarch/pull/123"}`, key: "k1", code: http.StatusUnprocessableEntity},
		{name: "oversized reason", path: path, body: `{"reason":"` + strings.Repeat("x", 4001) + `","pull_request":"https://github.com/agentarchdev/agentarch/pull/123"}`, key: "k1", code: http.StatusUnprocessableEntity},
		{name: "bad pull request", path: path, body: `{"reason":"x","pull_request":"https://github.com/agentarchdev/agentarch/pull/0"}`, key: "k1", code: http.StatusUnprocessableEntity},
		{name: "repo mismatch", path: path, body: `{"reason":"x","pull_request":"https://github.com/other/repo/pull/1"}`, key: "k1", code: http.StatusUnprocessableEntity},
		{name: "missing run", path: "/v1/runs/missing/production-failure", body: `{"reason":"x","pull_request":"https://github.com/agentarchdev/agentarch/pull/123"}`, key: "k1", code: http.StatusNotFound},
		{name: "unauthorized", path: path, body: `{"reason":"x","pull_request":"https://github.com/agentarchdev/agentarch/pull/123"}`, key: "", code: http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			token := userToken
			if tc.name == "unauthorized" {
				token = ""
			}
			response := h.do(t, http.MethodPost, tc.path, token, tc.body, tc.key)
			if response.Code != tc.code {
				t.Fatalf("status = %d, want %d: %s", response.Code, tc.code, response.Body.String())
			}
		})
	}
}

func TestRevertPullHookReaderErrorIsRetryable(t *testing.T) {
	reader := &fakePullReader{err: errors.New("github unavailable")}
	h, rejections, _ := pullHarness(t, func(d *httpapi.Deps) {
		d.Repositories = map[string][]string{"ws-1": {pullRepo}}
		d.PRRead = reader
	})
	body := minimalClosed(map[string]string{
		"NUMBER": "202",
		"BODY":   `Reverts agentarchdev/agentarch#123`,
		"MERGED": "true", "MERGED_AT": `"2026-12-13T15:10:00Z"`,
	})
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequest, "delivery-revert-error", body)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 0 {
		t.Fatalf("signals = %+v, want none after reader failure", rejections.recordedSignals())
	}
}

func intakeHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:8])
}

type productionFixture struct {
	*harness
	rejections *fakePullRejections
	starter    *fakeLessonStarter
}

func productionHarness(t *testing.T) *productionFixture {
	t.Helper()
	rejections := newFakePullRejections()
	starter := newFakeLessonStarter()
	base := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.Rejections = rejections
		d.LessonStarter = starter
	})
	base.runMeta.set(defaultRunMeta())
	return &productionFixture{harness: base, rejections: rejections, starter: starter}
}
