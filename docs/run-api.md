# Run API

The run API is one vertical slice from `POST /v1/runs` to a terminal run. The
normal path ends with the virtual key gone; the one exception, a control-plane
restart that loses the in-memory key record, is stated under
[Retention, scale, and durability](#retention-scale-and-durability). The
contract is `api/openapi/control-plane.yaml`; this document records how the
implementation behaves where the contract leaves a choice to the platform.

## Lifecycle

The run workflow is the only writer of `Run.status`. The HTTP handler creates
the record and starts the workflow; it never writes a transition. A read
projects the workflow's `run` query, so `GET` needs no database.

| Status | Meaning |
| --- | --- |
| `pending` | The run record exists; the workflow is creating the Sandbox. |
| `running` | The Sandbox reported `Ready=True`. |
| `succeeded` | The pod exited successfully (`Finished=True`, reason `PodSucceeded`). |
| `failed` | The pod failed, the Sandbox disappeared before a terminal condition, or the Sandbox could not be created or watched. |
| `budget_exhausted` | The pod failed and LiteLLM reports spend at or above `max_budget`. |
| `canceled` | Cancellation was requested, or the Sandbox was suspended. |

The workflow records `pending`, then `running`, then the terminal state.
Budget exhaustion is classified before the terminal write, so a client sees
`budget_exhausted` rather than a transient `failed`.

## Workflow

The Temporal workflow ID is the run ID. Its memo carries `pod_name` and
`budget_usd`; the `run` query returns the full run view, including the status
sequence, for diagnostics.

```text
RunWorkflow(ctx, in)
  set query "run"
  status = pending
  CreateRun(ref)          # read key, sign claims, create Secret + Sandbox
  WaitReady(ref)          # one activity, polls every 2s, heartbeats
  status = running
  AwaitFinished(ref)      # one activity, polls every 2s, heartbeats
  status = terminal
  defer on a disconnected context:
    CancelRun(ref)        # canceled runs only; best effort
    RevokeKey(run id)     # retries until the key is gone
```

The two watch activities poll the runtime adapter's `Status` every two
seconds and record a heartbeat on every poll. The adapter's condition mapping
(`Finished`, then `Suspended`, then `Ready`) stays the single source of truth;
an informer would duplicate it and pull client-go into the workflow package.
Because the loop is inside one activity per phase, workflow history stays at
two activity pairs regardless of run length. A worker restart retries the
activity and it re-watches from the current Sandbox state.

`CreateRun` is one attempt, not a retrying activity: the adapter's create is
not idempotent at the API-server level, and a retry could leave a second
Sandbox. A failed create ends the run `failed` and the deferred revoke still
runs.

## Key handling

`POST /v1/runs` mints the virtual key before starting the workflow, because
the key is returned exactly once in the 201 response. If the workflow cannot be
started, the handler revokes that key inline and answers 500. Once the key is
gone it discards the run and its idempotency record, so a retry with the same
`Idempotency-Key` starts a fresh run instead of replaying one that no workflow
will finish. If the inline revoke fails, the record stays for a later
reconciler rather than disappearing with the key.

The key is never put in workflow input, activity arguments, or history. The
activities read it from the run store by run id in the control-plane process.
`RevokeKey` calls the same idempotent delete as
`POST /v1/internal/runs/{run_id}/revoke`, on a disconnected context after
cancellation, with no attempt limit for transient failures. A missing key
record is a non-retryable error: the workflow ends instead of retrying for the
retention window. The revoke endpoint never writes run state.

## Budget

LiteLLM is configured with `budget_exceeded_status_code: 429`, but run state
does not depend on an HTTP code. When a run fails, `ClassifyBudget` reads
`GET /key/info` for the key, waits for spend accounting to settle (about one
second), reads once more if the first value is below the cap, and compares
`spend` with `max_budget` (falling back to the request's `budget_usd` when the
key has no cap). A run that exhausted its budget ends `budget_exhausted`.

## Runner

`deploy/templates/sandboxtemplate.yaml` renders a shell runner, not a general
agent. The pod performs one real chat completion through agentgateway with only
the mounted virtual key, emits one OTLP span for that call, then sleeps for the
template's `runSeconds` (default 20s) so the status walk can observe `running`.
The adapter owns every per-run value the runner uses; the template itself holds
no credential and no run identifier.

The adapter injects:

| Env | Source | Use |
| --- | --- | --- |
| `OPENAI_API_KEY` | `run-<id>` Secret, `secretKeyRef` | The run's virtual key. |
| `AGENTO_CLAIMS_JWT` | `run-<id>` Secret, `secretKeyRef` | Short-lived claims token; not validated by the gateway in this slice. |
| `OPENAI_BASE_URL` | adapter literal from `GATEWAY_URL` | agentgateway's OpenAI-compatible base. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | adapter literal from `AGENT_OTEL_EXPORTER_OTLP_ENDPOINT` | Collector OTLP/HTTP base. |
| `OTEL_RESOURCE_ATTRIBUTES` | adapter, URL-encoded | The four run identifiers plus the key alias, for any OTel-instrumented runner. |
| `AGENTO_OTEL_RESOURCE` | adapter, OTLP/JSON | Resource attributes as the `attributes` array the shell posts. |
| `AGENTO_OTEL_SPAN_ATTRS` | adapter, OTLP/JSON | Span attributes (operation, model, run id) as array contents, so the shell appends only integer usage values. |
| `AGENTO_MODEL` | adapter, from the run request | The model the pod asks the gateway for. |

The two OTLP/JSON values are built by the adapter with `encoding/json`, so an
identifier or model name cannot break or inject into the payload. The image is
`busybox:1.36`, already on the node; its `wget` sends the POST and its `od`
reads `/dev/urandom` for the hex trace and span ids. The runner:

```sh
trace_id="$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
span_id="$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
response="$(wget -q -O - \
  --header="Authorization: Bearer ${OPENAI_API_KEY}" \
  --header="Content-Type: application/json" \
  --header="traceparent: 00-${trace_id}-${span_id}-01" \
  --post-data="${payload}" \
  "${OPENAI_BASE_URL}/chat/completions")"
# then: one span named agento.run, kind CLIENT, with the model, the run id,
# and the usage the completion reported, posted to ${OTEL_EXPORTER_OTLP_ENDPOINT}/v1/traces
```

The span is the trace root. Its `traceparent` travels to agentgateway and on to
LiteLLM, whose FastAPI instrumentation continues the same trace, so the run's
trace holds both the pod's `agento.run` span and LiteLLM's `chat`/`route`/
`POST /v1/chat/completions` spans carrying the key alias. Export is best
effort: a Collector outage logs `agento-run-span: failed` and does not fail the
run, and the acceptance fails if the span never arrives. The pod never receives
an upstream provider key, the response line is printed, the key is not, and the
shell does not use `set -x`.

The claims JWT is mounted but not validated by the gateway in this slice; the
gateway accepts LiteLLM's virtual key on the `Authorization` header. A real
agent runner that emits richer `gen_ai.*` spans replaces this shell in a later
phase; it would consume the same adapter-injected contract.

## End-to-end acceptance

`make acceptance` runs `scripts/acceptance/run-slice.sh`. The script is the
proof, not a test double: it starts its own host control plane on `:18080`
against the in-cluster LiteLLM and Temporal, creates a run, and records what it
observed. It is re-runnable on a cluster where `make telemetry-install` already
ran.

Preflight:

- `make telemetry-prereqs` (Gateway API and agentgateway CRDs, cert-manager,
  ClickHouse operator).
- `make telemetry-install` (the umbrella; two Helm passes because Temporal's
  pre-upgrade hook reads the LiteLLM database Secret). It creates the four
  Secrets the stack mounts through `scripts/dev/bootstrap-secrets.sh`; the
  first run needs `DEEPSEEK_API_KEY` (from the environment or
  `dev/.env.local`), and later runs keep the existing Secrets.
- Wait for LiteLLM, Langfuse web/worker, the Collector, Temporal, agentgateway,
  and ClickHouse.
- Assert that Langfuse accepts the `langfuse-init` API pair
  (`GET /api/public/projects`) before any run starts. A persisted Langfuse
  database with recreated keys leaves every pod healthy and breaks trace export
  with a 401, which this check turns into a preflight failure.
- Port-forward LiteLLM, Temporal, and Langfuse on free local ports. The
  in-cluster LiteLLM is the one agentgateway uses; the optional compose proxy
  on port 4000 is not involved.

The six checks, in order:

| # | Result | What the script records |
| --- | --- | --- |
| 1 | Create returns a key, a replay is stable, reads hide it | `201` with `sk-` key; replay `201` with the same `id`; `GET` has no `key` field; `Location` |
| 2 | One Ready Sandbox, env from the run Secret, no provider key | `Ready=True`; `OPENAI_API_KEY`/`AGENTO_CLAIMS_JWT` refs; adapter-injected telemetry env; pod spec search for provider key names |
| 3 | The pod log shows a completion through the gateway | `agento-run: calling http://agentgateway...`; completion content, model, token usage; the trace and span ids the pod announced; `agento-run-span:` |
| 4 | `GET` walked `pending → running → succeeded` | status timeline, `pod_name`, null `error` |
| 5 | The key is gone and a second revoke returns 204 | first and second revoke `204`; `/key/info` `status=deleted`; `/v1/models` `401` |
| 6 | The run's own trace is sliceable by five dimensions; a fake key reads `[REDACTED]` | run span name and trace id, the four resource dimensions, the key alias, the model, usage tokens, LiteLLM spans in the same trace, and the Langfuse v2 five-dimension match; then a synthetic fake-key span read back with `[REDACTED]` |

The script writes `ledger/evidence/acceptance-<timestamp>.md` with the observed
values, not only `PASS`, and exits non-zero if any check fails. It never writes
the run key to the evidence: the evidence records the alias and a key shape
(`sk-` prefix and length).

Check 6 has two parts, and they use two different traces on purpose:

- **The run's own trace.** The run pod emits an `agento.run` span with the four
  run identifiers, the key alias, the model, the run id, and the usage it read
  from the completion. The check queries ClickHouse for that span by the key
  alias, asserts the trace id equals the one the pod logged, and asserts every
  dimension and the usage. It then counts LiteLLM spans in the same trace that
  carry the alias, which only holds if the runner's `traceparent` survived
  agentgateway. Finally it asks Langfuse's v2 observations API for the trace
  under the promise's five dimensions: workspace, project, agent, model (a span
  attribute, `attributes.gen_ai.request.model`), and key alias. `spec` is
  recorded in ClickHouse but is not one of the promise's five.
