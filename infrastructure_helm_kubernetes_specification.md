# Infrastructure, Helm & Kubernetes Specification

## 1. Umbrella Helm Chart Structure
Organize the platform deployment as a GitOps-managed Helm umbrella chart synced by ArgoCD:

```text
deploy/
├── Chart.yaml                  # Umbrella chart referencing subcharts
├── values.yaml                 # Global defaults (OIDC issuer, OTLP endpoint, domains)
├── values-prod.yaml            # Production overrides (HA replicas, gVisor runtimeClass)
├── charts/                     # Vendored or OCI-referenced subcharts
│   ├── keycloak/
│   ├── agentgateway/
│   ├── litellm-proxy/
│   ├── kagent/                 # Or agent-sandbox
│   ├── kueue/
│   ├── keda/
│   ├── temporal/
│   ├── paperclip/
│   ├── willow-otlp/
│   └── langfuse/
└── templates/
    ├── gateway/                # K8s Gateway, HTTPRoute, CEL RBAC policies
    ├── kueue/                  # ClusterQueue & per-team LocalQueue manifests
    ├── sandboxes/              # SandboxWarmPool & AgentTemplate CRDs
    └── khook/                  # K8s event wakeup rules
```

## 2. Team Quotas & Autoscaling (Kueue + KEDA)
* **Namespace-per-Team:** Each enterprise team/workspace gets a dedicated Kubernetes namespace (`ws-<workspace_id>`).
* **Kueue `ClusterQueue` / `LocalQueue`:** Define CPU, memory, and GPU flavor quotas per team. Enable preemption within a team's queue so high-priority HITL resumes preempt background Meta-Agent jobs.
* **KEDA `ScaledObject`:** Scale agent worker deployments and warm pools from `0` to `N` based on pending Temporal task queue depth or Paperclip heartbeat queue length.

## 3. Gateway & CEL RBAC Policy (`agentgateway`)
All external and internal agent traffic must traverse `agentgateway`.

* **JWT Validation:** Validate bearer tokens against Keycloak's JWKS endpoint (`https://auth.internal.example.com/realms/agents/protocol/openid-connect/certs`).
* **MCP Tool Filtering (CEL):** Filter MCP `tools/list` responses and block `tools/call` requests using Common Expression Language (CEL) rules bound to JWT claims:
  ```yaml
  # Example conceptual CEL policy for MCP tool authorization
  policy:
    mcp:
      allow: |
        (jwt.groups.contains("platform-admins")) ||
        (mcp.tool.name.startsWith("read_") && jwt.workspace_id == request.headers["x-workspace-id"]) ||
        (mcp.tool.name == "github_create_pr" && jwt.roles.contains("agent-contributor"))
  ```
* **Streaming:** Enable HTTP/2, SSE, and WebSocket pass-through with idle timeouts >= 300s for long-running LLM generations and MCP sessions.

## 4. Sandboxed Agent Pod Specification
Every agent execution pod must enforce:
* `runtimeClassName: gvisor` (or `kata-qemu`)
* `automountServiceAccountToken: false`
* `readOnlyRootFilesystem: true` with an ephemeral `emptyDir` mounted at `/workspace`
* `NetworkPolicy` allowing egress **only** to `agentgateway` and internal DNS (blocking direct internet and cloud metadata `169.254.169.254` access).