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

func githubActionsCheckRunBody(topRepo, headRepo, baseRepo string) string {
	head := strings.Repeat("a", 40)
	base := strings.Repeat("b", 40)
	return `{
		"action": "completed",
		"check_run": {
			"id": 153134518936, "name": "verify", "head_sha": "` + head + `",
			"status": "completed", "conclusion": "failure",
			"completed_at": "2026-12-16T03:40:55Z", "started_at": "2026-12-16T03:40:00Z",
			"app": {"id": 15368, "slug": "github-actions", "name": "GitHub Actions"},
			"pull_requests": [{
				"number": 95,
				"head": {"ref": "agentarch/run-run-1", "sha": "` + head + `", "repo": ` + headRepo + `},
				"base": {"ref": "main", "sha": "` + base + `", "repo": ` + baseRepo + `}
			}]
		},
		"repository": ` + topRepo + `,
		"sender": {"id": 2929174, "login": "bolacha", "type": "User"}
	}`
}

func TestDecodeCheckRunAcceptsGitHubActionsRepoIdentityWithoutHeadFullName(t *testing.T) {
	const (
		repoURL  = "https://api.github.com/repos/agentarchdev/agentarch"
		topRepo  = `{"id": 1494164045, "name": "agentarch", "full_name": "agentarchdev/agentarch", "url": "` + repoURL + `"}`
		nested   = `{"id": 1494164045, "name": "agentarch", "url": "` + repoURL + `"}`
		headSHA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		delivery = "delivery-live-shape"
	)
	result, err := DecodeCheckRun(EventCheckRun, delivery, []byte(githubActionsCheckRunBody(topRepo, nested, nested)), time.Now())
	if err != nil {
		t.Fatalf("DecodeCheckRun: %v", err)
	}
	if result.Repository != "agentarchdev/agentarch" || result.PullRequestNumber != 95 ||
		result.HeadRef != "agentarch/run-run-1" || result.RunID != "run-1" ||
		result.HeadSHA != headSHA || result.PullRequestMissing {
		t.Fatalf("result = %+v", result)
	}
	if result.Sender.Login != "bolacha" || result.Sender.Type != "User" || result.CheckAppID != 15368 ||
		result.CheckAppSlug != "github-actions" {
		t.Fatalf("sender/app = %+v app id=%d slug=%q", result.Sender, result.CheckAppID, result.CheckAppSlug)
	}
}

func TestDecodeCheckRunAcceptsRepositoryIdentityWithNormalizedURLAndAbsentBase(t *testing.T) {
	const (
		topRepo  = `{"id":1494164045,"full_name":"AgentArchDev/AgentArch","url":"https://API.GitHub.com/repos/agentarchdev/agentarch/"}`
		headRepo = `{"full_name":"agentarchdev/agentarch","id":1494164045,"url":"https://api.github.com/repos/agentarchdev/agentarch"}`
	)
	result, err := DecodeCheckRun(EventCheckRun, "delivery-normalized",
		[]byte(githubActionsCheckRunBody(topRepo, headRepo, `{}`)), time.Now())
	if err != nil {
		t.Fatalf("DecodeCheckRun: %v", err)
	}
	if result.Repository != "AgentArchDev/AgentArch" || result.RunID != "run-1" {
		t.Fatalf("result = %+v", result)
	}
}

