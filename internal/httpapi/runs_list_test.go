package httpapi_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/runs"
)

func seedListedRun(t *testing.T, h *harness, run runs.Run) {
	t.Helper()
	if run.KeyAlias == "" {
		run.KeyAlias = "run-" + run.ID
	}
	if run.Model == "" {
		run.Model = "deepseek-chat"
	}
	if run.CreatedAt.IsZero() {
		run.CreatedAt = time.Now().UTC()
	}
	if run.UpdatedAt.IsZero() {
		run.UpdatedAt = run.CreatedAt
	}
	_, err := h.store.Create(context.Background(), run, "seed-list-"+run.ID, "hash-list-"+run.ID,
		func(context.Context) (string, error) { return "sk-secret-" + run.ID, nil })
	if err != nil {
		t.Fatalf("seed listed run %s: %v", run.ID, err)
	}
}

func TestRunsListRouteFiltersSortsAndReturnsSafeMetadata(t *testing.T) {
	h := newHarnessWithDeps(t, nil)
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	seedListedRun(t, h, runs.Run{
		ID: "run-old", WorkspaceID: "ws-1", ProjectID: "7", SpecID: "PVTI_1",
		Agent: "coder", Repository: "Owner/Repo", Status: runs.StatusSucceeded,
		Definition: runs.AgentConfig{Name: "coder", Kind: "coding"}, CreatedAt: base,
		ExternalRef: &runs.ExternalRef{Provider: "github", Board: "7", Item: "PVTI_1"},
	})
	seedListedRun(t, h, runs.Run{
		ID: "run-new", WorkspaceID: "ws-1", ProjectID: "7", SpecID: "PVTI_1",
		Agent: "verifier", Repository: "owner/repo", Status: runs.StatusRunning,
		Definition: runs.AgentConfig{Name: "verifier", Kind: "verify"}, CreatedAt: base.Add(time.Hour),
		ExternalRef: &runs.ExternalRef{Provider: "github", Board: "7", Item: "PVTI_1"},
	})
	seedListedRun(t, h, runs.Run{
		ID: "run-other", WorkspaceID: "ws-2", ProjectID: "9", SpecID: "PVTI_9",
		Agent: "coder", Repository: "owner/other", Status: runs.StatusFailed,
		Definition: runs.AgentConfig{Name: "coder", Kind: "coding"}, CreatedAt: base.Add(2 * time.Hour),
		Error: ptr("boom"),
	})

	if rec := h.do(t, "GET", "/v1/runs", "", "", ""); rec.Code != 401 {
		t.Fatalf("missing bearer status = %d, want 401", rec.Code)
	}
	for _, path := range []string{
		"/v1/runs?status=bogus",
		"/v1/runs?limit=0",
		"/v1/runs?limit=201",
		"/v1/runs?limit=abc",
		"/v1/runs?workspace=" + strings.Repeat("a", 129),
		"/v1/runs?kind=" + strings.Repeat("a", 65),
		"/v1/runs?repository=" + strings.Repeat("a", 301),
		"/v1/runs?card=" + strings.Repeat("a", 513),
	} {
		if rec := h.do(t, "GET", path, userToken, "", ""); rec.Code != 400 {
			t.Fatalf("%s status = %d, want 400: %s", path, rec.Code, rec.Body.String())
		}
	}

	rec := h.do(t, "GET", "/v1/runs", userToken, "", "")
	if rec.Code != 200 {
		t.Fatalf("list status = %d: %s", rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	list, _ := body["runs"].([]any)
	if len(list) != 3 {
		t.Fatalf("runs = %v, want three", body["runs"])
	}
	first, _ := list[0].(map[string]any)
	if first["id"] != "run-other" {
		t.Fatalf("newest first = %v, want run-other", first["id"])
	}
	if _, ok := first["workspace_id"]; !ok {
		t.Fatalf("run view missing workspace_id: %v", first)
	}
	second, _ := list[1].(map[string]any)
	if second["id"] != "run-new" || second["card_key"] != "card-ws-1-7-PVTI_1" ||
		second["agent"] != "verifier" || second["kind"] != "verify" ||
		second["repository"] != "owner/repo" || second["status"] != "running" {
		t.Fatalf("second run = %v", second)
	}
	if strings.Contains(rec.Body.String(), "sk-secret-") || strings.Contains(rec.Body.String(), "definition") {
		t.Fatalf("runs list leaked hidden data: %s", rec.Body.String())
	}

	cases := []struct {
		path string
		want []string
	}{
		{"/v1/runs?workspace=ws-1", []string{"run-new", "run-old"}},
		{"/v1/runs?status=running", []string{"run-new"}},
		{"/v1/runs?kind=coding", []string{"run-other", "run-old"}},
		{"/v1/runs?repository=OWNER/REPO", []string{"run-new", "run-old"}},
		{"/v1/runs?card=card-ws-1-7-PVTI_1", []string{"run-new", "run-old"}},
		{"/v1/runs?workspace=ws-1&limit=1", []string{"run-new"}},
	}
	for _, tc := range cases {
		rec := h.do(t, "GET", tc.path, userToken, "", "")
		if rec.Code != 200 {
			t.Fatalf("%s status = %d: %s", tc.path, rec.Code, rec.Body.String())
		}
		runsRaw, _ := decode(t, rec)["runs"].([]any)
		var got []string
		for _, item := range runsRaw {
			got = append(got, item.(map[string]any)["id"].(string))
		}
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Fatalf("%s runs = %v, want %v", tc.path, got, tc.want)
		}
	}

}
