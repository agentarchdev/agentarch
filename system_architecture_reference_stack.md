# System Architecture & Reference Stack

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
|        +---> [Langfuse] (4D Traces, Costs, Tool Calls, Evals)           |
|        +---> [Prometheus + Grafana] (Real-Time Metrics & SLOs)          |
+-------------------------------+-----------------------------------------+
                                | (Post-Run Trace Event)
+-------------------------------v-----------------------------------------+
| 5. META-AGENT & GITOPS PLANE                                            |
|   [Temporal Meta-Loop] -> [Promptfoo / DSPy] -> [Git PR / ArgoCD]       |
+-------------------------------------------------------------------------+
```

## 2. Reference Open-Source Stack

| Layer | Component | License | Integration Mode |
| :--- | :--- | :--- | :--- |
| **Pod Spawning & Sandboxing** | `kagent 1.0` + `Agent Substrate` (K8s 1.37+) or `agent-sandbox` + `NVIDIA OpenShell` (K8s < 1.37) | Apache 2.0 | Deploy via Helm; reference OpenShell egress/Landlock templates. |
| **Gateway & Team LB** | `agentgateway` | Apache 2.0 | Deploy via Helm; handles K8s Gateway API, MCP routing, CEL RBAC. |
| **Virtual Keys & Budgets** | `LiteLLM Proxy` (digest-pinned) | MIT | Deploy via Helm; mints `sk_...` virtual keys and enforces dollar caps. |
| **Fairness & Autoscaling** | `Kueue` + `KEDA` + `Karpenter` | Apache 2.0 | Deploy via Helm; manages per-team queues and scale-to-zero. |
| **Workspaces & Tasks** | `Paperclip` | MIT | Deploy per org/dept or copy PostgreSQL schema & heartbeat engine. |
| **Durable Orchestration** | `Temporal` (or `LangGraph`) | MIT | Deploy via Helm; runs multi-day agent & Meta-Agent workflows. |
| **Event Wakeups** | `khook` | Apache 2.0 | Deploy via Helm; triggers agent wakeups on K8s events. |
| **Identity & OAuth** | `Keycloak` | Apache 2.0 | Deploy via Helm; federates Google/GitHub/SAML into unified OIDC. |
| **Telemetry Router** | `Willow OTLP Router` | Apache 2.0 | Deploy via Helm; scrubs PII/secrets and routes OTLP spans. |
| **Analytics & Evals** | `Langfuse` + `Prometheus/Grafana` | MIT / Apache 2.0 | Deploy via Helm; stores traces, tool calls, costs, and eval scores. |
| **Regression & Optimization** | `Promptfoo` + `DSPy` | MIT | Run as containerized jobs inside the Meta-Agent Temporal workflow. |
| **GitOps Delivery** | `ArgoCD` | Apache 2.0 | Syncs Helm charts, `AgentTemplate`s, and `SKILL.md` repos. |

## 3. Core Data Flows

### 3.1 User-Scoped `sk_...` Execution Flow
1. User authenticates via **Keycloak** (Google/corporate SSO) and creates a spec in **Paperclip**.
2. Control plane calls **LiteLLM Proxy** to mint/fetch a scoped virtual key (`sk_run_...`) tagged with `user_id`, `workspace_id`, `project_id`, `agent_id`, and `spec_id`.
3. Control plane spawns an isolated pod via **kagent** / **agent-sandbox**, injecting only the `sk_run_...` key and internal `agentgateway` URL.
4. All LLM and MCP tool calls route through **agentgateway** (which validates RBAC/CEL policies) and **LiteLLM Proxy** (which validates the `sk_...` budget and injects the real upstream key at egress).
5. **Willow OTLP Router** scrubs PII from spans and forwards them to **Langfuse** and **Prometheus**.

### 3.2 Meta-Agent Post-Run Loop
1. Run completion or stall triggers a **Temporal** workflow with the `trace_id`.
2. Workflow fetches the trace from **Langfuse** and runs deterministic + LLM-as-a-judge evaluators.
3. If below threshold, a **Meta-Agent** (or **DSPy** optimizer) generates a diff against the agent's `SKILL.md` or `AgentTemplate`.
4. **Promptfoo** executes the diff against a golden regression dataset.
5. Low-risk passing diffs auto-commit to Git; high-risk diffs open a PR / **Paperclip Review Gate** for human approval before **ArgoCD** rolls out the update.