func TestDecodeCheckRunIgnoresRepositoryIdentityMismatch(t *testing.T) {
	const (
		repoURL = "https://api.github.com/repos/agentarchdev/agentarch"
		topRepo = `{"id": 1494164045, "name": "agentarch", "full_name": "agentarchdev/agentarch", "url": "` + repoURL + `"}`
		good    = `{"id": 1494164045, "name": "agentarch", "url": "` + repoURL + `"}`
	)
	cases := map[string]string{
		"head id differs": githubActionsCheckRunBody(topRepo,
			`{"id": 99, "url": "`+repoURL+`"}`, good),
		"head url differs": githubActionsCheckRunBody(topRepo,
			`{"id": 1494164045, "url": "https://api.github.com/repos/fork/agentarch"}`, good),
		"head full_name differs": githubActionsCheckRunBody(topRepo,
			`{"full_name": "fork/agentarch", "id": 1494164045, "url": "`+repoURL+`"}`, good),
		"base id and url differ": githubActionsCheckRunBody(topRepo, good,
			`{"id": 99, "url": "https://api.github.com/repos/fork/agentarch"}`),
		"missing head repo": githubActionsCheckRunBody(topRepo, `{}`, good),
		"head repo name only": githubActionsCheckRunBody(topRepo,
			`{"name": "agentarch"}`, good),
		"no shared identity signal": githubActionsCheckRunBody(
			`{"full_name": "agentarchdev/agentarch"}`,
			`{"id": 1494164045, "url": "`+repoURL+`"}`, `{"id": 1494164045, "url": "`+repoURL+`"}`),
		"missing payload repository": githubActionsCheckRunBody(`{}`, good, good),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := DecodeCheckRun(EventCheckRun, "delivery-conflict", []byte(body), time.Now())
			if !errors.Is(err, ErrCheckRunIgnored) {
				t.Fatalf("err = %v, want ErrCheckRunIgnored", err)
			}
		})
	}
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
	if result.Status != "completed" || !result.Completed || !result.Failing {
		t.Fatalf("completed/failing facts = status %q completed %v failing %v", result.Status, result.Completed, result.Failing)
	}
	if got := result.DecisionTime().Format(time.RFC3339); got != "2026-12-15T10:00:00Z" {
		t.Fatalf("DecisionTime = %s", got)
	}
}

func TestDecodeCheckRunRecordsPassingPendingAndSkippedChecks(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		status     string
		completed  bool
		failing    bool
		conclusion string
	}{
		{"success", checkRunBody("completed", "completed", "success", "alice", "User"), "completed", true, false, "success"},
		{"neutral", checkRunBody("completed", "completed", "neutral", "alice", "User"), "completed", true, false, "neutral"},
		{"skipped", checkRunBody("completed", "completed", "skipped", "alice", "User"), "completed", true, false, "skipped"},
		{"created queued", checkRunBody("created", "queued", "", "alice", "User"), "queued", false, false, ""},
		{"requested in progress", checkRunBody("requested", "in_progress", "", "alice", "User"), "in_progress", false, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := DecodeCheckRun(EventCheckRun, "delivery-1", []byte(tc.body), time.Now())
			if err != nil {
				t.Fatalf("DecodeCheckRun: %v", err)
			}
			if result.Status != tc.status || result.Completed != tc.completed ||
				result.Failing != tc.failing || result.CheckConclusion != tc.conclusion {
				t.Fatalf("result = %+v, want status %q completed %v failing %v conclusion %q",
					result, tc.status, tc.completed, tc.failing, tc.conclusion)
			}
		})
	}
}

