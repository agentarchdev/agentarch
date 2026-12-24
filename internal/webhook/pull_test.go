package webhook

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func readPullFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return body
}

func TestDecodePullReadsSyntheticReviewFixtures(t *testing.T) {
	now := time.Date(2026, 12, 13, 15, 1, 0, 0, time.UTC)
	body := readPullFixture(t, "pull_request_review.submitted.json")
	result, err := DecodePull(EventPullRequestReview, "delivery-review", body, now)
	if err != nil {
		t.Fatalf("DecodePull() unexpected error: %v", err)
	}
	if result.Provider != ProviderGitHub || result.Event != EventPullRequestReview ||
		result.Action != PullActionSubmitted || result.DeliveryID != "delivery-review" {
		t.Fatalf("result = %+v, want github review submitted", result)
	}
	if result.Review == nil || result.Review.ID != 456 || result.Review.State != ReviewStateChangesRequested ||
		result.Review.CommitID != result.PullRequest.Head.SHA ||
		result.Review.Body != "The loader test only covers the happy path; add the unknown-key case." ||
		result.Review.HTMLURL != "https://github.com/agentarchdev/agentarch/pull/123#pullrequestreview-456" {
		t.Fatalf("review = %+v, want the synthetic changes-requested review", result.Review)
	}
	if result.PullRequest.Number != 123 || result.Repository != "agentarchdev/agentarch" ||
		result.PullRequest.Head.Ref != "agentarch/run-11111111-1111-4111-8111-111111111111" {
		t.Fatalf("pull request = %+v, repository %q", result.PullRequest, result.Repository)
	}
	if result.Reviewer.Login != "alice" || !result.ReceivedAt.Equal(now) {
		t.Fatalf("reviewer=%+v received=%v", result.Reviewer, result.ReceivedAt)
	}
	class := ClassifyPull(result)
	if !class.Eligible() || class.Kind != PullReviewChangesRequested ||
		class.Disposition != DispositionReviewChangesRequested || class.Stale {
		t.Fatalf("classification = %+v, want eligible changes-requested", class)
	}
	if got := RunIDFromPull(result.PullRequest); got != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("RunIDFromPull = %q, want the branch run id", got)
	}
}

func TestDecodePullReadsSyntheticDismissedFixture(t *testing.T) {
	result, err := DecodePull(EventPullRequestReview, "delivery-dismiss",
		readPullFixture(t, "pull_request_review.dismissed.json"), time.Now())
	if err != nil {
		t.Fatalf("DecodePull() unexpected error: %v", err)
	}
	if result.Action != PullActionDismissed || result.Review == nil || result.Review.ID != 456 ||
		result.Review.State != ReviewStateDismissed {
		t.Fatalf("result = %+v, want dismissed review 456", result)
	}
	class := ClassifyPull(result)
	if !class.Eligible() || class.Kind != PullReviewDismissed ||
		class.Disposition != DispositionReviewDismissed {
		t.Fatalf("classification = %+v, want eligible dismissal", class)
	}
}

func TestDecodePullReadsSyntheticClosedFixture(t *testing.T) {
	result, err := DecodePull(EventPullRequest, "delivery-close",
		readPullFixture(t, "pull_request.closed.json"), time.Now())
	if err != nil {
		t.Fatalf("DecodePull() unexpected error: %v", err)
	}
	if result.Action != PullActionClosed || result.PullRequest.Number != 123 ||
		result.PullRequest.IsMerged() || result.Repository != "agentarchdev/agentarch" {
		t.Fatalf("result = %+v, want closed unmerged pull request 123", result)
	}
	class := ClassifyPull(result)
	if !class.Eligible() || class.Kind != PullClosedUnmerged ||
		class.Disposition != DispositionPRClosedUnmerged {
		t.Fatalf("classification = %+v, want eligible closed-unmerged", class)
	}
}

func TestDecodePullDismissalReviewerIsTheDismissingSender(t *testing.T) {
	body := strings.Replace(
		string(readPullFixture(t, "pull_request_review.dismissed.json")),
		`"sender": {
    "login": "alice"`, `"sender": {
    "login": "bob"`, 1)
	result, err := DecodePull(EventPullRequestReview, "delivery-dismiss", []byte(body), time.Now())
	if err != nil {
		t.Fatalf("DecodePull() unexpected error: %v", err)
	}
	if result.Review == nil || result.Review.User.Login != "alice" {
		t.Fatalf("review author = %+v, want alice", result.Review)
	}
	if result.Reviewer.Login != "bob" {
		t.Fatalf("dismissal reviewer = %q, want the dismissing sender bob", result.Reviewer.Login)
	}
}

