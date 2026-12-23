package httpapi_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// newCodingHarness turns the fake workspace's coder agent into a coding agent
// and optionally configures the platform's repository mapping.
func newCodingHarness(t *testing.T, repositories map[string][]string) *harness {
	t.Helper()
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.Repositories = repositories
	})
	h.factory.mu.Lock()
	coder := h.factory.snapshot.Agents["coder"]
	coder.Kind = factory.KindCoding
	coder.Runtime = "coding"
	coder.Image = "ghcr.io/agentarchdev/agentarch/coding-harness@sha256:" + strings.Repeat("a", 64)
	coder.Model = "deepseek-flash"
	coder.MaxExecutionSeconds = 2400
	coder.Resources = &factory.Resources{
		Requests: factory.ResourceList{CPU: "500m", Memory: "1Gi"},
		Limits:   factory.ResourceList{CPU: "2", Memory: "4Gi", EphemeralStorage: "8Gi"},
	}
	h.factory.snapshot.Agents["coder"] = coder
	h.factory.mu.Unlock()
	h.factory.setPolicy(&factory.Policy{Timeout: &factory.TimeoutPolicy{
		DefaultSeconds: ptr(1800),
		MaxSeconds:     ptr(2400),
	}})
	return h
}

func TestCreateCodingRunPinsRepositoryAndBounds(t *testing.T) {
	h := newCodingHarness(t, map[string][]string{"ws-1": {"agentarchdev/agentarch"}})

	rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-coding")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}

	starts := h.workflow.started()
	if len(starts) != 1 {
		t.Fatalf("workflow starts = %d, want 1", len(starts))
	}
	start := starts[0]
	if start.Repository != "agentarchdev/agentarch" {
		t.Fatalf("start.Repository = %q, want the platform mapping", start.Repository)
	}
	if !start.Run.Definition.Coding() {
		t.Fatalf("start run kind = %q, want coding", start.Run.Definition.Kind)
	}
	if start.Run.Definition.MaxExecutionSeconds != 2400 {
		t.Fatalf("start max execution = %d, want 2400", start.Run.Definition.MaxExecutionSeconds)
	}
	if start.Run.Definition.Resources == nil {
		t.Fatalf("start resources = nil, want the bundle profile")
	}
	if start.Timeout.Seconds() != 1800 {
		t.Fatalf("start timeout = %v, want the 1800s default", start.Timeout)
	}
	if start.Run.Model != "deepseek-flash" {
		t.Fatalf("start model = %q, want the agent's model", start.Run.Model)
	}
}

func TestCreateCodingRunWithoutARepositoryIsRefused(t *testing.T) {
	h := newCodingHarness(t, nil)

	rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-no-repo")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "has no repository configured") {
		t.Fatalf("body = %s, want the repository refusal", rec.Body.String())
	}
	if starts := h.workflow.started(); len(starts) != 0 {
		t.Fatalf("workflow starts = %d, want none", len(starts))
	}
}

func TestCreateCodingRunWithoutAPolicyDefaultsInsideTheCap(t *testing.T) {
	h := newCodingHarness(t, map[string][]string{"ws-1": {"agentarchdev/agentarch"}})
	h.factory.setPolicy(nil)

	rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-no-policy")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	starts := h.workflow.started()
	if len(starts) != 1 {
		t.Fatalf("workflow starts = %d, want 1", len(starts))
	}
	if got := starts[0].Timeout.Seconds(); got != 2400 {
		t.Fatalf("start timeout = %v, want the 2400s bundle cap", starts[0].Timeout)
	}
}

func TestCreateCodingRunRefusesATimeoutPastTheBundleCap(t *testing.T) {
	h := newCodingHarness(t, map[string][]string{"ws-1": {"agentarchdev/agentarch"}})
	h.factory.mu.Lock()
	coder := h.factory.snapshot.Agents["coder"]
	coder.MaxExecutionSeconds = 1200
	h.factory.snapshot.Agents["coder"] = coder
	h.factory.mu.Unlock()

	body := `{"workspace_id":"ws-1","project_id":"proj-1","spec_id":"spec-1","agent":"coder","timeout_seconds":1800}`
	rec := h.do(t, "POST", "/v1/runs", userToken, body, "idem-cap")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "exceeds the coding bundle cap 1200") {
		t.Fatalf("body = %s, want the bundle cap refusal", rec.Body.String())
	}
}

