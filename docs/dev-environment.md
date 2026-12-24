# Local development environment

AgentArch development runs on a single-node k3s cluster inside Colima.
`make telemetry-prereqs` and `make telemetry-install` install the platform
stack; `make acceptance` starts a host control plane on `:18080` and proves the
run API slice end to end. The control-plane workload stays disabled locally
(`control-plane.enabled=false`); the host process is the accepted local path.

## Prerequisites

- Colima with the `k3s` VM type available
- Helm 3.22+
- Go 1.27+
- `kubectl` pointed at the Colima context
- `make`, `jq`, `curl`, `openssl`, and Python 3 for the acceptance and chart
  checks
- `cloudflared` and a named tunnel for the manual inbound edge (optional)

## Start the cluster

```sh
make dev-up
```

which runs exactly:

```sh
colima start --cpu 6 --memory 12 --disk 60 --kubernetes --kubernetes-version v1.34.3+k3s1 --kubernetes-disable=traefik
```

## Why these resources

- **6 CPUs and 12 GB memory.** The stack is LiteLLM, the platform Postgres,
  Temporal's four services with its separate Postgres, agentgateway, the
  OpenTelemetry Collector, and Tempo
  (one StatefulSet with a local volume), plus the cluster prerequisites. Six
  CPUs keeps the API server and the Temporal worker responsive while the model
  path starts. 12 GB remains the practical floor; the platform stack uses well
  under it, and the optional observability release is what makes the headroom
  matter.
- **Tempo is the only workload added for traces.** It stores to a local volume
  with `retention: 72h`; there is no ClickHouse, Postgres, Redis, or object
  store to wait for. It requests `100m`/`256Mi` and is limited to `500m`/`1Gi`.
  It measured about `33Mi` just after install and `137–452Mi` working set
  across repeated five-query runs of the dashboard's default query (20 traces,
  10 spans per trace), with zero restarts; the two passes at `33a95ac` read
  `379Mi` and `236Mi`. The earlier `512Mi` limit was too small: the original
  100-trace
  default page with full prompt and completion text OOM-killed the container
  (exit 137) through five restarts. Against roughly `3GiB` across Langfuse's
  seven pods before the swap, the 1Gi limit is still headroom rather than a
  reservation.
- **60 GB disk.** Tempo and Postgres grow during trace-heavy testing; 60 GB
  avoids a resize in the middle of a run.
- **No UI flags.** The profile is CPU-only. GPU workloads need a host with a GPU runtime and are out of scope for local development.

## Why Kubernetes 1.34

The `agent-sandbox` v1 runtime has a Kubernetes 1.34 floor. Colima's k3s `v1.34.3+k3s1` satisfies that floor and keeps the local profile aligned with the chart's `kubeVersion`. `kagent` plus Agent Substrate requires Kubernetes 1.37+, so the local cluster cannot exercise that mode until Colima ships a newer k3s.

`--kubernetes-disable=traefik` removes the bundled ingress controller. agentgateway plus the Gateway API provides ingress in the local profile, and two controllers competing for the same ports causes confusing failures.

The local smoke test ran on this exact version (`v1.34.3+k3s1`): the
agent-sandbox dependency and umbrella installed, a run Sandbox reached
`Ready=True`, the pod completed a real model call through agentgateway and
emitted its own OTLP span, `GET` walked `pending → running → succeeded`, the
key was revoked, and Tempo returned the run's own trace under the
five-dimension filter (workspace, project, agent, model, key alias) with
LiteLLM's spans in the same trace. The `kagent` mode remains untested because
Agent Substrate requires Kubernetes 1.37+.

## Services

