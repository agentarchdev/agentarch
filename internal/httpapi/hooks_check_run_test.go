package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/boardroute"
	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/checkstatus"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

type fakeCheckRecorder struct {
	observations []checkstatus.Observation
	err          error
}

func (f *fakeCheckRecorder) Record(_ context.Context, obs checkstatus.Observation) error {
	if f.err != nil {
		return f.err
	}
	f.observations = append(f.observations, obs)
	return nil
}

func checkRunPayload(sender, senderType, headSHA, branch, conclusion string) string {
	return `{
		"action": "completed",
		"check_run": {
			"id": 99, "name": "verify", "head_sha": "` + headSHA + `",
			"status": "completed", "conclusion": "` + conclusion + `",
			"completed_at": "2026-12-15T10:00:00Z",
			"app": {"slug": "ci-app", "name": "CI App"},
			"output": {"title": "verify", "summary": "make verify failed"},
			"pull_requests": [{
				"number": 123,
				"head": {"ref": "` + branch + `", "sha": "` + headSHA + `", "repo": {"full_name": "` + pullRepo + `"}},
				"base": {"repo": {"full_name": "` + pullRepo + `"}}
			}]
		},
		"repository": {"full_name": "` + pullRepo + `"},
		"sender": {"login": "` + sender + `", "type": "` + senderType + `"}
	}`
}

func checkRunMeta() runmeta.Record {
	return runmeta.Record{
		RunID:        "run-1",
		Workspace:    "ws-a",
		Repository:   pullRepo,
		Agent:        "coder",
		Model:        "deepseek-flash",
		Stage:        "development",
		Role:         "writer",
		CardProvider: "github",
		CardProject:  "7",
		CardItem:     "PVTI_1",
		CreatedAt:    time.Date(2026, 12, 13, 15, 1, 0, 0, time.UTC),
	}
}

func checkRunWithoutPullRequests(senderLogin, senderType string) string {
	head := strings.Repeat("a", 40)
	return `{
		"action": "completed",
		"check_run": {
			"id": 99, "name": "verify", "head_sha": "` + head + `",
			"status": "completed", "conclusion": "failure",
			"completed_at": "2026-12-15T10:00:00Z",
			"app": {"id": 15368, "slug": "github-actions", "name": "GitHub Actions"},
			"output": {"title": "verify", "summary": "make verify failed"},
			"pull_requests": []
		},
		"check_suite": {
			"id": 100, "head_branch": "agentarch/run-run-1", "head_sha": "` + head + `",
			"app": {"id": 15368, "slug": "github-actions", "name": "GitHub Actions"},
			"pull_requests": []
		},
		"repository": {"full_name": "` + pullRepo + `"},
		"sender": {"login": "` + senderLogin + `", "type": "` + senderType + `"}
	}`
}

// When both pull_requests arrays are empty the handler makes no GitHub call:
// it accepts and routes the bounded branch/head facts with PullRequestNumber 0
// so the card workflow activity resolves the same-repository pull request.
func TestUnifiedCheckRunEmptyPullRequestsRoutesMissingPRToCardActivity(t *testing.T) {
	head := strings.Repeat("a", 40)
	cases := []struct {
		name       string
		sender     string
		senderType string
	}{
		{name: "bot sender", sender: "agentarch-coding[bot]", senderType: "Bot"},
		{name: "human sender", sender: "alice", senderType: "User"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, starter, _ := hookHarness(t, nil)
			h.runMeta.set(checkRunMeta())
			response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventCheckRun, "delivery-empty-prs-"+tc.name, checkRunWithoutPullRequests(tc.sender, tc.senderType))
			if response.Code != http.StatusAccepted {
				t.Fatalf("status = %d body=%s, want 202", response.Code, response.Body.String())
			}
			if starter.count() != 1 {
				t.Fatalf("signals = %d, want 1", starter.count())
			}
			fb := starter.events[0].PRFeedback
			if fb == nil || fb.PullRequestNumber != 0 || fb.HeadSHA != head ||
				fb.Branch != "agentarch/run-run-1" || fb.OriginalRunID != "run-1" ||
				fb.CheckAppSlug != "github-actions" || fb.CheckAppID != 15368 ||
				fb.Actor != tc.sender || fb.ActorType != tc.senderType {
				t.Fatalf("feedback = %+v", fb)
			}
		})
	}
}

