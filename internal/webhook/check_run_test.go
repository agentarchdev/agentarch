package webhook

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func checkRunBody(action, status, conclusion, sender, senderType string) string {
	return `{
		"action": "` + action + `",
		"check_run": {
			"id": 11, "name": "verify", "head_sha": "` + strings.Repeat("a", 40) + `",
			"status": "` + status + `", "conclusion": "` + conclusion + `",
			"completed_at": "2026-12-15T10:00:00Z", "started_at": "2026-12-15T09:59:00Z",
			"app": {"slug": "ci-app", "name": "CI App"},
			"output": {"title": "verify failed", "summary": "make verify failed"},
			"pull_requests": [{
				"number": 7,
				"head": {"ref": "agentarch/run-run-1", "sha": "` + strings.Repeat("a", 40) + `", "repo": {"full_name": "o/r"}},
				"base": {"repo": {"full_name": "o/r"}}
			}]
		},
		"repository": {"full_name": "o/r"},
		"sender": {"login": "` + sender + `", "type": "` + senderType + `"}
	}`
}

func TestDecodeCheckRunAcceptsFailingCompletedHumanCheck(t *testing.T) {
	result, err := DecodeCheckRun(EventCheckRun, "delivery-1", []byte(checkRunBody("completed", "completed", "failure", "alice", "User")), time.Now())
	if err != nil {
		t.Fatalf("DecodeCheckRun: %v", err)
	}
	if result.RunID != "run-1" || result.PullRequestNumber != 7 || result.Repository != "o/r" {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.CheckConclusion != "failure" || result.CheckName != "verify" || result.CheckApp != "ci-app" {
		t.Fatalf("unexpected check facts: %+v", result)
	}
	if got := result.DecisionTime().Format(time.RFC3339); got != "2026-12-15T10:00:00Z" {
		t.Fatalf("DecisionTime = %s", got)
	}
}

func TestDecodeCheckRunIgnoresNonFailingOrUntrusted(t *testing.T) {
	cases := map[string]string{
		"action":     checkRunBody("requested", "completed", "failure", "alice", "User"),
		"status":     checkRunBody("completed", "in_progress", "failure", "alice", "User"),
		"success":    checkRunBody("completed", "completed", "success", "alice", "User"),
		"neutral":    checkRunBody("completed", "completed", "neutral", "alice", "User"),
		"bot sender": checkRunBody("completed", "completed", "failure", "dependabot[bot]", "Bot"),
		"app sender": checkRunBody("completed", "completed", "failure", "agentarch[bot]", "Bot"),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := DecodeCheckRun(EventCheckRun, "delivery-1", []byte(body), time.Now())
			if !errors.Is(err, ErrCheckRunIgnored) {
				t.Fatalf("err = %v, want ErrCheckRunIgnored", err)
			}
		})
	}
}

func TestDecodeCheckRunIgnoresSelfAppAndStaleHead(t *testing.T) {
	for _, slug := range []string{"agentarch", "agentarch-coding", "agentarch-board"} {
		body := strings.Replace(checkRunBody("completed", "completed", "failure", "alice", "User"), `"slug": "ci-app"`, `"slug": "`+slug+`"`, 1)
		if _, err := DecodeCheckRun(EventCheckRun, "delivery-1", []byte(body), time.Now()); !errors.Is(err, ErrCheckRunIgnored) {
			t.Fatalf("self app %q err = %v, want ignored", slug, err)
		}
	}
	body := strings.Replace(checkRunBody("completed", "completed", "failure", "alice", "User"), `"ref": "agentarch/run-run-1"`, `"ref": "feature/no-run"`, 1)
	if _, err := DecodeCheckRun(EventCheckRun, "delivery-1", []byte(body), time.Now()); !errors.Is(err, ErrCheckRunIgnored) {
		t.Fatalf("foreign branch err = %v, want ignored", err)
	}
	body = strings.Replace(checkRunBody("completed", "completed", "failure", "alice", "User"), `"ref": "agentarch/run-run-1"`, `"ref": "agentarch/run-run-1..bad"`, 1)
	if _, err := DecodeCheckRun(EventCheckRun, "delivery-1", []byte(body), time.Now()); !errors.Is(err, ErrCheckRunIgnored) {
		t.Fatalf("unsafe branch err = %v, want ignored", err)
	}
}

func TestDecodeCheckRunRejectsWrongEvent(t *testing.T) {
	if _, err := DecodeCheckRun("push", "delivery-1", []byte("{}"), time.Now()); !errors.Is(err, ErrNotCheckRunEvent) {
		t.Fatalf("err = %v, want ErrNotCheckRunEvent", err)
	}
}

func TestRunIDFromBranchRejectsTraversal(t *testing.T) {
	for _, ref := range []string{"agentarch/run-", "agentarch/run-a..b", "agentarch/run-a.lock", "main"} {
		if id := RunIDFromBranch(ref); id != "" {
			t.Fatalf("RunIDFromBranch(%q) = %q, want empty", ref, id)
		}
	}
	if got := RunIDFromBranch("agentarch/run-run-123"); got != "run-123" {
		t.Fatalf("RunIDFromBranch = %q", got)
	}
}
