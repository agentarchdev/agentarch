package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/runtimebuild"
)

// mcpHandler serves the read-only MCP Streamable HTTP endpoint at /mcp. It is
// stateless: every request carries the same bearer auth as the REST routes,
// and tool calls read through the same services without touching Postgres,
// Temporal or Kubernetes directly.
func (h *handlers) mcpHandler() http.Handler {
	server := h.newMCPServer()
	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{
			Stateless:    true,
			JSONResponse: true,
			Logger:       h.deps.Logger,
		},
	)
}

func setQueryValue(values url.Values, key, value string) {
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		values.Set(key, trimmed)
	}
}

func setQueryInt(values url.Values, key string, value int) {
	if value != 0 {
		values.Set(key, strconv.Itoa(value))
	}
}

func jsonToolResult(value any) (*mcp.CallToolResult, any, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}},
	}, nil, nil
}

func readOnlyTool(name, title, description string) *mcp.Tool {
	return &mcp.Tool{
		Name:        name,
		Title:       title,
		Description: description,
		Annotations: &mcp.ToolAnnotations{
			Title:          title,
			ReadOnlyHint:   true,
			IdempotentHint: true,
		},
	}
}

type overviewArgs struct {
	Workspace string `json:"workspace,omitempty" jsonschema:"workspace id; omit for all workspaces"`
	Since     string `json:"since,omitempty" jsonschema:"window start as RFC 3339; defaults to seven days before until"`
	Until     string `json:"until,omitempty" jsonschema:"window end as RFC 3339; defaults to now"`
}

type listRunsArgs struct {
	Workspace  string `json:"workspace,omitempty" jsonschema:"workspace id filter"`
	Status     string `json:"status,omitempty" jsonschema:"run status filter: queued, pending, running, waiting_for_approval, succeeded, failed, canceled, or budget_exhausted"`
	Kind       string `json:"kind,omitempty" jsonschema:"agent kind filter, for example coding, verify, or shell"`
	Repository string `json:"repository,omitempty" jsonschema:"repository owner/name filter"`
	Card       string `json:"card,omitempty" jsonschema:"card key filter, for example card-ws-project-item"`
	Limit      int    `json:"limit,omitempty" jsonschema:"maximum runs to return (1-200), default 50"`
}

type getRunArgs struct {
	RunID string `json:"run_id" jsonschema:"run id to read"`
}

type listDecisionsArgs struct {
	Card        string `json:"card,omitempty" jsonschema:"card key to list decisions for"`
	Run         string `json:"run,omitempty" jsonschema:"run id to list decisions for"`
	PullRequest string `json:"pull_request,omitempty" jsonschema:"pull request owner/repo#number to list decisions for"`
	Limit       int    `json:"limit,omitempty" jsonschema:"maximum entries per page (1-200), default 50"`
	Cursor      string `json:"cursor,omitempty" jsonschema:"opaque cursor from a previous page"`
}

type listSpecialistResultsArgs struct {
	Card        string `json:"card,omitempty" jsonschema:"card key to list results for"`
	Repository  string `json:"repository,omitempty" jsonschema:"repository owner/name for a head lookup (requires pull_request_number and head)"`
	PullRequest int    `json:"pull_request_number,omitempty" jsonschema:"pull request number for a head lookup (requires repository and head)"`
	Head        string `json:"head,omitempty" jsonschema:"head commit SHA for a head lookup (requires repository and pull_request_number)"`
	Recent      bool   `json:"recent,omitempty" jsonschema:"list recent results across cards and pull requests, newest first"`
	Workspace   string `json:"workspace,omitempty" jsonschema:"workspace filter for the recent view"`
	Since       string `json:"since,omitempty" jsonschema:"recent window start as RFC 3339; defaults to the last seven days"`
	Limit       int    `json:"limit,omitempty" jsonschema:"maximum results to return (1-200), default 50"`
}

type listRuntimeBuildsArgs struct {
	Runtime string `json:"runtime,omitempty" jsonschema:"runtime name filter"`
	Status  string `json:"status,omitempty" jsonschema:"build status filter"`
	Limit   int    `json:"limit,omitempty" jsonschema:"maximum builds per page"`
	Cursor  string `json:"cursor,omitempty" jsonschema:"opaque cursor from a previous page"`
}