func TestClassifyPullExcludesPlatformBoardLogins(t *testing.T) {
	submitted, err := DecodePull(EventPullRequestReview, "d",
		readPullFixture(t, "pull_request_review.submitted.json"), time.Now())
	if err != nil {
		t.Fatalf("DecodePull(submitted) unexpected error: %v", err)
	}
	submitted.Review.User = Actor{Login: "agentarch-board", Type: "User"}
	class := ClassifyPull(submitted, "agentarch-board")
	if class.Eligible() || class.Ignored != "bot_actor" {
		t.Fatalf("excluded review author classification = %+v, want ignored board login", class)
	}
	if class := ClassifyPull(submitted); !class.Eligible() {
		t.Fatalf("unconfigured board login classification = %+v, want actor-type behavior", class)
	}

	dismissed, err := DecodePull(EventPullRequestReview, "d",
		readPullFixture(t, "pull_request_review.dismissed.json"), time.Now())
	if err != nil {
		t.Fatalf("DecodePull(dismissed) unexpected error: %v", err)
	}
	dismissed.Sender = Actor{Login: "agentarch-board", Type: "User"}
	class = ClassifyPull(dismissed, "agentarch-board")
	if class.Eligible() || class.Ignored != "bot_actor" {
		t.Fatalf("excluded dismissal sender classification = %+v, want ignored board login", class)
	}

	closed, err := DecodePull(EventPullRequest, "d",
		readPullFixture(t, "pull_request.closed.json"), time.Now())
	if err != nil {
		t.Fatalf("DecodePull(closed) unexpected error: %v", err)
	}
	closed.Sender = Actor{Login: "agentarch-board", Type: "User"}
	class = ClassifyPull(closed, "agentarch-board")
	if class.Eligible() || class.Ignored != "bot_actor" {
		t.Fatalf("excluded close sender classification = %+v, want ignored board login", class)
	}
}

func TestClassifyPullIgnoresWhatMustNotStartALesson(t *testing.T) {
	now := time.Now()
	reviewBody := strings.Replace(string(readPullFixture(t, "pull_request_review.submitted.json")),
		`"state": "CHANGES_REQUESTED"`, `"state": "COMMENTED"`, 1)
	approvedBody := strings.Replace(string(readPullFixture(t, "pull_request_review.submitted.json")),
		`"state": "CHANGES_REQUESTED"`, `"state": "APPROVED"`, 1)
	botBody := strings.Replace(string(readPullFixture(t, "pull_request_review.submitted.json")),
		`"user": {
      "login": "alice"`, `"user": {
      "login": "agentarch-board[bot]"`, 1)
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "commented", body: reviewBody, want: "review_state"},
		{name: "approved", body: approvedBody, want: "review_state"},
		{name: "bot author", body: botBody, want: "bot_actor"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := EventPullRequestReview
			result, err := DecodePull(event, "d", []byte(tt.body), now)
			if err != nil {
				t.Fatalf("DecodePull() unexpected error: %v", err)
			}
			class := ClassifyPull(result)
			if class.Eligible() || class.Ignored != tt.want {
				t.Fatalf("classification = %+v, want ignored %q", class, tt.want)
			}
		})
	}
}

func TestClassifyPullRejectsNonHumanActorTypes(t *testing.T) {
	for _, actor := range []Actor{
		{Login: "some-app[bot]", Type: "Bot"},
		{Login: "some-app", Type: "Bot"},
		{Login: "some-app[bot]", Type: "User"},
		{Login: "some-app-bot", Type: "User"},
		{Login: "org", Type: "Organization"},
		{Login: "ghost", Type: "Mannequin"},
		{Login: "", Type: "User"},
	} {
		if IsHuman(actor) {
			t.Fatalf("IsHuman(%+v) = true, want false", actor)
		}
	}
	if !IsHuman(Actor{Login: "alice", Type: "User"}) {
		t.Fatal("IsHuman rejected a person")
	}
	if IsHumanExcluding(Actor{Login: "alice", Type: "User"}, "alice") {
		t.Fatal("IsHumanExcluding accepted an excluded platform login")
	}
}

