# Upgrading from Agento to AgentArch

AgentArch is the new name of this project. The display name is `AgentArch`, the
Go module is `github.com/agentarchdev/agentarch`, and every platform-owned
identifier now uses the `agentarch` prefix: environment variables, Kubernetes
objects, Helm releases, metrics, span and attribute names, and the Temporal
task queue.

The repository moved to `agentarchdev/agentarch`. GitHub redirects the old
clone URL and `uses:` references, but the old GHCR package keeps its old path;
images are published under `ghcr.io/agentarchdev/agentarch/...` from now on.

## Breaking: the run pod environment

**This breaks every runtime image that reads the old variables.** The
variables injected into a run pod were renamed from `AGENTO_*` to
`AGENTARCH_*` with no compatibility alias. An image that still reads the old
names starts with the values missing and fails, usually at its first model
call or when it looks for its instructions, skills, or MCP configuration.

Update the image to read the new names, then deploy it. The acceptance and the
adapter tests still assert the exact variable names. `AGENTARCH_SKILLS` appears
only when the agent selects skills, `AGENTARCH_SKILLS_DIR` only when the
workspace has skill content, and `AGENTARCH_MCP_CONFIG` only when the workspace
declares MCP servers; a runner must treat those as optional.

| Old (removed) | New |
| --- | --- |
| `AGENTO_CLAIMS_JWT` | `AGENTARCH_CLAIMS_JWT` |
| `AGENTO_CONFIG_VERSION` | `AGENTARCH_CONFIG_VERSION` |
| `AGENTO_INSTRUCTIONS` | `AGENTARCH_INSTRUCTIONS` |
| `AGENTO_MCP_CONFIG` | `AGENTARCH_MCP_CONFIG` |
| `AGENTO_MODEL` | `AGENTARCH_MODEL` |
| `AGENTO_OTEL_RESOURCE` | `AGENTARCH_OTEL_RESOURCE` |
| `AGENTO_OTEL_SPAN_ATTRS` | `AGENTARCH_OTEL_SPAN_ATTRS` |
| `AGENTO_RUNNER` | `AGENTARCH_RUNNER` |
| `AGENTO_RUNTIME` | `AGENTARCH_RUNTIME` |
| `AGENTO_SKILLS` | `AGENTARCH_SKILLS` |
| `AGENTO_SKILLS_DIR` | `AGENTARCH_SKILLS_DIR` |

The control plane's own variables were renamed the same way:
`AGENTARCH_ENV`, `AGENTARCH_CLAIMS_ISSUER`, `AGENTARCH_CLAIMS_AUDIENCE`,
`AGENTARCH_CLAIMS_PRIVATE_KEY`, and `AGENTARCH_CLAIMS_PRIVATE_KEY_FILE`. They
are process configuration, not part of the pod contract, but a hand-written
deployment that sets the old names must be updated too. See
[secrets.md](secrets.md) for the values.

## Renamed platform identifiers

- **Kubernetes objects.** The `agento-*` prefix became `agentarch-*`:
  `agentarch-control-plane`, `agentarch-litellm-upstream`,
  `agentarch-postgresql`, `agentarch-otel-collector`, the per-workspace
  `agentarch-board-<workspace_id>` Secret and ConfigMap, the
  `agentarch-factory-*` snapshots and pointers, and `agentarch-grafana-admin`.
  A hand-maintained install does not adopt the old objects automatically;
  either reinstall under the new names or keep the old objects and point the
  new values at them. The local profile rebuilds them from scratch.
- **Helm releases.** The platform release is `agentarch` and the observability
  release is `agentarch-observability`. The observability Loki Service, the
  Grafana datasource, and the Alloy write URL all embed the release name, so
  they must be installed under the new name; the chart renders
  `agentarch-observability-loki`.
- **Labels and annotations.** `agentarch/factory*` replaces `agento/factory*`,
  and `agentarch.dev/*` replaces `agento.dev/*`.
- **Metrics.** Prometheus families are now `agentarch_*`
  (`agentarch_run_creates_total`, `agentarch_board_handoff_total`, and the
  rest). Dashboards, recording rules, or alerts that name the old families
  must be updated. The shipped dashboards already are.
- **Telemetry names.** The synthetic span is `agentarch.run`, the attribute is
  `agentarch.config.version`, and the OTel resource attributes keep the same
  keys. A Tempo or Grafana query filtered on the old span name needs the new
  one.
- **Temporal.** The default task queue is `agentarch-runs`. Renaming a task
  queue while histories exist leaves work on the old queue; finish the old
  queue with its old workers, or run the new queue after the in-flight runs
  drain. The workflow type itself did not contain the product name.

## Local cluster upgrade reset after chart hardening

