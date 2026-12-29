package httpapi_test

import (
	"context"
	"strings"
	"testing"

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
