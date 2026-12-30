# Read-only MCP endpoint

The control plane serves a read-only Model Context Protocol (MCP) endpoint over
Streamable HTTP at `POST /mcp`. It uses the same user bearer auth as the REST
routes: missing or invalid bearer answers `401`, and the endpoint is stateless
(every request carries its own bearer, no MCP session id is required).

The endpoint is a thin protocol adapter over the same control-plane reads and
exposes no mutation tools: agents can observe AgentArch, not start, approve, or
cancel runs. Depending on the tool, reads use the control-plane API services,
the decision/specialist stores, the workspace factory snapshots, the existing
board and pull-request GitHub readers, pod logs through the control plane's
Kubernetes client, Temporal lesson state, Tempo, and Prometheus when configured.

## Tools

| Tool | Purpose |
| --- | --- |
| `overview` | Factory outcome scoreboard for all workspaces or one workspace and time window. |
| `list_runs` | Newest-first runs, filtered by workspace, status, kind, repository, or card; includes workspace/repository/agent/kind/card metadata. |
| `get_run` | One run with its public fields plus that metadata. |
| `list_decisions` | One page of the decision ledger for a card, run, or pull request (`owner/repo#number`). |
| `list_specialist_results` | Specialist results by card, by repository/pull request/head, or recent across cards and pull requests. |
| `list_runtime_builds` | Runtime image builds, optionally filtered by runtime or status. |
| `get_runtime_build` | One runtime build's full record. |
| `list_workspaces` | Published workspaces with active config version, git provenance, settings/policy, agents, workflows, squad, runtimes, MCP server slots, and counts. |
| `get_workspace` | One workspace's active config snapshot summary; agent instructions and literal env values are omitted. |
| `list_lessons` | Workspace lessons from the active snapshot; expired lessons are hidden unless `include_expired` is true. |
| `get_lesson` | One lesson by id from the active snapshot. |
| `get_card_status` | Composite card view: claim, runs, specialist results, and decision-ledger history. |
| `list_cards` | Current board cards for a workspace with column, title, URL, priority, repository, and optional column filter. |
| `get_card` | One card's column, comment state, title, body, URL, and repository. |
| `list_pending_gates` | Cards parked in human-gate columns with the stage's approvers, role, reviewers, and escalation contacts. |
| `get_check_readiness` | Required GitHub check readiness evaluated from stored check_run observations for one repository/head. |
| `list_rejections` | Bounded rejection records newest first, filtered by workspace, source, status, and created-at lower bound. |
| `get_rejection` | One rejection record with its lesson turn outcome, publish outcome, and retirement record when present. |
| `list_lesson_candidates` | Rejection records joined with their lesson-lifecycle outcomes newest first. |
| `get_lesson_lifecycle` | One rejection's lesson lifecycle: record, turn outcome, publish outcome, and retirement record. |
| `list_questions` | Leader questions from the decision ledger newest first; defaults to open questions, with answer details when answered. Supports workspace, card, run, status, and since filters. |
| `system_status` | Control-plane version, per-dependency readiness, process uptime, and active workspace config versions with provenance, config timestamp, and retained version count. |
| `get_rejection_signal` | Original review, dismissal, or failure signal for one rejection id. |
| `get_run_logs` | Bounded head or tail of a run pod's log with credentials redacted; defaults to the last 64 KiB after the last 200 lines. |
| `get_run_cost` | One run's budget, status, and recorded spend from its `run_spend_recorded` ledger entry. |
| `get_pull_request` | Live pull-request metadata and recent reviews for a workspace repository/PR, plus card keys linked through the ledger. |
| `list_workspace_versions` | Retained configuration snapshot versions for a workspace newest first, marking the current version and provenance. |
| `get_run_trace` | Summarize a run's Tempo trace (bounded span names/services/timing/status and selected diagnostic attributes; prompt/completion content omitted). |
| `whoami` | Caller identity, verified OIDC scopes/roles, and whether configured write grants permit mutation routes; never returns the token. |
| `get_workspace_version` | Read one retained workspace snapshot version by digest with settings, agents, workflows, squad, runtimes, and provenance. |
| `search_cards` | Search current board cards by text query, repository, or column. |
| `query_metrics` | Bounded read-only Prometheus instant or range query for operational diagnosis; capped at 500 series, 7-day window, 10k points, and 4 MiB response. |

Board, check, and pull-request tools depend on deployment configuration:
board reads need `BOARD_PROVIDER=github` and the workspace board/App
credentials; check readiness needs stored check_run observations and workspace
`required_checks`; `get_pull_request` uses the workspace PR-read App credential
and repository allow-list. `get_run_logs` reads pod logs through the control
plane's `pods/log` permission in its own namespace. `get_run_trace` needs
`TEMPO_URL` (the chart derives it from the bundled Tempo Service when
`telemetry.tempo.enabled=true`, or from `telemetry.tempo.queryURL`).
`get_lesson_lifecycle` / `get_rejection` include live
`lesson_workflow_running` state when Temporal is reachable. `query_metrics`
requires `PROMETHEUS_URL` pointing at a reachable Prometheus HTTP API; empty
makes the tool report that Prometheus is not configured.

