package httpapi_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/specialistworkflow"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

type fakePullSpecialistStarter struct {
	reqs []specialistworkflow.PullRequestInput
	err  error
}

func (f *fakePullSpecialistStarter) StartPullRequest(_ context.Context, req specialistworkflow.PullRequestInput) (string, error) {
	f.reqs = append(f.reqs, req)
	if f.err != nil {
		return "", f.err
	}
	return "wf-pr", nil
}

const pullOpenedPayload = `{
  "action": "opened",
  "pull_request": {
    "number": 7,
    "html_url": "https://github.com/Owner/Repo/pull/7",
    "head": {"sha": "ABCDEF", "ref": "feature", "repo": {"full_name": "Owner/Repo"}},
    "base": {"sha": "123456", "repo": {"full_name": "Owner/Repo"}}
  },
  "repository": {"full_name": "Owner/Repo"},
  "sender": {"login": "alice", "type": "User"}
}`

func TestUnifiedPullHookStartsSpecialistPullTrigger(t *testing.T) {
	starter := &fakePullSpecialistStarter{}
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.SpecialistPullStarter = starter
		d.Repositories = map[string][]string{"ws-1": {"Owner/Repo"}}
	})
	h.factory.snapshot.Version = "v1"
	h.factory.snapshot.Workflows = map[string]factory.Workflow{
		"security-review": {
			Name: "security-review", Agents: []string{"verifier"},
			Outputs: factory.WorkflowOutputs{PRComment: true, GateEvidence: true},
			Triggers: []factory.WorkflowTrigger{{
				On: factory.WorkflowTriggerPullRequest, Mode: factory.WorkflowTriggerModeAdvisory,
				Actions: []string{"opened", "synchronize"},
			}},
		},
	}
	rec := unifiedHookDo(t, h.handler, hookSecret, webhook.EventPullRequest, "delivery-pr-1", pullOpenedPayload)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
	}
	if len(starter.reqs) != 1 {
		t.Fatalf("starts = %d, want one", len(starter.reqs))
	}
	req := starter.reqs[0]
	if req.Workspace != "ws-1" || req.Workflow != "security-review" || req.WorkflowVersion != "v1" ||
		req.Repository != "owner/repo" || req.PullRequestNumber != 7 || req.HeadSHA != "ABCDEF" ||
		req.Action != "opened" || req.Definition.TriggersPullRequest("opened") != true {
		t.Fatalf("request = %+v", req)
	}
	if req.PullRequestURL != "https://github.com/Owner/Repo/pull/7" || req.Branch != "feature" || req.BaseSHA != "123456" {
		t.Fatalf("pull facts = %+v", req)
	}
}

func TestManualSpecialistRunRoute(t *testing.T) {
	starter := &fakePullSpecialistStarter{}
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.SpecialistPullStarter = starter
		d.Repositories = map[string][]string{"ws-1": {"Owner/Repo"}}
	})
	h.factory.snapshot.Version = "v1"
	h.factory.snapshot.Workflows = map[string]factory.Workflow{
		"security-review": {
			Name: "security-review", Agents: []string{"verifier"},
			Outputs:  factory.WorkflowOutputs{PRComment: true, GateEvidence: true},
			Triggers: []factory.WorkflowTrigger{{On: factory.WorkflowTriggerManual, Mode: factory.WorkflowTriggerModeAdvisory}},
		},
	}
	body := `{"workspace":"ws-1","workflow":"security-review","repository":"owner/repo","pull_request_number":7,"head_sha":"abcdef","branch":"feature","base_sha":"123456"}`
	if rec := h.do(t, "POST", "/v1/specialist-workflows/runs", "", body, ""); rec.Code != 401 {
		t.Fatalf("unauth status = %d, want 401", rec.Code)
	}
	for _, bad := range []string{`{}`, `{"workspace":"ws-1"}`, body + `x`} {
		if rec := h.do(t, "POST", "/v1/specialist-workflows/runs", userToken, bad, ""); rec.Code != 400 {
			t.Fatalf("bad body status = %d, want 400: %s", rec.Code, rec.Body.String())
		}
	}
	notAllowed := `{"workspace":"ws-1","workflow":"security-review","repository":"other/repo","pull_request_number":7,"head_sha":"abcdef"}`
	if rec := h.do(t, "POST", "/v1/specialist-workflows/runs", userToken, notAllowed, ""); rec.Code != 422 {
		t.Fatalf("allowlist status = %d, want 422", rec.Code)
	}
	unknown := `{"workspace":"ws-1","workflow":"ghost","repository":"owner/repo","pull_request_number":7,"head_sha":"abcdef"}`
	if rec := h.do(t, "POST", "/v1/specialist-workflows/runs", userToken, unknown, ""); rec.Code != 404 {
		t.Fatalf("unknown workflow status = %d, want 404", rec.Code)
	}
	rec := h.do(t, "POST", "/v1/specialist-workflows/runs", userToken, body, "")
	if rec.Code != 202 {
		t.Fatalf("start status = %d, want 202: %s", rec.Code, rec.Body.String())
	}
	if len(starter.reqs) != 1 {
		t.Fatalf("starts = %d, want one", len(starter.reqs))
	}
	req := starter.reqs[0]
	if req.Workspace != "ws-1" || req.Workflow != "security-review" || req.Action != "manual" ||
		req.Trigger != "manual" || req.Repository != "owner/repo" || req.PullRequestNumber != 7 ||
		req.HeadSHA != "abcdef" || req.Branch != "feature" || req.BaseSHA != "123456" ||
		req.PullRequestURL != "https://github.com/owner/repo/pull/7" {
		t.Fatalf("request = %+v", req)
	}
	out := decode(t, rec)
	if out["status"] != "started" || out["workflow_id"] != "wf-pr" {
		t.Fatalf("response = %v", out)
	}
}
