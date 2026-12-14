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

## Checking a migrated install

`make verify` is cluster-free and covers the loader, the variable names the
adapter injects, the chart render, and the contract. On a live install, the
acceptance checks the pod environment, the Secret keys, the run trace, and the
board handoff under the new names. The repository's own history keeps the old
name as it was written; only the product and the shipped documents changed.