func TestClassifyPullStaleHead(t *testing.T) {
	result, err := DecodePull(EventPullRequestReview, "d",
		readPullFixture(t, "pull_request_review.submitted.json"), time.Now())
	if err != nil {
		t.Fatalf("DecodePull() unexpected error: %v", err)
	}
	result.Review.CommitID = "0000000000000000000000000000000000000000"
	class := ClassifyPull(result)
	if class.Ignored != "" || !class.Stale || class.Eligible() ||
		class.Disposition != DispositionStale || class.Kind != PullReviewChangesRequested {
		t.Fatalf("classification = %+v, want stale changes-requested", class)
	}
	// Either commit being empty means the payload cannot prove a mismatch.
	for _, pair := range [][2]string{{"", "head"}, {"head", ""}, {"", ""}, {"same", "same"}} {
		if StaleReview(pair[0], pair[1]) {
			t.Fatalf("StaleReview(%q, %q) = true, want false", pair[0], pair[1])
		}
	}
	if !StaleReview("old", "new") {
		t.Fatal("StaleReview(old, new) = false, want true")
	}
}

func TestDecodePullAcceptsEmptyHeadOrCommitForCurrentCheck(t *testing.T) {
	body := strings.Replace(string(readPullFixture(t, "pull_request_review.submitted.json")),
		`"commit_id": "abcdef0123456789abcdef0123456789abcdef01"`, `"commit_id": ""`, 1)
	result, err := DecodePull(EventPullRequestReview, "d", []byte(body), time.Now())
	if err != nil {
		t.Fatalf("DecodePull() unexpected error: %v", err)
	}
	if class := ClassifyPull(result); !class.Eligible() {
		t.Fatalf("classification = %+v, want eligible when commit_id is empty", class)
	}
}

func TestDecodePullIgnoresUnknownEventsAndActions(t *testing.T) {
	body := readPullFixture(t, "pull_request.closed.json")
	if _, err := DecodePull(EventProjectsV2Item, "d", body, time.Now()); !errors.Is(err, ErrNotPullEvent) {
		t.Fatalf("DecodePull(projects_v2_item) = %v, want ErrNotPullEvent", err)
	}
	if _, err := DecodePull("ping", "d", []byte(`{}`), time.Now()); !errors.Is(err, ErrNotPullEvent) {
		t.Fatalf("DecodePull(ping) = %v, want ErrNotPullEvent", err)
	}
	opened := strings.Replace(string(body), `"action": "closed"`, `"action": "opened"`, 1)
	if _, err := DecodePull(EventPullRequest, "d", []byte(opened), time.Now()); !errors.Is(err, ErrPullIgnored) {
		t.Fatalf("DecodePull(opened) = %v, want ErrPullIgnored", err)
	}
	editedReview := strings.Replace(string(readPullFixture(t, "pull_request_review.submitted.json")),
		`"action": "submitted"`, `"action": "edited"`, 1)
	if _, err := DecodePull(EventPullRequestReview, "d", []byte(editedReview), time.Now()); !errors.Is(err, ErrPullIgnored) {
		t.Fatalf("DecodePull(edited review) = %v, want ErrPullIgnored", err)
	}
}

func TestDecodePullRejectsMalformedPayloads(t *testing.T) {
	valid := string(readPullFixture(t, "pull_request_review.submitted.json"))
	tests := []struct {
		name  string
		event string
		id    string
		body  string
	}{
		{name: "no delivery", event: EventPullRequestReview, id: " ", body: valid},
		{name: "empty body", event: EventPullRequestReview, id: "d", body: " "},
		{name: "not json", event: EventPullRequestReview, id: "d", body: "{"},
		{name: "trailing json", event: EventPullRequestReview, id: "d", body: valid + `{}`},
		{name: "no action", event: EventPullRequestReview, id: "d", body: strings.Replace(valid, `"action": "submitted",`, "", 1)},
		{name: "no pull request", event: EventPullRequestReview, id: "d",
			body: strings.Replace(valid, `"pull_request": {`, `"ignored": {`, 1)},
		{name: "no review", event: EventPullRequestReview, id: "d",
			body: strings.Replace(valid, `"review": {`, `"ignored": {`, 1)},
		{name: "no review state", event: EventPullRequestReview, id: "d",
			body: strings.Replace(valid, `"state": "CHANGES_REQUESTED",`, "", 1)},
		{name: "no repository", event: EventPullRequestReview, id: "d",
			body: strings.ReplaceAll(valid, `"full_name": "agentarchdev/agentarch"`, `"full_name": ""`)},
		{name: "wrong id type", event: EventPullRequestReview, id: "d",
			body: strings.Replace(valid, `"id": 456`, `"id": "456"`, 1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := DecodePull(tt.event, tt.id, []byte(tt.body), time.Now()); err == nil {
				t.Fatal("DecodePull() accepted a malformed payload")
			}
		})
	}
}