func TestUnifiedCheckRunSignalsLinkedCard(t *testing.T) {
	h, starter, _ := hookHarness(t, nil)
	h.runMeta.set(checkRunMeta())
	head := strings.Repeat("a", 40)
	body := checkRunPayload("alice", "User", head, "agentarch/run-run-1", "failure")
	response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventCheckRun, "delivery-check-1", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d body=%s, want 202", response.Code, response.Body.String())
	}
	if starter.count() != 1 {
		t.Fatalf("signals = %d, want 1", starter.count())
	}
	event := starter.events[0]
	if event.Kind != cardworkflow.EventPRFeedback || event.PRFeedback == nil {
		t.Fatalf("event = %+v, want pr_feedback", event)
	}
	fb := event.PRFeedback
	if fb.Source != runs.FeedbackSourceCheckRun || fb.Repository != pullRepo || fb.PullRequestNumber != 123 ||
		fb.HeadSHA != head || fb.Branch != "agentarch/run-run-1" || fb.CheckConclusion != "failure" ||
		fb.OriginalRunID != "run-1" || fb.Actor != "alice" {
		t.Fatalf("feedback = %+v", fb)
	}
	if event.DeliveryID != "delivery-check-1" || event.Event != webhook.EventCheckRun || event.Action != "completed" {
		t.Fatalf("event envelope = %+v", event)
	}
}

func TestUnifiedCheckRunAcceptsBotSender(t *testing.T) {
	h, starter, _ := hookHarness(t, nil)
	h.runMeta.set(checkRunMeta())
	head := strings.Repeat("a", 40)
	body := checkRunPayload("agentarch-coding[bot]", "Bot", head, "agentarch/run-run-1", "failure")
	response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventCheckRun, "delivery-bot-sender", body)
	if response.Code != http.StatusAccepted || starter.count() != 1 {
		t.Fatalf("bot sender status=%d signals=%d, want accepted follow-up", response.Code, starter.count())
	}
	fb := starter.events[0].PRFeedback
	if fb == nil || fb.Actor != "agentarch-coding[bot]" || fb.ActorType != "Bot" {
		t.Fatalf("feedback sender = %+v, want bot login/type recorded", fb)
	}
}

func TestUnifiedCheckRunIgnoresUntrustedOrUnlinkedDeliveries(t *testing.T) {
	h, starter, _ := hookHarness(t, nil)
	h.runMeta.set(checkRunMeta())
	head := strings.Repeat("a", 40)
	cases := map[string]string{
		"success":          checkRunPayload("alice", "User", head, "agentarch/run-run-1", "success"),
		"foreign branch":   checkRunPayload("alice", "User", head, "feature/x", "failure"),
		"payload mismatch": strings.Replace(checkRunPayload("alice", "User", head, "agentarch/run-run-1", "failure"), `"head_sha": "`+head+`"`, `"head_sha": "`+strings.Repeat("b", 40)+`"`, 1),
		"fork head":        strings.Replace(checkRunPayload("alice", "User", head, "agentarch/run-run-1", "failure"), `"head": {"ref": "agentarch/run-run-1", "sha": "`+head+`", "repo": {"full_name": "`+pullRepo+`"}}`, `"head": {"ref": "agentarch/run-run-1", "sha": "`+head+`", "repo": {"full_name": "fork/agentarch"}}`, 1),
		"self app":         strings.Replace(checkRunPayload("alice", "User", head, "agentarch/run-run-1", "failure"), `"slug": "ci-app"`, `"slug": "agentarch-coding"`, 1),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventCheckRun, "delivery-"+name, body)
			if response.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202", response.Code)
			}
		})
	}
	// An unknown run metadata record is acknowledged without signalling.
	h2, starter2, _ := hookHarness(t, nil)
	response := unifiedHookDo(t, h2.handler, hookSecret, webhook.EventCheckRun, "delivery-unknown", checkRunPayload("alice", "User", head, "agentarch/run-run-1", "failure"))
	if response.Code != http.StatusAccepted {
		t.Fatalf("unknown run status = %d, want 202", response.Code)
	}
	if starter.count() != 0 || starter2.count() != 0 {
		t.Fatalf("ignored check_run signalled: %d %d", starter.count(), starter2.count())
	}
}

