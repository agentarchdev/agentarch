# Product Requirements Document (PRD): Enterprise Agentic Platform

## 1. Executive Summary
This document defines the requirements for an enterprise-grade, open-source agentic platform capable of running autonomous and human-in-the-loop (HITL) AI agents at scale on Kubernetes. The platform combines workspace and task management (inspired by Paperclip/Multica), isolated pod-based agent execution (kagent/OpenHands), team-level load balancing, OAuth/RBAC security, user-scoped `sk_...` virtual key attribution, 4D analytics, and a Meta-Agent self-improvement loop.

## 2. Target Personas
* **Platform Engineer:** Manages Kubernetes clusters, Helm releases, Kueue quotas, Keycloak OIDC federation, and GitOps rollouts.
* **Team Lead / Project Owner:** Manages workspaces, projects, budgets, and reviews high-risk agent outputs or Meta-Agent skill upgrade PRs.
* **Spec Creator / End User:** Creates task specs, triggers agent runs using their scoped `sk_...` virtual key, monitors execution, and handles HITL approvals.
* **Autonomous Agent:** Executes tasks inside ephemeral, sandboxed Kubernetes pods using MCP tools and LLM APIs via the internal gateway.
* **Meta-Agent:** Evaluates completed runs, diagnoses failures, generates skill/prompt patches, runs regression suites, and triggers auto-upgrades or human handoffs.

## 3. Functional Requirements

### 3.1 Execution & Kubernetes Operations
* **FR-1 (Helm-Driven Pod Spawning):** Dynamically spawn, suspend, and resume isolated agent pods via Kubernetes CRDs (`AgentTemplate`, `Sandbox`, `SandboxClaim`) and Helm charts.
* **FR-2 (Sandboxing):** Enforce kernel-level isolation (gVisor/Kata + Landlock/seccomp) and strict egress controls on all agent execution pods.
* **FR-3 (Team Load Balancing & Fairness):** Route team traffic and LLM/MCP requests across providers with SSE/WebSocket support; enforce per-team CPU/GPU quotas and scale-to-zero when idle.

### 3.2 Workspaces, Workflows & Handoffs
* **FR-4 (Workspaces & Task Boards):** Support isolated workspaces, private projects, org charts, atomic single-owner task checkouts, and persistent ticket threads.
* **FR-5 (Durable Workflows):** Persist multi-step, long-running agent state across pod restarts and failures.
* **FR-6 (Human & Agent Handoffs):** Support pause-and-resume approval gates (`requireApproval`, Review/Approval stages) and Agent-to-Agent (A2A) delegation.
* **FR-7 (Autoloops & Wakeup Actions):** Replace polling loops with event-driven wakeups (Kubernetes events, webhooks, delta-payload heartbeats) and stall/loop-detection watchdogs.

### 3.3 Security, Identity & Virtual Keys
* **FR-8 (OAuth & RBAC):** Authenticate users via OIDC (Keycloak federating Google Workspace, GitHub, or SAML). Enforce fine-grained RBAC on workspaces, projects, and MCP tools.
* **FR-9 (User-Scoped `sk_...` Virtual Keys):** Every run initiated by a user must execute using a gateway-minted virtual key (`sk_usr_...` or `sk_run_...`) bound to `{user_id, workspace_id, project_id, agent_id, spec_id}`.
* **FR-10 (Zero-Secret Pods):** Agent pods must never receive raw upstream LLM provider keys or un-scoped tool credentials; real secrets are injected strictly at gateway egress.

### 3.4 Observability & 4D Analytics
* **FR-11 (PII Scrubbing):** Scrub sensitive prompts/secrets from telemetry streams before routing to BI or analytics backends.
* **FR-12 (Multi-Dimensional Analytics):** Track token usage, dollar spend, latency, tool calls, and error rates sliceable by **User (`sk_...` key)**, **Workspace**, **Project**, **Agent**, and **Model**.

### 3.5 Meta-Agent Self-Improvement Loops
* **FR-13 (Post-Run Evaluation):** Automatically evaluate completed or stalled runs using deterministic checks and LLM-as-a-judge scoring.
* **FR-14 (Skill & Agent Upgrading):** Generate concrete diffs to `SKILL.md`, system prompts, or `AgentTemplate`s when runs underperform or exhibit repeated tool errors.
* **FR-15 (Regression & Rollout Gates):** Validate proposed patches against a golden dataset before rollout. Auto-upgrade low-risk changes; route high-risk changes to human PR/approval handoffs.

## 4. Non-Functional Requirements
* **NFR-1 (Multi-Tenancy):** Hard isolation between teams/workspaces at the Kubernetes namespace, queue, and database/release level.
* **NFR-2 (Auditability):** Immutable audit trail linking every LLM call, tool invocation, and skill upgrade back to a specific user `sk_...` key and Git commit.
* **NFR-3 (Open-Source Licensing):** All core components must use permissive open-source licenses (Apache 2.0 or MIT).

## 5. Phased Delivery Milestones
1. **Phase 1 (Foundation):** Umbrella Helm chart with Keycloak, `agentgateway`, LiteLLM Proxy, Kueue, KEDA, and Langfuse.
2. **Phase 2 (Agent Runtime & Workspaces):** Deploy `kagent` / `agent-sandbox`, Paperclip workspace control plane, and `sk_...` key minting + OTel attribution.
3. **Phase 3 (Durable Loops & HITL):** Wire Temporal/LangGraph workflows, `khook` event wakeups, and A2A/human approval gates.
4. **Phase 4 (Meta-Agent Engine):** Deploy post-run Temporal evaluation pipeline, Promptfoo regression suites, DSPy/Meta-Agent patchers, and ArgoCD GitOps rollout.