func TestRunIDFromPullPrefersBranchAndFallsBackToBody(t *testing.T) {
	pull := PullRequest{
		Head: PullRef{Ref: "agentarch/run-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"},
		Body: "Implements the request for AgentArch run `run-bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb`.\n\n- Run: `run-cccccccc-cccc-4ccc-8ccc-cccccccccccc`\n",
	}
	if got := RunIDFromPull(pull); got != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
		t.Fatalf("RunIDFromPull(branch) = %q, want the branch id", got)
	}
	pull.Head.Ref = "feature/renamed"
	// The dash marker is the wrapper's durable line; the prose marker is the
	// fallback when only that sentence survived.
	if got := RunIDFromPull(pull); got != "cccccccc-cccc-4ccc-8ccc-cccccccccccc" {
		t.Fatalf("RunIDFromPull(body dash) = %q, want the - Run marker", got)
	}
	pull.Body = "Implements https://github.com/owner/repo/issues/1 for AgentArch run `run-dddddddd-dddd-4ddd-8ddd-dddddddddddd`.\n"
	if got := RunIDFromPull(pull); got != "dddddddd-dddd-4ddd-8ddd-dddddddddddd" {
		t.Fatalf("RunIDFromPull(body sentence) = %q, want the sentence marker", got)
	}
	pull.Body = "no run here"
	if got := RunIDFromPull(pull); got != "" {
		t.Fatalf("RunIDFromPull(no link) = %q, want empty", got)
	}
	pull.Head.Ref = "agentarch/run-"
	pull.Body = ""
	if got := RunIDFromPull(pull); got != "" {
		t.Fatalf("RunIDFromPull(empty branch suffix) = %q, want empty", got)
	}
}

func TestRevertTargetFromPullParsesGitHubGeneratedBody(t *testing.T) {
	target, ok := RevertTargetFromPull(PullRequest{
		Body: "Reverts agentarchdev/agentarch#123\n\nProduction checkout failed after deploy.",
	})
	if !ok || target.Repository != "agentarchdev/agentarch" || target.PullRequest != 123 {
		t.Fatalf("RevertTargetFromPull(full) = %+v, %v", target, ok)
	}
	target, ok = RevertTargetFromPull(PullRequest{Body: "  * REVERTS #42"})
	if !ok || target.Repository != "" || target.PullRequest != 42 {
		t.Fatalf("RevertTargetFromPull(no repo) = %+v, %v", target, ok)
	}
	for _, body := range []string{"", "Revert \"something\" without a target", "Reverts owner/repo#0", "mentions Reverts owner/repo#1 inline"} {
		if target, ok := RevertTargetFromPull(PullRequest{Body: body}); ok {
			t.Fatalf("RevertTargetFromPull(%q) = %+v, want not detected", body, target)
		}
	}
	if got := RunIDFromBranchAndBody("feature/renamed",
		"Implements the task for AgentArch run `run-1234567890`."); got != "1234567890" {
		t.Fatalf("RunIDFromBranchAndBody = %q, want body marker", got)
	}
}

func TestClassifyPullMergedCloseTargetsTheCardFailurePath(t *testing.T) {
	body := strings.NewReplacer(
		`"merged": false`, `"merged": true`,
		`"merged_at": null`, `"merged_at": "2026-12-13T15:10:00Z"`,
	).Replace(string(readPullFixture(t, "pull_request.closed.json")))
	result, err := DecodePull(EventPullRequest, "d", []byte(body), time.Now())
	if err != nil {
		t.Fatalf("DecodePull() unexpected error: %v", err)
	}
	class := ClassifyPull(result)
	if !class.Eligible() || class.Kind != PullMerged || class.Disposition != DispositionPRMerged {
		t.Fatalf("classification = %+v, want eligible pr_merged", class)
	}
}