- **The redaction clause.** A synthetic span in its own trace, emitted through
  `scripts/dev/emit-span.sh` and the in-cluster Collector, carries a fake `sk-`
  value in `gen_ai.prompt`, `gen_ai.completion`, and `mcp.tool.arguments`. The
  check asserts ClickHouse stored `[REDACTED]` and that the fake key is absent.
  The synthetic trace is explicitly compared against the run's trace so the
  redaction proof cannot be mistaken for the run-attribution proof.

Prompt and completion bodies are not recorded for the run's own span; the
runner does not emit them and LiteLLM's spans do not carry them. The redaction
boundary is documented in `ledger/evidence/phase6-telemetry.md`.

## Retention, scale, and durability

These are the slice's real limits, not placeholders:

- **Temporal retention is three days.** The run workflow is the record; after
  the retention window the query target is gone and `GET /v1/runs/{id}`
  answers 404. Extend retention before relying on older runs.
- **`control-plane.replicaCount` is 1.** The run store (records, virtual keys,
  and idempotency outcomes) is in memory, and the workflow worker runs in the
  same process (`WORKFLOW_WORKER=true`). More than one replica would split
  those maps and break both idempotent replay and revocation.
- **A restart before a run reaches terminal loses the key record.** The
  workflow survives in Temporal, and `GET` keeps projecting it while the
  workflow exists because the query carries the run fields. The in-memory
  store does not survive: the virtual key and the idempotency outcome are gone.
  If the restart lands before `CreateRun`, the activity cannot read the key,
  fails non-retryably, and the run ends `failed` with the key never handed to a
  pod; the key stays live in LiteLLM until its TTL expires. If the pod already
  started, the watch continues, but the terminal `ClassifyBudget`/`RevokeKey`
  cannot read the key, the revoke activity fails non-retryably, and the key
  stays live until its TTL. `GET` answers 404 only once the workflow itself is
  gone (terminal plus retention, or terminated), not because the restart
  removed the projection. This is the one case where "the key is always
  revoked" does not hold. The mitigation is a durable store shared by the
  handler and the worker (a later phase), or a reconciler that deletes `run-*`
  keys with no live Temporal execution. The slice deliberately has neither.

