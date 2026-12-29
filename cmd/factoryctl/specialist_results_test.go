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

	"github.com/agentarchdev/agentarch/internal/specialist"
)

func TestSpecialistResultsCommandCardAndHeadQueries(t *testing.T) {
	const token = "super-secret-results-token"
	var gotAuth, gotPath string
	var gotQuery url.Values
	record := specialist.Record{
		ID: "spec-1", Workspace: "ws", Workflow: "security-review", WorkflowVersion: "v1",
		Trigger: specialist.TriggerPullRequest, TriggerKey: "owner/repo#7@abcdef:opened",
		Repository: "owner/repo", PullRequestNumber: 7, HeadSHA: "abcdef",
		Status: specialist.ResultFail, CreatedAt: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
		Result: specialist.Result{Rubric: specialist.RubricVersion, Steps: []specialist.Step{{
			Agent: "security-reviewer", RunID: "run-1", Result: specialist.ResultFail,
		}}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []specialist.Record{record}})
	}))
	defer server.Close()
	t.Setenv("TEST_RESULTS_TOKEN", token)

	var stdout, stderr bytes.Buffer
	code := run([]string{
		"specialist-results", "--url", server.URL, "--token-env", "TEST_RESULTS_TOKEN",
		"--repository", "Owner/Repo", "--pull-request", "7", "--head", "ABCDEF", "--limit", "10",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("specialist-results = %d; stderr %s", code, stderr.String())
	}
	if gotPath != "/v1/specialist-results" || gotAuth != "Bearer "+token {
		t.Fatalf("path=%q auth=%q", gotPath, gotAuth)
	}
	if gotQuery.Get("repository") != "owner/repo" || gotQuery.Get("pull_request") != "7" ||
		gotQuery.Get("head") != "abcdef" || gotQuery.Get("limit") != "10" || gotQuery.Get("card") != "" {
		t.Fatalf("query = %v", gotQuery)
	}
	out := stdout.String()
	for _, want := range []string{
		"spec-1 workflow=security-review version=v1 trigger=pull_request",
		"status=fail", "repository=owner/repo pull_request=7 head=abcdef",
		"step=security-reviewer:fail(run-1)",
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
	code = run([]string{
		"specialist-results", "--url", server.URL, "--token-env", "TEST_RESULTS_TOKEN",
		"--card", "card-ws-1-item-1", "--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("specialist-results --json = %d; stderr %s", code, stderr.String())
	}
	if gotQuery.Get("card") != "card-ws-1-item-1" || gotQuery.Get("repository") != "" {
		t.Fatalf("query = %v", gotQuery)
	}
	var decoded map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("--json output is not JSON: %v\n%s", err, stdout.String())
	}

	for _, args := range [][]string{
		{"specialist-results", "--url", server.URL, "--token-env", "TEST_RESULTS_TOKEN"},
		{"specialist-results", "--url", server.URL, "--token-env", "TEST_RESULTS_TOKEN", "--card", "c", "--repository", "o/r", "--pull-request", "1", "--head", "a"},
		{"specialist-results", "--url", server.URL, "--token-env", "TEST_RESULTS_TOKEN", "--card", "c", "--limit", "0"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := run(args, &stdout, &stderr); code != 2 {
			t.Fatalf("%v = %d, want 2; stderr %s", args, code, stderr.String())
		}
	}
}