| Component | Local workloads | Purpose |
| --- | --- | --- |
| agentgateway | `deployment/agentgateway`; Service in `agentgateway-system` | LLM/MCP data plane. The run pod's `OPENAI_BASE_URL` points here. |
| LiteLLM | `deployment/litellm` (upstream 1.114.1 monolith), `agentarch-postgresql` | Virtual-key mint/revoke, model routing, OTel export. |
| Temporal | `temporal-frontend`, `temporal-history`, `temporal-matching`, `temporal-worker`, `temporal-postgresql` | Durable run workflow; its own Postgres, role and Secret, separate from the platform Postgres. |
| Tempo | `statefulset/tempo`; Service in `control-plane` | Traces, the five-dimension query, and the Grafana generations panel. |
| OpenTelemetry Collector | `deployment/agentarch-otel-collector` | Scrubs `sk-` values and exports traces to Tempo. |
| Cluster prerequisites | Gateway API and agentgateway CRDs | Installed by `make telemetry-prereqs`; not part of the umbrella. |

The control-plane workload is intentionally disabled in `deploy/values-local.yaml`.
`make acceptance` builds and runs the control plane on the host instead.
Local development talks to the in-cluster Temporal frontend in plaintext
(`TEMPORAL_TLS=false`). External deployments enable `TEMPORAL_TLS` with
optional CA/mTLS/API-key settings, and trust private CAs through the mounted
bundle and `SSL_CERT_FILE`; see [run-api.md](run-api.md#configuration) and
[secrets.md](secrets.md#control-plane-environment). `GET /healthz` remains a
local liveness check and `GET /readyz` reports Postgres and Temporal
reachability.

## Teardown

```sh
make dev-down        # colima stop, preserving the VM
colima delete        # remove the VM and all cluster state
```

Use `colima delete` when a chart leaves cluster-scoped resources behind, or when upgrading the k3s version.

## Install the stack

Prerequisites first, then the umbrella:

```sh
make telemetry-prereqs
make telemetry-install
```

`telemetry-prereqs` applies the Gateway API and agentgateway CRDs.
`telemetry-install` first runs the read-only
`scripts/dev/preflight-local-upgrade.sh` check, then
`scripts/dev/bootstrap-secrets.sh` (which creates the `control-plane`
namespace because nothing else in the install does, plus the
`agentarch-control-plane`, upstream and board/acceptance Secrets; the two local
Postgres Secrets are chart-rendered; see [secrets.md](secrets.md)), then runs
two Helm passes: the first installs everything except Temporal and both dev-only
local Postgres StatefulSets (platform `agentarch-postgresql` for the control
plane and local LiteLLM, and `temporal-postgresql` with its own role and
Secret), and waits for both pods; the second enables Temporal. A single pass
fails because Temporal's pre-upgrade hook reads the chart-rendered
`temporal-postgresql` Secret and Service, which are normal resources created
after hooks. Both targets are idempotent.

### Upgrading an existing local cluster

A local cluster installed before the local chart hardening cannot upgrade in
place. The old bundled Bitnami Postgres StatefulSet also used the name
`agentarch-postgresql`, but with a different immutable selector and PGDATA
layout than the current dev-only `localPostgres` StatefulSet. Helm rejects that
selector change, and legacy objects such as the `litellm-dbcredentials`
Secret or a Bitnami-owned `data-agentarch-postgresql-0` PVC can remain behind
(the current StatefulSet also uses that PVC name, so ownership matters).
`make telemetry-install` detects this expected incompatibility before mutating
Secrets or the release: the preflight check only reads the cluster, fails with
a clear message, and prints copy-pasteable reset commands. It never deletes
data itself.

To reset only the local development cluster (this destroys its local dev
Postgres data; production installs use an external PostgreSQL and are not
affected), copy-paste:

```sh
helm uninstall agentarch -n control-plane 2>/dev/null || true
kubectl -n control-plane delete statefulset agentarch-postgresql --ignore-not-found
kubectl -n control-plane delete service agentarch-postgresql agentarch-postgresql-hl --ignore-not-found
kubectl -n control-plane delete pvc data-agentarch-postgresql-0 --ignore-not-found
kubectl -n control-plane delete secret litellm-dbcredentials --ignore-not-found
make telemetry-install
```

A fresh cluster and a cluster already using the current localPostgres
StatefulSet pass the preflight unchanged, including that StatefulSet's own
`data-agentarch-postgresql-0` PVC. The preflight treats the PVC as legacy only
when no current StatefulSet owns it, the StatefulSet still has the retired
selector/layout, or the PVC's labels/ownerReferences point at the retired
Bitnami workload; non-NotFound kubectl errors and unparseable responses fail
closed without suggesting a reset.

Local LiteLLM migrations run as ordered init containers on the proxy pod in the
local monolith profile: `wait-for-postgres` first, then `run-migrations` using
the upstream LiteLLM image's `migrations` entrypoint, before the proxy starts
with `DISABLE_SCHEMA_UPDATE=true`. The separate `litellm-migrations` Job is
disabled for this profile, so there is no Job TTL, stale completed Job or
Kubernetes API RBAC to maintain: fresh installs wait for Postgres, and pod
rollouts or restarts rerun the idempotent migrations before the proxy starts.
Production stays external-only and unchanged.

Within the bootstrap, `agentarch-control-plane` is re-applied from the fixed dev
literals on every run and `agentarch-litellm-upstream` is created only when
missing, so re-running keeps its generated credentials stable. Tempo needs no
Secret: it stores traces locally and has no authentication in the local stack.

The first install needs an upstream model credential: copy `dev/.env.example`
to `dev/.env.local` and fill in `OPENAI_COMPATIBLE_KEY` (and `OPENAI_COMPATIBLE_URL`).
`dev/.env.local` is git-ignored; the bootstrap script is the only reader the
install has.

The chart still renders as:

```sh
helm template agentarch deploy -f deploy/values-local.yaml
```

Production validation uses the documented production example rather than bare
defaults, which fail fast until an existing Secret and external endpoints are
supplied:

```sh
helm lint deploy -f deploy/values-production.example.yaml
```

Do not install `deploy/` into a shared cluster: its local values create
development-only Secrets by design.

## Optional observability stack

`make observability` installs a second release (`agentarch-observability` in
namespace `observability`) with Prometheus, Grafana, Loki, and Alloy, and
provisions Grafana with a Tempo datasource and the eight dashboards. It is
optional: `make verify` and `make acceptance` never resolve or install it, and
the platform stack runs the same with or without it. For an in-cluster k3s
control plane, run `make observability-k3s` instead.

```sh
make observability
METRICS_ADDR=:9090 make acceptance
kubectl -n observability port-forward svc/agentarch-observability-grafana 13001:80
```

The control plane only serves metrics when `METRICS_ADDR` is set; the
observability chart's local values point Prometheus at the Colima host gateway
`192.168.5.2:9090`, so the acceptance's host control plane is scraped without
a pod. Six dashboards are provisioned automatically; the components, metrics,
log pipeline, checks, and measured footprint are in
[observability.md](observability.md).

Alloy is a DaemonSet that reads the node's `/var/log/pods` files. Colima's k3s
runs Docker, so those files are symlinks into `/var/lib/docker/containers` and
the local values mount both paths; `logs.format: docker` makes Alloy parse the
JSON framing. On a containerd cluster, set `logs.format: cri` and drop the
`dockercontainers` mount.

## Acceptance and the host control plane

```sh
make acceptance
```

The script runs `make telemetry-prereqs` and `make telemetry-install` again
(idempotent), waits for the workloads including both local Postgres pods
(`agentarch-postgresql-0` and `temporal-postgresql-0`),
port-forwards the in-cluster LiteLLM, Temporal, Tempo, and platform Postgres on free
local ports, runs `cmd/migrate` and grants the runtime role without printing
database URLs, builds `cmd/control-plane` and `cmd/factoryctl`, and starts the
control plane on `:18080` with the run worker. It writes a temporary factory
source tree (the repository's `factory/` plus workspaces for the board-failure
and configuration checks), starts the control plane's sync loop against it,
creates a run, and checks the twenty-six results in order: the run slice,
team-owned configuration, card control (claims and fencing, ledger reads,
attribution, questions and answers), verification and compute validation,
lesson-loop boundaries, and bounded pull-request feedback auto-fix. On exit it deletes only test DB rows under
`card-ws-acceptance-` unless `KEEP_RESOURCES=1`. The
generated transcript is `ledger/evidence/acceptance-<timestamp>.md`; it records
observed values, not only PASS. The host process is stopped, the run's Sandbox
and Secret are deleted, and the test-only factory snapshots are removed on exit
(set `KEEP_RESOURCES=1` to keep them for debugging).

## Production-profile install acceptance

```sh
bash scripts/acceptance/prod-core-install.sh   # or make acceptance-production
```

This is the separate cluster acceptance for the external-only production
profile. It creates isolated namespaces (`agentarch-prod-accept` and
`agentarch-prod-accept-fixtures`), builds the fixture binary in
`scripts/acceptance/prod-core-fixtures/` (OIDC issuer over TLS with a private
CA, LiteLLM-compatible management API, OpenAI-compatible gateway and an
OTLP/HTTP receiver that counts requests and bytes without parsing spans), a
disposable Postgres database and runtime role on the shared Postgres pod, an
external Temporal namespace and task queue, and a pre-created Secret. It then
installs the chart reading from `deploy/` (or `PROD_ACCEPT_CHART` when set) in
one pass, runs the migration hook, `helm test` and NOTES assertions, checks
OIDC rejection and identity attribution, the run lifecycle and key revocation,
a rollout restart preserving reads/cancel/approval/revoke/replay, two API
replicas and the separate worker, external NetworkPolicy connectivity with
default-deny and CA trust, and cleans up every resource it created. The
transcript is `ledger/evidence/production-core-install-<timestamp>.md`; it
records no secret values. `PROD_ACCEPT_KEEP=1` leaves resources in place for
debugging (the script's `cleanup_all` runs at the start of the next invocation).

Prerequisites and limits: the shared local stack must already be installed
(the acceptance uses the `control-plane` Postgres pod, existing agent-sandbox
CRDs/controller and Temporal), and the Docker daemon plus a `docker://` k3s
node runtime are required to build and load the local fixture image. The OIDC
issuer, LiteLLM-compatible management API, OpenAI-compatible gateway and
OTLP/HTTP receiver are in-memory fixtures; no real IdP, LiteLLM, gateway or
OTLP backend is exercised, the OTLP receiver does not parse spans, Temporal
TLS/mTLS/API-key is not exercised, and the rollout check is a Kubernetes
`rollout restart`, not node failure. The accepted PR #103 lease-pause residual
race remains documented in `docs/run-api.md` and `docs/upgrade.md`.

## Manual inbound edge

`scripts/dev/inbound-edge.sh` runs the host control plane behind a named
Cloudflare tunnel for inbound GitHub webhook deliveries. A cluster-managed
alternative for a production install is the chart's optional, off-by-default
`tunnel.enabled` cloudflared Deployment documented in
[deploy/README.md](../deploy/README.md#cloudflare-tunnel-optional) and
[install-checklist.md](install-checklist.md#6-configure-the-tunnel-dns-and-route);
the host helper below remains the manual development/capture path. It is
manual only: no launchd or other always-on service is installed, and GitHub
does not retry a delivery while the edge is stopped. The production edge is
configured at `https://hooks.agentarch.dev/v1/hooks/github` through the named tunnel
`agentarch-hooks`; on the shared cluster it is started with the explicit
`FACTORY_WORKSPACES=agentarch-live GIT_REPOSITORIES=agentarch-live=agentarchdev/agentarch`
command below and is stopped between captures.

Prerequisites:

- `cloudflared` on `PATH`
- `cloudflared tunnel login` completed on the host
- a named tunnel configured in `~/.cloudflared/config.yml` (or
  `CLOUDFLARED_CONFIG`), with `tunnel:` naming it and an ingress `hostname`
  routed to `http://127.0.0.1:18280` (or your `EDGE_PORT`)
- a DNS route for that hostname (`cloudflared tunnel route dns <tunnel> <hostname>`)
- `githubWebhookSecret` in the cluster Secret
  `control-plane/agentarch-control-plane`
- published factory pointer ConfigMaps whose current snapshots have board
  mappings and squads; select the routed workspace(s) explicitly when stale
  pointers conflict

```sh
# Bind workspaces explicitly; one route per board. Production example:
FACTORY_WORKSPACES=agentarch-live \
  GIT_REPOSITORIES=agentarch-live=agentarchdev/agentarch \
  bash scripts/dev/inbound-edge.sh start
bash scripts/dev/inbound-edge.sh status
bash scripts/dev/inbound-edge.sh stop

# A scratch workspace for a live capture:
FACTORY_WORKSPACES=<scratch-workspace> \
  GIT_REPOSITORIES=<scratch-workspace>=agentarchdev/agentarch \
  bash scripts/dev/inbound-edge.sh start
```

`start` builds `cmd/control-plane` from the working tree under
`~/.agentarch/inbound-edge/bin`, port-forwards LiteLLM, Temporal, Tempo,
Postgres, agentgateway, and (when the Service exists) Grafana on free local
ports, reads `devAuthToken`, `internalToken`, `litellmMasterKey`,
`migrationDatabaseUrl`, `databaseUrl`, and `githubWebhookSecret` (plus
optional `githubPullWebhookSecret`) from the cluster Secret, and starts the
control plane on `:18280`. It serves the cluster-published factory snapshots:
it does not set `FACTORY_SOURCE_DIR`, so no local sync runs, but it sets
`FACTORY_WORKSPACES` for the child control plane and its board-route index.
Workspaces resolve in this order:

1. `FACTORY_WORKSPACES` in the caller's environment (explicit override; must
   name published pointer workspaces).
2. `FACTORY_WORKSPACES` in ConfigMap
   `control-plane/agentarch-control-plane` when that ConfigMap exists and the
   value is non-empty.
3. The workspace labels on cluster pointer ConfigMaps
   (`-l agentarch/factory=pointer`, label `agentarch/factory.workspace`).

Before starting anything, the helper validates the selection against each
workspace's current snapshot and fails clearly if a named workspace has no
pointer, if selected workspaces claim the same board project (for example the
stale `ws-acceptance` and `ws-leader` pointers both claiming project 7), or if
the selection yields zero board routes. On the current cluster, use
`FACTORY_WORKSPACES=agentarch-live` for production routing or
`FACTORY_WORKSPACES=<scratch-workspace>` for a live capture. `status` and the
startup output print the selected workspaces, count, source, and resolved board
routes without printing any secret.

Platform settings use precedence caller environment override > ConfigMap
`control-plane/agentarch-control-plane` key > chart default. Supported keys:
`GIT_REPOSITORIES`, `LESSON_MODEL` (default `deepseek-flash`),
`LESSON_GATEWAY_URL` (default empty, falling back to `GATEWAY_URL`),
`ALLOWED_IMAGE_REGISTRIES`, `MCP_ALLOWED_HOSTS`,
`POLICY_MAX_TIMEOUT_SECONDS` (default `86400`), and `POLICY_MAX_BUDGET_USD`
(default `50`). With no control-plane ConfigMap on this cluster, supply
`GIT_REPOSITORIES=<workspace>=<owner>/<repo>` explicitly for a production edge
that starts coding runs; for example
`GIT_REPOSITORIES=agentarch-live=agentarchdev/agentarch`.

The runtime database URL is localized to the Postgres forward and kept in a
mode-0600 env file that is removed before the process starts; secrets are never
printed or placed in argv, and `migrationDatabaseUrl` is never passed to the
serving process. `stop` kills only the PIDs the helper started (allowing the
control plane's 10-second graceful shutdown to finish). State, build output,
and logs live under `~/.agentarch/inbound-edge/` (0700).

Overrides: `EDGE_PORT` (default `18280`), `INBOUND_EDGE_STATE_DIR`,
`CLOUDFLARED_CONFIG`, `INBOUND_EDGE_TUNNEL`, `INBOUND_EDGE_HOSTNAME`,
`GITHUB_BOARD_LOGINS`, `GRAFANA_URL`, `FACTORY_WORKSPACES`,
`GIT_REPOSITORIES`, `LESSON_MODEL`, `LESSON_GATEWAY_URL`,
`ALLOWED_IMAGE_REGISTRIES`, `MCP_ALLOWED_HOSTS`,
`POLICY_MAX_TIMEOUT_SECONDS`, `POLICY_MAX_BUDGET_USD`, `RUN_KEY_TTL`, and
`RUN_STARTUP_TIMEOUT`. `start` fails with a clear error if the tunnel config is
missing, has no ingress hostname routed to `EDGE_PORT`, or
`githubWebhookSecret` is absent. The helper does not run `cmd/migrate`; run the
migrations through `make acceptance` or the command in
[docs/secrets.md](secrets.md#database-urls-and-the-runtime-role) first.

## Team-owned configuration

Agent definitions live in `factory/`: `catalog.yaml` is platform-owned, and
each workspace has a folder with `factory.yaml` (defaults and optional `board:`
and `policy:` blocks), `agents/<agent>.yaml`, and optional `runtime.yaml`,
`mcp.yaml` and `skills/` content. `docs/team-config.md` describes the schema
and the ownership split.

```sh
make factory-validate    # the loader CI and the platform run
make factory-sync        # publish FACTORY_WORKSPACES (default ws-acceptance)
kubectl -n control-plane get configmap -l agentarch/factory=pointer
```

`make factory-sync` writes one immutable snapshot per workspace version, a
separate immutable ConfigMap for skill content when the workspace has it, and a
pointer for each workspace in `FACTORY_WORKSPACES` (default `ws-acceptance`);
an empty list publishes nothing. A run resolves its agent and policy from the
current pointer at create, pins the board mapping, skills ConfigMap and MCP
servers, records `config_version` and (when known) `config_source`, and keeps
them for the run's lifetime.

The deployed control plane does the same on an interval: with
`FACTORY_SOURCE_DIR` set, it re-reads that directory every
`FACTORY_SYNC_INTERVAL` (default 30s) and moves the pointer when the tree
validates and the workspace is in `FACTORY_WORKSPACES`. In the chart,
`control-plane.factory.gitSync` renders one dedicated single-replica
`factory-sync` Deployment (`strategy: Recreate`) with a git-sync sidecar and
the watcher, so only one pod publishes; API and worker pods keep
`FACTORY_SOURCE_DIR` empty. `control-plane.factory.syncJob` is the mutually
exclusive one-shot `factoryctl sync` alternative. `make acceptance` uses a host
directory and sets the list for the same code path.

The chart-managed git-sync path has its own live check:

```sh
make factory-sync-live
```

It uses the current `kubectl` context (a colima/k3s, kind or k3d cluster) and
an isolated namespace. Inside that namespace it creates a disposable Postgres
and a disposable git repository, installs the chart with
`control-plane.factory.gitSync.enabled=true`, commits a change to the served
repository, asserts that the chart-managed factory-sync publishes a new pointer
version, snapshot ConfigMap, commit annotation and agent content with no host
factory directory and no Deployment patch, then uninstalls the release and
deletes the namespace. It needs no GitHub credentials or secret material. CI
runs the same target on a disposable kind cluster.

## Optional compose LiteLLM

The compose key-lifecycle stack is separate:

```sh
make dev-litellm
bash scripts/dev/key-lifecycle.sh
make dev-litellm-down
```

It runs LiteLLM and Postgres in Docker on port 4000. The run's gateway uses the
in-cluster LiteLLM, not this compose proxy; the acceptance script port-forwards
the in-cluster Service to a free port, so the compose stack does not interfere.
