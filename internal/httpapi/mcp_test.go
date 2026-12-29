package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agentarchdev/agentarch/internal/factoryreport"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.Header.Set("Authorization", "Bearer "+b.token)
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cloned)
}

func mcpSession(t *testing.T, endpoint, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "agentarch-test", Version: "0.0.1"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           &http.Client{Transport: bearerTransport{token: token}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("mcp Connect() error: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func toolText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil {
		t.Fatal("nil CallToolResult")
	}
	if res.IsError {
		t.Fatalf("tool returned error: %v", res.Content)
	}
	var parts []string
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func TestMCPEndpointServesReadOnlyToolsWithAuth(t *testing.T) {
	store := specialist.NewMemoryStore()
	if _, err := store.Put(context.Background(), specialist.Record{
		Workspace: "ws-1", Workflow: "security-review", WorkflowVersion: "v1",
		Trigger: specialist.TriggerPullRequest, TriggerKey: "owner/repo#7@abcdef:opened",
		Repository: "owner/repo", PullRequestNumber: 7, HeadSHA: "abcdef",
		Result: specialist.Result{Rubric: specialist.RubricVersion, Steps: []specialist.Step{{
			Agent: "verifier", RunID: "run-verify", Result: specialist.ResultPass,
			CheckedAndFine: []string{"checked"},
		}}},
	}); err != nil {
		t.Fatalf("specialist Put(): %v", err)
	}
	reporter := &fakeFactoryReporter{report: factoryreport.Report{
		Workspace: "ws-1",
		Runs:      factoryreport.RunSummary{Total: 1},
	}}
	decisions := &stubDecisions{entries: []ledger.Entry{{ID: "e1", Kind: "run_started", RunID: "run-1"}}}
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.FactoryReports = reporter
		d.Decisions = decisions
		d.Specialists = store
	})
	now := time.Now().UTC()
	seedListedRun(t, h, runs.Run{
		ID: "run-1", WorkspaceID: "ws-1", ProjectID: "7", SpecID: "PVTI_1",
		Agent: "verifier", Repository: "owner/repo", Status: runs.StatusSucceeded,
		Definition: runs.AgentConfig{Name: "verifier", Kind: "verify"}, CreatedAt: now,
	})
	server := httptest.NewServer(h.handler)
	defer server.Close()

	// Without the bearer token the MCP endpoint refuses the session.
	unauthorized := mcp.NewClient(&mcp.Implementation{Name: "agentarch-test", Version: "0.0.1"}, nil)
	if session, err := unauthorized.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             server.URL + "/mcp",
		DisableStandaloneSSE: true,
	}, nil); err == nil {
		_ = session.Close()
		t.Fatal("MCP connect without a bearer token succeeded")
	}

	session := mcpSession(t, server.URL+"/mcp", userToken)
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools() error: %v", err)
	}
	names := map[string]bool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = true
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Fatalf("tool %s is not marked read-only", tool.Name)
		}
	}
	for _, want := range []string{"overview", "list_runs", "get_run", "list_decisions", "list_specialist_results", "list_runtime_builds"} {
		if !names[want] {
			t.Fatalf("tools = %v, missing %s", names, want)
		}
	}

	overview, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "overview",
		Arguments: map[string]any{"workspace": "ws-1"},
	})
	if err != nil {
		t.Fatalf("overview CallTool() error: %v", err)
	}
	if !strings.Contains(toolText(t, overview), `"total":1`) {
		t.Fatalf("overview result = %v", overview.Content)
	}
	if reporter.query.Workspace != "ws-1" {
		t.Fatalf("overview query workspace = %q", reporter.query.Workspace)
	}

	runsResult, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "list_runs",
		Arguments: map[string]any{"status": "succeeded", "repository": "owner/repo"},
	})
	if err != nil {
		t.Fatalf("list_runs CallTool() error: %v", err)
	}
	if text := toolText(t, runsResult); !strings.Contains(text, `"run-1"`) || !strings.Contains(text, `"card_key":"card-ws-1-7-PVTI_1"`) {
		t.Fatalf("list_runs result = %s", text)
	}

	runResult, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_run",
		Arguments: map[string]any{"run_id": "run-1"},
	})
	if err != nil {
		t.Fatalf("get_run CallTool() error: %v", err)
	}
	if text := toolText(t, runResult); !strings.Contains(text, `"workspace_id":"ws-1"`) {
		t.Fatalf("get_run result = %s", text)
	}
	missing, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_run",
		Arguments: map[string]any{"run_id": "missing"},
	})
	if err != nil {
		t.Fatalf("get_run missing CallTool() error: %v", err)
	}
	if missing == nil || !missing.IsError {
		t.Fatalf("get_run missing = %+v, want tool error", missing)
	}

	decisionsResult, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "list_decisions",
		Arguments: map[string]any{"run": "run-1"},
	})
	if err != nil {
		t.Fatalf("list_decisions CallTool() error: %v", err)
	}
	if text := toolText(t, decisionsResult); !strings.Contains(text, `"run_started"`) {
		t.Fatalf("list_decisions result = %s", text)
	}

	specialistsResult, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "list_specialist_results",
		Arguments: map[string]any{"recent": true, "workspace": "ws-1"},
	})
	if err != nil {
		t.Fatalf("list_specialist_results CallTool() error: %v", err)
	}
	if text := toolText(t, specialistsResult); !strings.Contains(text, `"security-review"`) {
		t.Fatalf("list_specialist_results result = %s", text)
	}

	builds, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_runtime_builds"})
	if err != nil {
		t.Fatalf("list_runtime_builds CallTool() error: %v", err)
	}
	if builds == nil || !builds.IsError {
		t.Fatalf("disabled runtime builder = %+v, want tool error", builds)
	}
}
