package httpapi_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

func TestSpecialistResultsRouteAuthValidationAndResponse(t *testing.T) {
	store := specialist.NewMemoryStore()
	record := specialist.Record{
		Workspace: "ws", Workflow: "security-review", WorkflowVersion: "v1",
		Trigger: specialist.TriggerColumn, TriggerKey: "Review/1", CardKey: "card-ws-1-item-1",
		Repository: "owner/repo", PullRequestNumber: 7, HeadSHA: "abcdef",
		Result: specialist.Result{Rubric: specialist.RubricVersion, Steps: []specialist.Step{{
			Agent: "verifier", RunID: "run-1", Result: specialist.ResultPass,
			CheckedAndFine: []string{"checked"},
		}}},
	}
	if _, err := store.Put(context.Background(), record); err != nil {
		t.Fatalf("store.Put(): %v", err)
	}
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) { d.Specialists = store })

	if rec := h.do(t, "GET", "/v1/specialist-results?card=card-ws-1-item-1", "", "", ""); rec.Code != 401 {
		t.Fatalf("missing bearer status = %d, want 401", rec.Code)
	}
	for _, path := range []string{
		"/v1/specialist-results",
		"/v1/specialist-results?card=" + strings.Repeat("a", 513),
		"/v1/specialist-results?card=card-ws-1-item-1&limit=0",
		"/v1/specialist-results?card=card-ws-1-item-1&limit=201",
		"/v1/specialist-results?card=card-ws-1-item-1&limit=abc",
	} {
		if rec := h.do(t, "GET", path, userToken, "", ""); rec.Code != 400 {
			t.Fatalf("%s status = %d, want 400: %s", path, rec.Code, rec.Body.String())
		}
	}
	rec := h.do(t, "GET", "/v1/specialist-results?card=card-ws-1-item-1&limit=10", userToken, "", "")
	if rec.Code != 200 {
		t.Fatalf("results status = %d: %s", rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	results, _ := body["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results = %v, want one", body["results"])
	}
	first, _ := results[0].(map[string]any)
	if first["workflow"] != "security-review" || first["status"] != "pass" {
		t.Fatalf("result = %v", first)
	}
	missing := h.do(t, "GET", "/v1/specialist-results?card=missing", userToken, "", "")
	if missing.Code != 200 {
		t.Fatalf("missing card status = %d, want 200", missing.Code)
	}
	emptyBody := decode(t, missing)
	if arr, ok := emptyBody["results"].([]any); !ok || len(arr) != 0 {
		t.Fatalf("missing results = %v, want empty array", emptyBody["results"])
	}

	cardless := specialist.Record{
		Workspace: "ws", Workflow: "qa-review", WorkflowVersion: "v1",
		Trigger: specialist.TriggerPullRequest, TriggerKey: "owner/repo#8@abcdef:opened",
		Repository: "owner/repo", PullRequestNumber: 8, HeadSHA: "abcdef",
		Result: specialist.Result{Rubric: specialist.RubricVersion, Steps: []specialist.Step{{
			Agent: "verifier", RunID: "run-2", Result: specialist.ResultPass,
			CheckedAndFine: []string{"checked"},
		}}},
	}
	if _, err := store.Put(context.Background(), cardless); err != nil {
		t.Fatalf("store.Put(cardless): %v", err)
	}
	secondCardless := cardless
	secondCardless.Workflow = "lint-review"
	secondCardless.TriggerKey = "owner/repo#8@abcdef:manual"
	if _, err := store.Put(context.Background(), secondCardless); err != nil {
		t.Fatalf("store.Put(secondCardless): %v", err)
	}
	headRec := h.do(t, "GET", "/v1/specialist-results?repository=owner/repo&pull_request=8&head=abcdef", userToken, "", "")
	if headRec.Code != 200 {
		t.Fatalf("head lookup status = %d: %s", headRec.Code, headRec.Body.String())
	}
	headBody := decode(t, headRec)
	headResults, _ := headBody["results"].([]any)
	if len(headResults) != 2 {
		t.Fatalf("head results = %v, want two", headBody["results"])
	}
	limitedHead := h.do(t, "GET", "/v1/specialist-results?repository=owner/repo&pull_request=8&head=abcdef&limit=1", userToken, "", "")
	if limitedHead.Code != 200 {
		t.Fatalf("limited head lookup status = %d: %s", limitedHead.Code, limitedHead.Body.String())
	}
	if arr, _ := decode(t, limitedHead)["results"].([]any); len(arr) != 1 {
		t.Fatalf("limited head results = %v, want one", arr)
	}
	for _, path := range []string{
		"/v1/specialist-results?repository=owner/repo&pull_request=8",
		"/v1/specialist-results?repository=owner/repo&pull_request=0&head=abcdef",
		"/v1/specialist-results?card=card-ws-1-item-1&repository=owner/repo&pull_request=8&head=abcdef",
	} {
		if rec := h.do(t, "GET", path, userToken, "", ""); rec.Code != 400 {
			t.Fatalf("%s status = %d, want 400: %s", path, rec.Code, rec.Body.String())
		}
	}

	unconfigured := newHarness(t)
	if rec := unconfigured.do(t, "GET", "/v1/specialist-results?card=card", userToken, "", ""); rec.Code != 503 {
		t.Fatalf("unconfigured status = %d, want 503", rec.Code)
	}
}
func TestSpecialistResultsRecentWindowWorkspaceAndLimit(t *testing.T) {
	store := specialist.NewMemoryStore()
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	put := func(workspace, workflow string, at time.Time) {
		t.Helper()
		record := specialist.Record{
			Workspace: workspace, Workflow: workflow, WorkflowVersion: "v1",
			Trigger: specialist.TriggerPullRequest, TriggerKey: workspace + "/" + workflow,
			Repository: "owner/repo", PullRequestNumber: 1, HeadSHA: "abcdef",
			Result: specialist.Result{Rubric: specialist.RubricVersion, Steps: []specialist.Step{{
				Agent: "verifier", RunID: "run-" + workflow, Result: specialist.ResultPass,
				CheckedAndFine: []string{"checked"},
			}}},
			CreatedAt: at,
		}
		if _, err := store.Put(context.Background(), record); err != nil {
			t.Fatalf("store.Put(%s): %v", workflow, err)
		}
	}
	put("ws-1", "old", base)
	put("ws-2", "other", base.Add(time.Hour))
	put("ws-1", "new", base.Add(2*time.Hour))
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) { d.Specialists = store })

	for _, path := range []string{
		"/v1/specialist-results?recent=maybe",
		"/v1/specialist-results?recent=true&since=bogus",
		"/v1/specialist-results?recent=true&workspace=" + strings.Repeat("a", 129),
		"/v1/specialist-results?recent=true&card=card-a",
		"/v1/specialist-results?recent=true&limit=0",
	} {
		if rec := h.do(t, "GET", path, userToken, "", ""); rec.Code != 400 {
			t.Fatalf("%s status = %d, want 400: %s", path, rec.Code, rec.Body.String())
		}
	}
	rec := h.do(t, "GET", "/v1/specialist-results?recent=true&workspace=ws-1&since=2026-12-01T12:30:00Z&limit=10", userToken, "", "")
	if rec.Code != 200 {
		t.Fatalf("recent status = %d: %s", rec.Code, rec.Body.String())
	}
	results, _ := decode(t, rec)["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("recent ws-1 results = %v, want one", results)
	}
	if got := results[0].(map[string]any)["workflow"]; got != "new" {
		t.Fatalf("recent workspace result = %v, want new", got)
	}

	// since alone implies the recent view and limit applies after filtering.
	rec = h.do(t, "GET", "/v1/specialist-results?since=2026-12-01T12:00:00Z&limit=1", userToken, "", "")
	if rec.Code != 200 {
		t.Fatalf("since-only status = %d: %s", rec.Code, rec.Body.String())
	}
	results, _ = decode(t, rec)["results"].([]any)
	if len(results) != 1 || results[0].(map[string]any)["workflow"] != "new" {
		t.Fatalf("since-only results = %v, want newest new", results)
	}
}
