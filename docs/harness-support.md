# Harness support

A harness is the agent program that runs inside the per-run pod: the thing that
reads a prompt, calls tools, and talks to a model. The platform can host several
harnesses in principle, because the runtime seam is harness-neutral. The
shipped catalogue runs a shell runner; a workspace may pin its own digest-pinned
image in `runtime.yaml`, whose entrypoint then replaces the shell for that
workspace. There is still no per-run selector: the contract has no `harness`
field, and the injected environment is OpenAI-shaped. Another harness needs
either a wrapper entrypoint inside the image or the contract and adapter change
sketched below.

This document separates the three layers, records what is already neutral, gives
a per-harness matrix, and sketches the delta that would make a harness
selectable per run. Every external claim about a harness carries a verification
marker. The markers are `[Vn]` for verified and `[Un]` for unverified; the
sources and the unverified gaps are in
[Verification status](#verification-status).

Line numbers were checked against the tree on 2026-12-11. Two files are being
edited in parallel while this document is written:
`deploy/templates/sandboxtemplate.yaml` and `scripts/acceptance/run-slice.sh`.
Their line numbers may move. The references are still to their current shape,
and the surrounding comments describe the same content.

## What a harness is here, and where the seam is

The control plane owns run identity, the LiteLLM virtual key, the claims JWT,
the `Sandbox`, and the workflow that watches the `Sandbox` to a terminal state.
The runtime is the Kubernetes object model that hosts the pod: agent-sandbox in
v1, with kagent accepted by the configuration parser but unimplemented
(`internal/sandbox/sandbox.go:6-14`, `architecture_decision_records_adrs.md:45-49`).
The harness is the program inside that pod.

The control plane talks to the runtime through `AgentRun`
(`internal/sandbox/agentrun.go:17-30`). `RunRequest`
(`internal/sandbox/agentrun.go:40-62`) carries the run id, namespace, image
override, Secret name, key, claims, model, key alias, attribution attributes,
and timeout. `runtime.mode` selects which adapter implements that interface.

That is a runtime seam, not a harness seam. `runtime.mode = sandbox` or
`kagent` chooses how a pod is created; it says nothing about what runs inside
the pod. A kagent adapter would still need to decide which harness image and
command to run. The harness is currently a property of the `SandboxTemplate`
blueprint, and the adapter copies that blueprint into every `Sandbox`
(`internal/sandbox/k8s/template.go:24`). One template means one default harness
for every run; a workspace's `runtime.yaml` image overrides the command for that
workspace.

```text
POST /v1/runs -> control plane -> AgentRun (runtime seam) -> Sandbox
                                                              |
                                                              v
                                                    pod -> harness -> agentgateway -> LiteLLM -> model
```

## What is already harness-neutral

The following properties do not depend on which program runs in the pod. They
are the reasons a second harness is a contract and packaging problem, not a
rewrite of the run lifecycle.

**One pod per run.** `Adapter.Create` names the `Sandbox` and its pod
`run-<id>` (`Adapter.Create`, `internal/sandbox/k8s/adapter.go:152-252`; name
assigned at `:172`). The template sets
`restartPolicy: Never` (`deploy/templates/sandboxtemplate.yaml:33`), so a
crashing harness is observed as a terminal run rather than restarted forever.
The workflow watches the `Sandbox`, not a process inside it
(`internal/workflow/activities.go:94-150`).

**The per-run Secret.** The adapter writes the virtual key and claims JWT into
a Secret before the pod exists, then attaches the Secret to the `Sandbox` with
an owner reference (`internal/sandbox/k8s/adapter.go:190-205`,
`internal/sandbox/k8s/adapter.go:232-249`). The pod reads both through
`secretKeyRef` (`internal/sandbox/k8s/adapter.go:341-352`). The harness never
receives a provider key.

**The four attribution dimensions as resource attributes.** The adapter emits
`org.workspace_id`, `app.project_id`, `app.spec_id`, and `gen_ai.agent.name`,
plus `user_api_key_alias`, as `OTEL_RESOURCE_ATTRIBUTES`
(`internal/sandbox/k8s/adapter.go:353-373`) and as the OTLP/JSON resource
(`internal/sandbox/k8s/adapter.go:447-461`). A harness that reads
`OTEL_RESOURCE_ATTRIBUTES` inherits the same dimensions; whether a given harness
does so is part of the matrix below. The adapter also puts them on pod labels
(`internal/sandbox/k8s/adapter.go:481-499`).

**The gateway endpoint.** The adapter injects the gateway base as
`OPENAI_BASE_URL` (`internal/sandbox/k8s/adapter.go:34-35`,
`internal/sandbox/k8s/adapter.go:337-340`). The HTTPRoute matches the `/v1`
prefix and sends it to LiteLLM (`deploy/templates/gateway.yaml:40-60`, prefix at
`deploy/templates/gateway.yaml:54-55`). A prefix match carries every `/v1/...`
path, so the gateway does not itself choose a harness API shape.

**Terminal state from the pod's exit.** The adapter reads the `Sandbox`'s
`Finished` condition, whose reason is `PodSucceeded` or `PodFailed`, and maps it
to `succeeded` or `failed` (`internal/sandbox/k8s/conditions.go:24-60`). A
harness that exits successfully is `succeeded`; any other exit is `failed`
(`docs/run-api.md:16-23`). The harness does not need to speak a platform
protocol to finish.

**The image is set by the factory, not by the request.** The adapter overrides
the template's agent container image from the resolved agent. The image is the
bundle's digest-pinned image from `factory/catalog.yaml`, or the one the
workspace pins for that bundle in `factory/runtime.yaml`; the shipped
`stub-shell` bundle pins `busybox` by digest. A per-request `RunCreate.image` is
not accepted.

**A team image runs its own entrypoint.** When `runtime.yaml` supplied the
image, the adapter omits the template's `command` and `args`, so the image's
`ENTRYPOINT` is the harness. A catalogue image keeps the template's shell
runner. In both cases the pod gets writable `/tmp` and `$HOME` from `emptyDir`s
while the root filesystem stays read-only.

**Skills and MCP are mounted, never embedded.** A workspace with skill content
has an immutable ConfigMap named by its snapshot; the adapter mounts it
read-only at `/skills` and sets `AGENTARCH_SKILLS_DIR=/skills`, while `AGENTARCH_SKILLS`
keeps the names. MCP servers declared in `mcp.yaml` are rendered into
`mcp.json` in the per-run Secret, mounted read-only at `/run/secrets` and named
by `AGENTARCH_MCP_CONFIG`; the credential never becomes an environment value. If a
workspace has no skill content or MCP servers, neither mount is added.

## What is fixed today

**No selector in `RunCreate`.** The schema allows `workspace_id`, `project_id`,
`spec_id`, `agent`, `model`, `budget_usd`, and `timeout_seconds`, and sets
`additionalProperties: false` (`api/openapi/control-plane.yaml:273-315`). The
handler mirrors that struct and rejects unknown fields
(`internal/httpapi/runs.go:36-45`, `internal/httpapi/runs.go:174-180`). Sending a
`harness` field today is a `422`, before any runtime choice is made. `agent`
selects the workspace's definition and `spec_id` is an attribution identifier
(`resolveAgent`, `internal/httpapi/runs.go:89-127`).

**The catalogue template's shell command.** For a catalogue image the template
runs an inline shell script that performs one chat completion and posts one
OTLP span. It is a stub, not a harness. A team that needs a real harness pins
its own digest-pinned image in `runtime.yaml`; the adapter then omits this
command and the image's entrypoint runs.

**The OpenAI-shaped environment contract.** The adapter injects
`OPENAI_BASE_URL`, `OPENAI_API_KEY`, `AGENTARCH_CLAIMS_JWT`,
`OTEL_RESOURCE_ATTRIBUTES`, `AGENTARCH_OTEL_RESOURCE`, `AGENTARCH_OTEL_SPAN_ATTRS`,
`AGENTARCH_MODEL`, and `OTEL_EXPORTER_OTLP_ENDPOINT`
(`internal/sandbox/k8s/adapter.go:34-48`,
`internal/sandbox/k8s/adapter.go:334-387`). The names `OPENAI_*` are literal,
not a generic gateway contract. A harness that reads `ANTHROPIC_*`,
`CODEX_HOME`, or a config file gets none of what it expects, even though the
underlying gateway and key would work.

**`RunCreate.model` is a bare string that scopes the key.** The handler mints a
key with `Models: []string{run.Model}` (`internal/httpapi/runs.go:298-303`;
the request type is at `internal/litellm/litellm.go:28-42`). One run gets one
model. A harness that makes auxiliary model calls, such as a small model for
titles or background work, is rejected by the key unless that model is the same
string.

**The documented limits still apply.** Two limits in
`docs/run-api.md` constrain any harness design. The run's own span records no
prompt or completion bodies (`docs/run-api.md:360-362`), so a harness that emits
prompt-level spans either has them redacted by the Collector or changes the
documented telemetry boundary. The run store is in memory and
`control-plane.replicaCount` is 1 (`docs/run-api.md:381-384`), so a harness
selector must travel on the run record and in the workflow input; it cannot
assume a durable store. A control-plane restart before `CreateRun` still loses
the key record (`docs/run-api.md:385-391`), and the selector does not change
that.

## Per-harness matrix

The markers are `[Vn]` for a verified external claim (source in
[Verification status](#verification-status)) and `[Un]` for an unverified one.
Internal claims cite the repository instead. "Config file" means the harness
needs more than environment variables to point at the gateway.

| | Claude Code | Codex CLI | opencode | Custom OpenAI-compatible |
| --- | --- | --- | --- | --- |
| Auth env | `ANTHROPIC_BASE_URL`, and either `ANTHROPIC_AUTH_TOKEN` (`Authorization: Bearer`) or `ANTHROPIC_API_KEY` (`x-api-key`) `[V1]` `[V2]` | `env_key` names an environment variable for the credential `[V5]` `[V6]`; the variable itself is chosen by the operator, so `OPENAI_API_KEY` is usable but not a fixed contract | Provider `env` lists the credential variables `[V7]`; LiteLLM mode also reads `LITELLM_API_KEY` or `LITELLM_PROXY_API_KEY` `[V7]` | Whatever the image reads; today `OPENAI_API_KEY` (`internal/sandbox/k8s/adapter.go:342-346`) |
| API shape | Anthropic Messages, `POST {base}/v1/messages` `[V1]` `[V2]` | OpenAI Responses; `wire_api = "responses"` is the only supported value `[V4]` | Selectable by provider package, including `@opencode/ai/providers/openai-compatible` and `@opencode/ai/providers/anthropic-compatible` `[V7]` | Project's choice; the current shell uses `POST {OPENAI_BASE_URL}/chat/completions` (`deploy/templates/sandboxtemplate.yaml:69-79`) |
| Config file needed | No; environment variables alone configure the gateway `[V1]` `[V2]` | Yes; `~/.codex/config.toml` with `[model_providers.<id>]` `[V4]` `[V5]` `[V6]` | Yes; `opencode.json(c)` with a `providers` entry `[V7]` `[V8]` | No, unless the wrapper wants one |
| Model naming | `ANTHROPIC_MODEL`, plus default/opus/sonnet/haiku aliases; a background haiku-class model still runs when a main model is pinned `[V1]` | `model` plus `model_provider`; a custom alias may need model-catalog metadata `[V5]` `[V6]` | `provider/model`; `models.<id>.modelID` is the id sent upstream `[V7]` | Reads `AGENTARCH_MODEL` today (`internal/sandbox/k8s/adapter.go:365-368`) |
| Telemetry | OTel metrics, log events, and beta spans; `claude_code.interaction` and `claude_code.llm_request` spans are prompt-level; prompt text is redacted unless gated `[V3]` | OTel log events and metrics through `[otel]`; prompt content is redacted unless `otel.log_user_prompt` `[V5]`; span export is unverified `[U3]` | Native OTel is unverified `[U2]`; community plugins exist `[U2]` | The current shell emits one synthetic span with the four dimensions (`deploy/templates/sandboxtemplate.yaml:88-98`) |
| Isolation conflicts | Writes user state; by default sends nonessential traffic outside the gateway unless disabled `[V1]` `[V2]`; needs a writable home `[U4]` | Writes `~/.codex` and SQLite state; sends analytics to OpenAI unless disabled `[V5]`; needs a writable home `[U4]` | Starts a shared background server by default; `--standalone` avoids it `[V9]`; default permission is `ask` when no rule matches `[V10]` | None beyond the current shell |

### Claude Code

Claude Code is the only one of the four that a gateway can configure with
environment variables alone. The official gateway page sets
`ANTHROPIC_BASE_URL` and one credential variable, then verifies the connection
with `POST $ANTHROPIC_BASE_URL/v1/messages` `[V1]` `[V2]`. It therefore fits
`RunRequest`'s "inject env, start the pod" shape better than the two harnesses
that need a config file.

The mismatch is the API shape and the `ANTHROPIC_*` names. The platform injects
`OPENAI_BASE_URL` with a `/v1` suffix. Claude Code appends `/v1/messages` to the
base, so a wrapper must either strip the `/v1` suffix or point
`ANTHROPIC_BASE_URL` at the host. The key is already a LiteLLM virtual key, and
LiteLLM 1.110.4 registers `POST /v1/messages` `[V11]`, so the gateway side
exists; only the environment mapping is missing.

Two details matter for a pod. First, Claude Code can make background calls to a
haiku-class model even when a main model is pinned `[V1]`. A wrapper should set
`ANTHROPIC_DEFAULT_HAIKU_MODEL` to the same model the run is scoped to, or the
key must include the auxiliary model. Second, Claude Code enriches what it
sends with prompt-level spans, but it does not send `traceparent` to a custom
`ANTHROPIC_BASE_URL` unless `CLAUDE_CODE_PROPAGATE_TRACEPARENT=1` is set `[V3]`.
Without that flag the pod's spans do not join LiteLLM's spans in the same trace.

### Codex CLI

Codex connects to a custom gateway through `~/.codex/config.toml`:
`model`, `model_provider`, and a `[model_providers.<id>]` table with `base_url`,
an authentication field, and `wire_api` `[V4]` `[V5]` `[V6]`. The official
reference states that `wire_api` accepts only `responses` `[V4]`. That is a
different shape from both OpenAI chat completions and Anthropic Messages, and
it is the sharper outlier than Claude Code's Anthropic shape.

The credential field is `env_key`, which names an environment variable rather
than holding the secret `[V5]` `[V6]`. A wrapper can therefore write a static
`config.toml` that points `env_key` at `OPENAI_API_KEY`, and the adapter's
existing Secret reference supplies the value. The file still has to exist, and
because the pod has `readOnlyRootFilesystem: true`
(`deploy/templates/sandboxtemplate.yaml:102`), it must be written into an
`emptyDir` mounted at `CODEX_HOME`, or baked into the image at build time.

Codex emits OTel log events and metrics when `[otel]` is configured `[V5]`.
That configuration is TOML, not an environment variable, so telemetry for Codex
is part of the per-harness config file, not the adapter's env alone.

### opencode

opencode is configured by `opencode.json` or `opencode.jsonc`, with a
`providers` object keyed by provider id `[V7]` `[V8]`. A custom provider names
an `env` array for the credential, a runtime `package`, `settings.baseURL`, and
a `models` map `[V7]`. The package list includes both an OpenAI-compatible and
an Anthropic-compatible runtime `[V7]`, so opencode can follow either API shape.
That flexibility makes it the least sensitive to the gateway's shape and the
most sensitive to config-file handling.

The CLI has a non-interactive form, `opencode run "<prompt>"` `[V9]`. By default
it discovers or starts one shared background server per user; `--standalone`
runs a private server `[V9]`. In a one-pod-per-run design, `--standalone` is the
right default, otherwise the harness assumes a user-scoped service that does not
exist.

Native OpenTelemetry support is not established. The official providers, config,
and CLI pages fetched for this document do not document an OTel exporter; the
material found is community plugins `[U2]`. Treat opencode as a harness that
needs the synthetic span until its own telemetry is verified.

### A custom OpenAI-compatible harness

This one works today with no control-plane change. Build an image whose
entrypoint reads `OPENAI_BASE_URL`, `OPENAI_API_KEY`, and `AGENTARCH_MODEL`,
performs its work, and exits, then pin it per bundle in the workspace's
`runtime.yaml`; the adapter drops the template's command and runs the
entrypoint. The current shell is the reference
(`deploy/templates/sandboxtemplate.yaml:58-99`). It already proves the whole
path: the virtual key reaches the gateway, the model call completes, the span is
exported, and the exit code becomes the run's terminal state.

The cost is that the choice is per workspace and bundle, not per run. Changing
`runtime.yaml` and publishing a version changes the next run in that workspace;
a per-run choice needs the selector and the template lookup described below.

The same trick, a wrapper entrypoint inside the image, is the bridge for the
other three. The wrapper can map `OPENAI_BASE_URL` and `OPENAI_API_KEY` to the
harness's variables, write the config file into a writable `HOME`, and exec the
harness. That is an image change and a `runtime.yaml` digest, not a contract
change or control-plane code, and it is the shortest path to running a real
harness before the selector exists.

## The change that would make a harness selectable per run

This is a design sketch, not an implementation. The shape below keeps the
existing neutral properties and adds selection in four places.

### 1. A contract field, and the version bump it forces

Add an optional `harness` to `RunCreate` with a default that preserves current
callers:

```yaml
harness:
  type: string
  enum: [shell, claude-code, codex, opencode]
  default: shell
  description: Agent program the pod runs. Defaults to the built-in shell.
```

The version moves from `0.2.0` to `0.3.0`
(`api/openapi/control-plane.yaml:4`). An optional field is a minor change; a
required field would be a major change and would break every existing caller
and generated client.

The handler change must land with the schema. `createRequest` gains the field
and validation (`internal/httpapi/runs.go:36-45`, `internal/httpapi/runs.go:47-85`), and the request hash still
covers the body (`internal/httpapi/runs.go:190`), so a replay with a different
harness is a conflict, which is correct.

Expose the selected harness on `Run` as a read-only field so a caller can tell
what ran. It is not part of the key information and does not change the
`RunCreated` key rule.

### 2. One `SandboxTemplate` per harness

The adapter currently holds one template name in `Config.TemplateName`
(`internal/sandbox/k8s/adapter.go:97-98`) and reads it in `podTemplate`
(`internal/sandbox/k8s/template.go:24`). Change the lookup to take a
template name per request:

- `RunRequest` gains `TemplateName` (or `Harness`).
- `Adapter.podTemplate` takes the name, falling back to `TemplateName` when the
  request has none.
- The chart would ship `agent-run-shell`, `agent-run-claude-code`,
  `agent-run-codex`, and `agent-run-opencode`, each with its own image, command,
  and writable volume mounts.
- `SANDBOX_TEMPLATE` stays as the default template
  (`internal/config/config.go:223-226`), so a control plane without the new
  field behaves exactly as it does now.

The image stays server-side. `RunRequest.Image` should be set from the selected
template's allowlist, not from `RunCreate`. See
[Open decisions](#open-decisions).

### 3. An environment mapping per harness

`runEnv` becomes a per-harness function
(`internal/sandbox/k8s/adapter.go:334-387`). The common values stay: the key,
the claims, the OTLP endpoint, and the four attribution attributes. The harness
specific part is small but decisive:

| Harness | Additional or changed values |
| --- | --- |
| `shell` | Today's `OPENAI_BASE_URL`, `AGENTARCH_MODEL`, and OTLP variables, unchanged. |
| `claude-code` | `ANTHROPIC_BASE_URL` (gateway host, `/v1` stripped), `ANTHROPIC_AUTH_TOKEN` from the Secret, `ANTHROPIC_MODEL`, `ANTHROPIC_DEFAULT_HAIKU_MODEL` pinned to the same model, `CLAUDE_CONFIG_DIR` on a writable volume, `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`, and `CLAUDE_CODE_PROPAGATE_TRACEPARENT=1`. |
| `codex` | `CODEX_HOME` on a writable volume, a rendered `config.toml` with `model`, `model_provider`, `base_url`, `env_key = "OPENAI_API_KEY"`, `wire_api = "responses"`, and an `[otel]` block when tracing is on. |
| `opencode` | A rendered `opencode.json` with a custom provider, `settings.baseURL`, `env: ["OPENAI_API_KEY"]`, and a model entry, then `opencode run` with `--standalone`. |

The config files must be rendered from a ConfigMap or an init container, not
from a Secret. The key stays in the environment and the config refers to the
variable, which matches Codex's `env_key` contract `[V5]` `[V6]` and opencode's
`env` array `[V7]`.

### 4. Gateway routing per API shape

The current route does not need a new match for the three `/v1` shapes. The
HTTPRoute matches `PathPrefix /v1` and forwards to LiteLLM
(`deploy/templates/gateway.yaml:54-55`), so `/v1/chat/completions`,
`/v1/messages`, and `/v1/responses` all reach the proxy. LiteLLM 1.110.4
registers `/v1/messages` `[V11]` and `/v1/responses` `[V12]`, and it documents
`/v1/messages` as a proxy endpoint for all providers `[V13]`. The chart's pinned
proxy is 1.110.4 (`deploy/Chart.yaml:42-48`) `[V14]`.

Two routing caveats:

- LiteLLM's `/v1/messages` handler is tagged beta in the source and its
  docstring points at `/anthropic/v1/messages` instead `[V11]`. If the platform
  adopts that path, add a second HTTPRoute match, because `/anthropic/...` does
  not match `/v1`. The `/v1/messages` path remains registered, so Claude Code's
  default works without a route change.
- LiteLLM also stubs `POST /api/event_logging/batch` for Claude Code clients
  `[V11]`. That path is outside `/v1`, so through the current route it does not
  reach LiteLLM. It is optional traffic, but a harness that expects a 200 there
  will see a 404 through the gateway.

What does change is the LiteLLM model configuration, not the gateway route.
Claude Code's haiku model, Codex's catalog metadata, and opencode's model map
all need a LiteLLM model alias or model group that resolves to the configured
provider. That is a chart values change, not a new route.

### 5. Key scoping

The key is minted for one model string
(`internal/httpapi/runs.go:150-155`). A harness with auxiliary calls needs a
key that can reach the auxiliary model too. Two options:

- Keep one model id and pin every auxiliary model to it, as Claude Code's
  haiku variable can be pinned. This is the smallest change and keeps the key
  exactly one model.
- Let `RunCreate.model` name a LiteLLM model group, and scope the key to that
  group. LiteLLM's key request already accepts a list
  (`internal/litellm/litellm.go:28-42`), so the client does not need a new
  field; the contract and handler need to pass the group name through. This is
  the better long-term shape because it keeps the caller in charge of the model
  policy and lets the platform route a group.

### 6. Acceptance checks that would have to grow

`make acceptance` is written around the shell runner. The create request body
carries the four required fields and an optional `model`, which check 9 leaves
out; the helper is `create_team_run` (`scripts/acceptance/run-slice.sh:409-418`).
Each check then asserts the shell's specifics:

| Check | Current assumption | What a harness matrix needs |
| --- | --- | --- |
| 2, pod env | Required presence of `OPENAI_API_KEY`, `AGENTARCH_CLAIMS_JWT`, `OPENAI_BASE_URL`, `OTEL_RESOURCE_ATTRIBUTES`, `AGENTARCH_OTEL_*`, `AGENTARCH_MODEL`, `AGENTARCH_RUNTIME`, `AGENTARCH_CONFIG_VERSION`, `AGENTARCH_INSTRUCTIONS`, `AGENTARCH_SKILLS`, and `OTEL_EXPORTER_OTLP_ENDPOINT` names, and Secret keys exactly `AGENTARCH_CLAIMS_JWT,OPENAI_API_KEY` (`scripts/acceptance/run-slice.sh:793-806`) | A per-harness expected env map and config-file assertion, plus the common Secret keys. |
| 3, model call | Log markers `agentarch-run: calling .../chat/completions` and `agentarch-run-completion: ok`, then `.choices[0].message.content` and `.model` (`scripts/acceptance/run-slice.sh:850-908`) | A per-harness success signal, the expected request path (`/v1/chat/completions`, `/v1/messages`, or `/v1/responses`), and a provider-neutral way to read the response. |
| 4, status | Final status `succeeded` (`scripts/acceptance/run-slice.sh:910-949`) | Unchanged, provided the harness exits cleanly. |
| 6, telemetry | One `agentarch.run` span with the trace id the pod logged, plus LiteLLM spans in the same trace (`scripts/acceptance/run-slice.sh:987-1214`) | A per-harness span expectation: native spans where documented, the synthetic span otherwise, and the `traceparent` flag for Claude Code. |

Add a check that the run's key cannot call a model outside the selected group.
That is the acceptance proof for the key-scoping change, and it is cheaper than
inspecting the key object.

### What breaks

The OpenAPI checker does not exhaustively inspect `RunCreate`'s fields. It
prints nine invariant groups: the create response, the absence of a key on
read, no request-only field in a response, the exact seven-state status enum,
the required `Idempotency-Key`, the revoke semantics, the closed required
`ExternalRef`, `external_ref`'s `$ref` in both `RunCreate` and `Run`, and the
read-only policy/audit fields plus the approval route
(`scripts/check_openapi.py`). An additive optional field passes it
unchanged. What rejects the field today is the schema's
`additionalProperties: false` and the handler's `DisallowUnknownFields`
(`internal/httpapi/runs.go`). Both must change in the same release.

If `harness` becomes required rather than optional, the checker still passes,
but generated clients, the acceptance body, and every external caller break.
The status enum check does not change unless a harness introduces a new state.
`waiting_for_approval` is already in the enum
(`api/openapi/control-plane.yaml`) and in the run model
(`internal/runs/runs.go`), and the workflow now writes it while a workspace's
approval gate waits before `CreateRun`. A harness that waits for a person
*inside the pod* is still a different gate and does not report this state.

The key scoping change is visible to callers: today a key for `deepseek-flash`
cannot call anything else, and after the change a group name would be accepted
where a model id was accepted. That is a contract semantic change, even with the
same field name, and it needs a note in the version bump.

The acceptance script's assumptions are the largest test surface. Its exact env
names, exact Secret keys, log markers, and `.choices` parsing are all shell
runner facts. A second harness that passes the run but logs something else would
fail check 3, which is a false negative, not a platform bug.

## Open decisions

### Harness approval modes versus the out-of-scope approval gate

All three real harnesses can pause for approval before a tool call. Claude Code
has a non-interactive mode (`-p`) `[V1]`; Codex has `approval_policy = "never"`
for non-interactive runs `[V4]`; opencode has ordered `allow`/`deny`/`ask`
permission rules and defaults to `ask` when none match `[V10]`. The platform's
approval gate is the one before `CreateRun`, owned by the control plane: it is
in scope and shipped (see `docs/run-api.md`, "Policy and approval"). An
in-pod harness approval mode is a different, still out-of-scope gate: the
runtime state is narrower than the public status
(`internal/sandbox/agentrun.go:70-80`).

Why it matters: a harness that waits for a human inside the pod will sit until
the run timeout, then fail with no useful signal. The pod has no interactive
terminal and the control plane cannot answer the prompt.

Recommendation: run every harness in its non-interactive, auto-approve mode
inside the pod, and treat the control plane's approval gate as the only human
boundary. That gate is shipped: it sets `waiting_for_approval` and waits for
`POST /v1/runs/{run_id}/approval` before the Sandbox exists
(`docs/run-api.md`, "Policy and approval"). Mapping a prompt *inside* the pod
to that state is still a later feature; it needs the harness to surface the
prompt to the platform, not a harness setting.

### Telemetry variance

Only Claude Code documents prompt-level spans: `claude_code.interaction`,
`claude_code.llm_request`, and tool spans `[V3]`. Codex documents OTel log
events and metrics `[V5]`; span-level export is unverified `[U3]`. opencode's
native telemetry is unverified `[U2]`. The shell emits the synthetic
`agentarch.run` span (`deploy/templates/sandboxtemplate.yaml:88-98`).

Why it matters: the acceptance proof and the four-dimension query depend on a
span that carries the run's resource attributes and joins LiteLLM's spans. A
harness that emits its own spans in a different shape could satisfy the run but
break attribution.

Recommendation: keep the synthetic `agentarch.run` span as the baseline for every
harness, including Claude Code. Native spans are additive. For Claude Code, set
`CLAUDE_CODE_PROPAGATE_TRACEPARENT=1`, because the default suppresses
`traceparent` when `ANTHROPIC_BASE_URL` is custom `[V3]`. Revisit per harness
only after a run shows the native span carrying the four dimensions and joining
the LiteLLM trace.

### Whether the harness or the caller owns model ids

Today the caller owns one model string and the key is scoped to it
(`internal/httpapi/runs.go:150-155`). A harness also has opinions: Claude Code
has a small-model slot `[V1]`, Codex has a model provider and catalog `[V5]`,
and opencode has a provider/model map `[V7]`.

Why it matters: if the harness owns the id, the caller cannot predict spend or
attribute analytics; if the caller owns it, a harness's auxiliary calls fail
unless the platform includes them.

Recommendation: the caller owns a LiteLLM model group, and the harness template
maps its internal slots to that group. The key is scoped to the group. This
keeps the public contract stable and moves the auxiliary-model problem into
configuration, where it belongs. A single model id remains valid as a group of
one.

### Whether a harness may bring its own image from an untrusted registry

Today the image comes from the resolved agent's catalogue bundle in
`factory/catalog.yaml`, or from the chart value when a bundle carries none
(`deploy/values.yaml:115-122`), so it is server-side. `RunRequest.Image` is set
from that definition (`internal/workflow/activities.go:104`); only a
caller-supplied `RunCreate.image` is unbuilt. Such an image would run with the
run's virtual key and claims JWT mounted.

Why it matters: the key is budget-bounded and revocable, so the direct damage is
limited to that run's spend. The pod still sits on the cluster network and can
attempt to reach other services, so an untrusted image is a cluster trust
question, not only a key question.

Recommendation: keep image selection server-side and allowlisted per harness.
Do not accept `image` on `RunCreate`. If caller-supplied images become a
requirement, require a signed image and an admission policy before the run
Secret is mounted, and document that the run key is only as safe as the image
that receives it.

## Verification status

Every external claim above is listed here with its source and the date it was
checked. `[Vn]` entries are verified against the linked source. `[Un]` entries
are not established; each says what would settle it. The repository references
are checked against the tree on 2026-12-11 and are not repeated here.

### Verified

| Id | Claim | Source | Checked |
| --- | --- | --- | --- |
| V1 | Claude Code reads `ANTHROPIC_BASE_URL`, `ANTHROPIC_AUTH_TOKEN` (sent as `Authorization: Bearer`), `ANTHROPIC_API_KEY` (sent as `X-Api-Key`), and `ANTHROPIC_MODEL`; `-p` is non-interactive; background work uses a haiku-class model; `CLAUDE_CONFIG_DIR` and `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC` are supported. | https://code.claude.com/docs/en/env-vars | 2026-12-11 |
| V2 | Claude Code connects to a gateway with `ANTHROPIC_BASE_URL` plus one credential variable, and the verification request is `POST $ANTHROPIC_BASE_URL/v1/messages`. Environment variables alone are sufficient. | https://code.claude.com/docs/en/llm-gateway-connect | 2026-12-11 |
| V3 | Claude Code exports OTel metrics, log events, and beta traces; the span hierarchy starts at `claude_code.interaction` and includes `claude_code.llm_request` and `claude_code.tool`; prompt text is redacted unless `OTEL_LOG_USER_PROMPTS=1`; `traceparent` is not sent to a custom `ANTHROPIC_BASE_URL` unless `CLAUDE_CODE_PROPAGATE_TRACEPARENT=1`. | https://code.claude.com/docs/en/monitoring-usage | 2026-12-11 |
| V4 | Codex configuration is `~/.codex/config.toml`; `model_providers` entries carry `base_url`, `env_key`, and `wire_api`; `wire_api` accepts only `responses`; `approval_policy = "never"` is supported for non-interactive runs. | https://developers.openai.com/codex/config-reference | 2026-12-11 |
| V5 | Codex custom providers use `[model_providers.<id>]` with `base_url`, `env_key`, `http_headers`, and `wire_api = "responses"`; `[otel]` exports log events and metrics with prompt redaction by default; `codex exec` is the non-interactive path; project config cannot override provider or telemetry keys. | https://developers.openai.com/codex/config-advanced | 2026-12-11 |
| V6 | Codex gateway setup uses an API-key environment variable through `env_key`, an optional custom header, and `wire_api = "responses"`; ChatGPT sign-in requires a different route but a custom gateway is a normal API-key provider. | https://developers.openai.com/codex/enterprise/connect-to-a-gateway | 2026-12-11 |
| V7 | opencode providers are configured in `opencode.json(c)` under `providers`, with `env`, `package`, `settings.baseURL`, `headers`, `body`, and `models`; packages include `@opencode/ai/providers/openai-compatible` and `@opencode/ai/providers/anthropic-compatible`; the LiteLLM provider is documented, including `LITELLM_API_KEY` and `LITELLM_BASE_URL`. | https://opencode.ai/docs/providers/ | 2026-12-11 |
| V8 | opencode reads `opencode.json` or `opencode.jsonc` from the project, global, and system locations; environment variables are substituted with `{env:NAME}`. | https://opencode.ai/docs/config/ | 2026-12-11 |
| V9 | opencode has `opencode run "<prompt>"` for non-interactive use, a shared background server by default, and `--standalone` for a private server. | https://opencode.ai/docs/cli/ | 2026-12-11 |
| V10 | opencode permissions are ordered rules with `allow`, `deny`, or `ask`; the default when no rule matches is `ask`; non-interactive clients must decide how to handle approval requests. | https://opencode.ai/docs/permissions/ | 2026-12-11 |
| V11 | LiteLLM at tag v1.110.4 registers `POST /v1/messages`, and the handler is tagged beta with a docstring pointing at `/anthropic/v1/messages`. The same file stubs `POST /api/event_logging/batch` for Claude Code clients. | https://raw.githubusercontent.com/BerriAI/litellm/v1.110.4/litellm/proxy/anthropic_endpoints/endpoints.py | 2026-12-11 |
| V12 | LiteLLM at tag v1.110.4 registers `POST /v1/responses` (also `/responses` and `/openai/v1/responses`). | https://raw.githubusercontent.com/BerriAI/litellm/v1.110.4/litellm/proxy/response_api_endpoints/endpoints.py | 2026-12-11 |
| V13 | LiteLLM documents the proxy `/v1/messages` endpoint as calling all supported providers in the Anthropic format, with a proxy curl example to `POST /v1/messages`. | https://docs.litellm.ai/docs/anthropic_unified/ | 2026-12-11 |
| V14 | LiteLLM 1.110.4 was released on 2026-11-25 and its tag points at commit `92f4055`. | https://docs.litellm.ai/release_notes/v1.110.4/v1-110-4 | 2026-12-11 |

The orchestrator's open question is therefore resolved at the source level:
LiteLLM 1.110.4, the chart's pinned version (`deploy/Chart.yaml:42-48`), does
register the Anthropic `/v1/messages` shape `[V11]`. The route is marked beta in
the code, and LiteLLM's current documentation recommends the path through
`/anthropic/v1/messages` `[V11]`, but `/v1/messages` is present and reachable
through the existing `/v1` route. What was not done here is a live call through
the in-cluster proxy to prove translation to the configured DeepSeek model; that
is `[U5]`.

### Unverified

| Id | Claim still open | What would settle it |
| --- | --- | --- |
| U1 | Whether Codex CLI can be pointed at a custom gateway with environment variables only (`OPENAI_BASE_URL` and `OPENAI_API_KEY`) and no `config.toml`. The official gateway path uses `config.toml`. | A `codex exec` run against the in-cluster gateway with only environment variables set, or an official environment-variable reference that names a base URL override. |
| U2 | Whether opencode has native OpenTelemetry export. The official providers, config, and CLI pages do not document one; the material found is community plugins. | An official opencode telemetry page or release note, or a run with `OTEL_*` set and an exporter observed at the Collector. |
| U3 | Whether Codex exports span-level traces in the documented `[otel]` configuration. The docs describe log events and metrics; managed requirements mention a trace exporter, but the page fetched does not specify span content. | A run with an OTLP trace exporter and an inspection of the received spans. |
| U4 | Whether each harness runs under the current pod security context (`readOnlyRootFilesystem: true`, non-root uid/gid 65534) without extra writable mounts. | A pod test per harness image with the current `securityContext`, logging the harness's first write failure or success. |
| U5 | Whether LiteLLM 1.110.4 translates `/v1/messages` to the configured DeepSeek model correctly at runtime. The route exists in the pinned source; no live call was made here. | `curl` the in-cluster proxy's `/v1/messages` with a run key and the model alias, and inspect the response. |
| U6 | Whether Claude Code's built-in model aliases resolve through LiteLLM model names without a catalog or discovery step. | A run with `ANTHROPIC_MODEL` set to the LiteLLM alias, then a check of `/status` and the model call in the proxy log. |

## What you can do today

With no change to the contract or control-plane code, you can run any harness
whose entrypoint is wrapped to read the injected environment:

- `OPENAI_BASE_URL`, `OPENAI_API_KEY`, and `AGENTARCH_MODEL` are present in the
  pod (`internal/sandbox/k8s/adapter.go:334-387`).
- The key is scoped to the run's one model (`internal/httpapi/runs.go:298-303`).
- The gateway `/v1` route reaches LiteLLM
  (`deploy/templates/gateway.yaml:54-55`). The current acceptance proves
  `/v1/chat/completions` through the same route; LiteLLM 1.110.4 also serves
  `/v1/messages` and `/v1/responses` `[V11]` `[V12]`.

So a wrapper image can:

- run a custom OpenAI-compatible harness directly, using the current variables;
- run Claude Code by mapping the base URL to `ANTHROPIC_BASE_URL` (host only,
  no `/v1`), the key to `ANTHROPIC_AUTH_TOKEN`, and the model to both
  `ANTHROPIC_MODEL` and `ANTHROPIC_DEFAULT_HAIKU_MODEL`;
- run Codex by writing `~/.codex/config.toml` with `wire_api = "responses"` and
  `env_key = "OPENAI_API_KEY"`, and giving it a writable `CODEX_HOME`;
- run opencode by writing `opencode.json` with an OpenAI-compatible or
  Anthropic-compatible provider, then `opencode run --standalone`.

In every case you must replace the template's image and command
(`deploy/templates/sandboxtemplate.yaml:43`, `:58-99`), and the change applies to
every run. You cannot select a harness per run, and you cannot rely on the
platform's telemetry contract until the wrapper or the harness emits the
synthetic span. Those two limits are what the selector and the per-harness
template change remove.
