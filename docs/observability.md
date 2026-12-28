# Observability stack

The platform ships an optional local observability stack: Prometheus,
Grafana with provisioned dashboards, Loki for logs, and Grafana Alloy as the
shipper. It lives in
`deploy/observability/`, is installed as its own Helm release
(`agentarch-observability` in namespace `observability`), and is not a dependency
of `deploy/` or of `make verify`/`make acceptance`.

Traces are the exception. Tempo is a dependency of the platform chart, because
the platform contract says a run's trace is retained and queryable even when a
deployment brings its own observability backend. This chart provisions the Tempo
datasource and the dashboard that reads it, so the optional release is the one
Grafana a person opens for metrics, logs, and traces together.

The control plane exposes its own metrics; the stack only scrapes them. The
metric families and their labels are in
[Metrics](#metrics), and the targets are listed in
[What is scraped](#what-is-scraped).

## Install

Prerequisites: the dev cluster from [dev-environment.md](dev-environment.md),
`kubectl` pointed at it, Helm 3.22+, and Python 3 for the chart checks.

```sh
make observability
```

For a control plane already running in the cluster on k3s with containerd, use
the in-cluster profile instead:

```sh
make observability-k3s
```

Both targets create the Grafana admin Secret (only when it is missing), then
run `helm upgrade --install`. `values-local.yaml` enables the host
control-plane target for Colima; `values-k3s.yaml` scrapes the platform's
in-cluster control-plane Service and reads CRI pod logs. The base values leave
the control-plane target off.

`make observability` resolves the chart dependencies itself. To do that step
alone, or to validate without a cluster:

```sh
make observability-deps     # fetch the three charts into deploy/observability/charts
make observability-verify   # lint, render, dashboard JSON, RBAC, redaction fixtures
```

`deploy/observability/charts/*.tgz` is git-ignored; `make observability-deps`
only registers the Helm repositories when a chart is missing or has the wrong
version. On a machine where no repository is registered yet, it adds
`prometheus-community` and `grafana` itself before `helm dependency build`, so a
fresh checkout installs with `make observability` and no earlier setup.

Remove the release with:

```sh
make observability-down
```

The target runs `helm uninstall` and then deletes the `observability` namespace,
so the Grafana admin Secret and Prometheus's volume go with the release and the
next `make observability` starts from an empty namespace. The
`monitoring.coreos.com` and `PodLogs` custom resource definitions survive,
because they are cluster-scoped and Helm never removes them. They are harmless
without the release, and removing them by hand
(`kubectl delete crd servicemonitors.monitoring.coreos.com …`) would break any
other Prometheus operator on the cluster, so leave them.

### Reach the UIs

Grafana is the default entry point:

```sh
kubectl -n observability port-forward svc/agentarch-observability-grafana 13001:80
# http://localhost:13001, user admin
kubectl -n observability get secret agentarch-grafana-admin \
  -o jsonpath='{.data.admin-password}' | base64 -d
```

Prometheus and Loki are reachable the same way:

```sh
kubectl -n observability port-forward svc/agentarch-observability-kube-prometheus 19090:9090
kubectl -n observability port-forward svc/agentarch-observability-loki 13100:3100
```

Tempo is in the platform release, so it is forwarded from the `control-plane`
namespace when you want to query it without Grafana:

```sh
kubectl -n control-plane port-forward svc/tempo 13200:3200
```

The Grafana admin password is generated once by
`scripts/observability/bootstrap-grafana-secret.sh` and never printed by the
scripts. Delete the Secret before the next `make observability` to rotate it.

### The control-plane target

The control plane runs on the host during `make acceptance`, so the stack
cannot use a normal pod selector. `values-local.yaml` enables
`controlPlane.enabled: true` with the Colima host gateway address, and
`templates/control-plane-target.yaml` renders a selectorless Service, an
`Endpoints` object for that address, and a ServiceMonitor for it.

The host control plane only publishes metrics when `METRICS_ADDR` is set:

```sh
METRICS_ADDR=:9090 make acceptance
```

Without it the `agentarch-control-plane` target is down and the run dashboards stay
empty; the platform dashboard's `Targets down` panel shows it.

`192.168.5.2` is the Colima host gateway. On a different cluster or VM provider
it is the address pods use to reach the host; override it in
`values-local.yaml` (`controlPlane.host`) or pass `--set
controlPlane.host=<address>`.

For an in-cluster control plane, set `controlPlane.enabled: false` and
`controlPlane.inCluster.enabled: true`; the chart renders a ServiceMonitor that
selects the platform's own `agentarch-control-plane` Service in
`targets.platformNamespace`. `values-k3s.yaml` sets this profile.

The `Endpoints` object is deprecated in Kubernetes 1.33+; the chart still uses
it because the ServiceMonitor needs an address to scrape and `EndpointSlice`
support in the Prometheus operator is newer than the local cluster. Helm lint
prints that deprecation warning on every run.

## Components

| Component | What runs | Notes |
| --- | --- | --- |
| kube-prometheus-stack 96.2.1 | Prometheus v3.17, kube-state-metrics, node-exporter | Alertmanager, the default rule groups, and the control-plane component scrapers (API server, controller manager, scheduler, etcd, proxy, CoreDNS) are off. Retention is `72h` with a `3GiB` size cap. |
| Grafana 13.4 | one Grafana pod | Dashboards and the Loki and Tempo datasources are provisioned from ConfigMaps; the admin password comes from the `agentarch-grafana-admin` Secret. |
| Loki 7.7 | one single-binary Loki | Filesystem storage, `retention_period: 72h`, compactor enabled, caches and the canary off. |
| Alloy 1.16 | one DaemonSet | Reads every pod's log files from the node's `/var/log/pods` and writes to Loki after redaction. |
| Tempo 2.9 | one StatefulSet in the platform release (`tempo` in `control-plane`) | Local filesystem storage, `tempo.tempo.retention: 72h`, a 4Gi volume, and no Kafka or object store. The datasource in this release points at Tempo's HTTP API in the platform namespace, `http://tempo.<namespace>.svc.cluster.local:3200`. |

Every component has an explicit CPU and memory request and limit; see
[Footprint](#footprint).

## What is scraped

| Target | Endpoint | What it carries |
| --- | --- | --- |
| Control plane | host `:9090` (`METRICS_ADDR`) | `agentarch_*` families below |
| Collector | `agentarch-otel-collector` Service, port `metrics` | Prometheus exporter endpoint; it serves whatever OTLP metrics a pipeline sends, which today is nothing |
| Temporal | headless Services, port `9090` | frontend, history, matching service and persistence metrics |
| agentgateway | `agentgateway` Service, port `9092` | controller and xDS metrics |
| Sandbox controller | `agent-sandbox-controller` Service, port `8080` | controller-runtime metrics |
| kubelet | `/metrics` and `/metrics/cadvisor` | a keep-list only: `kubelet_volume_stats_{capacity,used,available}_bytes`, `kubelet_running_pods`, `kubelet_running_containers`, `container_memory_working_set_bytes`, `container_cpu_usage_seconds_total` |
| kube-state-metrics | the operator's own Service | object state, including requests and limits for the capacity dashboard |

The kubelet keep-list exists because k3s exposes the API server and etcd
histograms on the same endpoint. Without it the first install ingested 110k
series; with it the stack settles at about 33k active series.

LiteLLM's metrics server is disabled in this profile, so no `litellm_*` series
are scraped. A run's model and tokens are span attributes in its Tempo trace,
and per-run spend comes from LiteLLM's `/key/info` and spend log.

## Metrics

The control plane serves these on `METRICS_ADDR`; unset means no listener.
Labels are bounded on purpose: a run id, key alias, workspace, project, spec,
card id, or raw error text never appears as a label, so neither memory nor the
Prometheus index grows with run history.

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `agentarch_http_requests_total` | counter | `route`, `method`, `status` | API requests by fixed route name |
| `agentarch_http_request_duration_seconds` | histogram | `route`, `method`, `status` | API latency |
| `agentarch_run_creates_total` | counter | `outcome` | `created`, `replayed`, `queued`, `policy_rejected`, `workspace_concurrency_limit`, `repository_concurrency_limit`, `card_concurrency_limit`, `card_claim_stale`, `card_claimed`, `conflict`, `invalid`, `start_failed`, `error` |
| `agentarch_run_create_duration_seconds` | histogram | `outcome` | time to answer a create |
| `agentarch_run_terminal_total` | counter | `status` | one per run that reached a terminal status |
| `agentarch_run_duration_seconds` | histogram | `status` | create-to-terminal wall clock |
| `agentarch_run_startup_total` | counter | `result` | `ready`, `startup_timeout`, `observe_failed`, `create_failed` |
| `agentarch_run_spend_usd` | histogram | none | spend observed when a failed run's budget is classified |
| `agentarch_run_queue_depth` | gauge | none | runs currently waiting in the concurrency queue |
| `agentarch_run_queue_oldest_age_seconds` | gauge | none | age of the oldest queued run in seconds |
| `agentarch_run_queue_wait_seconds` | histogram | none | time from enqueue to workflow start |
| `agentarch_card_reconcile_total` | counter | `result` | reconciled missed card deliveries (`healed` or `stale` past SLA) |
| `agentarch_card_reconcile_age_seconds` | histogram | none | age of a reconciled card stage run |
| `agentarch_budget_classification_total` | counter | `result` | `within_budget`, `exhausted`, `error` |
| `agentarch_key_revoke_total` | counter | `result` | `revoked`, `missing_key`, `error` |
| `agentarch_key_revoke_duration_seconds` | histogram | `result` | revoke latency |
| `agentarch_board_handoff_total` | counter | `result` | `moved`, `unchanged`, `unconfirmed`, `not_configured`, `error` |
| `agentarch_temporal_query_total` | counter | `result` | `ok`, `not_found`, `not_ready`, `error` |
| `agentarch_sandbox_create_duration_seconds` | histogram | none | sandbox creation latency |
| `agentarch_worker_up` | gauge | none | 1 while the workflow worker is registered |
| `agentarch_factory_report_value` | gauge | `metric`, `window` | rolling factory outcome scoreboard values; `window` is `24h`, `7d`, or `30d`, and `metric` is one of the fixed keys emitted by the factory report |

Workflow-level families (`agentarch_run_terminal_total`,
`agentarch_run_duration_seconds`, `agentarch_run_startup_total`,
`agentarch_budget_classification_total`) are emitted from workflow code through a
`client.MetricsHandler` adapter, which the Temporal SDK wraps in its
replay-aware handler. A replayed workflow execution does not double-count, and
each terminal run is counted once even though the cleanup block runs on every
terminal path. Activity-level families count attempts, because an attempt is
what the activity cost.

The terminal counter and duration cover every terminal path, including a
canceled run and a run whose handoff could not be confirmed. A run that never
becomes terminal (for example the control plane dies) is absent from both; the
Temporal UI is the place to look for those.

When `METRICS_ADDR` is set, the control plane recomputes the factory outcome
scoreboard every minute for the trailing `24h`, `7d`, and `30d` windows and
publishes each value as `agentarch_factory_report_value{metric="...",window="..."}`
(`internal/factoryreport`). The same values are available on demand from
`GET /v1/reports/factory` and `factoryctl stats`. The same gauge set also
publishes `cost_recorded_usd`, `cost_budgeted_usd`, `cost_known_runs`,
`cost_not_reported_rows`, and `cost_per_merged_pr_usd` from the report's cost
roll-up; see
[Run API › Factory outcome report](run-api.md#factory-outcome-report). The
gauge refresh is best effort: a failed query logs one warning and keeps the
previous gauge value until the next minute.

## Dashboards

The eight dashboards are plain JSON in `deploy/observability/dashboards/` and
are rendered into labelled ConfigMaps by `templates/dashboards.yaml`. Grafana's
dashboard sidecar loads them; there is nothing to import by hand.

| UID | Title | Answers |
| --- | --- | --- |
| `agentarch-running` | Running tasks and agents | running and pending agent pods, in-flight runs, active workspaces, Temporal task completions |
| `agentarch-runs` | Runs and outcomes | create outcomes, terminal statuses, wall-clock duration, startup results |
| `agentarch-platform` | Platform health | scrape health, API latency by route, Temporal service latencies, key revokes, Temporal query results, gateway reconciliations |
| `agentarch-spend` | Model spend | spend per classified run, budget classification, and where the per-request detail lives |
| `agentarch-handoff` | Board handoff | moved, unchanged, unconfirmed, and not-configured handoffs, plus the unconfirmed share |
| `agentarch-capacity` | Pod resources and capacity | requests and limits against allocatable, working set by namespace, top pods, PVC usage |
| `agentarch-generations` | Generations | a run's prompt, completion, model, and tokens from its Tempo spans |
| `agentarch-factory` | Factory outcomes | first-try verify pass rate, rework rate, PR open-to-merge median, human gate wait, rounds, pull requests, lesson citation totals, recorded spend, cost per merged PR, unreported spend rows, queue depth/wait, stale-card reconciles, and create-stop rates, plus aggregate specialist result totals/pass rate and recorded spend (`specialists_total`, `specialists_passed`, `specialists_failed`, `specialists_pass_rate`, `specialists_recorded_usd`, `specialists_unknown_spend`); per-lesson citation counts (`lessons.by_lesson`) and per-workflow specialist counts are in the report API and `factoryctl stats`, kept off Prometheus labels to avoid unbounded series |

The capacity dashboard is the reason the stack exists for sizing: memory limits
sit above allocatable on the local profile (about 130% measured), which is the
overcommit the research measured rather than an empty panel.

`agentarch-spend` carries a `Grafana URL` dashboard variable (default
`http://localhost:13001`, the port-forward above) and a link to the
`agentarch-generations` dashboard. `agentarch-generations` has a `Trace ID`
textbox variable (default empty) and two table panels:

- **Recent generations** is the default view. It filters on the generation span
  itself, so it renders with no variable set, across the dashboard's `72h`
  range (the local retention):

  ```traceql
  { span.gen_ai.request.model != nil }
    | select(span.gen_ai.prompt, span.gen_ai.completion,
             span.gen_ai.request.model,
             span.gen_ai.usage.input_tokens, span.gen_ai.usage.output_tokens)
  ```

- **Generations in the run's trace** filters to the id in the variable. Tempo
  2.9 rejects some `trace:id` regular expressions in its fetch path with HTTP
  500 and `operator not supported for IDs: =~`; a full id passed to `=~`
  triggers it, while a wildcard pattern can return 200. The old panel's
  `=~` plus generation filter and `select` hit it on a populated dashboard, so
  this panel uses exact `=`; the query is empty when the variable is empty:

  ```traceql
  { trace:id = "$trace_id" && span.gen_ai.request.model != nil }
    | select(span.gen_ai.prompt, span.gen_ai.completion,
             span.gen_ai.request.model,
             span.gen_ai.usage.input_tokens, span.gen_ai.usage.output_tokens)
  ```

The runner stamps prompt and completion on its `agentarch.run` span, and
LiteLLM stamps the model and token usage on its own spans in the same trace.
A span that does not carry one of those attributes shows an empty cell rather
than a guess. `internal/telemetry/attributes_test.go` pins the names the panels
and acceptance check 6 share, and that check executes each panel's exact query
string against live Tempo with the variable set and unset.

The **Recent generations** panel is a cross-run feed. With no `Trace ID` it
shows the latest generation rows from every run in the time range, not only the
run a reader arrived from, so anyone who can read the Tempo datasource can read
every run's prompt and completion there. That is the content decision, and
access is the control; a deployment that needs per-run isolation must scope
Grafana or the datasource, or use the trace-scoped panel. The default page is
bounded at 20 traces and 10 spans per trace because a 100-trace page carrying
full content OOM-killed Tempo at its old 512Mi limit. Both fields are editable
in Grafana, and raising either or widening the time range can exceed the 1Gi
headroom even though the shipped default cannot; acceptance bounds only the
shipped default.

The Tempo datasource also joins a span to its logs. It maps `service.name`,
`k8s.namespace.name`, and `k8s.pod.name` to Loki's `service_name`, `namespace`,
and `pod` labels and uses a custom LogQL query built from `${__tags}`. The run
span carries its namespace and pod name, and the pod is unique to the run, so
**Logs for this span** opens that run's whole stream. Alloy rewrites
`service_name` to `agentarch-run` only for pods carrying the `agentarch-run`
label, because the stream otherwise inherits the container name `agent` while
the span says `agentarch-run`; that mismatch silently breaks the default tag
mapping.

Traces written before this change have no `k8s.namespace.name` or
`k8s.pod.name`, and their Loki streams carry `service_name="agent"`. Their
trace-to-logs pivot therefore returns no logs or another run's logs, depending
on what is in the window. This heals as the old data ages out of the 72h
retention; there is no backfill, and no migration is required.

`make observability-verify` parses each dashboard and asserts that the rendered
chart carries one labelled ConfigMap per file. After an install, the same
checks can be repeated against Grafana itself; the datasources are `prometheus`,
`loki`, and `tempo` (uids), and each panel query is a real PromQL, LogQL, or
TraceQL expression over the stored data.

## What the trace store holds

A run's trace now holds the content of the run, not only its shape. The
`agentarch.run` span carries two text attributes:

- `gen_ai.prompt` is the agent's resolved instructions, the
  `AGENTARCH_INSTRUCTIONS` value the workflow passes to the sandbox. It is not
  the card body: the card text travels as `RunRequest.Task`, and the stub-model
  runner does not send it, so for a stub-model run the prompt is the
  definition's instructions and nothing else.
- `gen_ai.completion` is the whole response envelope the runner read back from
  LiteLLM: `id`, `model`, `choices`, `usage`, and the rest of the JSON object.
  It is not only the model's answer text. The card comment parses
  `choices[0].message.content` out of the same envelope.

Before this change that content stayed in the run pod's log and on the card;
Langfuse never received it. The generations dashboard renders both fields for
whoever opens it.

The span is emitted by the stub-model runner. A coding run's harness
(`runtimes/coding/entrypoint/`) does not emit an `agentarch.run` span or print
the `agentarch-run: trace` line, so a coding run has no trace, no `trace_id` on
its response, and no link on its card. Its diff and pull request are still in
the card comment and the run record. Instrumenting that harness is separate
work; the claims in this section, acceptance check 6, and the generations
dashboard cover stub-model runs.

Anyone with access to this Grafana and its Tempo datasource can read that
content. Access is the deployment's decision: Grafana authentication, the
datasource's permissions, and who can reach the service. This repository's local
profile has a single admin account, which is not a production access model.

Redaction is narrow by design. The Collector replaces key-shaped strings
(`sk-` and `sk_`) in `gen_ai.prompt`, `gen_ai.completion`, and
`mcp.tool.arguments`; it does not classify, mask, or drop card text or model
output. A secret pasted into a card body, a tool argument, or emitted by a model
is stored the same as any other text. Read "scrubbed" here as "key-shaped
strings replaced", not as "content safe to store".

Retention is the deployment's setting: `tempo.tempo.retention` in the platform
values, `72h` in this repository's local profile. That is the Tempo chart's
config block, not a top-level value: `tempo.retention` is accepted by Helm and
silently ignored, while `--set tempo.tempo.retention=1h` renders
`block_retention: 1h`. Check the rendered value with:

```sh
helm template agentarch deploy -f deploy/values-local.yaml \
  --set tempo.tempo.retention=1h \
  | grep block_retention
```

There is no second copy of the content elsewhere in the chart, and nothing
expires it ahead of that setting. A deployment that must keep content for a
shorter or longer time changes `tempo.tempo.retention`; it should also confirm
the volume is sized for that retention.

## Logs

Alloy runs as a DaemonSet. It discovers every pod in every namespace, including
the run sandboxes in `agent-sandbox-system`, maps each container to its log
file under `/var/log/pods`, and reads the files from the node. Reading files
rather than opening one kubelet log stream per container keeps the API server
and the node's inotify budget free, which the platform's own port-forwards
depend on.

Loki streams carry `namespace`, `pod`, and `container`, plus the runtime's
`stream` (stdout or stderr) and Alloy's `job`, `instance`, and `service_name`.
Run pods are relabeled to `service_name="agentarch-run"` to match their span;
other pods keep the container-derived value. The log file path is dropped
because it changes on rotation.

The chart assumes Docker's JSON framing, which is what Colima's k3s writes
(`/var/lib/docker/containers`): `alloy.alloy.mounts.dockercontainers` mounts
that path and `stage.docker` parses the lines. On a containerd or CRI-O cluster
set `logs.format: cri` and drop the `dockercontainers` mount; `stage.cri`
then parses the lines instead.

Before the write, a `loki.process` stage rewrites virtual-key shaped strings:

```alloy
stage.replace {
  expression = "(sk[-_][A-Za-z0-9_-]+)"
  replace    = "[REDACTED]"
}
```

The parentheses are load-bearing: Alloy replaces the expression's capture
groups, not the whole match, so an uncaptured pattern is a silent no-op.
`scripts/observability/check-redaction.sh` extracts the expression from the
rendered chart, faults on a pattern without a spanning capture group, and
applies it to fixtures that check both the redacted key and the untouched rest
of the line.

Redaction only covers strings shaped like a virtual key, and only in logs. It
cannot cover a secret that reaches a log line in another form, and it cannot
undo a secret a user pastes into a prompt: the model echoes the secret into its
completion, the sandbox prints that completion, and the line is stored with the
secret in the clear. The same happens to a secret an agent reads from a file or
prints from a tool. Treat Loki as a place where anything a run printed is
visible, and keep secrets out of prompts and tool output.

Query logs by pod or namespace in Grafana's Explore view, for example:

```logql
{namespace="control-plane", pod=~"run-.*"}
```

The acceptance deletes a run's sandbox pod when it finishes, so this query is
the way to read a run's output after the fact; the lines stay in Loki for the
72h retention period, or until `make observability-down` deletes the volume.

### RBAC

Alloy's ClusterRole is allowed to get, list, and watch pods, namespaces,
services, endpoints, endpointslices, ingresses, nodes, nodes/pods, and
nodes/metrics. It cannot read Secrets or container logs through the API:
`scripts/observability/check-rbac.sh` fails `make observability-verify` if
either a `secrets` or a `pods/log` rule appears in the rendered chart. Alloy's
Kubernetes discovery opens informers for services, endpoints, endpointslices,
and ingresses as well as pods; without those permissions it discovers no pod at
all and silently ships nothing.

## Verify

```sh
make observability-verify   # no cluster: lint, render, dashboard JSON, RBAC, redaction fixtures
make observability-log-check  # needs the release: writes a fixture key to a pod, reads Loki
```

`make observability-verify` runs `helm lint` with and without the local values,
renders the chart, parses all eight dashboards, asserts the rendered Alloy
ClusterRole has neither a `secrets` nor a `pods/log` rule, and runs the
redaction fixtures against the rendered expression.

`make observability-log-check` creates a short-lived pod in `control-plane`,
writes a fixture key and a normal line to its stdout, waits for Loki to store
both, and asserts the key arrived as `[REDACTED]` with the rest of the line
intact. It removes the pod afterwards. This is the end-to-end proof that the
pipeline works; the fixture test alone cannot catch a broken discovery or push.

`make verify` and `make acceptance` do not resolve, lint, or install this chart.
`make acceptance` passes with the stack absent and with it installed.

## Footprint

Measured on the Colima k3s profile (6 CPU, 12 GiB) with the platform stack
running and the observability release a minute old (Prometheus and Loki still
ingesting, Alloy replaying log files):

| Component | Memory (working set) | Limit |
| --- | --- | --- |
| Grafana | 462Mi, 617Mi pod total with both sidecars | 512Mi (Grafana container) |
| Prometheus | 429Mi | 1Gi |
| Loki | 269Mi, plus 70Mi for the rules sidecar | 512Mi |
| Alloy | 191Mi while replaying logs, 102Mi steady | 192Mi |
| Tempo (platform release) | 137–452Mi across repeated five-query runs (379Mi and 236Mi at `33a95ac`) | 1Gi |
| kube-state-metrics | 18Mi | 256Mi |
| Prometheus operator | 18Mi | 256Mi |
| node-exporter | 10Mi | 128Mi |

`make observability` returns in about 12s; with images already cached, all
pods reach Ready about 55s from the start of the install. Node memory moves
from 8,092Mi (67%) before the install to 8,831Mi (73%) after, roughly +740Mi.
Seventeen targets are up and about 29k series are active; Prometheus's head
holds more until compaction drops series that no longer exist.

Two 4Gi volumes are bound while this release is installed: Prometheus and Loki.
Tempo adds a third 4Gi volume, in the `control-plane` namespace, for as long as
the platform release is installed. All three are `local-path` claims, so the data
survives pod restarts but not `colima delete`. `make observability-down` deletes
the namespace, so Prometheus and Loki volumes and their data go with it; Loki's
StatefulSet additionally sets `persistentVolumeClaimRetentionPolicy:
whenDeleted: Delete`, so its claim also disappears if the StatefulSet alone is
removed. Tempo's claim goes with the platform release's namespace or its PVC.

The Tempo figure is from `kubectl top` on a fresh pod at the current limits
(`500m`/`1Gi`), with five runs of the dashboard's exact default query (limit 20
traces, 10 spans per trace) and zero restarts. Repeated five-query runs observed
`137Mi` to `452Mi`; the two passes at `33a95ac` read `379Mi` and `236Mi`.
The earlier `512Mi` limit was too small: the same dashboard's then-default
100-trace page with full prompt and completion text OOM-killed the container
(exit 137) after five restarts. The panel is bounded and the limit is doubled;
acceptance check 6 reruns that default query five times and fails if the restart
count moves or the last termination says `OOMKilled`.

## Limits

- Single replica everywhere, no sharding, and no Alertmanager. The stack is for
  looking at the local platform, not for paging anyone.
- Prometheus keeps 72h or 3GiB, whichever comes first; Loki keeps 72h. Older
  data is compacted away.
- Tempo cuts a block every minute (`tempo.tempo.ingester.max_block_duration:
  1m` in `deploy/values-local.yaml`). Search reads complete blocks, so the
  default 30m block could hide a fresh run from a TraceQL search while its
  trace-by-id read already worked; one minute keeps acceptance and dashboard
  searches timely. The local profile accepts roughly 1,440 blocks a day instead
  of 48 and the extra compaction work; the base chart leaves Tempo's 30m
  default, and retention stays `72h`.
- The API server, controller manager, scheduler, etcd, kube-proxy, and CoreDNS
  scrapers are off to keep node memory and the series count down. Cluster
  control-plane health comes from `up` and node-exporter only.
- The collector's `:8889` endpoint is a Prometheus exporter for OTLP metrics.
  No pipeline sends OTLP metrics today, so the endpoint only answers `up`; its
  panel says so.
- LiteLLM metrics are off; per-model and per-run spend come from LiteLLM's
  `/key/info` and spend log. A run's model, tokens, prompt, and completion are
  in its Tempo trace; the spend dashboard links to the generations dashboard,
  whose `Trace ID` variable takes the id from the run response or its card.
- Log redaction matches virtual-key shapes only. A secret a user puts in a
  prompt comes back in the completion, and the sandbox's log line keeps it in
  the clear; see [Logs](#logs).
- The control-plane target is the host gateway, so a run created on the host is
  scraped every 15s (the other ServiceMonitors use 30s). A run shorter than one
  scrape still appears in the counters, but a `rate()` panel needs a second
  sample.
- The run dashboards show counts and durations, not run ids. Trace lookup by
  run id goes through the run response's `trace_id` (stub-model runs), the card
  link, and Grafana's Tempo datasource; log lookup goes through Loki.
- Alloy keeps its read positions in the pod's `/tmp`, so a DaemonSet restart
  re-reads the log files from the beginning. Expect duplicate entries for
  lines written before the restart; Loki's 72h retention bounds how far back
  that goes.
