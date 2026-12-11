# Local development environment

agento development runs on a single-node k3s cluster inside Colima. Phase 0 does not install any charts; this document describes the cluster the later phases target.

## Prerequisites

- Colima with the `k3s` VM type available
- Helm 3.22+
- Go 1.27+
- `kubectl` pointed at the Colima context

## Start the cluster

```sh
make dev-up
```

which runs exactly:

```sh
colima start --cpu 6 --memory 12 --disk 60 --kubernetes --kubernetes-version v1.34.3+k3s1 --kubernetes-disable=traefik
```

## Why these resources

- **6 CPUs and 12 GB memory.** Phase 1 adds Keycloak, LiteLLM, Langfuse (with ClickHouse and Postgres), Temporal, Willow, and the gateway. Six CPUs keeps the control plane responsive while one heavy component starts, and 12 GB leaves room for those data services without swapping the VM.
- **60 GB disk.** ClickHouse and Postgres grow during trace-heavy testing; 60 GB avoids a resize in the middle of a Phase 1 run.
- **No UI flags.** The profile is CPU-only. GPU workloads need a host with a GPU runtime and are out of scope for local development.

## Why Kubernetes 1.34

ADR-008 fixes the v1 runtime at `agent-sandbox` with a Kubernetes 1.34 floor. Colima's k3s `v1.34.3+k3s1` satisfies that floor and keeps the local profile aligned with the chart's `kubeVersion`. `kagent` plus Agent Substrate requires Kubernetes 1.37+, so the local cluster cannot exercise that mode until Colima ships a newer k3s.

`--kubernetes-disable=traefik` removes the bundled ingress controller. agentgateway plus the Gateway API provides ingress in Phase 1, and two controllers competing for the same ports causes confusing failures.

## Teardown

```sh
make dev-down        # colima stop, preserving the VM
colima delete        # remove the VM and all cluster state
```

Use `colima delete` when a chart leaves cluster-scoped resources behind, or when upgrading the k3s version.

## Apply the chart locally

Phase 0 only renders the chart:

```sh
helm template agento deploy -f deploy/values-local.yaml
```

A later phase installs it. Do not install `deploy/` into a shared cluster: its local values create development-only Secrets by design.
