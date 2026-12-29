# Read-only MCP endpoint

The control plane serves a read-only Model Context Protocol (MCP) endpoint over
Streamable HTTP at `POST /mcp`. It uses the same user bearer auth as the REST
routes: missing or invalid bearer answers `401`, and the endpoint is stateless
(every request carries its own bearer, no MCP session id is required).

The endpoint is a thin protocol adapter over the same control-plane reads. It
does not connect to Postgres, Temporal, or Kubernetes and exposes no mutation
tools: agents can observe AgentArch, not start, approve, or cancel runs.

## Tools

| Tool | Purpose |
| --- | --- |
| `overview` | Factory outcome scoreboard for all workspaces or one workspace and time window. |
| `list_runs` | Newest-first runs, filtered by workspace, status, kind, repository, or card; includes workspace/repository/agent/kind/card metadata. |
| `get_run` | One run with its public fields plus that metadata. |
| `list_decisions` | One page of the decision ledger for a card, run, or pull request (`owner/repo#number`). |
| `list_specialist_results` | Specialist results by card, by repository/pull request/head, or recent across cards and pull requests. |
| `list_runtime_builds` | Runtime image builds, optionally filtered by runtime or status. |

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
short-lived OIDC access token works as the bearer, and a service-token or token
refresh flow is not part of this endpoint yet.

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

See [run API](run-api.md) and [specialist workflows](specialist-workflows.md)
for the underlying semantics and bounds.
