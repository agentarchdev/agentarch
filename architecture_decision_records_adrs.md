# Architecture Decision Records (ADRs)

## ADR-001: Kubernetes-Native Sandboxed Pod Execution
* **Status:** Accepted
* **Context:** Enterprise agents execute arbitrary code, shell commands, and tool calls. Running agents as long-lived shared processes creates security blast-radius risks and noisy-neighbor issues.
* **Decision:** Use `kagent 1.0` + `Agent Substrate` (on K8s 1.37+) or `kubernetes-sigs/agent-sandbox` + `NVIDIA OpenShell` (on K8s < 1.37) to spawn ephemeral, gVisor/Kata-sandboxed pods per agent session, governed by `Kueue` for team quotas and `KEDA` for scale-to-zero.
* **Consequences:** Strong tenant isolation and predictable resource governance, at the cost of requiring container runtime classes (gVisor/Kata) and warm pools (`SandboxWarmPool`) to minimize cold-start latency.

## ADR-002: Gateway-First Zero-Secret Identity & `sk_...` Virtual Keys
* **Status:** Accepted
* **Context:** Users need their runs attributed to their identity and budget, but passing raw upstream LLM API keys (OpenAI/Anthropic) into agent pods risks credential exfiltration via prompt injection.
* **Decision:** Federate all user logins through **Keycloak** (OIDC). Mint user- and run-scoped `sk_...` virtual keys via **LiteLLM Proxy** and route all LLM/MCP traffic through **agentgateway** with CEL RBAC policies. Real upstream keys are injected strictly at gateway egress.
* **Consequences:** Zero secrets inside agent pods, instant key revocation per run, and exact per-user/per-project cost enforcement. Adds one internal network hop (~5–15ms) per LLM/MCP call.

## ADR-003: Durable Orchestration & Event-Driven Wakeups
* **Status:** Accepted
* **Context:** Polling-based agent loops waste tokens and compute, and in-memory state machines lose progress when Kubernetes evicts or restarts pods.
* **Decision:** Use **Temporal** (or **LangGraph** with PostgreSQL checkpointing) for durable multi-day workflows and HITL pause/resume states. Use **khook** for Kubernetes event wakeups (with 10-minute deduplication) and **Paperclip Heartbeats** (delta payloads + stall watchdogs) for scheduled/reactive wakeups.
* **Consequences:** Resilient long-running execution and zero-cost idle waiting during human approvals. Requires maintaining a Temporal cluster (or PostgreSQL state store).

## ADR-004: 4D OpenTelemetry Attribution & PII Scrubbing
* **Status:** Accepted
* **Context:** Enterprise teams require granular analytics sliced by User (`sk_...`), Workspace, Project, Agent, and Model, while compliance teams prohibit raw secrets or PII from landing in BI/analytics tools.
* **Decision:** Standardize on OpenTelemetry (`gen_ai.*` semantic conventions + custom org/project/key attributes). Route all OTLP traffic through **Willow OTLP Router** to scrub PII/secrets before fanning out to **Langfuse** (traces/evals) and **Prometheus/Grafana** (metrics).
* **Consequences:** Unified observability across all models and tools without vendor lock-in. Requires strict attribute enforcement at the gateway layer.

## ADR-005: GitOps-Backed Meta-Agent Self-Improvement Loop
* **Status:** Accepted
* **Context:** Agents and skills degrade or encounter repeated tool errors in production, but unverified self-modification can introduce regressions or privilege escalation.
* **Decision:** Run an asynchronous **Temporal** Meta-Agent pipeline triggered by completed Langfuse traces. Every proposed skill/prompt diff must pass a **Promptfoo** golden regression suite. Low-risk skill text updates may auto-merge as canaries; high-risk changes (tool permissions, core prompts) require a human-approved Git PR or Paperclip Review Gate before **ArgoCD** deploys them.
* **Consequences:** Continuous, auditable agent improvement with deterministic safety rails and instant Git rollback.

