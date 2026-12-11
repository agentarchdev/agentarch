# agento

agento is an enterprise-grade, open-source platform for running autonomous and human-in-the-loop AI agents on Kubernetes. Agents execute in isolated, sandboxed pods, authenticate only with run-scoped virtual keys, reach models and tools exclusively through a policy gateway, and improve themselves through a gated post-run evaluation loop. Platform code is Go; third-party components are deployed as upstream Helm charts.

## Architecture in brief

The platform is five decoupled planes:

1. **Identity and gateway** — Keycloak OIDC, agentgateway (Gateway API plus CEL RBAC), and LiteLLM Proxy for virtual keys and budgets.
2. **Control and workspace** — Paperclip workspaces and tasks, Temporal durable workflows, and khook event-driven wakeups.
3. **Execution and autoscaling** — agent-sandbox (v1) or kagent agent pods, Kueue team quotas, and KEDA scale-to-zero.
4. **Observability and analytics** — Willow OTLP router for scrubbing, then Langfuse and Prometheus/Grafana.
5. **Meta-agent and GitOps** — a Temporal evaluation loop feeding Promptfoo and ArgoCD.

[ADR-001](architecture_decision_records_adrs.md) through [ADR-010](architecture_decision_records_adrs.md) record the decisions behind this layout.

## Repository layout

```text
.
├── api/openapi/            # Frozen control-plane OpenAPI 3.1 contract
├── cmd/
│   ├── control-plane/      # Run API, key lifecycle, sandbox creation
│   └── meta-agent/         # Post-run evaluation worker
├── internal/               # config, keys, sandbox, telemetry helpers
├── deploy/                 # Umbrella Helm chart and the control-plane subchart
├── docs/                   # Development environment and secrets guides
├── .github/workflows/      # Continuous integration
└── *_*.md, Chart.yaml, values-local.yaml   # Phase 1 design specification
```

The root `Chart.yaml` and `values-local.yaml` are design documents describing the target platform, not the runnable chart. The runnable chart lives in `deploy/`.

## Status

Phase 0 scaffold. The nine specification documents at the repository root are the design; `deploy/` and the Go module are the implementation. The control plane currently exposes only `/healthz` and `/version`; run creation, key minting, and sandbox creation land in Phase 2 behind the frozen contract in `api/openapi/control-plane.yaml`.

## Quickstart

Prerequisites: Go 1.27+, Helm 3.22+, and Colima.

```sh
make dev-up          # start the Colima k3s cluster (see docs/dev-environment.md)
make verify          # gofmt, vet, tests, OpenAPI parse, helm lint and template
helm template agento deploy
```

`make dev-up` is never run for you by CI. Tear down with `make dev-down`; see [docs/dev-environment.md](docs/dev-environment.md) for the full teardown.

Secrets handling is described in [docs/secrets.md](docs/secrets.md).

## Design documents

- [Product requirements](product_requirements_document_prd.md)
- [System architecture and reference stack](system_architecture_reference_stack.md)
- [Architecture decision records](architecture_decision_records_adrs.md)
- [Infrastructure, Helm, and Kubernetes specification](infrastructure_helm_kubernetes_specification.md)
- [Virtual keys, OTel schema, and analytics specification](virtual_keys_otel_schema_analytics_specification.md)
- [Meta-agent evaluation and upgrade handoff specification](meta_agent_evaluation_upgrade_handoff_specification.md)
- [Implementation guide for coding agents](agent_implementation_guide.md)
- [Target umbrella chart](Chart.yaml)
- [Target local values](values-local.yaml)
