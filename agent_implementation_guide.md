# AGENTS.md — Implementation Guide for Coding Agents

## 1. Mission
You are building an enterprise-grade, open-source agentic platform on Kubernetes. Read `PRD.md`, `ARCHITECTURE.md`, `ADRs.md`, and the `SPEC_*.md` files in this repository before writing any code.

## 2. Strict Security & Architectural Invariants
1. **NEVER pass raw upstream LLM API keys into agent pods.** All agent pods must authenticate exclusively via gateway-minted `sk_...` virtual keys (`SPEC_ANALYTICS_KEYS.md`).
2. **NEVER implement polling loops for agent wakeups.** Use `khook` (K8s events), Temporal signals, or Paperclip delta-payload heartbeats.
3. **NEVER allow self-modifying agents to bypass GitOps.** All Meta-Agent upgrades to `SKILL.md` or `AgentTemplate`s must pass Promptfoo regression tests and be committed to Git (`SPEC_META_AGENT_LOOP.md`).
4. **ALWAYS propagate OTel attribution headers** (`enduser.id`, `org.workspace_id`, `app.project_id`, `app.spec_id`, `gen_ai.agent.name`) across every service boundary.

## 3. Use Directly vs. Copy Reference Code
* **Deploy directly via Helm (do not rewrite):** Keycloak, `agentgateway`, LiteLLM Proxy (digest-pinned), `kagent` / `agent-sandbox`, Kueue, KEDA, Temporal, Willow OTLP Router, Tempo, Prometheus/Grafana, ArgoCD.
* **Copy / adapt reference implementations:**
  * Copy **Paperclip** (MIT) patterns for PostgreSQL workspace/project/task schemas, atomic task checkout, heartbeat delta payloads, and Review/Approval gates.
  * Copy **NVIDIA OpenShell** (Apache 2.0) Landlock/seccomp and egress supervisor templates if targeting K8s < 1.37.
  * Copy **kagent** (Apache 2.0) `requireApproval` A2A HITL snapshot/resume patterns.

## 4. Recommended Repository Layout
```text
.
├── docs/                  # PRD.md, ARCHITECTURE.md, ADRs.md, SPEC_*.md
├── deploy/                # Umbrella Helm chart & ArgoCD ApplicationSets
├── services/
│   ├── control-plane/     # Workspace API, sk_... key minting, Paperclip integration
│   └── meta-agent/        # Temporal worker for eval, DSPy/patcher, Promptfoo, PR creation
├── agents/                # Versioned AgentTemplates and SKILL.md definitions (GitOps)
└── evals/                 # Promptfoo configs & golden datasets
```

## 5. Step-by-Step Build Order
1. **Scaffold `deploy/`:** Create the umbrella `Chart.yaml`, `values.yaml`, Kueue queues, and `agentgateway` CEL RBAC templates (`SPEC_INFRA_HELM.md`).
2. **Build `services/control-plane/`:** Implement OIDC JWT middleware (Keycloak), LiteLLM `POST /key/generate` virtual key minting, and pod spawning via `kagent`/`agent-sandbox` CRDs.
3. **Wire Observability:** Configure `Willow OTLP Router` scrubbing rules and verify 4D attribute ingestion (`SPEC_ANALYTICS_KEYS.md`) in Tempo through Grafana.
4. **Build `services/meta-agent/`:** Implement `MetaAgentUpgradeWorkflow` in Temporal with Tempo trace fetching, Promptfoo regression execution, and GitHub PR / Paperclip handoff (`SPEC_META_AGENT_LOOP.md`).

## 6. Implementation Language & Module Layout
* All platform code is **Go** (ADR-006). Use one Go module at the repository root; split modules only when a build boundary proves necessary.
* The two `services/` entries in section 4 are binaries in that module:
```text
.
├── cmd/
│   ├── control-plane/      # Run API, sk- key minting/revocation, sandbox creation
│   └── meta-agent/         # Temporal worker: eval, patch orchestration, PR creation
├── internal/               # gateway, litellm, sandbox, telemetry, run packages
└── api/                    # Shared API types (REST/gRPC)
```
* Use `client-go` / `controller-runtime` for CRDs, the Temporal Go SDK for workflows, and the OTel Go SDK for spans.
* Keep the DSPy optimizer in Python behind a job boundary: the Go worker submits a trace and receives a diff. Never import Python into the platform.
* Go provider SDK coverage is not a constraint: all LLM and MCP traffic goes through `agentgateway` and LiteLLM.
