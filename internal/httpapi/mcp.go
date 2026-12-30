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

type listWorkspacesArgs struct{}

type getWorkspaceArgs struct {
	Workspace string `json:"workspace" jsonschema:"workspace id to read"`
}

type listLessonsArgs struct {
	Workspace      string `json:"workspace" jsonschema:"workspace id"`
	IncludeExpired bool   `json:"include_expired,omitempty" jsonschema:"include lessons past their expires_at timestamp"`
}

type getLessonArgs struct {
	Workspace string `json:"workspace" jsonschema:"workspace id"`
	LessonID  string `json:"lesson_id" jsonschema:"lesson id to read"`
}

type getCardStatusArgs struct {
	CardKey string `json:"card_key" jsonschema:"card key to summarize"`
	Limit   int    `json:"limit,omitempty" jsonschema:"maximum runs, results, and decisions per section (1-200), default 50"`
}

type listCardsArgs struct {
	Workspace  string   `json:"workspace" jsonschema:"workspace id"`
	Columns    []string `json:"columns,omitempty" jsonschema:"board column names to include; omit for all columns"`
	Repository string   `json:"repository,omitempty" jsonschema:"anchor repository owner/name for the board read; defaults to the workspace allow-list"`
	Limit      int      `json:"limit,omitempty" jsonschema:"maximum cards to return (1-500), default 100"`
}

type getCardArgs struct {
	Workspace string `json:"workspace" jsonschema:"workspace id"`
	Project   string `json:"project,omitempty" jsonschema:"board project number; defaults to the workspace board"`
	Item      string `json:"item,omitempty" jsonschema:"board item node id to read"`
	CardKey   string `json:"card_key,omitempty" jsonschema:"card key, used to resolve project and item when item is omitted"`
}

type listPendingGatesArgs struct {
	Workspace string `json:"workspace" jsonschema:"workspace id"`
}

type getCheckReadinessArgs struct {
	Workspace  string `json:"workspace" jsonschema:"workspace id whose required checks to evaluate"`
	Repository string `json:"repository" jsonschema:"repository owner/name"`
	HeadSHA    string `json:"head_sha" jsonschema:"pull request head commit SHA"`
}

type getRuntimeBuildArgs struct {
	BuildID string `json:"build_id" jsonschema:"runtime build id to read"`
}

type listRejectionsArgs struct {
	Workspace string `json:"workspace,omitempty" jsonschema:"workspace id filter"`
	Source    string `json:"source,omitempty" jsonschema:"rejection source filter, for example pull_request_review"`
	Status    string `json:"status,omitempty" jsonschema:"rejection record status filter, for example recorded or dismissed"`
	Since     string `json:"since,omitempty" jsonschema:"created-at lower bound as RFC 3339"`
	Limit     int    `json:"limit,omitempty" jsonschema:"maximum rejections to return (1-200), default 50"`
}

type getRejectionArgs struct {
	RejectionID string `json:"rejection_id" jsonschema:"rejection id to read"`
}

type listLessonCandidatesArgs struct {
	Workspace string `json:"workspace,omitempty" jsonschema:"workspace id filter"`
	Source    string `json:"source,omitempty" jsonschema:"rejection source filter"`
	Status    string `json:"status,omitempty" jsonschema:"rejection record status filter"`
	Since     string `json:"since,omitempty" jsonschema:"created-at lower bound as RFC 3339"`
	Limit     int    `json:"limit,omitempty" jsonschema:"maximum lifecycle items to return (1-200), default 50"`
}

type getLessonLifecycleArgs struct {
	RejectionID string `json:"rejection_id" jsonschema:"rejection id whose lesson lifecycle to read"`
}

type getRejectionSignalArgs struct {
	RejectionID string `json:"rejection_id" jsonschema:"rejection id whose original signal to read"`
}

type getRunLogsArgs struct {
	RunID      string `json:"run_id" jsonschema:"run id whose pod log to read"`
	Mode       string `json:"mode,omitempty" jsonschema:"tail (default) or head"`
	LimitBytes int64  `json:"limit_bytes,omitempty" jsonschema:"maximum log bytes to return (1-1048576), default 65536"`
}

