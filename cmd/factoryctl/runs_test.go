package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/runs"
)

func TestRunsCommandsListAndGet(t *testing.T) {
	const token = "super-secret-runs-token"
	var gotAuth, gotPath string
	var gotQuery url.Values
	created := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	sample := runs.Run{
		ID: "run-1", WorkspaceID: "ws-1", ProjectID: "7", SpecID: "PVTI_1",
		Agent: "verifier", Repository: "owner/repo", Status: runs.StatusSucceeded,
		Definition:  runs.AgentConfig{Name: "verifier", Kind: "verify"},
		PullRequest: &runs.PullRequest{URL: "https://github.com/owner/repo/pull/7", Number: 7},
		CreatedAt:   created, UpdatedAt: created.Add(time.Minute),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/runs/run-1" {
			_ = json.NewEncoder(w).Encode(sample)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"runs": []runs.RunView{runs.ViewOf(sample)}})
	}))
	defer server.Close()
	t.Setenv("TEST_RUNS_TOKEN", token)

	var stdout, stderr bytes.Buffer
	code := run([]string{
		"runs", "list", "--url", server.URL, "--token-env", "TEST_RUNS_TOKEN",
		"--workspace", "ws-1", "--status", "succeeded", "--kind", "verify",
		"--repository", "Owner/Repo", "--card", "card-ws-1-7-PVTI_1", "--limit", "10",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runs list = %d; stderr %s", code, stderr.String())
	}
	if gotPath != "/v1/runs" || gotAuth != "Bearer "+token {
		t.Fatalf("path=%q auth=%q", gotPath, gotAuth)
	}
	for key, want := range map[string]string{
		"workspace": "ws-1", "status": "succeeded", "kind": "verify",
		"repository": "Owner/Repo", "card": "card-ws-1-7-PVTI_1", "limit": "10",
	} {
		if got := gotQuery.Get(key); got != want {
			t.Fatalf("query %s = %q, want %q", key, got, want)
		}
	}
	out := stdout.String()
	for _, want := range []string{
		"run-1 status=succeeded", "workspace=ws-1", "repository=owner/repo",
		"kind=verify", "agent=verifier", "card=card-ws-1-7-PVTI_1",
		"pr=https://github.com/owner/repo/pull/7",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, token) || strings.Contains(stderr.String(), token) {
		t.Fatal("token was printed to the terminal")
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"runs", "get", "run-1", "--url", server.URL, "--token-env", "TEST_RUNS_TOKEN", "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runs get --json = %d; stderr %s", code, stderr.String())
	}
	if gotPath != "/v1/runs/run-1" {
		t.Fatalf("get path = %q", gotPath)
	}
	var decoded map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("--json output is not JSON: %v\n%s", err, stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"runs", "list", "--url", server.URL, "--token-env", "TEST_RUNS_TOKEN", "--limit", "0"}, &stdout, &stderr); code != 2 {
		t.Fatalf("invalid limit = %d, want 2", code)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"runs", "get", "--url", server.URL}, &stdout, &stderr); code != 2 {
		t.Fatalf("missing run id = %d, want 2", code)
	}
}

func TestSpecialistResultsRecentFlags(t *testing.T) {
	const token = "super-secret-results-token"
	var gotQuery url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer server.Close()
	t.Setenv("TEST_RESULTS_TOKEN", token)

	var stdout, stderr bytes.Buffer
	code := run([]string{
		"specialist-results", "--url", server.URL, "--token-env", "TEST_RESULTS_TOKEN",
		"--recent", "--workspace", "ws-1", "--since", "2026-12-01T12:00:00Z", "--limit", "10",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("specialist-results --recent = %d; stderr %s", code, stderr.String())
	}
	if gotQuery.Get("recent") != "true" || gotQuery.Get("workspace") != "ws-1" ||
		gotQuery.Get("since") != "2026-12-01T12:00:00Z" || gotQuery.Get("limit") != "10" {
		t.Fatalf("query = %v", gotQuery)
	}
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"specialist-results", "--url", server.URL, "--token-env", "TEST_RESULTS_TOKEN",
		"--recent", "--card", "card-a",
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("mixed recent/card = %d, want 2", code)
	}
}