func TestDecodeCheckRunIgnoresMalformedOrUntrustedChecks(t *testing.T) {
	cases := map[string]string{
		"unknown action":        checkRunBody("deleted", "completed", "failure", "alice", "User"),
		"completed in_progress": checkRunBody("completed", "in_progress", "failure", "alice", "User"),
		"completed without conclusion": strings.Replace(checkRunBody("completed", "completed", "failure", "alice", "User"),
			`"conclusion": "failure"`, `"conclusion": ""`, 1),
		"fork head": strings.Replace(checkRunBody("completed", "completed", "failure", "alice", "User"),
			`"head": {"ref": "agentarch/run-run-1", "sha": "`+strings.Repeat("a", 40)+`", "repo": {"full_name": "o/r"}}`,
			`"head": {"ref": "agentarch/run-run-1", "sha": "`+strings.Repeat("a", 40)+`", "repo": {"full_name": "fork/r"}}`, 1),
		"missing head repo": strings.Replace(checkRunBody("completed", "completed", "failure", "alice", "User"),
			`"head": {"ref": "agentarch/run-run-1", "sha": "`+strings.Repeat("a", 40)+`", "repo": {"full_name": "o/r"}}`,
			`"head": {"ref": "agentarch/run-run-1", "sha": "`+strings.Repeat("a", 40)+`"}`, 1),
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

func TestDecodeCheckRunAcceptsBotSenderAndRecordsAppIdentity(t *testing.T) {
	body := `{
		"action": "completed",
		"check_run": {
			"id": 11, "name": "verify", "head_sha": "` + strings.Repeat("a", 40) + `",
			"status": "completed", "conclusion": "failure",
			"completed_at": "2026-12-15T10:00:00Z",
			"app": {"id": 15368, "slug": "github-actions", "name": "GitHub Actions"},
			"pull_requests": [{
				"number": 7,
				"head": {"ref": "agentarch/run-run-1", "sha": "` + strings.Repeat("a", 40) + `", "repo": {"full_name": "o/r"}},
				"base": {"repo": {"full_name": "o/r"}}
			}]
		},
		"check_suite": {"id": 22, "head_branch": "agentarch/run-run-1", "app": {"id": 15368, "slug": "github-actions", "name": "GitHub Actions"}},
		"repository": {"full_name": "o/r"},
		"sender": {"id": 49699333, "login": "dependabot[bot]", "type": "Bot"}
	}`
	result, err := DecodeCheckRun(EventCheckRun, "delivery-bot", []byte(body), time.Now())
	if err != nil {
		t.Fatalf("DecodeCheckRun: %v", err)
	}
	if result.Sender.Login != "dependabot[bot]" || result.Sender.Type != "Bot" || result.Sender.ID != 49699333 {
		t.Fatalf("sender = %+v, want bot login/type/id recorded", result.Sender)
	}
	if result.CheckAppID != 15368 || result.CheckAppSlug != "github-actions" || result.CheckAppName != "GitHub Actions" {
		t.Fatalf("check app facts = id %d slug %q name %q", result.CheckAppID, result.CheckAppSlug, result.CheckAppName)
	}
	if result.CheckSuiteAppID != 15368 || result.CheckSuiteAppSlug != "github-actions" || result.CheckSuiteAppName != "GitHub Actions" {
		t.Fatalf("suite app facts = id %d slug %q name %q", result.CheckSuiteAppID, result.CheckSuiteAppSlug, result.CheckSuiteAppName)
	}
}

func TestDecodeCheckRunAcceptsSeparateAgentArchPrefixedCIApp(t *testing.T) {
	body := strings.Replace(checkRunBody("completed", "completed", "failure", "dependabot[bot]", "Bot"),
		`"slug": "ci-app"`, `"slug": "agentarch-ci-external"`, 1)
	if _, err := DecodeCheckRun(EventCheckRun, "delivery-1", []byte(body), time.Now()); err != nil {
		t.Fatalf("separate CI app err = %v, want accepted; only exact platform/board Apps are self", err)
	}
}

func TestDecodeCheckRunMarksMissingPullRequestsForReadOnlyFallback(t *testing.T) {
	body := `{
		"action": "completed",
		"check_run": {
			"id": 11, "name": "verify", "head_sha": "` + strings.Repeat("a", 40) + `",
			"status": "completed", "conclusion": "failure",
			"app": {"slug": "ci-app", "name": "CI App"},
			"pull_requests": []
		},
		"check_suite": {
			"id": 22, "head_branch": "agentarch/run-run-1", "head_sha": "` + strings.Repeat("a", 40) + `",
			"app": {"id": 9, "slug": "external-ci", "name": "External CI"},
			"pull_requests": []
		},
		"repository": {"full_name": "o/r"},
		"sender": {"login": "agentarch-coding[bot]", "type": "Bot"}
	}`
	result, err := DecodeCheckRun(EventCheckRun, "delivery-empty", []byte(body), time.Now())
	if err != nil {
		t.Fatalf("DecodeCheckRun: %v", err)
	}
	if !result.PullRequestMissing || result.PullRequestNumber != 0 || result.PullRequestURL != "" {
		t.Fatalf("result = %+v, want missing pull request marked for fallback", result)
	}
	if result.Repository != "o/r" || result.HeadRef != "agentarch/run-run-1" || result.RunID != "run-1" ||
		result.HeadSHA != strings.Repeat("a", 40) {
		t.Fatalf("fallback facts = %+v", result)
	}
	if result.CheckSuiteAppSlug != "external-ci" || result.CheckSuiteAppID != 9 {
		t.Fatalf("suite app = %+v", result)
	}
	empty := `{
		"action": "completed",
		"check_run": {"id": 11, "name": "verify", "head_sha": "` + strings.Repeat("a", 40) + `", "status": "completed", "conclusion": "failure", "app": {"slug": "ci-app"}, "pull_requests": []},
		"check_suite": {"id": 22, "head_branch": "agentarch/run-run-1", "pull_requests": []},
		"repository": {"full_name": "o/r"},
		"sender": {"login": "alice", "type": "User"}
	}`
	if r, err := DecodeCheckRun(EventCheckRun, "delivery-empty-2", []byte(empty), time.Now()); err != nil || !r.PullRequestMissing || r.RunID != "run-1" {
		t.Fatalf("empty arrays with top-level check_suite = %+v err=%v", r, err)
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