type getRunCostArgs struct {
	RunID string `json:"run_id" jsonschema:"run id whose recorded cost to read"`
}

type getPullRequestArgs struct {
	Workspace         string `json:"workspace" jsonschema:"workspace id for repository credential and allow-list"`
	Repository        string `json:"repository" jsonschema:"repository owner/name"`
	PullRequestNumber int    `json:"pull_request_number" jsonschema:"pull request number"`
}

type queryMetricsArgs struct {
	Query string `json:"query" jsonschema:"PromQL expression to evaluate"`
	Time  string `json:"time,omitempty" jsonschema:"instant query evaluation time as RFC 3339 or unix seconds; defaults to now"`
	Start string `json:"start,omitempty" jsonschema:"range query start as RFC 3339 or unix seconds"`
	End   string `json:"end,omitempty" jsonschema:"range query end as RFC 3339 or unix seconds"`
	Step  string `json:"step,omitempty" jsonschema:"range query step duration such as 30s or 5m (minimum 1s)"`
	Limit int    `json:"limit,omitempty" jsonschema:"maximum series to return (1-500), default 100"`
}

type getRunTraceArgs struct {
	RunID string `json:"run_id" jsonschema:"run id whose Tempo trace to summarize"`
}

type whoamiArgs struct{}

type getWorkspaceVersionArgs struct {
	Workspace string `json:"workspace" jsonschema:"workspace id"`
	Version   string `json:"version" jsonschema:"retained snapshot version digest to read"`
}

type searchCardsArgs struct {
	Workspace  string `json:"workspace" jsonschema:"workspace id"`
	Query      string `json:"query,omitempty" jsonschema:"case-insensitive text to match in title, URL, repository, priority, column, or content id"`
	Repository string `json:"repository,omitempty" jsonschema:"repository owner/name filter"`
	Column     string `json:"column,omitempty" jsonschema:"board column filter"`
	Limit      int    `json:"limit,omitempty" jsonschema:"maximum cards to return (1-500), default 50"`
}

type listWorkspaceVersionsArgs struct {
	Workspace string `json:"workspace" jsonschema:"workspace id"`
}

type listQuestionsArgs struct {
	Workspace string `json:"workspace,omitempty" jsonschema:"workspace id filter"`
	CardKey   string `json:"card_key,omitempty" jsonschema:"card key filter"`
	RunID     string `json:"run_id,omitempty" jsonschema:"run id filter"`
	Status    string `json:"status,omitempty" jsonschema:"question status: open (default), answered, or all"`
	Since     string `json:"since,omitempty" jsonschema:"asked-at lower bound as RFC 3339"`
	Limit     int    `json:"limit,omitempty" jsonschema:"maximum questions to return (1-200), default 50"`
}

type systemStatusArgs struct{}

