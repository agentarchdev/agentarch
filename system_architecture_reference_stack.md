# System Architecture & Reference Stack

This document is the target stack, not the installed platform. Each entry in
the [reference stack](#2-reference-open-source-stack) carries a status against
the shipped tree; the evidence and gaps behind every status are kept outside
this repository.

## 1. High-Level Topology
The platform is structured into five decoupled planes running on Kubernetes:

```text
+-------------------------------------------------------------------------+
| 1. IDENTITY & GATEWAY PLANE                                             |
|   [Keycloak OIDC] ---> [agentgateway (K8s Gateway API + CEL RBAC)]      |
|                               |                                         |
|                        [LiteLLM Proxy] (sk_... virtual keys & budgets)  |
+-------------------------------+-----------------------------------------+
                                |
+-------------------------------v-----------------------------------------+
| 2. CONTROL & WORKSPACE PLANE                                            |
|   [Paperclip] (Workspaces, Tasks, Heartbeats, Review Gates)             |
|   [Temporal / LangGraph] (Durable Workflows, HITL State Machines)       |
|   [khook] (K8s Event-Driven Wakeups with Deduplication)                 |
+-------------------------------+-----------------------------------------+
                                |
+-------------------------------v-----------------------------------------+
| 3. EXECUTION & AUTOSCALING PLANE                                        |
|   [kagent 1.0 / agent-sandbox + OpenShell] (gVisor/Kata Agent Pods)     |
|   [Kueue] (Team Quotas)  |  [KEDA + Karpenter] (Scale-to-Zero)          |
+-------------------------------+-----------------------------------------+
                                | (OTLP :4317/:4318)
+-------------------------------v-----------------------------------------+
| 4. OBSERVABILITY & ANALYTICS PLANE                                      |
|   [Willow OTLP Router] (PII Scrubbing & Fan-Out)                        |
|        +---> [Tempo] (4D Traces, Tool Calls)                             |
|        +---> [Prometheus + Grafana] (Metrics, Traces, Logs & SLOs)      |
+-------------------------------+-----------------------------------------+
                                | (Post-Run Trace Event)
+-------------------------------v-----------------------------------------+
| 5. META-AGENT & GITOPS PLANE                                            |
|   [Temporal Meta-Loop] -> [Promptfoo / DSPy] -> [Git PR / ArgoCD]       |
+-------------------------------------------------------------------------+
```

## 2. Reference Open-Source Stack

Each row carries one status:

- `runs`: installed and exercised by the runnable platform.
- `partial`: installed, but configured for less than the row claims.
- `design only`: absent from `deploy/`, the code, and the scripts.
- `contradicted`: another mechanism fills the role, or the claimed behaviour
  does not exist.

| Layer | Component | License | Integration Mode | Status |
| :--- | :--- | :--- | :--- | :--- |
| **Pod Spawning & Sandboxing** | `kagent 1.0` | Apache 2.0 | Deploy via Helm on K8s 1.37+. | `design only` |
| | `Agent Substrate` | Apache 2.0 | Part of the kagent runtime on K8s 1.37+. | `design only` |
| | `agent-sandbox` | Apache 2.0 | Deploy via Helm; the only runtime the runnable chart vendors. | `runs` |
| | `NVIDIA OpenShell` | Apache 2.0 | Reference egress/Landlock templates for agent-sandbox. | `design only` |
| | gVisor / Kata runtime classes | — | Run agent pods under a stronger runtime class. | `design only` |
| **Gateway & Team LB** | `agentgateway` (routes `/v1`; no MCP route, CEL/JWT policy, or team LB) | Apache 2.0 | Deploy via Helm; handles K8s Gateway API. | `partial` |
| **Virtual Keys & Budgets** | `LiteLLM Proxy` (tag-pinned, not digest-pinned) | MIT | Deploy via Helm; mints `sk_...` virtual keys and enforces dollar caps. | `runs` |
| | LiteLLM key tagging (the mint sends alias, models, budget, and TTL only) | — | Tag the key with `user_id`, `workspace_id`, `project_id`, `agent_id`, and `spec_id`. | `contradicted` |
| **Fairness & Autoscaling** | `Kueue` | Apache 2.0 | Deploy via Helm; manages per-team queues. | `design only` |
| | `KEDA` | Apache 2.0 | Deploy via Helm; scale-to-zero on queue depth. | `design only` |
| | `Karpenter` | Apache 2.0 | Deploy via Helm; node autoscaling. | `design only` |
| **Workspaces & Tasks** | `Paperclip` (the outbound GitHub Projects handoff is the board mechanism; no workspace UI) | MIT | Deploy per org/dept or copy PostgreSQL schema & heartbeat engine. | `contradicted` |
| **Durable Orchestration** | `Temporal` | MIT | Deploy via Helm; runs multi-day agent workflows. | `runs` |
| | `LangGraph` (Temporal is the only orchestrator) | MIT | Alternative durable orchestration. | `design only` |
| | HITL state machine (runs go pending → running → terminal; no approval state) | — | Temporal runs human-in-the-loop state machines. | `contradicted` |
| **Event Wakeups** | `khook` | Apache 2.0 | Deploy via Helm; triggers agent wakeups on K8s events. | `design only` |
| **Identity & OAuth** | `Keycloak` (user auth is a static dev bearer token) | Apache 2.0 | Deploy via Helm; federates Google/GitHub/SAML into unified OIDC. | `design only` |
| **Telemetry Router** | `Willow OTLP Router` (the OpenTelemetry Collector scrubs and fans out spans) | Apache 2.0 | Deploy via Helm; scrubs PII/secrets and routes OTLP spans. | `contradicted` |
| **Analytics & Evals** | `Tempo` (traces and tool calls; prompt management, datasets, and evals are not shipped; costs come from LiteLLM's spend log) | Apache 2.0 | Deploy via Helm; stores and queries traces by workspace, project, agent, model, and key alias. | `runs` |
| | `Prometheus + Grafana` (separate optional release; alerting and default rules off, so no SLO is evaluated) | Apache 2.0 | Deploy via Helm; real-time metrics and SLOs. | `partial` |
| **Regression & Optimization** | `Promptfoo` | MIT | Run as containerized jobs inside the Meta-Agent Temporal workflow. | `design only` |
| | `DSPy` | MIT | Optimizer that proposes diffs. | `design only` |
| **GitOps Delivery** | `ArgoCD` (delivery is `helm upgrade` in the Makefile, CI, and acceptance) | Apache 2.0 | Syncs Helm charts, `AgentTemplate`s, and `SKILL.md` repos. | `design only` |

## 3. Core Data Flows

Target flow. What ships today is control plane → agentgateway/LiteLLM → agent-sandbox → OpenTelemetry Collector → Tempo, plus the GitHub Projects handoff; Grafana, Prometheus, Loki, and Alloy are the optional observability release. Keycloak, Paperclip, kagent, Willow, the meta-loop, DSPy, Promptfoo, and ArgoCD are not built.

### 3.1 User-Scoped `sk_...` Execution Flow
1. User authenticates via **Keycloak** (Google/corporate SSO) and creates a spec in **Paperclip**.
2. Control plane calls **LiteLLM Proxy** to mint/fetch a scoped virtual key (`sk_run_...`) tagged with `user_id`, `workspace_id`, `project_id`, `agent_id`, and `spec_id`.
3. Control plane spawns an isolated pod via **kagent** / **agent-sandbox**, injecting only the `sk_run_...` key and internal `agentgateway` URL.
4. All LLM and MCP tool calls route through **agentgateway** (which validates RBAC/CEL policies) and **LiteLLM Proxy** (which validates the `sk_...` budget and injects the real upstream key at egress).
5. **Willow OTLP Router** scrubs PII from spans and forwards them to **Tempo** and **Prometheus**.

### 3.2 Meta-Agent Post-Run Loop
1. Run completion or stall triggers a **Temporal** workflow with the `trace_id`.
2. Workflow fetches the trace from **Tempo** and runs deterministic + LLM-as-a-judge evaluators.
3. If below threshold, a **Meta-Agent** (or **DSPy** optimizer) generates a diff against the agent's `SKILL.md` or `AgentTemplate`.
4. **Promptfoo** executes the diff against a golden regression dataset.
5. Low-risk passing diffs auto-commit to Git; high-risk diffs open a PR / **Paperclip Review Gate** for human approval before **ArgoCD** rolls out the update.

## 4. What runs today that this document does not name

- **OpenTelemetry Collector** — the actual telemetry router and scrubber behind the Willow role.
- **GitHub Projects handoff and GitHub App/token auth** — the board mechanism behind the Paperclip role.
- **Control-plane run API and run store** — create, read, cancel, and revoke, and the only writer of run status.
- **Team-owned factory definitions** — `factory/` source, `factoryctl validate/sync`, digest-versioned ConfigMaps, and a per-run version pin.
- **Tempo** — the trace store behind the Collector's OTLP exporter, one StatefulSet with a local volume and a 72h retention.
- **Shared Postgres and Tempo storage** — one LiteLLM-bundled Postgres for LiteLLM and Temporal; Tempo adds a local trace volume, with no extra Postgres, Redis, ClickHouse, or object store.
- **Loki and Alloy** — cluster log aggregation and the redaction check.
- **Cluster prerequisites** — Gateway API and agentgateway CRDs.
- **Pod-level isolation** — non-root uid 65534, `seccompProfile: RuntimeDefault`, no service-account token, one per-run Secret, and Sandbox `shutdownPolicy: Delete`.