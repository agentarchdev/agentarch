# Virtual Keys (`sk_...`), OTel Schema & Analytics Specification

## 1. User-Scoped `sk_...` Virtual Key Lifecycle
When a user creates a spec or launches an agent run, the Control Plane provisions a scoped virtual key via **LiteLLM Proxy** (`POST /key/generate`).

### 1.1 Key Generation Payload
```json
{
  "key_alias": "run-spec-9482-usr-alice",
  "user_id": "usr_alice_123",
  "team_id": "ws_engineering",
  "max_budget": 15.00,
  "budget_duration": "1d",
  "models": ["claude-4-sonnet", "gpt-5", "gemini-2.5-pro"],
  "metadata": {
    "org.workspace_id": "ws_engineering",
    "app.project_id": "proj_payments_v2",
    "gen_ai.agent.name": "backend-coder-agent",
    "app.spec_id": "spec_9482",
    "enduser.id": "usr_alice_123",
    "auth.key_scope": "run"
  }
}
```
* **Injection:** The returned `sk-...` key is mounted into the agent pod as `OPENAI_API_KEY` / `ANTHROPIC_API_KEY` alongside `OPENAI_BASE_URL=http://agentgateway.gateway.svc/v1`.
* **Revocation:** Upon run completion or cancellation, the Control Plane calls `POST /key/delete` (for single-run keys) or enforces budget exhaustion (for persistent user keys).

## 2. OpenTelemetry (OTel) Attribute Schema
All spans emitted by `agentgateway`, `LiteLLM Proxy`, `kagent`, and `Temporal` must include the following attributes to power 4D analytics:

| Attribute Key | Type | Example | Purpose |
| :--- | :--- | :--- | :--- |
| `enduser.id` | string | `usr_alice_123` | Attributes run to the spec creator |
| `auth.virtual_key_alias` | string | `run-spec-9482-usr-alice` | Links usage to the exact `sk_...` key |
| `org.workspace_id` | string | `ws_engineering` | Workspace-level cost & quota slicing |
| `app.project_id` | string | `proj_payments_v2` | Project-level analytics |
| `app.spec_id` | string | `spec_9482` | Groups all agent/tool spans for one spec |
| `gen_ai.agent.name` | string | `backend-coder-agent` | Agent-level success & latency metrics |
| `gen_ai.agent.version` | string | `v1.4.2-git-a1b2c3d` | Tracks performance before/after Meta-Agent upgrades |
| `gen_ai.request.model` | string | `claude-4-sonnet` | Model-level cost & token breakdown |
| `gen_ai.usage.input_tokens` | int | `14200` | Input token accounting |
| `gen_ai.usage.output_tokens` | int | `1850` | Output token accounting |
| `mcp.tool.name` | string | `github_create_pr` | Tool-call frequency & failure tracking |
| `mcp.tool.status` | string | `ok` / `error` / `denied` | Identifies broken or unauthorized tools |

## 3. Telemetry Scrubbing & Routing (`Willow OTLP Router`)
* **Ingest:** Receive OTLP/gRPC (`:4317`) and OTLP/HTTP (`:4318`) from all planes.
* **Scrubbing:** Apply regex/NER redaction to `gen_ai.prompt`, `gen_ai.completion`, and tool arguments to strip API keys (`sk-.*`, `ghp_.*`), bearer tokens, and PII (emails, SSNs, credit cards).
* **Fan-Out:**
  * **Tempo/Grafana:** Full scrubbed traces, tool-call trees, and user/project tags; costs come from LiteLLM's spend log.
  * **Prometheus/Grafana:** Aggregated RED metrics (Rate, Errors, Duration) and token/dollar burn-rate alerts.