## ADR-006: Go as the Primary Platform Language
* **Status:** Accepted
* **Context:** Most platform work is control-plane work: Kubernetes APIs and CRDs, HTTP/gRPC services, and durable Temporal workflows. LLM provider access is already abstracted behind LiteLLM and agentgateway, so the platform needs no native provider SDK. The team's primary language is Go.
* **Decision:** Implement platform code in **Go**: the control plane (run API, `sk-...` key minting and revocation, sandbox creation), the sandbox adapter / `AgentRun` controller, the Meta-Agent Temporal worker, and operational tooling. Carve-outs: the DSPy optimizer runs as a Python job invoked by the Go worker across a process boundary; Promptfoo remains an external evaluation tool configured in YAML; agent code inside sandboxes stays polyglot; third-party services (Keycloak, LiteLLM, Langfuse, Temporal, Paperclip) are deployed as-is, not extended in Go.
* **Consequences:** One Go module with `cmd/control-plane`, `cmd/meta-agent`, `internal/...`, and a shared API package; `client-go`/`controller-runtime`, the Temporal Go SDK, and the OTel Go SDK are the default libraries. The Python boundary must remain a process boundary (trace in, patch out) or Python will leak into the platform. Go's thinner LLM-SDK ecosystem is not a constraint because all model traffic traverses the gateway.

## ADR-007: Control Plane as a Go Service
* **Status:** Accepted
* **Context:** Key minting, revocation, and sandbox creation belong to no deployable artifact, yet every run starts there. Folding them into Paperclip would fork an upstream MIT project.
* **Decision:** Implement the control plane as a Go service (`cmd/control-plane`) with its own umbrella subchart (`deploy/charts/control-plane`) in namespace `control-plane`. It is the sole caller of LiteLLM `POST /key/generate` and `POST /key/delete` and the sole creator of sandbox CRDs. Phase 1 ships the subchart and a frozen OpenAPI contract; the implementation lands in Phase 2.
* **Consequences:** One owner for run identity and key lifecycle, and Paperclip stays an upstream copy. The service must be charted and deployed before any run can execute.

## ADR-008: agent-sandbox Runtime on Kubernetes 1.34
* **Status:** Accepted
* **Context:** The specification allows kagent + Agent Substrate (K8s 1.37+) or agent-sandbox (below 1.37). Both conditions can be true and their CRD sets differ.
* **Decision:** `agent-sandbox` is the v1 runtime with a Kubernetes 1.34 floor, including local k3s under Colima. A single `runtime.mode` value (`sandbox` | `kagent`) selects one dependency. The control plane targets an internal `AgentRun` interface, and runtime-specific CRDs stay behind an adapter.
* **Consequences:** v1 runs where agent-sandbox's CRDs are available; kagent can be added later without changing callers. The chart's `kubeVersion` enforces the floor, and publishing both modes needs separate chart versions.

## ADR-009: `sk-` Virtual Keys with a Claims JWT
* **Status:** Accepted
* **Context:** The PRD writes `sk_usr_...` and `sk_run_...`, LiteLLM returns `sk-...`, CEL reads JWT claims the pod never presents, and the scrub regex misses underscore keys.
* **Decision:** `sk-` is canonical; `sk_usr` and `sk_run` are aliases and metadata only. The control plane mints the key and a short-lived claims JWT (user, workspace, project, spec, agent, roles) that agentgateway validates in CEL. Key introspection is the fallback if the gateway cannot trust a second issuer. The scrub regex becomes `sk[-_]`.
* **Consequences:** A pod presents a key for model calls and a JWT for policy, both bound to one run. Falling back to introspection adds a hop per call.

## ADR-010: Mandatory Telemetry Scrubbing
* **Status:** Accepted
* **Context:** Willow implements PII scrubbing, but it is absent from the chart and every phase, and the only values file routes OTLP straight to Langfuse.
* **Decision:** All platform OTLP traverses Willow in staging and production with no bypass. Local development defaults to scrubbed; `telemetry.allowUnscrubbed: true` is a local-only explicit override that changes the routing target. Acceptance is a synthetic span containing a fake key being redacted before fan-out.
* **Consequences:** A charted Willow is a Phase 1 dependency. Local development without the override requires Willow to be running.
