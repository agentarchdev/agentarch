// Package httpapi is the control plane's HTTP surface.
//
// It registers the run routes from api/openapi/control-plane.yaml on a
// stdlib ServeMux, authenticates every route, and answers errors as RFC 9457
// problem details. Handlers depend on the runs, litellm, and sandbox seams, so
// tests exercise every documented status over fakes.
package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/agentarchdev/agentarch/internal/auth"
	"github.com/agentarchdev/agentarch/internal/boardroute"
	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/checkstatus"
	"github.com/agentarchdev/agentarch/internal/delivery"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/factoryreport"
	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/metrics"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runcreate"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/runtimebuild"
	"github.com/agentarchdev/agentarch/internal/specialist"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

// IssueLookup resolves an issue node to the card mapped to it.
type IssueLookup interface {
	LookupIssue(ctx context.Context, issueNodeID string) (cardclaim.IssueLink, bool, error)
}

// Deps are the handlers' collaborators. Every field except Logger is
// required.
type Deps struct {
	// Store holds run records, the virtual keys, and idempotency outcomes.
	Store runs.Store
	// Projection supplies the status returned by reads.
	Projection runs.Projection
	// Keys mints and deletes run-scoped virtual keys.
	Keys litellm.Client
	// KeyTTL is the fallback execution window used when a run sets no timeout
	// and the workspace policy declares no default. Zero makes create fall
	// back to 24 hours.
	KeyTTL time.Duration
	// StartupTimeout is the platform's readiness budget. A run's key is
	// minted before its pod exists, so its lifetime includes this budget.
	StartupTimeout time.Duration
	// PolicyMaxTimeoutSeconds is the platform ceiling on an effective run
	// timeout. Zero uses factory.DefaultPolicyMaxTimeoutSeconds.
	PolicyMaxTimeoutSeconds int
	// PolicyMaxBudgetUSD is the platform ceiling on an effective run budget.
	// Zero uses factory.DefaultPolicyMaxBudgetUSD.
	PolicyMaxBudgetUSD float64
	// Workflow starts and cancels the run workflow. The workflow owns run
	// creation, every status transition, and revocation.
	Workflow runs.Workflow
	// Factory resolves an agent from the workspace's current snapshot. A
	// missing snapshot rejects the create before a key is minted or a pod
	// exists.
	Factory factory.Provider
	// Repositories is the platform-owned workspace-to-repository allowlist.
	// A coding workspace must name at least one entry; a team file cannot
	// choose a repository outside the list.
	Repositories map[string][]string
	// SandboxNamespace is where run Sandboxes live. Empty uses control-plane.
	SandboxNamespace string
	// UserAuth authenticates user-facing routes.
	UserAuth auth.Verifier
	// InternalAuth authenticates the internal revoke route.
	InternalAuth auth.Verifier
	// Logger records failures whose cause the client cannot see. A nil
	// Logger discards them.
	Logger *slog.Logger
	// Metrics records request latency and create outcomes. A nil Metrics
	// records nothing.
	Metrics *metrics.Metrics
	// Create is the run-creation service. Nil builds one from the fields
	// above, which is what the tests do.
	Create *runcreate.Service
	// HookSecret is the platform-level webhook secret for the unified App
	// route POST /v1/hooks/github, which dispatches board and pull-request
	// events. Empty leaves that route answering 503 instead of accepting
	// unsigned events.
	HookSecret []byte
	// BoardRoutes resolves a board to the workspace that owns it. Nil makes
	// every delivery unroutable.
	BoardRoutes *boardroute.Index
	// CardStarter delivers an event to a card workflow.
	CardStarter CardStarter
	// Deliveries answers whether a delivery was already handled.
	Deliveries delivery.Recorder
	// HookDecoder turns a verified body into a typed event. Nil uses the
	// GitHub projects_v2_item decoder.
	HookDecoder webhook.Decoder
	// PullHookSecret is the HMAC secret for the dedicated route
	// POST /v1/hooks/github/pull. It is separate from HookSecret, which the
	// unified route uses for pull events too; empty leaves the dedicated
	// route answering 503.
	PullHookSecret []byte
	// RunMeta joins a pull request to the coding run that opened it. Coding
	// creates write it before starting their workflow.
	RunMeta runmeta.Recorder
	// Rejections stores the create-only rejection signal (and, when the
	// implementation supports it, the role-unresolved rejection record).
	Rejections RejectionSignalRecorder
	// RejectionReads reads rejection and lesson-lifecycle records. Nil leaves
	// the rejection MCP tools reporting that reads are not configured.
	RejectionReads rejection.Reader
	// LessonWorkflowRunning reports whether a rejection's lesson workflow is
	// still running. Nil omits live workflow state from lifecycle reads.
	LessonWorkflowRunning func(ctx context.Context, rejectionID string) (bool, error)
	// RunLogs reads bounded run pod logs for get_run_logs. Nil makes that tool
	// report logs are not configured.
	RunLogs handoff.Logs
	// TempoURL is the Tempo HTTP API base URL for get_run_trace. Empty leaves
	// trace reads disabled.
	TempoURL string
	// TempoTimeout bounds one Tempo query. Zero uses a 10s default.
	TempoTimeout time.Duration
	// PrometheusURL is the Prometheus HTTP API base URL for query_metrics.
	// Empty leaves metric queries disabled.
	PrometheusURL string
	// PrometheusTimeout bounds one Prometheus query. Zero uses a 10s default.
	PrometheusTimeout time.Duration
	// LessonStarter starts the lesson or retirement workflow by its
	// deterministic rejection-id-derived workflow id.
	LessonStarter LessonStarter
	// BoardLogins are platform-owned GitHub logins (typically the board
	// account) that must never count as human reviewers, even when GitHub
	// types them as User. Configured from GITHUB_BOARD_LOGINS.
	BoardLogins []string
	// Cards resolves a workspace's read-only card reader. The pull hook uses
	// it best-effort to resolve the card URL on a role-unresolved rejection
	// record; nil is a conservative fallback that never fabricates a URL.
	Cards CardResolver
	// Boards resolves a workspace's board adapter for read-only listing and
	// card reads. Nil leaves card tools reporting that reads are not configured.
	Boards BoardResolver
	// Workspaces lists the workspace ids the platform publishes. Nil falls back
	// to the keys of Repositories.
	Workspaces []string
	// Version is the control-plane build version reported by system_status.
	Version string
	// StatusChecks are the dependency probes reported by system_status and
	// shared with the readiness route.
	StatusChecks []ReadinessCheck
	// WriteAuth gates user-facing mutation routes on OIDC scopes or roles.
	// Zero keeps the legacy any-authenticated-user behavior.
	WriteAuth WriteAuth
	// StartedAt is the control-plane process start time for system_status.
	StartedAt time.Time
	// Claims is the durable card claim store. Nil leaves run creates without
	// a claim and the card workflow on its synthetic lease.
	Claims cardclaim.Store
	// IssueCards resolves an issue node to the card mapped to it. Nil leaves
	// issue_comment deliveries answering 503 rather than dropping them.
	IssueCards IssueLookup
	// Decisions is the append-only decision ledger. Nil disables the read
	// route and drops decision writes.
	Decisions DecisionStore
	// RuntimeBuilds serves the platform-hosted runtime builder API. Nil
	// leaves the runtime build routes answering 503.
	RuntimeBuilds *runtimebuild.Service
	// SpecialistPullStarter starts cardless specialist workflows from verified
	// pull_request deliveries on the unified hook. Nil leaves PR triggers off.
	SpecialistPullStarter SpecialistPullStarter
	// Specialists reads stored specialist workflow results for the
	// card-result read route and gate evidence. Nil makes the route answer 503.
	Specialists specialist.Store
	// FactoryReports serves the read-only factory outcome scoreboard. Nil
	// leaves the report route answering 503.
	FactoryReports factoryreport.Reporter
	// Checks records observed check_run statuses for required-check
	// readiness. Nil records no check status.
	Checks checkstatus.Recorder
	// PRRead reads one pull request by number for merged-revert intake.
	// Nil leaves merged reverts acknowledged without a lesson signal.
	PRRead PullRequestReader
	// IntakeCards resolves a workspace's board card creator for issue, signal,
	// and revert fix-card intake. Nil leaves those intake paths refused.
	IntakeCards CardCreatorResolver
	// SignalSecret is the HMAC secret for POST /v1/intake/signal. Empty leaves
	// the route answering 503.
	SignalSecret []byte
}