The local development profile changed its bundled Postgres from the retired
Bitnami subchart to the dev-only `localPostgres` StatefulSet, and moved local
LiteLLM to the upstream monolith chart. Both old and new platform Postgres
workloads use the StatefulSet name `agentarch-postgresql`, but their selectors
and PGDATA layouts are incompatible. A pre-hardening local cluster therefore
cannot upgrade in place: Helm fails on the immutable StatefulSet selector, and
legacy objects such as the `litellm-dbcredentials` Secret or a Bitnami-owned
`data-agentarch-postgresql-0` PVC can remain (the current StatefulSet also uses
that PVC name, so ownership matters). This is accepted because the local profile
is dev-only and production uses an external PostgreSQL.

`make telemetry-install` runs a read-only preflight check
(`scripts/dev/preflight-local-upgrade.sh`) that detects the old StatefulSet
selector/layout, a legacy Secret or a PVC not owned by the current StatefulSet /
still carrying Bitnami labels, and fails before changing Secrets or the
release. It prints copy-pasteable reset commands and never deletes data.
To reset only the local dev cluster (this destroys its local dev Postgres data;
production is unaffected), run:

```sh
helm uninstall agentarch -n control-plane 2>/dev/null || true
kubectl -n control-plane delete statefulset agentarch-postgresql --ignore-not-found
kubectl -n control-plane delete service agentarch-postgresql agentarch-postgresql-hl --ignore-not-found
kubectl -n control-plane delete pvc data-agentarch-postgresql-0 --ignore-not-found
kubectl -n control-plane delete secret litellm-dbcredentials --ignore-not-found
make telemetry-install
```

Fresh local clusters and clusters already running the current localPostgres
StatefulSet pass the preflight, including the StatefulSet's own
`data-agentarch-postgresql-0` PVC. The preflight treats the PVC as legacy only
when no current StatefulSet owns it, the StatefulSet has the retired
selector/layout, or the PVC's labels/ownerReferences still point to the retired
Bitnami workload; non-NotFound kubectl errors and unparseable responses fail
closed without suggesting a reset.

On the local bundled monolith profile, LiteLLM migrations run as ordered init
containers on the proxy pod: `wait-for-postgres` first, then `run-migrations`
using the upstream LiteLLM image's `migrations` entrypoint, before the proxy
starts with `DISABLE_SCHEMA_UPDATE=true`. The separate `litellm-migrations` Job
is disabled in this profile. There is no migration Job TTL to expire and no
separate Job/RBAC to reconcile, so fresh installs, rolling upgrades and proxy
pod restarts all wait for Postgres and rerun the idempotent migrations before
serving traffic instead of observing a stale completed Job or a deleted-Job
404. Production remains external-only and unchanged.

## Moving traces from Langfuse to Tempo

The platform chart no longer installs Langfuse. A run's trace now goes to
Tempo in the platform release and is read in Grafana; the Langfuse UI, its
datasource, and its credentials are gone from the chart. Nothing migrates old
trace content: traces written to Langfuse stay in its backing stores until you
delete them, and nothing in the new stack reads them.

`helm upgrade` removes the objects it manages from the old release but leaves
the subchart's Secrets and PersistentVolumeClaims behind. On the local profile
that is eight Secrets in `control-plane`:

```
langfuse-app
langfuse-clickhouse-auth
langfuse-init
langfuse-otel-auth
langfuse-postgresql-auth
langfuse-redis-auth
langfuse-s3-auth
langfuse-s3-sftp-secret
```

and three PVCs totalling 5 GiB:

| PVC | Size | Holds |
| --- | --- | --- |
| `clickhouse-storage-volume-langfuse-clickhouse-0-0-0` | 2Gi | every old trace and generation |
| `clickhouse-storage-volume-langfuse-keeper-0-0` | 1Gi | ClickHouse keeper coordination state |
| `postgres-data-langfuse-postgresql-0` | 2Gi | Langfuse users, projects, and API keys |

`make langfuse-cleanup` prints the commands to list and delete them; it runs
none of them, because the deletion cannot be undone. Run the list commands
first, then the deletes:

```sh
kubectl -n control-plane get secret -o name | grep -i langfuse
kubectl -n control-plane get pvc -o name | grep -i langfuse

kubectl -n control-plane delete secret \
  $(kubectl -n control-plane get secret -o name | grep -i langfuse | cut -d/ -f2)
kubectl -n control-plane delete pvc \
  $(kubectl -n control-plane get pvc -o name | grep -i langfuse | cut -d/ -f2)
```

- **Deleting the Secrets** removes credentials and encryption keys for a stack
  that no longer runs. It is irreversible and harmless to the new stack, unless
  you plan to reinstall Langfuse: `langfuse-app` carries the encryption key and
  salt, so a reinstall without it cannot decrypt the old database.