After a restart, `GET` still reports a run because Temporal holds it, while
`POST /v1/internal/runs/{id}/revoke` answers 404 `run not found` for the same
id: the endpoint can no longer find the key record, not the run. The key itself
stays live in LiteLLM until its TTL expires.

## Configuration

The control plane reads:

| Variable | Default | Purpose |
| --- | --- | --- |
| `PORT` | `8080` | HTTP listen port. Acceptance starts its own process on `:18080`. |
| `LITELLM_URL` | empty | LiteLLM base URL. Empty keeps the key client stubbed; the chart uses `http://litellm:4000` in-cluster. |
| `RUN_KEY_TTL` | `24h` | Key lifetime when a run sets no `timeout_seconds`. A run's `timeout_seconds` wins. |
| `RUNTIME_MODE` | `sandbox` | Runtime adapter. `kagent` is accepted by parsing but not implemented. |
| `SANDBOX_NAMESPACE` | `control-plane` | Namespace for the run Sandbox and its Secret. |
| `SANDBOX_TEMPLATE` | `agent-run` | SandboxTemplate blueprint for a run. |
| `GATEWAY_URL` | `http://agentgateway.agentgateway-system.svc/v1` | Injected into the pod as `OPENAI_BASE_URL`. |
| `AGENT_OTEL_EXPORTER_OTLP_ENDPOINT` | `http://agento-otel-collector.control-plane.svc:4318` | Injected into the pod as `OTEL_EXPORTER_OTLP_ENDPOINT`. |
| `TEMPORAL_HOSTPORT` | `localhost:7233` | Temporal frontend. In-cluster: `temporal-frontend:7233`. |
| `TEMPORAL_NAMESPACE` | `default` | Temporal namespace. |
| `TEMPORAL_TASK_QUEUE` | `agento-runs` | Queue shared by the starter and worker. |
| `WORKFLOW_WORKER` | `false` | Start the worker in this process. The chart sets it to `true`. |

The chart also sets `OTEL_EXPORTER_OTLP_ENDPOINT` and
`TELEMETRY_ALLOW_UNSCRUBBED` in the control-plane ConfigMap. The current
control plane emits no telemetry of its own and reads neither; the keys are
reserved for that exporter. Scrubbing is enforced by the Collector on every
agent span, so the acceptance does not depend on an application-side switch.

The chart exposes the Temporal values as `control-plane.temporal.hostPort`,
`control-plane.temporal.namespace`, `control-plane.temporal.taskQueue`, and
`control-plane.temporal.worker`. It renders the LiteLLM URL, key TTL, run
runtime, gateway, and agent telemetry endpoints into the control-plane
ConfigMap, which the Deployment consumes with `envFrom`. `docs/secrets.md`
lists the credential keys; the `agento-control-plane` Secret supplies the
master key, the internal token, and the dev bearer token.