// New builds the run API router. Register /healthz and /version on the
// returned mux; they are intentionally outside auth.
func New(d Deps) *http.ServeMux {
	h := &handlers{deps: d, create: d.Create}
	if h.create == nil {
		h.create = runcreate.New(runcreate.Deps{
			Store:                   d.Store,
			Projection:              d.Projection,
			Keys:                    d.Keys,
			Workflow:                d.Workflow,
			Factory:                 d.Factory,
			Repositories:            d.Repositories,
			SandboxNamespace:        d.SandboxNamespace,
			KeyTTL:                  d.KeyTTL,
			StartupTimeout:          d.StartupTimeout,
			PolicyMaxTimeoutSeconds: d.PolicyMaxTimeoutSeconds,
			PolicyMaxBudgetUSD:      d.PolicyMaxBudgetUSD,
			RunMeta:                 d.RunMeta,
			Claims:                  d.Claims,
			Decisions:               d.Decisions,
			Metrics:                 d.Metrics,
			Logger:                  d.Logger,
		})
	}
	mux := http.NewServeMux()
	userWrite := func(next http.Handler) http.Handler {
		return requireAuth(d.UserAuth, requireWrite(d.WriteAuth, next))
	}
	mux.Handle("POST /v1/runs", instrument(
		d.Metrics, "createRun", userWrite(http.HandlerFunc(h.createRun)),
	))
	mux.Handle("GET /v1/runs", instrument(
		d.Metrics, "listRuns", requireAuth(d.UserAuth, http.HandlerFunc(h.listRuns)),
	))
	mux.Handle("GET /v1/runs/{run_id}", instrument(
		d.Metrics, "getRun", requireAuth(d.UserAuth, http.HandlerFunc(h.getRun)),
	))
	mux.Handle("/mcp", instrument(
		d.Metrics, "mcp", requireAuth(d.UserAuth, h.mcpHandler()),
	))
	mux.Handle("GET /v1/decisions", instrument(
		d.Metrics, "listDecisions", requireAuth(d.UserAuth, http.HandlerFunc(h.listDecisions)),
	))
	mux.Handle("GET /v1/reports/factory", instrument(
		d.Metrics, "factoryReport", requireAuth(d.UserAuth, http.HandlerFunc(h.factoryReport)),
	))
	mux.Handle("GET /v1/specialist-results", instrument(
		d.Metrics, "listSpecialistResults", requireAuth(d.UserAuth, http.HandlerFunc(h.listSpecialistResults)),
	))
	mux.Handle("POST /v1/specialist-workflows/runs", instrument(
		d.Metrics, "startSpecialistRun", userWrite(http.HandlerFunc(h.startSpecialistRun)),
	))
	mux.Handle("POST /v1/runs/{run_id}/cancel", instrument(
		d.Metrics, "cancelRun", userWrite(http.HandlerFunc(h.cancelRun)),
	))
	mux.Handle("POST /v1/runs/{run_id}/approval", instrument(
		d.Metrics, "approveRun", userWrite(http.HandlerFunc(h.approveRun)),
	))
	mux.Handle("POST /v1/runs/{run_id}/production-failure", instrument(
		d.Metrics, "reportProductionFailure", userWrite(http.HandlerFunc(h.reportProductionFailure)),
	))
	mux.Handle("POST /v1/internal/runs/{run_id}/revoke", instrument(
		d.Metrics, "revokeRun", requireAuth(d.InternalAuth, http.HandlerFunc(h.revokeRun)),
	))
	// Platform-hosted runtime builder routes.
	mux.Handle("POST /v1/runtime-builds", instrument(
		d.Metrics, "createRuntimeBuild", userWrite(http.HandlerFunc(h.createRuntimeBuild)),
	))
	mux.Handle("GET /v1/runtime-builds", instrument(
		d.Metrics, "listRuntimeBuilds", requireAuth(d.UserAuth, http.HandlerFunc(h.listRuntimeBuilds)),
	))
	mux.Handle("GET /v1/runtime-builds/{build_id}", instrument(
		d.Metrics, "getRuntimeBuild", requireAuth(d.UserAuth, http.HandlerFunc(h.getRuntimeBuild)),
	))
	mux.Handle("POST /v1/runtime-builds/{build_id}/cancel", instrument(
		d.Metrics, "cancelRuntimeBuild", userWrite(http.HandlerFunc(h.cancelRuntimeBuild)),
	))
	mux.Handle("POST /v1/runtime-builds/{build_id}/pin", instrument(
		d.Metrics, "retryRuntimeBuildPin", userWrite(http.HandlerFunc(h.retryRuntimeBuildPin)),
	))
	mux.Handle("POST /v1/internal/runtime-builds/base-updates", instrument(
		d.Metrics, "runtimeBuildBaseUpdates", requireAuth(d.InternalAuth, http.HandlerFunc(h.runtimeBuildBaseUpdates)),
	))
	mux.Handle("POST /v1/internal/runtime-builds/{build_id}/poll", instrument(
		d.Metrics, "pollRuntimeBuild", requireAuth(d.InternalAuth, http.HandlerFunc(h.pollRuntimeBuild)),
	))
	// The board's inbound surface. It is authenticated by the provider's HMAC
	// over the raw body, not by the user bearer, so it is registered outside
	// requireAuth.
	mux.Handle("POST /v1/hooks/github", instrument(
		d.Metrics, "githubHook", http.HandlerFunc(h.githubHook),
	))
	// The pull-request inbound surface for the lesson loop. It has its own
	// HMAC secret and is likewise outside the user bearer auth.
	mux.Handle("POST /v1/hooks/github/pull", instrument(
		d.Metrics, "githubPullHook", http.HandlerFunc(h.githubPullHook),
	))
	// Signed generic signal intake. Like the GitHub hooks it verifies the raw
	// body with HMAC rather than the user bearer.
	mux.Handle("POST /v1/intake/signal", instrument(
		d.Metrics, "intakeSignal", http.HandlerFunc(h.signalIntake),
	))
	return mux
}