func TestUnifiedCheckRunRecordsStatusForPassingPendingAndSkippedChecks(t *testing.T) {
	recorder := &fakeCheckRecorder{}
	h, starter, _ := hookHarness(t, func(d *httpapi.Deps) { d.Checks = recorder })
	h.runMeta.set(checkRunMeta())
	head := strings.Repeat("a", 40)
	cases := []struct {
		delivery   string
		body       string
		status     string
		conclusion string
	}{
		{"delivery-success", checkRunPayload("alice", "User", head, "agentarch/run-run-1", "success"), "completed", "success"},
		{"delivery-skipped", checkRunPayload("alice", "User", head, "agentarch/run-run-1", "skipped"), "completed", "skipped"},
		{"delivery-pending", checkRunPayload("alice", "User", head, "agentarch/run-run-1", ""), "completed", ""},
	}
	// The pending case needs an in-progress check_run body: the helper above
	// still sends action completed.
	cases[2].body = `{
		"action": "created",
		"check_run": {
			"id": 99, "name": "verify", "head_sha": "` + head + `",
			"status": "in_progress", "conclusion": null,
			"app": {"slug": "ci-app", "name": "CI App"},
			"pull_requests": [{
				"number": 123,
				"head": {"ref": "agentarch/run-run-1", "sha": "` + head + `", "repo": {"full_name": "` + pullRepo + `"}},
				"base": {"repo": {"full_name": "` + pullRepo + `"}}
			}]
		},
		"repository": {"full_name": "` + pullRepo + `"},
		"sender": {"login": "alice", "type": "User"}
	}`
	cases[2].status = "in_progress"
	for _, tc := range cases {
		response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventCheckRun, tc.delivery, tc.body)
		if response.Code != http.StatusAccepted {
			t.Fatalf("%s status = %d body=%s, want 202", tc.delivery, response.Code, response.Body.String())
		}
		if tc.conclusion == "" && tc.status == "completed" {
			t.Fatal("test case would have failed DecodeCheckRun without a conclusion")
		}
	}
	if starter.count() != 0 {
		t.Fatalf("non-failing check runs signalled %d times, want 0", starter.count())
	}
	if len(recorder.observations) != 3 {
		t.Fatalf("observations = %+v, want 3", recorder.observations)
	}
	for i, tc := range cases {
		obs := recorder.observations[i]
		if obs.Repository != pullRepo || obs.HeadSHA != head || obs.Name != "verify" ||
			obs.Status != tc.status || obs.Conclusion != tc.conclusion || obs.DeliveryID != tc.delivery {
			t.Fatalf("observation %d = %+v, want status %q conclusion %q", i, obs, tc.status, tc.conclusion)
		}
	}

	// A failing check records its status and still signals the bounded
	// follow-up path.
	failing := checkRunPayload("alice", "User", head, "agentarch/run-run-1", "failure")
	response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventCheckRun, "delivery-failure", failing)
	if response.Code != http.StatusAccepted || starter.count() != 1 {
		t.Fatalf("failing check status=%d signals=%d, want 202 and 1", response.Code, starter.count())
	}
	if len(recorder.observations) != 4 || recorder.observations[3].Conclusion != "failure" {
		t.Fatalf("observations after failure = %+v", recorder.observations)
	}

	// A check status store failure answers 500 so GitHub can redeliver.
	recorder.err = errors.New("store down")
	response = unifiedHookDo(t, h.handler, hookSecret, webhook.EventCheckRun, "delivery-store-error",
		checkRunPayload("alice", "User", head, "agentarch/run-run-1", "success"))
	if response.Code != http.StatusInternalServerError || starter.count() != 1 {
		t.Fatalf("store error status=%d signals=%d, want 500 and no new signal", response.Code, starter.count())
	}
}

