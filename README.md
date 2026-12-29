# AgentArch

AgentArch is a working vertical slice of a Kubernetes platform for running
autonomous agents. One run is one isolated pod: the control plane mints one
run-scoped LiteLLM virtual key, a Temporal workflow creates the Sandbox and
owns the run's status, the pod reaches models only through agentgateway, and
the workflow revokes the key when the run reaches a terminal state. A run can
optionally hand its outcome to a GitHub Projects card: move it, comment on it,
and read both changes back. Card-started runs coordinate through durable
Postgres claims and an append-only decision ledger, and can hand a coding
result to an independent verify stage. `deploy/` is the runnable chart.

Upgrading an existing install or runtime image from the old name? The
`AGENTO_*` pod variables became `AGENTARCH_*` as a breaking change; see
[docs/upgrade.md](docs/upgrade.md).

## What exists today

**Run API and execution**

- `cmd/control-plane` serves the frozen contract in
  `api/openapi/control-plane.yaml`: `POST /v1/runs`, `GET /v1/runs/{run_id}`,
  cancel, approval, ledger reads, and the internal revoke route. Run reads
  carry `requested_by`, `compute`, card ownership/provenance
  (`stage`/`role`/`claim_id`/`parent`), and for verify runs the target run,
  commit, pull request, and verification result.
- A Temporal workflow is the only writer of `Run.status`. It creates one
  Sandbox from the `agent-run` SandboxTemplate and walks the run through
  `pending`, `waiting_for_approval` when the workspace policy requires it,
  `running`, and a terminal state.
