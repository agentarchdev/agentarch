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
func newCodingHarness(t *testing.T, repositories map[string]string) *harness {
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
	h := newCodingHarness(t, map[string]string{"ws-1": "agentarchdev/agentarch"})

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
	h := newCodingHarness(t, map[string]string{"ws-1": "agentarchdev/agentarch"})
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
	h := newCodingHarness(t, map[string]string{"ws-1": "agentarchdev/agentarch"})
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

func TestCreateCodingRunRefusesASecondActiveRun(t *testing.T) {
	h := newCodingHarness(t, map[string]string{"ws-1": "agentarchdev/agentarch"})

	first := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-first")
	if first.Code != http.StatusCreated {
		t.Fatalf("first status = %d, want 201; body %s", first.Code, first.Body.String())
	}

	second := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-second")
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429; body %s", second.Code, second.Body.String())
	}
	if !strings.Contains(second.Body.String(), "already has an active coding run") {
		t.Fatalf("body = %s, want the active-run refusal", second.Body.String())
	}
	if starts := h.workflow.started(); len(starts) != 1 {
		t.Fatalf("workflow starts = %d, want only the first", len(starts))
	}
}

// A finished run frees the workspace for the next one.
func TestCreateCodingRunAllowsASecondRunAfterTheFirstFinishes(t *testing.T) {
	h := newCodingHarness(t, map[string]string{"ws-1": "agentarchdev/agentarch"})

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

// A run that has not opened a pull request omits the field.
func TestRunWithoutAPullRequestOmitsTheField(t *testing.T) {
	h := newCodingHarness(t, map[string]string{"ws-1": "agentarchdev/agentarch"})

	rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-no-pull")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	created := decode(t, rec)
	if _, ok := created["pull_request"]; ok {
		t.Fatalf("create pull_request = %v, want it omitted", created["pull_request"])
	}

	read := h.do(t, "GET", "/v1/runs/"+created["id"].(string), userToken, "", "")
	if read.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", read.Code)
	}
	if _, ok := decode(t, read)["pull_request"]; ok {
		t.Fatal("GET invented a pull_request")
	}
}

// A run that opened a pull request echoes its URL and number.
func TestRunWithAPullRequestEchoesItsURLAndNumber(t *testing.T) {
	h := newCodingHarness(t, map[string]string{"ws-1": "agentarchdev/agentarch"})

	rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-pull")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	id := decode(t, rec)["id"].(string)

	run, err := h.store.Get(t.Context(), id)
	if err != nil {
		t.Fatalf("read run: %v", err)
	}
	const url = "https://github.com/agentarchdev/agentarch/pull/42"
	run.PullRequest = &runs.PullRequest{URL: url, Number: 42}
	if err := h.store.Update(t.Context(), run); err != nil {
		t.Fatalf("update run: %v", err)
	}

	read := h.do(t, "GET", "/v1/runs/"+id, userToken, "", "")
	if read.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", read.Code)
	}
	pull, ok := decode(t, read)["pull_request"].(map[string]any)
	if !ok {
		t.Fatalf("GET pull_request = %v, want an object", pull)
	}
	if pull["url"] != url {
		t.Fatalf("pull_request.url = %v, want %s", pull["url"], url)
	}
	if number, _ := pull["number"].(float64); number != 42 {
		t.Fatalf("pull_request.number = %v, want 42", pull["number"])
	}
}