- **Deleting the PVCs** destroys all old Langfuse traces, generations, projects,
  users, and keys. It is irreversible. `make observability-down` and
  `helm uninstall` do not remove them. If there is any chance you will roll
  back to Langfuse, keep all three PVCs together; a partial delete leaves a
  Langfuse that cannot start or cannot read its own history.
- **Tempo's data** lives in `storage-tempo-0` in the same namespace and is not
  touched by either command.

## Traces from before the Tempo pivot

Traces and Loki streams written before this branch lack the `k8s.namespace.name`
and `k8s.pod.name` resource attributes, and their log streams are indexed as
`service_name="agent"`. Their **Logs for this span** pivot can return no logs or
another run's logs until they age out of the 72h retention. There is no
backfill; new runs pivot correctly as soon as this chart and the observability
release are installed.

## Durable Postgres run and key store

The control plane no longer keeps run records, virtual keys, or idempotency
outcomes in process memory. Migration `0004_runs_store.sql` adds four tables
in the same `DATABASE_URL` database as the claim and decision stores:

| Table | Holds |
| --- | --- |
| `runs` | The full run record as JSON plus workspace, kind, status, and timestamps for lookup. Read queries select `payload` only. |
| `run_keys` | The virtual key minted for a run id. `ON DELETE CASCADE` from `runs`; only `Store.Key`/`Create`/`Replay` select it. |
| `run_idempotency` | One row per `Idempotency-Key`: `pending` reservation with owner token and lease, or `complete` outcome pointing at a stored run. |
| `run_create_locks` | Short-lived database leases serializing creates per `Idempotency-Key` and coding creates per workspace across replicas. |

Existing migrations and data are untouched. Run `cmd/migrate --runtime-role
<role>` (or the chart migrate hook) before rolling the new control-plane
image. The chart's pre-install/pre-upgrade hook pins
`ghcr.io/agentarchdev/agentarch/factoryctl@sha256:d8b02585544627ae97da4ecc94de275fce574e1e398b0d00eaf87a31128f4564`
(v0.4.0, built from `29711c1`, recorded in `deploy/release-manifest.json`);
its `/migrate` embeds the unchanged migrations
`0001`–`0004` (unchanged since `df13140`), including `0004_runs_store.sql`, and
applies them idempotently before granting
the runtime role. If you run the migration yourself, use that image or build
`cmd/migrate` from a commit that contains `0004_runs_store.sql`. `GrantRuntime`
now grants the runtime role `SELECT, INSERT, UPDATE, DELETE` on the four
run-store tables; claim-table grants and the append-only `decisions` grants are
unchanged. The serving control plane never runs migrations itself.

### Schema and behavior notes

- **Restart and replica safety.** A restart keeps the key record and
  idempotency outcome, so `RevokeKey`, `POST /v1/internal/runs/{id}/revoke`,
  and idempotent create replay work after restart and from a different API
  replica or a separately scaled `WORKFLOW_WORKER` process. Both API and
  worker processes need `DATABASE_URL` and the migrated runtime-role grants.
- **Cross-replica serialization.** Creates acquire database leases in
  `run_create_locks` for the `Idempotency-Key` from replay through workflow
  start/cleanup, and for the workspace around coding-run active checks. A
  second identical create waits and replays the same run and key; a different
  request body returns 409. A crashed lease is taken over after its 30s lease
  expiry (heartbeat every 10s). Coding creates carry the workspace lease token
  into the persistence transaction, which locks and checks the lease row, and
  revalidate it again immediately before `Workflow.Start`. A stale owner
  therefore fails cleanly, revokes any key it minted, and does not store or
  start a duplicate coding run; if its stored record must be cleaned up after
  the pre-start check, the failed-start cleanup path discards it. Heartbeat
  failures and lost leases are reported through the store's `OnLeaseError`
  callback, which the control plane logs as `run store lease renewal failed`;
  the heartbeat also stops renewing once its row is expired or owned by
  another token.
- **Pending reservations.** Before calling the key minter, `Create` commits a
  `pending` row in `run_idempotency` with a 30s lease renewed every 10s. A
  concurrent create waits for the owner to complete; after a crash the pending
  row is reclaimed once the lease expires. An expired pending reservation can
  be reclaimed by any new request, including one with a different request
  body; a live pending reservation or a completed outcome still returns 409 for
  a different body. Mint failure, empty key, persistence failure, or a lost
  workspace lease releases the reservation immediately so a retry works, and
  the control plane revokes a key minted before failed persistence when it can.
  `Discard` removes the run, its key, and a matching idempotency row;
  `ReleaseIdempotency` removes only the idempotency row and keeps the run and
  key discoverable. Both persist across restarts.