- Startup has its own budget (`RUN_STARTUP_TIMEOUT`, default `15m`).
  `timeout_seconds` counts execution from the moment the Sandbox reports
  `running`. In the normal path the workflow revokes the key at the terminal
  state; run records, virtual keys, and idempotency outcomes live in durable
  Postgres, with the remaining crash-before-persist window documented in
  [docs/run-api.md](docs/run-api.md#retention-scale-and-durability). The key's
  lifetime is startup plus the execution window plus four minutes: a
  three-minute margin for create and scheduling before the readiness clock
  starts, and one minute so the revoke still authenticates after the pod's
  deadline (`internal/runs/lifetime.go`); an approval gate adds its window.
- Create applies the workspace's `policy:` defaults and caps and refuses an
  over-cap request with `422` instead of clamping it. Each run records the
  effective `timeout_seconds`, `budget_usd`, and its snapshot's
  `config_source` (repository and commit).
- Budget exhaustion is classified from LiteLLM spend before the terminal write.
  The behavior and its limits are in [docs/run-api.md](docs/run-api.md).

**Model path and telemetry**

- The run pod calls agentgateway with its run-scoped key. The upstream model
  credential stays in the cluster Secret and is never placed in the pod.
- The pod emits its own OTLP span. The Collector scrubs `sk-` values and sends
  traces to Tempo. The acceptance checks the run's trace under five dimensions
  and checks the scrubbing path separately.

**Board handoff and inbound webhooks**

- The outbound half is implemented for GitHub Projects v2. The run's workflow
  moves the card to the workspace's success or failure column, posts one
  comment carrying the run facts and the run's final answer in a collapsed
  block, and reads each mutation back. A refused read-back records
  `board_move_unconfirmed:` and leaves the card where it is. The answer comes
  from the run pod's log, capped at 4,000 characters; a Grafana trace link is
  added when `GRAFANA_URL` is set.
- The unified inbound App hook `POST /v1/hooks/github` verifies one GitHub HMAC
  signature (`GITHUB_WEBHOOK_SECRET`) over the raw body, then dispatches
  `projects_v2_item` and `issue_comment` deliveries to board intake,
  `pull_request` and `pull_request_review` deliveries to pull-request intake,
  and `check_run` deliveries to bounded pull-request feedback ingress; other
  verified events return 202. Board deliveries deduplicate by delivery id,
  resolve the project to the workspace whose published squad owns the board,
  and wake that card's Temporal workflow. The card workflow maps columns
  through `squad.yaml` (`leader`, `agent`, `verify`, `human`, `none`, with
  optional success/failure destinations), validates verify-agent bindings and
  action edges, enforces human gates and rework attempt caps, and can opt into
  child cards and runs. Card work holds a durable Postgres claim with a
  workflow/run holder and fencing token; a second create for a live card is
  refused with `409 card_claimed`, and a stale holder's board mutation fails
  naming the stale token without moving or commenting on the card. Duplicate
  deliveries resolve claims idempotently. A signed `issue_comment` delivery
  (`/answer <question-id> <option> [reason]`) records an answer to a parked
  leader question and posts one confirmation; it starts no pod, asks no model,
  and a second distinct answer is refused. The board and pull-request hooks
  never read a card body to start work; the comment route reads only the
  delivery's comment payload and never mutates GitHub itself.
- **Pull-request feedback auto-fix.** A verified completed failing `check_run`
  or a human `CHANGES_REQUESTED` review on the unified App route signals the
  linked card on a non-column `pr_feedback` event. The card preserves its
  column, gate, approvals, and rework attempt, deduplicates per repository,
  pull request, and head commit, and starts at most three follow-up coding runs
  per card (independent of `max_attempts`) on the linked `agentarch/run-*`
  branch and existing open pull request, after verifying a same-repository head
  and a card-owned pull-request link whose branch and original run match. A
  started follow-up and terminal skips consume the head; transient busy,
  unavailable, or refused skips post their marked stop comment but leave the
  head retryable. Closed, merged, stale, capped, no-change, failed, canceled,
  timed-out, budget-exhausted, and workflow-error updates consume the head and
  stop with one marked card comment and one marked PR comment. Ledger entries
  `pr_feedback_recorded`, `pr_fix_started`, `pr_fix_skipped`, and
  `pr_fix_stopped` carry deterministic delivery-scoped trigger/start/skip ids
  and a deterministic per-linked-PR/head stop ledger id, while stop comment
  markers are run-scoped. The coding wrapper receives the linked branch as
  `AGENTARCH_BRANCH` and bounded feedback as an untrusted `AGENTARCH_FEEDBACK`
  task section, keeps its guards, commits on top, pushes fast-forward only,
  reuses the open PR, and frames its markers with a fresh nonce. The App must
  subscribe to `check_run` with `Checks: read`, and `Issues: write` is needed
  for the marked PR comments; platform comments never retrigger. See
  [docs/run-api.md](docs/run-api.md#pull-request-feedback-auto-fix) and
  [docs/coding-harness.md](docs/coding-harness.md).
- Card and workflow ledger reads are served by
  `GET /v1/decisions?card=...|run=...|pull_request=...` and
  `factoryctl ledger --card|--run|--pr`, oldest-first with cursor paging.
  `GET /v1/runs` and `factoryctl runs list|get` list and read stored runs with
  workspace/repository/agent metadata. `GET /v1/reports/factory` and
  `factoryctl stats` read the factory outcome scoreboard (first-try verify
  pass, rework, PR open-to-merge, gate wait, and lesson citations); its rolling
  gauges feed the `agentarch-factory` Grafana dashboard. Local agents can read
  these surfaces through the read-only MCP Streamable HTTP endpoint at `/mcp`
  ([docs/mcp.md](docs/mcp.md)).
  Entries carry attributed principals from `members.yaml` (or a workspace/
  service resolution), claim events, question and answer outcomes,
  verification results, runs, handoffs, and rejection signals. Reads require
  the bearer; the ledger is append-only in Postgres.
- Pull-request events reach the same pull handler through the unified route
  above or through the dedicated `POST /v1/hooks/github/pull` route, which
  keeps its own `GITHUB_PULL_WEBHOOK_SECRET` and 503 behavior. Both exclude
  configured platform board logins (`GITHUB_BOARD_LOGINS`, chart value
  `githubBoardLogins`) from human-reviewer checks. They record create-only
  rejection signals for human review requests, dismissals, and unmerged closes
  joined to coding runs, and start the lesson or retirement workflow; only the
  unified route also signals bounded auto-fix from a human changes-requested
  review. The lesson turn makes one tool-free model call through a capped
  ephemeral key and can open one draft lesson PR in the configuration
  repository through the separate `agentarch-lessons` App; it has no ready,
  approve, merge, or label path. See [docs/run-api.md](docs/run-api.md) and
  [docs/squad.md](docs/squad.md).
- `cmd/board-stub` is an in-memory GitHub Projects endpoint used by the
  acceptance (it also serves the deterministic GitHub REST surface the
  pull-request and PR-feedback checks need, including marked PR comments). It
  drives the real adapter and workflows but not GitHub.
- `cmd/board-smoke` performs the outbound handoff once against a live project;
  the App credential contract, live check procedure, and known limits are in
  [docs/board-integration.md](docs/board-integration.md).

**Team-owned configuration**

- A company installation keeps one configuration repository, for example
  `company-agentarch-config-repo`. Teams onboard by pull request, CODEOWNERS per
  folder makes each team the owner of its definitions, and the platform's
  workspace allow-list is the publish switch. The platform keeps the catalogue,
  credentials, and its own release. The shapes and the ownership split are in
  [docs/team-config.md](docs/team-config.md).
- Each workspace owns a folder under `factory/<workspace>/`: a `factory.yaml`
  with defaults and optional `board:` and `policy:` blocks, one file per agent
  under `agents/`, and optional `runtime.yaml`, `mcp.yaml`, `squad.yaml`,
  `members.yaml`, `lessons/`, `skills/`, and `workflows/` content.
  `factory/catalog.yaml` is platform-owned and lists the runtime bundles,
  models, and bundle skills a team may name. A team-owned `workflows/<name>.yaml`
  definition binds up to four read-only verify agents with a timeout, budget
  and output switches; an advisory column trigger starts it when a card enters
  or parks at that column, stores a bounded fail-closed result, optionally
  comments on the card and linked pull request, and adds the result to review
  gate evidence. A squad column can use `action: workflow` to run one or more
  workflows as a blocking stage that routes the card on their joined result
  through a fenced completion write; a specialist workflow itself never moves a
  card or approves a gate. A workflow may also trigger on same-repository
  `pull_request` actions (opened, synchronize, reopened, ready_for_review) with
  no card required. See [docs/specialist-workflows.md](docs/specialist-workflows.md).
- `runtime.yaml` may pin a bundle image by digest and declare `compute.mode`.
  Only `ephemeral` is accepted; `persistent` is refused naming the file, field,
  slice limit, and supported value. An absent block resolves to `ephemeral`,
  which workspaces and older snapshots keep. `members.yaml` maps GitHub logins
  to stable member ids for provenance on runs, `runmeta`, claims, and the
  ledger. A verify stage binds an agent from a `kind: verify` bundle and starts
  from the latest implementing run with a linked pull request and non-empty
  head commit; a missing target posts a refusal and starts no pod. The
  repository catalogue pins the published verify runner by digest, and the
  acceptance runs live passing and failing verify pods; compute trees are
  validated through temporary fixtures.
- One loader validates the tree in CI, in `make factory-validate`, and in the
  platform. It rejects unknown keys, unresolved references, a max policy
  without its default, and oversized instructions, naming the file and the
  field and returning every finding. The platform limits are enforced at
  publish too: an empty `ALLOWED_IMAGE_REGISTRIES` refuses every team image, an
  empty `MCP_ALLOWED_HOSTS` approves no host, and
  `POLICY_MAX_TIMEOUT_SECONDS` / `POLICY_MAX_BUDGET_USD` (defaults 86400
  seconds and $50) cap a workspace's policy.
- Start a new workspace from the copyable starter in `examples/workspace/` or
  scaffold a complete configuration repository with
  `factoryctl init --dir <config-repo> --workspace <id>`. The starter carries
  defaults, run policy, squad routing, member placeholders, and implementation
  and verifier agents; `init` also writes the platform catalogue (or a
  supplied `--catalog` copied verbatim), `.github/CODEOWNERS`, and a validation
  workflow calling the reusable `factory-validate` workflow with a pinned image
  digest. It refuses overwrite unless `--force`, supports `--dry-run`, validates
  the generated tree with the platform loader and limits before success, and
  prints every placeholder and next step. See
  [docs/team-config.md](docs/team-config.md) for the starter, onboarding flow,
  and validation.
- `factoryctl board-init --owner <login> --owner-type user|org --title <title>
  --source <config-repo> --workspace <id>` creates or ensures the GitHub
  Projects v2 project for an explicit owner, its `Status` single-select options
  (squad stages in declaration order, then success and failure columns,
  deduplicated) and a board view. It is idempotent and non-destructive: only
  missing options are appended, existing options, cards and columns are never
  deleted or renamed, and `--dry-run` prints the GraphQL plan without calling
  GitHub. The token comes from `GITHUB_TOKEN` or `--token-env` and is never
  printed; the command reports the project number and the remaining
  `factory.yaml`, Secret, allow-list and factory-sync steps. The pinned
  `0.9.0` `factoryctl` image
  (`ghcr.io/agentarchdev/agentarch/factoryctl@sha256:c2e6f374f06d2440757aa2d6e429cbf4c2d196024cdcb05e640374157fd1738f`)
  includes `init`, `board-init` and `specialist-results`; older digests remain valid for `validate`
  but lack those commands.
- `factoryctl sync` (and the control plane's watcher) publishes each
  allow-listed workspace as an immutable, digest-versioned ConfigMap, its skill
  content as a second immutable ConfigMap when present, and a pointer. The
  platform owns that list; an empty list publishes nothing, so a team's merged
  folder is not live until the platform adds it. A merged change reaches the
  next run with no restart. The snapshots and pointer record the source
  repository and commit they came from, and `factoryctl sync` prints
  `repository@commit`; the digest alone remains the version.
- `factoryctl board-view` creates or updates a GitHub Projects v2 view from the
  flags you pass it, idempotent by view name. It writes only the view: columns
  are the project's existing `Status` options and are never created by the
  platform. `--dry-run` prints the GraphQL without calling GitHub. New boards
  use `board-init`, which provisions the project, Status options and view;
  `board-view` remains for additional named views.
- A create resolves its agent from the workspace's current snapshot before it
  mints a key or creates a pod, records `config_version` and, when the snapshot
  has provenance, the read-only `config_source` (repository and commit). It
  defaults an omitted `model` to the agent's (`model_source=agent`) or records
  an explicit one (`model_source=request`). An in-flight run keeps its version.
  See [docs/team-config.md](docs/team-config.md).

**Runtime recipes, platform-hosted builds and external/prebuilt images**

- A configuration repository can declare a strict `runtimes/<name>.yaml` recipe
  on top of the deployment's configured harness base (the published generic
  base in `runtimes/harness-base.yaml` or a same-digest mirror configured as
  `RUNTIME_HARNESS_BASE`).
  A recipe alone is not selectable: activation requires a matching
  digest-pinned `runtimes/pins/<name>.yaml` merged as a reviewed pull request.
  See [docs/runtimes.md](docs/runtimes.md).
- The control plane exposes `/v1/runtime-builds` (create/list/read/cancel/pin
  retry plus internal base-update and poll routes) and, with
  `provider=github`, a worker that dispatches the platform repository's
  `.github/workflows/runtime-build.yml`, polls the run, ingests the bounded
  result artifact, and opens a normal pin PR through the separate
  least-privilege `agentarch-builder` GitHub App. Builds run
  `runtimes/builder/build.sh` on ephemeral GitHub-hosted runners, push
  multi-arch digests only (never mutable tags), record max provenance and an
  SBOM, and attempt keyless cosign signing best-effort. The builder is disabled
  by default in the chart (`control-plane.runtimeBuilder.enabled=false`,
  `provider=none`); enabling it requires the `agentarch-builder` Secret, a live
  harness base, the builder registry in the allow-list, and migration `0005`.
- The default `provider=none` supports prebuilt/external images without any
  AgentArch registry push credential: company CI renders the build context
  with `factoryctl runtime-context`, builds/pushes by digest, and writes an
  external pin (`builder: external`) with `factoryctl runtime-pin` for review.
  Registry defaults/allow-list and runtime pull-secret names live under
  `control-plane.runtimeRegistries` (legacy `images.pullSecrets` /
  `factory.allowedImageRegistries` / `runtimeBuilder.registry` aliases remain
  accepted). Disabled build routes answer `503` with `runtime builder is not
  enabled in this deployment` after authentication. See
  [deploy/README.md](deploy/README.md), [docs/secrets.md](docs/secrets.md) and
  [docs/runtimes.md](docs/runtimes.md).
- The builder's cluster-free tests cover request validation/API, Postgres and
  in-memory stores, fake GitHub HTTP dispatch/poll/artifact/pin clients, the
  workflow contract, and the runner script's stub build/failure/redaction
  paths. `make prebuilt-runtime-harness` proves the external/prebuilt path
  end to end locally with `factoryctl`, Docker and Helm but no live
  credentials. Live GitHub App credentials, a live workflow dispatch against a
  real registry and a real multi-arch Docker build remain operator-provided
  and are not exercised in CI.

**Chart and tooling**

- `deploy/` is the single runnable `agentarch` chart. Its production defaults
  are external-only and fail fast; `deploy/values-local.yaml` is the local
  development/acceptance profile and `deploy/values-production.example.yaml` is
  the documented production example. It vendors the agent-sandbox controller
  and CRDs, and pulls agentgateway, LiteLLM, Temporal, Tempo, and the
  OpenTelemetry Collector only for explicit dev/add-on profiles. Gateway API
  and agentgateway CRDs are installed separately by `make telemetry-prereqs`.
  An optional off-by-default cloudflared tunnel Deployment can be enabled with
  `tunnel.enabled=true` and a pre-created token Secret; it creates no Secret in
  production and reads the token only through `secretKeyRef`. The single
  fresh-install checklist (GitHub Apps, cluster Secrets via
  `scripts/install/prepare-secrets.sh`, configuration repository, tunnel
  DNS/route, OIDC cutover, smoke checks) is
  [docs/install-checklist.md](docs/install-checklist.md).
- The control-plane API and worker are parent-chart workloads. The
  `control-plane-image.yml` workflow builds and publishes the multi-arch
  control-plane image on `control-plane-v*` tags or manual dispatch. Release
  `0.9.0` of the control-plane image is published from main `29c8a34`: the
  image digest is
  `ghcr.io/agentarchdev/agentarch/control-plane@sha256:42fa6c11fb668dfed304d0e3db0d8a962d632c91be4724b3b6dea99dcd7f2bb9`,
  pinned in `deploy/values-production.example.yaml`.
  The chart is published as
  `oci://ghcr.io/agentarchdev/charts/agentarch@sha256:266bdadf466d8c7be697fde5b188d0010cd29081bcd0650b885f09714a9d0e44`
  (version `0.3.0`, including the optional cloudflared tunnel Deployment and
  install checklist). Install the chart by digest:

  ```sh
  helm upgrade --install agentarch \
    oci://ghcr.io/agentarchdev/charts/agentarch@sha256:266bdadf466d8c7be697fde5b188d0010cd29081bcd0650b885f09714a9d0e44 \
    --namespace agentarch --create-namespace \
    -f values-production.yaml
  ```

  See [deploy/README.md](deploy/README.md#published-artifacts) for what is
  pinned and what remains instance-specific. The chart package's bundled
  example snapshot is from publication time; use the pinned example from the
  repository at the release commit (or set `control-plane.image.digest`
  explicitly). The local profile disables the control-plane workload
  (`control-plane.enabled=false`) and runs the control plane as a host process.
- `cmd/meta-agent` is a liveness and version stub. The meta-agent
  self-improvement loop is not implemented; the shipped lesson loop is
  described above.
- `scripts/acceptance/run-slice.sh`, `scripts/check_openapi.py`, and the
  Makefile targets below are the working test and verification paths.

Board ingress, the squad card workflow (including durable card claims and
fencing), the question/answer loop, the decision ledger, workspace member
attribution, and the lesson loop are built as described above. Labels or
properties, Jira or Linear, card-body startup, more than one project per
workspace, and a persistent compute implementation are not built. The verify
stage code path, published runtime image, and catalogue digest pin are built
and exercised by check 25 against the live cluster.

## Repository layout

```text
.
├── api/openapi/control-plane.yaml   # Frozen Run API contract
├── cmd/
│   ├── control-plane/               # Run API and Temporal worker
│   ├── factoryctl/                  # Scaffold, validate, publish, board-init, and ledger reads
│   ├── migrate/                     # Embedded Postgres migrations and runtime grant
│   ├── board-stub/                  # In-memory GitHub Projects double
│   ├── board-smoke/                 # One-shot live GitHub board check
│   └── meta-agent/                  # Liveness/version stub only
├── internal/                        # config, httpapi, runs, workflow, litellm,
│                                    # claims, sandbox, telemetry, handoff, auth,
│                                    # keys, board/{github,githubapp}, boardconfig,
│                                    # factory, cardclaim, ledger, postgres,
│                                    # principal, members, metrics
├── runtimes/                        # Coding, verify, and egress-proxy images
├── deploy/                          # Single runnable chart
│   ├── charts/agent-sandbox/        # CRD-only dependency (4 CRDs)
│   ├── templates/                   # Parent control-plane, runtime, policies
│   ├── values-local.yaml            # Profile used by the local install
│   └── values-production.example.yaml
├── dev/                             # Compose LiteLLM and .env.example
├── docs/                            # Run API, dev environment, secrets, board, config, runtimes
├── factory/                         # Team-owned agent definitions and catalogue
├── examples/workspace/              # Copyable starter workspace config
├── scripts/                         # Acceptance, render matrix, OpenAPI checks
├── ledger/                          # Local evidence records (not committed)
└── Makefile
```

## Prerequisites

- Go 1.27, from `go.mod`
- Helm 3.22 or newer
- `kubectl` and a k3s cluster. On macOS the documented local path is Colima;
  `make dev-up` starts it with the pinned Kubernetes version.
- `make`, `jq`, `curl`, `openssl`, Python 3 with PyYAML, `git`, and `base64`.
  The acceptance preflight checks the command-line tools; `make openapi` uses
  PyYAML.
- Docker with Compose for the optional `make dev-litellm` stack. The production
  acceptance additionally requires a running Docker daemon and a `docker://`
  k3s node runtime because it builds and loads a local fixture image.
- Network access for the first Helm dependency resolution and for cluster
  image pulls. `make verify` itself does not touch a cluster.
- For `make acceptance`: a reachable `kubectl` context, `OPENAI_COMPATIBLE_KEY` in
  `dev/.env.local`, and free local ports. The script uses `:18080` for the host
  control plane and picks free ports for the LiteLLM, Temporal, Tempo, and
  platform Postgres port-forwards. It runs the embedded migrations and grants
  the `agentarch_runtime` role before starting the host control plane.

## Run it locally

The local flow installs the telemetry stack, LiteLLM, Temporal, and the
agent-sandbox runtime into Colima's k3s cluster. The control-plane workload
stays disabled in the local profile because `make acceptance` runs the host
process instead.

```sh
make dev-up
cp dev/.env.example dev/.env.local
```

Edit `dev/.env.local` and fill in `OPENAI_COMPATIBLE_KEY`, `OPENAI_COMPATIBLE_URL`,
`LITELLM_MASTER_KEY`, and `LITELLM_SALT_KEY`. Do not commit that file.

```sh
make telemetry-prereqs
make telemetry-install
```

`make telemetry-prereqs` applies the Gateway API and agentgateway CRDs.
`make telemetry-install` runs `bash scripts/dev/bootstrap-secrets.sh` and then
two Helm passes: the first installs everything except Temporal, including both
dev-only local Postgres StatefulSets (`agentarch-postgresql` for the control
plane and local LiteLLM, and `temporal-postgresql` with its own role and
Secret), and waits for both pods; the second enables Temporal. The bootstrap
creates the `control-plane` namespace, the Secrets it owns (`agentarch-control-plane`,
`agentarch-litellm-upstream`, and the local board/upstream Secrets), and the
local `agentarch-board-ws-acceptance` Secret and ConfigMap; the two local
Postgres Secrets are rendered by the chart's dev-only `localPostgres` template.
To recreate those on an existing cluster, run the script directly:

```sh
bash scripts/dev/bootstrap-secrets.sh
```

The chart's control-plane workload is disabled by `deploy/values-local.yaml`
(`control-plane.enabled=false`). `make acceptance` is the maintained
way to run the control plane locally: it builds `cmd/control-plane` and starts
it on `:18080` with the in-cluster LiteLLM, Temporal, Tempo, and Postgres
port-forwarded after running `cmd/migrate`. For a manual process, build
`go build ./cmd/control-plane`, port-forward Postgres and run the migrator as
shown in [docs/secrets.md](docs/secrets.md), and use the remaining environment
and port-forward setup in `scripts/acceptance/run-slice.sh`; the configuration
keys are listed in [docs/run-api.md](docs/run-api.md#configuration).

For inbound GitHub deliveries, a manual host edge is available:

```sh
FACTORY_WORKSPACES=agentarch-live \
  GIT_REPOSITORIES=agentarch-live=agentarchdev/agentarch \
  bash scripts/dev/inbound-edge.sh start
bash scripts/dev/inbound-edge.sh status
bash scripts/dev/inbound-edge.sh stop
```

`start` builds `cmd/control-plane` from the working tree, port-forwards the
cluster services, reads the cluster Secret without printing secrets, runs the
control plane on `:18280` against the cluster-published factory snapshots, and
starts `cloudflared tunnel` for the named tunnel in `~/.cloudflared/config.yml`.
It resolves `FACTORY_WORKSPACES` from the caller override, the cluster
`agentarch-control-plane` ConfigMap when present, or pointer ConfigMaps, and
fails before starting if a workspace is unpublished, workspaces conflict on a
board, or the selection yields no board routes; use
`FACTORY_WORKSPACES=<scratch-workspace>` for a live capture. It also propagates
`GIT_REPOSITORIES`, `LESSON_MODEL`, `LESSON_GATEWAY_URL`,
`ALLOWED_IMAGE_REGISTRIES`, `MCP_ALLOWED_HOSTS`,
`POLICY_MAX_TIMEOUT_SECONDS`, and `POLICY_MAX_BUDGET_USD` from caller overrides
or the ConfigMap, falling back to chart defaults; with no ConfigMap on this
cluster, supply `GIT_REPOSITORIES=<workspace>=<owner>/<repo>` explicitly for
coding runs. It is manual only and GitHub does not retry while the edge is
stopped. Create the named tunnel and DNS route first; see
[docs/dev-environment.md](docs/dev-environment.md#manual-inbound-edge). The
production path is the chart-managed cloudflared tunnel or Ingress described in
[docs/install-checklist.md](docs/install-checklist.md).

Tear down the cluster with `make dev-down`. Use `colima delete` when you need to
remove the VM and all cluster state.

### Optional: LiteLLM without a cluster

`make dev-litellm` runs LiteLLM and Postgres in Docker on
`http://localhost:4000` using `dev/.env.local`. It is for virtual-key and proxy
work, not for running agents: the acceptance uses the in-cluster LiteLLM.

```sh
make dev-litellm
bash scripts/dev/key-lifecycle.sh
make dev-litellm-down
```

### Optional: observability stack

`deploy/observability/` is a separate Helm release with Prometheus, Grafana,
Loki, and Alloy. It scrapes the control plane's own metrics and every pod's
logs, and it is not part of `deploy/`, `make verify`, or `make acceptance`.

```sh
make observability
kubectl -n observability port-forward svc/agentarch-observability-grafana 13001:80
kubectl -n observability get secret agentarch-grafana-admin \
  -o jsonpath='{.data.admin-password}' | base64 -d
```

Grafana opens on <http://localhost:13001> with eight dashboards: running tasks
and agents, runs and outcomes, factory outcomes, platform health, model spend,
board handoff, pod resources and capacity, and generations. The generations
dashboard reads a run's prompt, completion, model, and tokens from its Tempo
spans. On an
in-cluster k3s control plane use `make observability-k3s` instead of
`make observability`. The control plane publishes
metrics only when `METRICS_ADDR` is set, so run the acceptance (or a manual
process) with `METRICS_ADDR=:9090` to feed them:

```sh
METRICS_ADDR=:9090 make acceptance
```

`make observability-verify` checks the chart without a cluster;
`make observability-log-check` proves the log pipeline redacts a fixture key
end to end; `make observability-down` removes the release. The log shipper, its
redaction rule, and the Docker-versus-CRI log format are covered in
[docs/observability.md](docs/observability.md#logs).

## Test it

```sh
make verify
```

`make verify` runs the local gate:

- `gofmt` and `go vet` over the tree
- `go test ./...`
- YAML parsing and the contract invariants in `scripts/check_openapi.py`
- team definition validation (`factoryctl validate --source factory` plus the
  starter example against the repository catalogue, the `make factory-validate`
  target)
- chart lint, render matrix and egress checks using the documented profiles:
  `helm lint deploy -f deploy/values-production.example.yaml`,
  `helm lint deploy -f deploy/values-local.yaml`, and
  `./scripts/chart-render-matrix.sh` (`make chart-render-matrix`). Bare
  `helm template agentarch deploy` intentionally fails fast because production
  defaults require an existing Secret and external endpoints.

The first `helm` step may resolve the dependencies under `deploy/charts`; it
does not contact a cluster.

```sh
make acceptance
```

The acceptance needs the k3s cluster and takes several minutes; it is not a
cluster-free unit test. It runs `make telemetry-prereqs` and
`make telemetry-install` again (both are idempotent), waits for the workloads
including both local Postgres pods, port-forwards LiteLLM, Temporal, Tempo, and
platform Postgres, runs the migrations with the owner URL without printing database
URLs, grants the runtime role, builds the host control plane, and drives
twenty-six checks: create and replay, Sandbox and pod environment, a real
model call through the gateway, the status timeline, key revocation, and the
Tempo trace and redaction (1-6); the board handoff scenarios (7); definition
validation and publication, the agent-default and explicit-model paths, and
config versioning across a definition change (8-11); signed board delivery,
leader plan and child card, human gate, and rework attempt cap (12-15); the
pull-request rejection signal (including a signed delivery on the unified App
route), lesson turn and draft PR, lesson publication and selection, and
card-text/missing-role bounds (16-19); durable card claim contention and
stale-token fencing (20); card, run, and pull-request ledger reads with cursor
paging and `factoryctl ledger` (21); principal attribution on runs, `runmeta`,
and ledger entries, including unknown and non-user actors (22); the leader
question park, `/answer issue_comment` confirmation, replay and refusal, ledger
record, and gate survival (23); strict `compute` validation for ephemeral,
persistent, and unknown fields (24); live verify pods against passing and
failing pinned commits plus real-bundle validation (25); and signed `check_run`
plus changes-requested review feedback on the unified route starting bounded
follow-ups on one linked branch/PR while preserving card column, gate,
approvals, and attempt, with marked card/PR comments, durable dedupe,
bot/self-App/closed/merged/stale/busy/cap stops, and ledger facts (26). The
verify check uses the repository catalogue's digest-pinned runner, runs the
catalogue checks and model review, and asserts verification routing and ledger
recording. Board handoff, inbound board, pull-request, and PR-feedback checks
drive `cmd/board-stub`, not live GitHub; lesson turns in checks 16-17 use a
local lesson gateway stub, while checks 18-19 drive leader turns through the
in-cluster model gateway.

The transcript is written to
`ledger/evidence/acceptance-<timestamp>.md`; `KEEP_RESOURCES=1` keeps the run's
Sandbox and Secret for debugging. On exit without `KEEP_RESOURCES=1`, the
script deletes only test rows whose card key starts with
`card-ws-acceptance-`. Live GitHub board and App-path evidence lives under
`ledger/evidence/`; see
[docs/board-integration.md](docs/board-integration.md#live-board-smoke-check).

### Production-profile install acceptance

```sh
bash scripts/acceptance/prod-core-install.sh   # or make acceptance-production
```

This script installs the external-only production profile into isolated
namespaces (`agentarch-prod-accept` and `agentarch-prod-accept-fixtures`) on
the shared local cluster. It builds a small fixture binary
(`scripts/acceptance/prod-core-fixtures/`) that serves an OIDC issuer over TLS
signed by a private CA, a LiteLLM-compatible management API and an
OpenAI-compatible gateway sharing key state, and an OTLP/HTTP receiver that
counts incoming requests and payload bytes without parsing spans, and it
creates a disposable Postgres database and runtime role, an external Temporal
namespace and task queue, and a pre-created Secret. It then proves one-pass
`helm upgrade --install` including the migration hook, `helm test` and
secret-free NOTES, OIDC 401 rejection and `requested_by`/`approved_by`
attribution with client identity overrides refused, the run lifecycle and key
revocation, a control-plane rollout restart preserving reads, cancel, approval,
revoke and idempotent replay/409, two API replicas plus the separate Temporal
worker, external NetworkPolicy connectivity with default-deny and CA trust, and
cleanup of its namespaces, release, database, role, Temporal namespace and
fixture image. Pass `PROD_ACCEPT_CHART='oci://...'` to run the same acceptance
against a published chart artifact, and `PROD_ACCEPT_KEEP=1` to leave resources
in place for debugging. The transcript goes to
`ledger/evidence/production-core-install-<timestamp>.md`; secret values are
never written to the transcript.

Prerequisites and limits: run it after the shared local stack is installed (it
uses the `control-plane` Postgres pod, existing agent-sandbox CRDs/controller,
Temporal, and a Docker daemon with a `docker://` k3s runtime). The OIDC issuer,
LiteLLM-compatible management API, OpenAI-compatible gateway and OTLP/HTTP
receiver are in-memory fixtures; no real IdP, LiteLLM, gateway or OTLP backend
is exercised, the OTLP receiver does not parse spans, Temporal TLS/mTLS/API-key
is not exercised, and the rollout check is a Kubernetes `rollout restart`, not
node failure. The accepted PR #103 lease-pause residual race remains documented
in `docs/run-api.md` and `docs/upgrade.md`.

Narrower targets are available when you do not need the whole gate:

```sh
make build          # go build ./...
make test           # go test ./...
make lint           # gofmt check and go vet
make openapi        # contract parse and invariants
make helm-lint      # helm lint deploy -f values-production.example.yaml and -f values-local.yaml
make helm-template  # render both documented profiles and assert the contract
make chart-render-matrix  # production/local/override/fail-fast render checks
make observability-verify     # observability chart lint, render, dashboards, RBAC, redaction
make observability-log-check  # needs the observability release: fixture key through Loki
make dev-litellm-logs         # tail the compose LiteLLM proxy logs
```

CI runs the Go build, vet, and tests, the factory definition validator, the
chart lint and render, and the OpenAPI parse and invariants. A `guard` job
rejects the dev-only literal outside the local profile, the bootstrap script,
and `docs/`. It does not run `make dev-up` or the acceptance.

## Where to read more

- [Install checklist: one-pass production install](docs/install-checklist.md)
- [Platform Helm chart: values, Secrets, published artifacts](deploy/README.md)
- [Run API behavior and limits](docs/run-api.md)
- [Read-only MCP endpoint for local agents and OIDC token helper](docs/mcp.md)
- [Team-owned agent configuration, starter, and validator](docs/team-config.md)
- [Specialist workflows: triggers, results, comments and gate evidence](docs/specialist-workflows.md)
- [Runtime recipes and the platform harness base](docs/runtimes.md)
- [Local development environment](docs/dev-environment.md)
- [Secrets and environment variables](docs/secrets.md)
- [Upgrading from Agento to AgentArch](docs/upgrade.md)
- [Squad configuration](docs/squad.md)
- [Board integration and live smoke check](docs/board-integration.md)
- [Observability stack: metrics, dashboards, logs](docs/observability.md)
- [Coding harness and the GitHub App](docs/coding-harness.md)