func TestUnifiedCheckRunAnswersRecordedDuplicateAndBadSignature(t *testing.T) {
	h, starter, deliveries := hookHarness(t, nil)
	h.runMeta.set(checkRunMeta())
	head := strings.Repeat("a", 40)
	body := checkRunPayload("alice", "User", head, "agentarch/run-run-1", "failure")
	if _, err := deliveries.Record(t.Context(), "delivery-check-dup"); err != nil {
		t.Fatalf("Record: %v", err)
	}
	response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventCheckRun, "delivery-check-dup", body)
	if response.Code != http.StatusAccepted || starter.count() != 0 {
		t.Fatalf("recorded duplicate status=%d signals=%d", response.Code, starter.count())
	}
	bad := unifiedHookDo(t, h.handler, "wrong", webhook.EventCheckRun, "delivery-check-bad", body)
	if bad.Code != http.StatusUnauthorized || starter.count() != 0 {
		t.Fatalf("wrong signature status=%d signals=%d", bad.Code, starter.count())
	}
}

func reviewRouteIndex(t *testing.T) *boardroute.Index {
	t.Helper()
	timeout := 2400
	index, err := boardroute.Build("github", []factory.Snapshot{{
		Workspace: "ws-1",
		Version:   "v-review",
		Settings: factory.Settings{
			Board:  &factory.BoardSettings{Provider: "github", ProjectNumber: "7"},
			Policy: &factory.Policy{Timeout: &factory.TimeoutPolicy{DefaultSeconds: &timeout, MaxSeconds: &timeout}},
		},
		Squad: &factory.Squad{
			Leader:  "lead",
			Members: []factory.SquadMember{{Role: "writer", Agent: "coder"}},
			Stages: []factory.SquadStage{{
				Column: "development", Action: factory.SquadActionAgent, Role: "writer",
			}},
		},
		Members: &factory.MemberDirectory{Members: []factory.Member{
			{ID: "alice", DisplayName: "Alice", GitHubLogins: []string{"alice"}},
		}},
		Agents: map[string]factory.SnapshotAgent{
			"lead": {Name: "lead", Model: "deepseek-flash", Instructions: "plan the card"},
		},
	}})
	if err != nil {
		t.Fatalf("boardroute.Build() unexpected error: %v", err)
	}
	return index
}

func TestReviewChangesRequestedAlsoSignalsFollowUp(t *testing.T) {
	var starter *fakeStarter
	starter = &fakeStarter{}
	h, rejections, lessonStarter := pullHarness(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.PullHookSecret = []byte(pullSecret)
		d.BoardRoutes = reviewRouteIndex(t)
		d.CardStarter = starter
		d.Deliveries = &fakeDeliveries{}
	})
	meta := defaultRunMeta()
	meta.Agent = "coder"
	meta.Stage = "development"
	meta.Role = "writer"
	h.runMeta.set(meta)
	body := minimalReview(nil)
	response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventPullRequestReview, "delivery-review-feedback", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d body=%s, want 202", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 1 || len(lessonStarter.lesson()) != 1 {
		t.Fatalf("lesson path changed: signals=%d lessons=%v", rejections.signalCount(), lessonStarter.lesson())
	}
	if starter.count() != 1 {
		t.Fatalf("follow-up signals = %d, want 1", starter.count())
	}
	event := starter.events[0]
	if event.Kind != cardworkflow.EventPRFeedback || event.PRFeedback == nil {
		t.Fatalf("event = %+v", event)
	}
	fb := event.PRFeedback
	if fb.Source != runs.FeedbackSourceReviewChangesReq || fb.PullRequestNumber != pullPRNumber ||
		fb.HeadSHA != pullHeadSHA || fb.Branch != "agentarch/run-"+pullRunID || fb.OriginalRunID != pullRunID ||
		fb.ReviewID != 456 || fb.ReviewState != "CHANGES_REQUESTED" || fb.Reviewer != "alice" {
		t.Fatalf("feedback = %+v", fb)
	}
}