func TestCreateCodingRunAllowsASecondActiveRun(t *testing.T) {
	h := newCodingHarness(t, map[string][]string{"ws-1": {"agentarchdev/agentarch"}})

	first := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-first")
	if first.Code != http.StatusCreated {
		t.Fatalf("first status = %d, want 201; body %s", first.Code, first.Body.String())
	}
	second := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-second")
	if second.Code != http.StatusCreated {
		t.Fatalf("second status = %d, want 201; body %s", second.Code, second.Body.String())
	}
	if starts := h.workflow.started(); len(starts) != 2 {
		t.Fatalf("workflow starts = %d, want 2 concurrent runs", len(starts))
	}
}

// A finished run frees the workspace for the next one.
func TestCreateCodingRunAllowsASecondRunAfterTheFirstFinishes(t *testing.T) {
	h := newCodingHarness(t, map[string][]string{"ws-1": {"agentarchdev/agentarch"}})

	first := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-first")
	if first.Code != http.StatusCreated {
		t.Fatalf("first status = %d, want 201; body %s", first.Code, first.Body.String())
	}
	id, _ := decode(t, first)["id"].(string)
	run, err := h.store.Get(t.Context(), id)
	if err != nil {
		t.Fatalf("read run: %v", err)
	}
	run.Status = runs.StatusSucceeded
	if err := h.store.Update(t.Context(), run); err != nil {
		t.Fatalf("update run: %v", err)
	}

	second := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-second")
	if second.Code != http.StatusCreated {
		t.Fatalf("second status = %d, want 201; body %s", second.Code, second.Body.String())
	}
}

func TestCreateCodingRunSupportsMultipleRepositories(t *testing.T) {
	repositories := map[string][]string{
		"ws-1": {"agentarchdev/agentarch", "agentarchdev/other"},
	}
	h := newCodingHarness(t, repositories)

	rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-missing-repo")
	if rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "allows multiple repositories") {
		t.Fatalf("missing repository status = %d body = %s, want 422 asking for repository", rec.Code, rec.Body.String())
	}

	bodyOne := `{"workspace_id":"ws-1","project_id":"proj-1","spec_id":"spec-1","agent":"coder","repository":"agentarchdev/agentarch"}`
	bodyTwo := `{"workspace_id":"ws-1","project_id":"proj-1","spec_id":"spec-1","agent":"coder","repository":"agentarchdev/other"}`
	first := h.do(t, "POST", "/v1/runs", userToken, bodyOne, "idem-repo-one")
	if first.Code != http.StatusCreated {
		t.Fatalf("first status = %d, want 201; body %s", first.Code, first.Body.String())
	}
	second := h.do(t, "POST", "/v1/runs", userToken, bodyTwo, "idem-repo-two")
	if second.Code != http.StatusCreated {
		t.Fatalf("second status = %d, want 201; body %s", second.Code, second.Body.String())
	}
	third := h.do(t, "POST", "/v1/runs", userToken, bodyOne, "idem-repo-one-again")
	if third.Code != http.StatusCreated {
		t.Fatalf("same-repository status = %d, want 201; body %s", third.Code, third.Body.String())
	}

	starts := h.workflow.started()
	if len(starts) != 3 || starts[0].Repository != "agentarchdev/agentarch" ||
		starts[1].Repository != "agentarchdev/other" ||
		starts[2].Repository != "agentarchdev/agentarch" {
		t.Fatalf("workflow starts = %+v, want concurrent runs across both repositories", starts)
	}

	bodyUnknown := `{"workspace_id":"ws-1","project_id":"proj-1","spec_id":"spec-1","agent":"coder","repository":"agentarchdev/three"}`
	unknown := h.do(t, "POST", "/v1/runs", userToken, bodyUnknown, "idem-repo-three")
	if unknown.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(unknown.Body.String(), "not configured for repository") {
		t.Fatalf("unknown repository status = %d body = %s, want 422 allowlist refusal", unknown.Code, unknown.Body.String())
	}
}