func (h *handlers) authorizedRuntimeBuilds(ctx context.Context) (*runtimebuild.Service, error) {
	if h.deps.RuntimeBuilds == nil || !h.deps.RuntimeBuilds.Enabled() {
		return nil, errors.New("runtime builder is not enabled in this deployment")
	}
	caller, _ := principal.FromContext(ctx)
	if !runtimebuild.PrincipalAllowed(h.deps.RuntimeBuilds.Config.Normalize().AllowedPrincipals, caller.IsZero(), caller.ID, caller.Login) {
		return nil, errors.New("caller is not allowed to read runtime builds")
	}
	return h.deps.RuntimeBuilds, nil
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
			svc, err := h.authorizedRuntimeBuilds(ctx)
			if err != nil {
				return nil, nil, err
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
			list, failure := svc.List(ctx, filter)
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

	mcp.AddTool(server, readOnlyTool("list_workspaces",
		"List workspaces",
		"List the published workspaces with their active config version, agents, workflows, squad, policy, runtimes, MCP servers, and lesson count."),
		func(ctx context.Context, _ *mcp.CallToolRequest, _ listWorkspacesArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.listWorkspacesFor(ctx)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("get_workspace",
		"Get workspace",
		"Read one workspace's active config snapshot summary: version, git provenance, settings/policy, agents, specialist workflows, squad stages, runtimes, MCP server slots, and counts. Agent instructions and literal env values are omitted."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getWorkspaceArgs) (*mcp.CallToolResult, any, error) {
			view, err := h.getWorkspaceFor(ctx, args.Workspace)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(view)
		})

	mcp.AddTool(server, readOnlyTool("list_lessons",
		"List lessons",
		"Read workspace lessons from the active config snapshot, including text, applicability, source reviews, and expiry. Expired lessons are hidden unless include_expired is true."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args listLessonsArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.listLessonsFor(ctx, args.Workspace, args.IncludeExpired, time.Now())
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("get_lesson",
		"Get lesson",
		"Read one lesson by id from a workspace's active config snapshot."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getLessonArgs) (*mcp.CallToolResult, any, error) {
			item, err := h.getLessonFor(ctx, args.Workspace, args.LessonID)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(item)
		})

	mcp.AddTool(server, readOnlyTool("get_card_status",
		"Get card status",
		"Read a composite status for one card: durable claim, runs for the card, specialist workflow results, and decision-ledger history."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getCardStatusArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.cardStatusFor(ctx, args.CardKey, args.Limit)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("list_cards",
		"List cards",
		"Read current board cards for a workspace with column, title, URL, priority, and repository, optionally filtered to selected columns."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args listCardsArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.listCardsFor(ctx, args.Workspace, args.Columns, args.Repository, args.Limit)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("get_card",
		"Get card",
		"Read one board card's current column, comment state, title, body, URL, and repository."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getCardArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.getCardFor(ctx, args.Workspace, args.Project, args.Item, args.CardKey)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("list_pending_gates",
		"List pending human gates",
		"List cards currently in a workspace's human-gate columns with the stage's approvers, role, reviewers, and escalation contacts."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args listPendingGatesArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.pendingGatesFor(ctx, args.Workspace)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("get_check_readiness",
		"Get check readiness",
		"Evaluate a workspace's required GitHub checks against stored check_run observations for one repository and head commit."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getCheckReadinessArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.checkReadinessFor(ctx, args.Workspace, args.Repository, args.HeadSHA)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("get_runtime_build",
		"Get runtime build",
		"Read one runtime image build by id."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getRuntimeBuildArgs) (*mcp.CallToolResult, any, error) {
			svc, err := h.authorizedRuntimeBuilds(ctx)
			if err != nil {
				return nil, nil, err
			}
			id := strings.TrimSpace(args.BuildID)
			if id == "" {
				return nil, nil, errors.New("build_id is required")
			}
			build, err := svc.Get(ctx, id)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(build)
		})

	mcp.AddTool(server, readOnlyTool("list_rejections",
		"List rejections",
		"List bounded rejection records newest first, optionally filtered by workspace, source, status, and created-at lower bound."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args listRejectionsArgs) (*mcp.CallToolResult, any, error) {
			filter, err := parseRejectionListFilter(args.Workspace, args.Source, args.Status, args.Since, args.Limit)
			if err != nil {
				return nil, nil, err
			}
			response, err := h.listRejectionsFor(ctx, filter)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("get_rejection",
		"Get rejection",
		"Read one rejection record with its lesson turn outcome, publish outcome, and retirement record when they exist."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getRejectionArgs) (*mcp.CallToolResult, any, error) {
			detail, err := h.getRejectionFor(ctx, args.RejectionID)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(detail)
		})

	mcp.AddTool(server, readOnlyTool("list_lesson_candidates",
		"List lesson candidates",
		"List rejection records joined with lesson turn outcome, publish outcome, and retirement records newest first, showing where each rejection sits in the lesson lifecycle."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args listLessonCandidatesArgs) (*mcp.CallToolResult, any, error) {
			filter, err := parseRejectionListFilter(args.Workspace, args.Source, args.Status, args.Since, args.Limit)
			if err != nil {
				return nil, nil, err
			}
			response, err := h.listLessonLifecycleFor(ctx, filter)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("get_lesson_lifecycle",
		"Get lesson lifecycle",
		"Read one rejection's lesson lifecycle: rejection record, turn outcome, publish outcome, and retirement record."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getLessonLifecycleArgs) (*mcp.CallToolResult, any, error) {
			detail, err := h.getRejectionFor(ctx, args.RejectionID)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(detail)
		})

	mcp.AddTool(server, readOnlyTool("list_questions",
		"List questions",
		"List leader questions from the decision ledger newest first, defaulting to open questions, with answer details when answered."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args listQuestionsArgs) (*mcp.CallToolResult, any, error) {
			filter, err := parseQuestionFilter(args.Workspace, args.CardKey, args.RunID, args.Status, args.Since, args.Limit)
			if err != nil {
				return nil, nil, err
			}
			response, err := h.listQuestionsFor(ctx, filter)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("system_status",
		"System status",
		"Read control-plane version, dependency readiness, and active workspace config versions with provenance."),
		func(ctx context.Context, _ *mcp.CallToolRequest, _ systemStatusArgs) (*mcp.CallToolResult, any, error) {
			return jsonToolResult(h.systemStatusFor(ctx))
		})

	mcp.AddTool(server, readOnlyTool("get_rejection_signal",
		"Get rejection signal",
		"Read the original review, dismissal, or failure signal for one rejection id."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getRejectionSignalArgs) (*mcp.CallToolResult, any, error) {
			signal, err := h.getRejectionSignalFor(ctx, args.RejectionID)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(signal)
		})

	mcp.AddTool(server, readOnlyTool("get_run_logs",
		"Get run logs",
		"Read a bounded head or tail of a run pod's log, with credentials redacted. Tail defaults to 64 KiB and reads the last 200 lines."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getRunLogsArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.runLogsFor(ctx, args.RunID, args.Mode, args.LimitBytes)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("get_run_cost",
		"Get run cost",
		"Read one run's budget, status, and recorded spend from the run record and its run_spend_recorded ledger entry."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getRunCostArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.runCostFor(ctx, args.RunID)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("get_pull_request",
		"Get pull request",
		"Read live pull-request metadata and recent reviews for a workspace repository and PR number, plus card keys linked through the decision ledger."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getPullRequestArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.pullRequestFor(ctx, args.Workspace, args.Repository, args.PullRequestNumber)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("list_workspace_versions",
		"List workspace versions",
		"List the retained configuration snapshot versions for a workspace newest first, marking the current version and each snapshot's provenance."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args listWorkspaceVersionsArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.listWorkspaceVersionsFor(ctx, args.Workspace)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("get_run_trace",
		"Get run trace",
		"Summarize a run's Tempo trace: bounded span names, service, timing, status, and selected diagnostic attributes without prompt or completion content."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getRunTraceArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.runTraceFor(ctx, args.RunID)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("whoami",
		"Who am I",
		"Report the caller's verified principal, OIDC scopes and roles, and whether the configured write scope or role grants permit mutation routes. Never returns the bearer token."),
		func(ctx context.Context, _ *mcp.CallToolRequest, _ whoamiArgs) (*mcp.CallToolResult, any, error) {
			return jsonToolResult(h.whoamiFor(ctx))
		})

	mcp.AddTool(server, readOnlyTool("get_workspace_version",
		"Get workspace version",
		"Read one retained workspace snapshot version by its digest, with settings, agents, workflows, squad, runtimes, and provenance."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args getWorkspaceVersionArgs) (*mcp.CallToolResult, any, error) {
			view, err := h.getWorkspaceVersionFor(ctx, args.Workspace, args.Version)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(view)
		})

	mcp.AddTool(server, readOnlyTool("search_cards",
		"Search cards",
		"Search current board cards by text query, repository, or column, returning the same card metadata as list_cards."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args searchCardsArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.searchCardsFor(ctx, args.Workspace, args.Query, args.Repository, args.Column, args.Limit)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	mcp.AddTool(server, readOnlyTool("query_metrics",
		"Query Prometheus metrics",
		"Run a bounded read-only Prometheus instant or range query for operational diagnosis. Returns metric labels and string sample values, capped by limit and a 7-day/10k-point range guard."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args queryMetricsArgs) (*mcp.CallToolResult, any, error) {
			response, err := h.queryMetricsFor(ctx, args.Query, args.Time, args.Start, args.End, args.Step, args.Limit)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(response)
		})

	return server
}