### Optional observability backends

- **`TEMPO_URL`** — Tempo's HTTP API base, no `/api/traces` path: in the local
  cluster `http://tempo.control-plane.svc:3200`. The chart derives this from
  the bundled Tempo Service when `telemetry.tempo.enabled=true`, or from
  `telemetry.tempo.queryURL`. In production set `telemetry.tempo.queryURL` to
  an external endpoint reachable from the control-plane pod. The traces must have been exported to
  that Tempo; local retention is 72h by default. No authentication is assumed
  for Tempo; use TLS/ingress or a reachable internal Service if needed.
- **`PROMETHEUS_URL`** — Prometheus HTTP API base (port 9090), e.g.
  `http://agentarch-observability-ku-prometheus.observability.svc:9090` for
  the optional observability release. Set chart value
  `control-plane.prometheusURL`; empty disables `query_metrics`. The tool only
  calls `/api/v1/query` and `/api/v1/query_range` and does not expose Prometheus
  admin endpoints.
Rejection and lesson-lifecycle reads use the existing `agentarch/rejection`
ConfigMaps in the control-plane namespace and stay bounded to the 90-day
retention window. Question reads query the decision ledger with the
`decisions_questions` index. Missing configuration is reported as a tool
error, not an empty success.

Each tool has a read-only annotation. Tool results are JSON text; errors are
returned as tool errors so the calling agent can see and correct its arguments.

## Local setup

Port-forward the control-plane service and read the development bearer from the
Secret:

```sh
kubectl -n control-plane port-forward svc/agentarch-control-plane 18080:80
export CONTROL_PLANE_DEV_AUTH_TOKEN=$(kubectl -n control-plane get secret agentarch-control-plane \
  -o jsonpath='{.data.devAuthToken}' | base64 -d)
```

The endpoint is then `http://127.0.0.1:18080/mcp` with header
`Authorization: Bearer $CONTROL_PLANE_DEV_AUTH_TOKEN`.

Example client configuration (replace the token; do not commit it):

```json
{
  "mcp": {
    "agentarch": {
      "type": "remote",
      "url": "http://127.0.0.1:18080/mcp",
      "headers": {
        "Authorization": "Bearer <CONTROL_PLANE_DEV_AUTH_TOKEN>"
      }
    }
  }
}
```

Clients that use the `mcpServers` shape can point at the same URL with
`"type": "http"` and the same `headers`.

In a deployed cluster the URL is the control-plane ingress or tunnel URL ending
in `/mcp`, with the same bearer auth. Production uses `AUTH_MODE=oidc`; a
Keycloak or Okta access token works as the bearer. The provider's `scope`/`scp`
claims and configured role claims (`OIDC_ROLES_CLAIMS`, default
`roles,groups,realm_access.roles`) are verified for authorization. User-facing
mutation routes require one configured `AUTH_WRITE_SCOPES` or `AUTH_WRITE_ROLES`
grant when either is set; the read-only `/mcp` tools only require a valid
token.

For local agents, `factoryctl token` fetches an access token from the provider
using client credentials or a refresh token:

```sh
export OIDC_CLIENT_SECRET=...
TOKEN=$(factoryctl token --issuer https://keycloak.example.com/realms/acme \
  --client-id agentarch-agent --scope "agentarch:mcp:write")
# Or: factoryctl token --issuer ... --client-id ... \
#       --refresh-token-env OIDC_REFRESH_TOKEN --json
```

The helper discovers `token_endpoint` from the issuer (or accepts `--token-url`),
requires HTTPS except on localhost, and prints only the access token unless
`--json` is passed. It never reads or prints the client secret. Short-lived
access tokens still need re-fetching by the calling agent or shell session;
the control plane does not run an OIDC login/refresh flow itself.

## REST and CLI equivalents

The SDK-level reads remain available directly:

- `GET /v1/runs?workspace=&status=&kind=&repository=&card=&limit=`
- `GET /v1/runs/{run_id}`
- `GET /v1/decisions?card=|run=|pull_request=`
- `GET /v1/specialist-results` (`recent=true` with optional `workspace` and
  `since`, or the card/head filters)
- `GET /v1/reports/factory`
- `GET /v1/runtime-builds`

`factoryctl` wraps the same routes for humans and shell agents:
`factoryctl runs list|get`, `factoryctl specialist-results --recent`,
`factoryctl ledger`, and `factoryctl stats`. All read commands accept `--url`,
`--token-env` (default `CONTROL_PLANE_DEV_AUTH_TOKEN`) and most accept `--json`.
Workspace, lesson, board, and card-status reads are currently exposed through
the MCP endpoint only.

See [run API](run-api.md) and [specialist workflows](specialist-workflows.md)
for the underlying semantics and bounds.