func TestReviewFromForkHeadRepositoryIsRejected(t *testing.T) {
	starter := &fakeStarter{}
	h, rejections, lessonStarter := pullHarness(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.BoardRoutes = reviewRouteIndex(t)
		d.CardStarter = starter
		d.Deliveries = &fakeDeliveries{}
	})
	meta := defaultRunMeta()
	meta.Agent = "coder"
	meta.Stage = "development"
	meta.Role = "writer"
	h.runMeta.set(meta)
	body := minimalReview(map[string]string{"HEAD_REPO": "fork/agentarch"})
	response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventPullRequestReview, "delivery-fork-review", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d body=%s, want 202", response.Code, response.Body.String())
	}
	if starter.count() != 0 || rejections.signalCount() != 0 || len(lessonStarter.lesson()) != 0 {
		t.Fatalf("fork review produced followups=%d signals=%d lessons=%v, want none",
			starter.count(), rejections.signalCount(), lessonStarter.lesson())
	}
}

func TestDedicatedPullRouteKeepsRejectionOnlyBehavior(t *testing.T) {
	starter := &fakeStarter{}
	h, rejections, lessonStarter := pullHarness(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.PullHookSecret = []byte(pullSecret)
		d.BoardRoutes = reviewRouteIndex(t)
		d.CardStarter = starter
	})
	meta := defaultRunMeta()
	meta.Agent = "coder"
	meta.Stage = "development"
	meta.Role = "writer"
	h.runMeta.set(meta)
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-dedicated-review", minimalReview(nil))
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d body=%s, want 202", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 1 || len(lessonStarter.lesson()) != 1 {
		t.Fatalf("dedicated pull route lesson path changed: signals=%d lessons=%v", rejections.signalCount(), lessonStarter.lesson())
	}
	if starter.count() != 0 {
		t.Fatalf("dedicated pull route signalled %d card follow-ups, want 0", starter.count())
	}
}

func TestBotReviewStillSignalsNoFollowUp(t *testing.T) {
	starter := &fakeStarter{}
	h, rejections, _ := pullHarness(t, func(d *httpapi.Deps) {
		d.PullHookSecret = []byte(pullSecret)
		d.BoardRoutes = reviewRouteIndex(t)
		d.CardStarter = starter
	})
	meta := defaultRunMeta()
	h.runMeta.set(meta)
	body := minimalReview(map[string]string{
		"REVIEW_LOGIN": "dependabot[bot]", "REVIEW_TYPE": "Bot",
		"SENDER_LOGIN": "dependabot[bot]", "SENDER_TYPE": "Bot",
	})
	response := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-bot-review", body)
	if response.Code != http.StatusAccepted || rejections.signalCount() != 0 || starter.count() != 0 {
		t.Fatalf("bot review status=%d signals=%d followups=%d", response.Code, rejections.signalCount(), starter.count())
	}
}

func TestMergedPullSignalsCardFailureEvent(t *testing.T) {
	starter := &fakeStarter{}
	h, rejections, lessonStarter := pullHarness(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.BoardRoutes = reviewRouteIndex(t)
		d.CardStarter = starter
		d.Deliveries = &fakeDeliveries{}
	})
	meta := defaultRunMeta()
	meta.Agent = "coder"
	meta.Stage = "development"
	meta.Role = "writer"
	h.runMeta.set(meta)
	body := minimalClosed(map[string]string{
		"MERGED": "true", "MERGED_AT": `"2026-12-13T15:10:00Z"`,
	})
	response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventPullRequest, "delivery-merged", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d body=%s, want 202", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 0 || len(lessonStarter.lesson()) != 0 {
		t.Fatalf("merged close wrote lesson state: signals=%d lessons=%v", rejections.signalCount(), lessonStarter.lesson())
	}
	if starter.count() != 1 {
		t.Fatalf("card signals = %d, want 1", starter.count())
	}
	event := starter.events[0]
	if event.Kind != cardworkflow.EventPRMerged || event.PRFeedback == nil ||
		event.PRFeedback.Source != runs.FeedbackSourceMerged ||
		event.PRFeedback.PullRequestNumber != pullPRNumber ||
		event.PRFeedback.HeadSHA != pullHeadSHA ||
		event.PRFeedback.Branch != "agentarch/run-"+pullRunID {
		t.Fatalf("event = %+v, want a merged PR card event", event)
	}
}