func (h *handlers) newMCPServer() *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "agentarch",
		Title:   "AgentArch",
		Version: "1.0.0",
	}, &mcp.ServerOptions{
		Instructions: "Read-only visibility into the AgentArch factory: overview reports, runs, decision history, specialist results and runtime builds. Results are scoped by the bearer token supplied on the HTTP request.",
	})

	mcp.AddTool(server, readOnlyTool("overview",
		"Factory overview",
		"Read the factory outcome scoreboard: run, card, verification, pull-request, human-gate, lesson, cost, queue and specialist summaries."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args overviewArgs) (*mcp.CallToolResult, any, error) {
			values := url.Values{}
			setQueryValue(values, "workspace", args.Workspace)
			setQueryValue(values, "since", args.Since)
			setQueryValue(values, "until", args.Until)
			query, err := parseFactoryReportQuery(values, time.Now())
			if err != nil {
				return nil, nil, err
			}
			if h.deps.FactoryReports == nil {
				return nil, nil, errors.New("the factory report is not configured")
			}
			report, err := h.deps.FactoryReports.Report(ctx, query)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(report)
		})

	mcp.AddTool(server, readOnlyTool("list_runs",
		"List runs",
		"List stored runs newest first, with workspace, repository, agent, kind and status metadata, optionally filtered by workspace, status, kind, repository or card."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args listRunsArgs) (*mcp.CallToolResult, any, error) {
			values := url.Values{}
			setQueryValue(values, "workspace", args.Workspace)
			setQueryValue(values, "status", args.Status)
			setQueryValue(values, "kind", args.Kind)
			setQueryValue(values, "repository", args.Repository)
			setQueryValue(values, "card", args.Card)
			setQueryInt(values, "limit", args.Limit)
			filter, err := parseRunListFilter(values)
			if err != nil {
				return nil, nil, err
			}
			if h.deps.Store == nil {
				return nil, nil, errors.New("the run store is not configured")
			}
			views, err := h.listRunsFor(ctx, filter)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(runListResponse{Runs: views})
		})

	mcp.AddTool(server, readOnlyTool("get_run",
		"Get run",
		"Read one run by id with its public fields and workspace, repository, agent and kind metadata."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getRunArgs) (*mcp.CallToolResult, any, error) {
			id := strings.TrimSpace(args.RunID)
			if id == "" {
				return nil, nil, errors.New("run_id is required")
			}
			if h.deps.Projection == nil {
				return nil, nil, errors.New("the run projection is not configured")
			}
			run, err := h.deps.Projection.Get(ctx, id)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(runs.ViewOf(run))
		})

	mcp.AddTool(server, readOnlyTool("list_decisions",
		"List decisions",
		"Read one page of the append-only decision ledger for exactly one card, run or pull request (owner/repo#number), oldest first."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args listDecisionsArgs) (*mcp.CallToolResult, any, error) {
			values := url.Values{}
			setQueryValue(values, "card", args.Card)
			setQueryValue(values, "run", args.Run)
			setQueryValue(values, "pull_request", args.PullRequest)
			setQueryInt(values, "limit", args.Limit)
			setQueryValue(values, "cursor", args.Cursor)
			filter, err := parseDecisionFilter(values)
			if err != nil {
				return nil, nil, err
			}
			list, err := h.listDecisionsFor(ctx, filter)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(list)
		})

	mcp.AddTool(server, readOnlyTool("list_specialist_results",
		"List specialist results",
		"Read specialist workflow results by card, by repository/pull_request_number/head, or recently across cards and pull requests."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args listSpecialistResultsArgs) (*mcp.CallToolResult, any, error) {
			values := url.Values{}
			setQueryValue(values, "card", args.Card)
			setQueryValue(values, "repository", args.Repository)
			setQueryInt(values, "pull_request", args.PullRequest)
			setQueryValue(values, "head", args.Head)
			if args.Recent {
				values.Set("recent", "true")
			}
			setQueryValue(values, "workspace", args.Workspace)
			setQueryValue(values, "since", args.Since)
			setQueryInt(values, "limit", args.Limit)
			query, err := parseSpecialistResultsQuery(values, time.Now())
			if err != nil {
				return nil, nil, err
			}
			results, err := h.listSpecialistResultsFor(ctx, query)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(map[string]any{"results": results})
		})

	mcp.AddTool(server, readOnlyTool("list_runtime_builds",
		"List runtime builds",
		"Read runtime image builds, optionally filtered by runtime or status."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args listRuntimeBuildsArgs) (*mcp.CallToolResult, any, error) {
			if h.deps.RuntimeBuilds == nil || !h.deps.RuntimeBuilds.Enabled() {
				return nil, nil, errors.New("runtime builder is not enabled in this deployment")
			}
			caller, _ := principal.FromContext(ctx)
			if !runtimebuild.PrincipalAllowed(h.deps.RuntimeBuilds.Config.Normalize().AllowedPrincipals, caller.IsZero(), caller.ID, caller.Login) {
				return nil, nil, errors.New("caller is not allowed to read runtime builds")
			}
			filter := runtimebuild.ListFilter{
				Runtime: strings.TrimSpace(args.Runtime),
				Status:  strings.TrimSpace(args.Status),
				Cursor:  strings.TrimSpace(args.Cursor),
			}
			if args.Limit != 0 {
				if args.Limit < 0 {
					return nil, nil, errors.New("limit must be a positive integer")
				}
				filter.Limit = args.Limit
			}
			list, failure := h.deps.RuntimeBuilds.List(ctx, filter)
			if failure != nil {
				detail := strings.TrimSpace(failure.Message)
				if detail == "" {
					detail = failure.Reason
				}
				if detail == "" {
					detail = "runtime build request failed"
				}
				return nil, nil, errors.New(detail)
			}
			return jsonToolResult(list)
		})

	return server
}