- **Connection pool and shutdown.** `DATABASE_URL` uses a per-process pool of
  `MaxConns=10`, `MinConns=1`, `MaxConnLifetime=1h` (10s startup ping). Each
  API replica, worker replica, and migrate job opens its own connections; size
  Postgres `max_connections` for the process count. On SIGTERM the process
  drains HTTP for up to 10s, stops the Temporal worker, then closes the pool;
  do not stop Postgres before the control plane exits.
- **Migration test database.** Run the SQL tests with `TEST_DATABASE_URL`
  pointing at a disposable database:
  `TEST_DATABASE_URL=postgres://... go test ./internal/runs ./internal/runcreate ./internal/postgres ./internal/cardclaim ./internal/ledger`.
  Without it the SQL tests skip and the in-memory unit tests still run.

### Remaining limits

- **Crash between mint and persistence can orphan one key.** If the process
  dies after LiteLLM mints a key but before `runs`/`run_keys` commit, the
  pending reservation is recoverable and a retry persists exactly one run, but
  the minted key value was never recorded. That key stays live in LiteLLM until
  its TTL expires; there is no alias reconciler.
- **Crash after persistence before `Workflow.Start`.** A stored pending run
  with no Temporal execution remains. A replay returns the stored creation and
  does not start the workflow (existing replay semantics); operator cleanup or
  a fresh create is needed.
- **No automatic run-row retention.** `runs`, `run_keys`, and
  `run_idempotency` are not pruned by the control plane; a revoked key's stored
  value remains in `run_keys` until an operator adds a retention job. Expired
  lease rows are reclaimed or deleted on release.
- **Key material at rest.** Virtual keys are stored in `run_keys` plaintext
  inside Postgres; protect database access, backups, and replicas. Keys never
  appear in run read responses, workflow input/history, or control-plane logs.
- **Lease clock and pause edge.** Lease expiry uses database `now()`. If an
  owner pauses past its lease and another replica takes over, the stale owner
  is rejected by the idempotency reservation owner-token check or the
  workspace-lease fence in the persistence transaction, and its pre-start
  lease validation also fails; it revokes any minted key it can and does not
  persist or start a duplicate. The remaining race is a pause after the
  pre-start validation returns and before Temporal accepts `Workflow.Start`:
  the lease cannot atomically fence the external start call, so that narrow
  window can still start a second run if another replica takes over and sees
  no workflow for the stored pending record. A key minted just before any
  stale-owner failure is deleted on a best-effort basis; if that delete fails,
  it stays live in LiteLLM until its TTL. A process crash between mint and
  persistence still leaves an orphan key until TTL because no request remains
  to revoke it.

## Chart rollouts, Secret rotation and release pins

- **ConfigMap changes roll themselves.** The API, worker and factory-sync pod
  templates carry a `checksum/config` annotation computed from the rendered
  control-plane ConfigMap, merged with `control-plane.podAnnotations`. Changing
  a value that feeds that ConfigMap rolls all three workloads. Unrelated values
  leave the checksum stable.
- **Pre-created Secret rotation is manual.** The chart never checksums Secret
  values, never hot-reloads keys, and runs no rotation job. Update the Secret
  (for example `scripts/install/prepare-secrets.sh --rotate` or your secret
  manager), then `kubectl -n <namespace> rollout restart
  deployment/<release>-control-plane` and, when enabled, the worker and
  factory-sync Deployments; wait with `kubectl -n <namespace> rollout status
  deployment/<name> --timeout=5m`; then confirm readiness and config sync (or
  run the read-only smoke checks). See
  [deploy/README.md](../deploy/README.md#secret-contract).
- **Release pins come from the manifest.** Published chart, control-plane,
  factoryctl, egress-proxy and harness-base references, plus the duplicated
  base-image pins, are recorded in `deploy/release-manifest.json` with their
  source workflow/run/commit. `python3 scripts/release-manifest.py check`
  (`make release-manifest-check`) fails on drift between the manifest, chart
  values, harness pin and docs without network or cluster access. Each publish
  workflow uploads an updated `release-manifest-<component>-<version>`
  artifact; refresh the checked-in manifest from it at release time. The chart
  version staged during `publish-chart.yml` is temporary in that workflow
  checkout, and the publish run does not update the repository. The manual
  release follow-up must copy the uploaded manifest over
  `deploy/release-manifest.json`, update the documented pins it reports, and
  make `make release-manifest-check` pass on `main` before committing. Component
  versions update independently.

## Checking a migrated install

`make verify` is cluster-free and covers the loader, the variable names the
adapter injects, the chart render, and the contract. On a live install, the
acceptance checks the pod environment, the Secret keys, the run trace, and the
board handoff under the new names. The repository's own history keeps the old
name as it was written; only the product and the shipped documents changed.
