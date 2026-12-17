# Team-owned agent configuration

A team owns the agents its workspace runs: their instructions, model choice,
skills, and the optional board mapping, run policy, runtime image and MCP
servers. The platform owns the runtime images it ships, the model catalogue,
the credentials, and the store that versions a workspace's configuration. Teams
write YAML in the company's configuration repository; the platform publishes
it as an immutable snapshot, and every run records which snapshot it used.

## One repository per company installation

A company installation keeps exactly one configuration repository, for example
`company-agentarch-config-repo`; the name is the company's choice. It holds every
team's definitions, so there is one source, one revision, one allow-list, and
one audit trail:

- **Onboarding is a pull request.** A team adds `factory/<workspace>/` and
  merges it. The merge puts the folder in Git; it does not publish anything
  yet. `factoryctl init` scaffolds a valid repository from the starter, or you
  can copy the starter with safe defaults, squad routing, members and
  implementation and verifier agents from `examples/workspace/`; see
  [Starter workspace template](workspace-template.md).
- **CODEOWNERS per folder is ownership.** A team owns its workspace folder;
  the platform owns the catalogue, the loader, the workflow file, and the
  deployment. A change to an already-enabled workspace needs no platform file
  change; a new workspace and a catalogue change do. The split is in
  [Ownership](#ownership).
- **The platform's allow-list is the publish switch.** The platform's
  `control-plane.factory.workspaces` names the workspaces it publishes. A
  merged folder the list does not name is skipped, not fatal, so a definition
  waits for approval instead of going live. See
  [Publish and roll out](#publish-and-roll-out).

The platform keeps what a team must not control. The catalogue file,
`factory/catalog.yaml`, is in the tree but platform-owned: a team file may only
name entries the catalogue declares, and the model allowance and bundle
environment behind those names come from the platform release, not from the
team's file. A team
may pin the image for a catalogue bundle in `runtime.yaml`, but only to a
digest-pinned image from a registry the platform's `ALLOWED_IMAGE_REGISTRIES`
names. Credentials stay in Kubernetes Secrets and never enter the repository.
The platform's own release is not a team artifact.

### What the tree expresses today

| Item | Today |
| --- | --- |
| Agent and instructions | Yes; `instructions` is required and capped at 64 KiB |
| Runtime | A bundle name from `factory/catalog.yaml`; the image is the bundle's, or the workspace's `runtime.yaml` override |
| Model | A name from the catalogue and the bundle's allowed list |
| Skills | Names the bundle ships, plus optional workspace skill content under `skills/` |
| Workspace defaults | `runtime` and `model` for its agents |
| Team | No entity; the workspace folder is the unit |
| Project and board settings | `board:` in `factory.yaml`; the mapping is pinned into a run at create |
| Per-team run policy | `policy:` in `factory.yaml`; create enforces timeout and budget bounds, and the workflow runs an approval gate |
| A runtime image pinned by a team | Yes; `runtime.yaml`, digest-pinned and checked against the platform registry allow-list |
| Execution compute slot | Yes; `runtime.yaml` `compute.mode`, strict and `ephemeral` only in this slice |
| Squad and stage routing | Yes; `squad.yaml` maps board columns to leader, agent, verify, human or none stages, optional success/failure destinations, and child-card limits |
| Workspace members | Yes; `members.yaml` maps GitHub logins to stable member ids for attribution |
| Lessons | Yes; `lessons/*.yaml` selected by role/stage, expiry and supersession and omitted when conflicting |
| Skill content | Yes; `skills/<name>/` published as an immutable ConfigMap and mounted at `/skills` |
| MCP servers | Yes; `mcp.yaml`, rendered into `mcp.json` in the run Secret and mounted at `/run/secrets` |
| Workflows | No; the run and card workflows are platform code |

All the optional shapes ship: `board:`, `policy:`, `runtime.yaml`, `mcp.yaml`,
`skills/`, `squad.yaml`, `members.yaml`, and `lessons/`. A tree that uses none
keeps the behaviour it had before they existed. Per-team policy is enforced: create computes the effective timeout and
budget, refuses an over-cap request with `422`, and the workflow waits for an
approval decision when the workspace requires one. A `max_seconds` or `max`
must be paired with its `default_seconds` or `default`: publish rejects a max
without one, because a silent request would otherwise fall back to the
platform's timeout or to an uncapped key instead of staying under the team's
ceiling ([Run API › Policy and approval](run-api.md#policy-and-approval)).

Team-pinned runtime images, skill content and MCP servers are part of the
run's pod contract: a team image runs its own entrypoint, skill content is
mounted read-only at `/skills`, and MCP configuration reaches the pod only as
the rendered `mcp.json` in its Secret. The registry allow-list and the MCP host
allow-list both fail closed: an empty `ALLOWED_IMAGE_REGISTRIES` refuses every
`runtime.yaml` image, and an empty `MCP_ALLOWED_HOSTS` approves no MCP host, so
a deployment that enables either capability must name what it trusts.

The source tree is:

```text
factory/
├── catalog.yaml                  platform-owned: runtime bundles, model catalogue
└── <workspace>/                  workspace slug; the folder name is the workspace id
    ├── factory.yaml              team defaults, optional board: and policy:
    ├── runtime.yaml              optional: digest-pinned images and compute mode
    ├── mcp.yaml                  optional: MCP servers and credential slots
    ├── squad.yaml                optional: leader, members, stages, limits, children
    ├── members.yaml              optional: stable member ids and GitHub logins
    ├── agents/
    │   └── <agent>.yaml          one agent: bundle, model, skills, instructions
    ├── lessons/
    │   └── <lesson>.yaml         optional: reviewed lessons selected per run
    └── skills/
        └── <skill>/SKILL.md      optional: workspace skill content
```

## Starting a new workspace and its board

A new company installation follows one sequence. Steps that need credentials or
cluster access refer to the [Install checklist](install-checklist.md); this
section covers the repository and board parts.

The currently published `v0.3.1` `factoryctl` image digest
(`sha256:46cea1e1…`) predates `init` and `board-init`. Until the next release
publishes and pins the updated image, run steps 1 and 3 from a `factoryctl`
binary from a platform release that includes them (or `go run
./cmd/factoryctl` from a platform checkout); the existing digest remains valid
for `validate` and for the generated validation workflow.

1. **Scaffold the configuration repository.**
   `factoryctl init --dir <config-repo> --workspace <workspace-id>` creates a
   valid tree from the starter embedded in the CLI: `catalog.yaml` (the shipped
   catalogue, or a supplied platform catalogue copied verbatim with
   `--catalog`), the `<workspace-id>/` folder with `factory.yaml`, `squad.yaml`,
   `members.yaml` and both agents, `.github/CODEOWNERS`, and
   `.github/workflows/factory.yml` calling the reusable
   `factory-validate` workflow with a digest-pinned validator image. It refuses
   existing files or a non-empty directory unless `--force`, supports
   `--dry-run` to list the files, validates the rendered tree with the platform
   loader and limits before reporting success, and prints every remaining
   placeholder plus the next steps. Placeholders cover workspace id, board
   project and columns, member logins, approver, agent instructions, CODEOWNERS
   handles, and the workflow ref and image digest. See
   [Scaffold a configuration repository](workspace-template.md#scaffold-a-configuration-repository-with-factoryctl-init).
2. **Fill the placeholders and validate.**
   Replace the board, member, approver and instruction placeholders, then run
   `factoryctl validate --source <config-repo>` (the generated tree already
   passes before the edits). Commit and push the repository.
3. **Provision the board.**
   `factoryctl board-init --owner <login> --owner-type user|org --title "<title>"
   --source <config-repo> --workspace <workspace-id>` finds or creates the
   GitHub Projects v2 project, creates or ensures the `Status` single-select
   field and board view, and prints the project number and the remaining
   configuration steps. It derives the Status options deterministically from
   the workspace: `squad.yaml` stage columns in declaration order, then
   `success_column` and `failure_column`, deduplicated. It only appends missing
   options; existing options, cards and extra columns are preserved, and it
   never deletes or renames a column, so rerunning is idempotent. A token from
   `GITHUB_TOKEN` (or `--token-env`) needs the `project` scope and permission to
   edit the project; it is never printed. `--dry-run` prints the GraphQL plan
   without calling GitHub. Owner-type mismatches, missing permissions and
   unconfirmed mutations fail with specific messages.
4. **Map the project in the tree.**
   Put the reported number in `<workspace>/factory.yaml` `board.project_number`
   as a quoted string, and keep `success_column`, `failure_column` and the
   `squad.yaml` stage columns matching the project's `Status` options.
5. **Create the Secrets and install.**
   Create the platform-owned `agentarch-board-<workspace>` and
   `agentarch-git-<workspace>` Secrets with the [Install checklist](install-checklist.md)
   steps, then perform the one Helm install. Never put credentials in the
   repository.
6. **Enable, sync and verify.**
   Add the workspace to the platform's `control-plane.factory.workspaces`
   allow-list, point factory sync at the configuration repository, sync, and
   run the checklist smoke check.

`factoryctl board-view` remains available for adding or updating additional
named views on an existing project (see
[External board integration](board-integration.md#creating-a-board-view)). The
starter workspace in `examples/workspace/` is the single canonical source both
`init` and manual copies use; `make factory-validate` validates it along with
the shipped tree.

## Authoring

Every file is strict YAML: an unknown key is an error, not something the
loader ignores. Every key below is required except `runtime`, `model`, and
`skills`.

```yaml
# factory/ws-acceptance/agents/agent-acceptance.yaml
agent: agent-acceptance
runtime: stub-shell              # bundle name from catalog.yaml
model: deepseek-flash            # optional; see the model order below
skills:
  - go-testing                   # a bundle skill or a workspace skill
instructions: |
  Reply with exactly: agentarch-run-ok
```

Rules the loader enforces for an agent:

- the file and the field are named in every finding, and the loader returns
  every finding at once, so one pull request fixes all of them;
- two agents with one name in a workspace fail, naming both files. The
  duplicate is reported once both files decode strictly; a file that also has
  an unknown key reports that decode error first;
- a runtime bundle or model not in `catalog.yaml` is an error; a skill must be
  in the bundle's `skills` list or be a workspace skill directory, and a name
  that is both is an error;
- an agent's model must be in both the catalogue and the bundle's `models`
  list;
- `instructions` is required and capped at 64 KiB;
- workspace and agent names are lowercase letters, digits, dot, underscore, or
  dash, at most 63 characters.

### Workspace settings (`factory.yaml`)

`factory.yaml` sets the defaults an agent inherits when it names nothing, and
carries the optional `board:` and `policy:` blocks. Every block is optional; a
file that omits them keeps the behaviour the platform had before they existed.

```yaml
# factory/<workspace>/factory.yaml
runtime: stub-shell
model: deepseek-flash

board:
  provider: github
  project_number: "7"            # quoted: the loader rejects an unquoted number
  success_column: Review
  failure_column: Blocked

policy:
  timeout:
    default_seconds: 900         # required when max_seconds is set
    max_seconds: 7200
  budget_usd:
    default: 1.00                # required when max is set
    max: 10.00
  approval:
    required: true
    timeout_seconds: 3600        # required when required is true
```

Rules the loader enforces:

- `board.provider` must be `github`; `project_number` must be a quoted string;
  `success_column` and `failure_column` are required and must differ.
- A run that names an `external_ref` needs a workspace with a `board:` mapping.
  Create compares the request's `board` with the pinned `project_number`; a
  workspace with no mapping, or a card on another project, is refused with
  `422` before a key is minted or a pod exists.
- `policy.timeout.default_seconds` must not exceed `max_seconds`; the same rule
  applies to `policy.budget_usd.default` and `max`. Values must be greater than
  zero. A `max_seconds` or `max` without its default is a publish error, so a
  request that omits the field stays under the team's ceiling instead of
  falling back to the platform's timeout or to an uncapped key.
- `policy.approval.required: true` requires a positive
  `policy.approval.timeout_seconds`; no default window is invented.
- A team maximum above the platform ceilings fails publish. The ceilings are
  `POLICY_MAX_TIMEOUT_SECONDS` (default `86400`) and `POLICY_MAX_BUDGET_USD`
  (default `50`), set from the chart's `control-plane.factory` values.
- Create applies the request's value, then the workspace default, then the
  platform fallback. A supplied value above the workspace max is refused with
  `422`, never clamped, and the effective value is checked against the platform
  ceilings too.

The board mapping is pinned into the workflow input at create, so a merge
during a run cannot move its card to a different column. The platform reads the
workspace's credentials from the Secret `agentarch-board-<workspace_id>` at
handoff time. A run created before the mapping was pinned falls back to the
ConfigMap of the same name for one release; the ConfigMap is not the primary
mapping for a current run.

### Runtime image (`runtime.yaml`)

A workspace may pin its own image for a catalogue bundle. The map key must name
a bundle in `catalog.yaml`; the image must be digest-pinned, and its registry
must appear in `ALLOWED_IMAGE_REGISTRIES`:

```yaml
# factory/<workspace>/runtime.yaml
images:
  coding: ghcr.io/acme/coding-harness@sha256:<64 hex characters>
```

The image replaces the bundle's catalogue image. The adapter removes the
SandboxTemplate's `command` and `args` for a team image, so the image's
`ENTRYPOINT` is the harness. A catalogue image keeps the template's shell
runner. The bundle still supplies the model allowance, environment entries and
skill contract; `runtime.yaml` changes only the image. For a coding or verify
bundle the team pin may repeat the catalogue's digest but may not diverge from
it.

A tag is rejected because a moving tag would make the snapshot's digest lie
about what runs. An unknown bundle and a registry outside the allow-list are
publish errors. The allow-list fails closed: with `ALLOWED_IMAGE_REGISTRIES`
empty, every team image is refused, while a catalogue-only tree still loads.

`runtime.yaml` may also declare the compute slot:

```yaml
# factory/<workspace>/runtime.yaml
compute:
  mode: ephemeral
```

An absent `compute` block means the effective mode is `ephemeral`, so existing
workspaces and old snapshots keep their behaviour and digest. A present block
requires `mode`, and the only accepted value is `ephemeral`. `mode: persistent`
is refused with a message naming the file, the field `compute.mode`, the slice
limit, and the supported value; any other mode names the supported value. An
unknown field under `compute` fails strict YAML decoding naming the file and
field. The block is snapshot-pinned with `omitempty`, and the resolved mode
travels on the run read as `compute`, in workflow input, and in `runmeta`; the
sandbox adapter still creates the ordinary ephemeral Sandbox.

### Squad, members, and verification (`squad.yaml`, `members.yaml`)

`squad.yaml` routes a card's board columns. Each stage has a unique `column`
and `priority`, and one of these actions:

```yaml
# factory/<workspace>/squad.yaml
leader: coder
members:
  - role: developer
    agent: coder
  - role: verifier
    agent: verifier
stages:
  - column: Development
    action: agent
    role: developer
    on_success: Verify
    on_failure: Blocked
  - column: Verify
    action: verify
    role: verifier
    on_success: Review
    on_failure: Blocked
  - column: Blocked
    action: agent
    role: developer
  - column: Review
    action: human
    approvers: [alice]
limits:
  max_attempts: 2
  human_timeout_seconds: 3600
children:
  enabled: true
```

- `action: agent` starts an agent run for the role; `action: leader` asks the
  leader for a plan or question; `action: verify` starts a verifier run for the
  role; `action: human` parks at a gate with optional `approvers`; `action:
  none` only records the stage.
- A verifier role must bind an agent whose runtime is a `kind: verify`
  catalogue bundle. A non-verify stage may not bind a verify agent, and a
  verify stage may not bind a coding or shell agent. A verify stage pins its
  target from the card's latest implementing run with a linked pull request and
  non-empty head commit; a missing target posts a fenced refusal and starts no
  pod.
- `on_success` and `on_failure` must name configured stages, never the stage
  itself. `on_failure` must start work (`agent`, `leader`, or `verify`);
  `on_success` must reach work or a human gate (`agent`, `leader`, `verify`, or
  `human`). Omitted `on_success` keeps the workspace `success_column`; omitted
  `on_failure` keeps the workspace `failure_column`. Both edge sets share one
  cycle check, so `Development -> Verify -> Development` is refused and names
  the cycle.
- `limits.max_attempts` caps rework attempts (default 2, ceiling 8).
- Pull-request feedback is a non-column card event. A verified failing
  `check_run` or a human changes-requested review on the unified route starts at
  most one bounded follow-up coding run for the card without changing its
  stage, gate, approvals, or attempt, and without adding a stage run. The
  follow-up reuses the linked original run's role and agent (resolved from the
  run record or `runmeta`, falling back to the current stage's role and agent,
  then the first squad member) and must resolve to a `kind: coding` agent; a
  non-coding result is refused with `422` and recorded as a skip/stop, never
  queued. The durable per-card cap is three automatic follow-ups, independent
  of `limits.max_attempts`; feedback is deduplicated durably per `(repository,
  pull request, head SHA)`. A started follow-up and terminal skips (closed,
  merged, stale, cap) consume the head; transient skips (busy slot, unavailable
  PR state, refused start) leave it retryable for a later delivery. A
  same-repository head and a card-owned pull-request link whose branch and
  original run match are required. Closed or merged pull requests, stale or
  changed heads, unavailable state, the cap, a busy workspace coding slot, a
  refused start, a no-change wrapper result, or a failed, canceled, timed-out,
  budget-exhausted, or workflow-error follow-up record a skip or stop with one
  marked card comment and one marked PR comment; no follow-up is queued or
  polled, and the card settles each follow-up to `succeeded` or `stopped`.

`members.yaml` maps stable member ids to display names and GitHub logins:

```yaml
# factory/<workspace>/members.yaml
members:
  - id: member-alice
    display_name: Alice Reviewer
    github_logins:
      - alice
```

Ids, display names and logins are required and non-empty; duplicate ids or
logins (compared without case) are refused naming the file and field. A
delivery sender whose GitHub login maps is recorded as `kind: member` with that
stable id and `resolution: member_login` on the card, claim requester, run
`requested_by`, `runmeta`, and ledger actor. An unmapped `User` is recorded as
`kind: workspace` with the workspace id and `resolution: unknown_user`; a bot or
organization is recorded as `kind: service`, id `<lower actor type>:<login>`,
with `resolution: non_user_actor`. A missing sender is `missing_actor`, and a
direct API create is `api_request`.

The shipped catalogue includes a platform-owned `bundles.verify` entry pinned
by digest to the published `0.6.0` verify runner:
`ghcr.io/agentarchdev/agentarch/verify-runner@sha256:bf38fc2c139aada70aa981bf3c35989b6023f604b7e5b4ee06627f762f7cbefe`
(built from commit `091c582` by the `runtime-image.yml` `workflow_dispatch`
run `49941715888`). The runner computes the full PR-base review diff with
bounded merge-base deepening and parent fallback.
It carries `kind: verify`, allowed models, a non-empty `checks` list of command
lines, positive `max_execution_seconds`, and resources requests/limits
including `limits.ephemeral-storage`. `checks` is required for a `kind: verify`
bundle and rejected on other kinds, and the platform injects it into the
verify pod as `AGENTARCH_VERIFY_COMMANDS`; the runner refuses to guess a
default command. When the target run recorded a pull request base commit, the
adapter also injects it as `AGENTARCH_TARGET_BASE_COMMIT` so the review covers
the full PR diff rather than only the head commit. A workspace adds a verify
agent (`runtime: verify`), a
verifier member role, and a verify stage with `on_success`/`on_failure`
destinations. To publish a new verify runtime image, trigger the
`runtime-image.yml` `verify-image` job to push and cosign a multi-arch digest,
then update the catalogue digest and run `go run ./cmd/factoryctl validate
--source factory`.

### MCP servers (`mcp.yaml`)

A workspace may declare MCP endpoints. Each entry has an HTTPS endpoint, a
transport (`http` or `sse`), and an optional credential slot:

```yaml
# factory/<workspace>/mcp.yaml
servers:
  docs:
    endpoint: https://mcp.internal.example/mcp
    transport: http
    credential: docs-token       # a slot name, never a Secret name
```

Rules:

- An endpoint must be HTTPS, must not carry a user or password, and its host
  must appear in `MCP_ALLOWED_HOSTS`. An empty host list approves no host.
- `transport` is `http` or `sse`. `stdio` is not accepted: that would run a
  command from the tree with the platform's identity.
- `credential` is a slot name, not a Secret name. The platform resolves it to
  the Secret `agentarch-mcp-<workspace>-<slot>`, reads the `token` key, and
  renders the document `{"mcpServers":{...}}` with an
  `Authorization: Bearer <token>` header. The tree never names the Secret.
- A slot whose Secret is missing fails create with `422` naming the object,
  before a key is minted or a pod exists. An empty `token` is caught when the
  adapter renders `mcp.json`, so the run fails instead of starting with an
  unauthenticated server.
- The rendered `mcp.json` lives only in the run Secret; the adapter mounts it
  read-only at `/run/secrets` and sets `AGENTARCH_MCP_CONFIG` to its path. The
  credential never becomes an environment value.

### Skill content (`skills/`)

Every directory under `skills/` is one skill. The directory name follows the
same lowercase/digits/dot/underscore/dash grammar as a workspace or agent name,
and the directory must contain `SKILL.md`:

```text
factory/<workspace>/skills/<skill>/SKILL.md
factory/<workspace>/skills/<skill>/<supporting files>
```

Rules:

- Only regular UTF-8 files are accepted; symlinks and binaries are errors. A
  binary belongs in the runtime image.
- One skill is at most 256 KiB; all skill content in a workspace is at most
  768 KiB. Content is published as a separate immutable ConfigMap, so a change
  versions the workspace without putting the files in the snapshot ConfigMap.
- A skill named in an agent must resolve to either a bundle skill or a
  workspace skill, never both. An unreferenced workspace skill is still
  validated and published; it is not an error.
- Skill content is mounted read-only at `/skills`; `AGENTARCH_SKILLS` carries
  the comma-separated names and `AGENTARCH_SKILLS_DIR` is set when the run has
  workspace content. The shipped stub runner does not read either; a real
  runner resolves one level from `AGENTARCH_SKILLS` and does not follow skill
  dependencies.

### Catalogue

The catalogue is platform-owned. A team file may name what appears there and
nothing else; credentials and the model allowance stay with the platform, and
a `runtime.yaml` image override is checked against the platform's registry
allow-list.

```yaml
# factory/catalog.yaml
bundles:
  stub-shell:
    # Digest-pinned: a tag would let the image move under a fixed version.
    image: busybox@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662
    default_model: deepseek-flash
    models:
      - deepseek-flash
      - deepseek-chat
    skills:
      - go-testing
    env:
      - name: AGENTARCH_RUNNER
        value: stub-shell
models:
  deepseek-flash:
    provider: deepseek
  # The upstream still serves the legacy alias; keeping it costs nothing and
  # lets a caller stay on it deliberately. New configurations default to flash.
  deepseek-chat:
    provider: deepseek
```

The shipped example defaults to `deepseek-flash`. `deepseek-chat` stays in the
catalogue as the legacy alias because the upstream still answers it.

A bundle's `env` entries are injected into the agent container. They may use a
literal `value` or a `secret_key_ref` naming a Secret the platform mounts; a
team never writes either. An entry cannot shadow a name the platform injects:
the server's value wins.

### Model selection

A run's model is chosen in this order:

1. `model` on the create request (`model_source=request`);
2. `model` on the agent (`model_source=agent`);
3. `model` in the workspace's `factory.yaml`;
4. the bundle's `default_model`.

`model` is optional on the request. When the request omits it, the agent's
resolved model is used and the run records `model_source=agent`; an explicit
request model records `model_source=request`. An empty string is rejected: omit
the field instead.

An unknown model supplied by the request is still accepted at create and fails
in the pod, which preserves the existing run-API behavior. A model the source
tree names must be in the catalogue and allowed by the bundle, so a bad choice
is a pull-request failure rather than a run failure.

## Validate before review

One loader runs in CI, in the Makefile, and in the platform:

```sh
make factory-validate
# or, against any tree:
go run ./cmd/factoryctl validate --source factory
```

The CI job runs the same command on every push and pull request. A deliberate
typo fails with the file and the field:

```text
factory/ws-acceptance/agents/agent-acceptance.yaml: field "runtime": unknown runtime bundle "stub-shll": bundles are defined in catalog.yaml
```

The same loader applies the platform limits when a tree is published:
`allowed-registries`, `mcp-hosts`, `policy-max-timeout-seconds` and
`policy-max-budget-usd` default from `ALLOWED_IMAGE_REGISTRIES`,
`MCP_ALLOWED_HOSTS`, `POLICY_MAX_TIMEOUT_SECONDS` and `POLICY_MAX_BUDGET_USD`.
CI runs with its own defaults, so it reports the same findings unless the
deployment narrows an allow-list or lowers a ceiling; those limits always apply
at publish.

### In the configuration repository

A company's configuration repository does not copy the loader: it calls
`.github/workflows/factory-validate.yml` in the platform repository, which is
a `workflow_call` workflow. By default it checks out the caller's tree, pulls
the published validator image, and runs the same `factoryctl validate` the
platform runs. The caller needs no checkout of the platform, no Go toolchain,
and no secret: this repository and its image are public. It needs a
GitHub-hosted Ubuntu runner, and its own `GITHUB_TOKEN` checks out its tree; a
reusable workflow cannot target a self-hosted runner.

Pin the image by digest so review and publish use the same loader, and set the
workflow's limit inputs when the deployment narrows a platform ceiling or
allow-list. [Validator image](validator-image.md) covers the image, how to pin
it, the flags behind those inputs, and the source fallback.

```yaml
# .github/workflows/factory.yml in company-agentarch-config-repo
name: factory
on:
  pull_request:
  push:
    branches: [main]
permissions:
  contents: read
jobs:
  validate:
    uses: agentarchdev/agentarch/.github/workflows/factory-validate.yml@0123456789abcdef0123456789abcdef01234567
    with:
      source-path: .                         # the tree root in the caller
      validator-image: ghcr.io/agentarchdev/agentarch/factoryctl@sha256:46cea1e1dce3573c05e5207db856759fa11975210f0d43ad8891645f5bf8d4c7
```

**A private platform repository** uses the workflow's source fallback
(`validator-image: source`), which checks out `validator-repository` at
`validator-ref` and needs Go and the module proxy. That fallback keeps the
older two requirements:

1. **The validator repository must allow the call.** Its Actions settings must
   configure *Access* for workflows outside the repository. When access is
   none, a caller fails before any job, with no job logs, and the run page says
   "This run likely failed because of a workflow file issue". In a company
   installation, the platform repository and the config repositories share an
   organization, so the platform owner sets the platform repository's access
   to that organization.
2. **The caller must supply a token that can read the validator repository.**
   `actions/checkout` runs with the caller's `GITHUB_TOKEN`, which is scoped to
   the caller repository and cannot read a private validator. Pass one secret:
   `validator-token`, a fine-grained personal access token with **Contents:
   Read** on the platform repository, or a GitHub App installation token
   installed on it with the same permission. The workflow uses it only for the
   validator checkout; the caller's tree checkout and the validation use the
   caller's token. Store the value as the config repository's
   `VALIDATOR_TOKEN` secret.

```yaml
jobs:
  validate:
    uses: acme/private-agentarch/.github/workflows/factory-validate.yml@<commit>
    with:
      source-path: .
      validator-image: source
      validator-repository: acme/private-agentarch
      validator-ref: <commit>
    secrets:
      validator-token: ${{ secrets.VALIDATOR_TOKEN }}   # Contents: Read
```

With access allowed and no token against a private validator, the job starts
and the fallback checkout fails (observed):

```text
remote: Repository not found.
##[error]fatal: repository 'https://github.com/acme/private-agentarch/' not found
The process '/usr/bin/git' failed with exit code 128
```

Where a private validator's token comes from depends on who owns the two
repositories:

- **Same organization.** Store it once as an organization secret and grant it
  to the config repositories that call the workflow.
- **Different organizations.** A private validator cannot be shared with an
  unrelated organization: the access policy has no cross-organization setting,
  and organization secrets do not cross organizations either. Use a public
  mirror or fork of the platform repository, mirror the validator image, or
  copy the workflow's steps. A public mirror needs no `validator-token`.

`permissions: contents: read` is enough for the caller's tree and the run; the
workflow accepts no other secrets. A caller in the validator repository itself
may omit the secret, because the fallback step uses the caller's `GITHUB_TOKEN`.
A caller that uses the source fallback with no egress to the Go proxy must
vendor the module cache or copy the steps; the image path needs neither.

A tree that would not load fails the pull request with the same file-and-field
finding `make factory-validate` prints, so the bad definition never reaches the
platform's allow-list.

## Publish and roll out

`factoryctl sync` validates the tree, then writes one immutable ConfigMap per
workspace version, one immutable ConfigMap for its skill content when it has
any, and one pointer per listed workspace:

```text
agentarch-factory-<workspace>-<digest12>         immutable: version=<digest>, factory=<workspace settings JSON>, agent.<name>=<json>, mcp=<servers JSON when declared>, skills=<skills ConfigMap and digests when present>
agentarch-factory-skills-<workspace>-<digest12>  immutable: index.json plus the skill files, when the workspace has skill content
agentarch-factory-<workspace>                    pointer: current=<snapshot name>, version=<digest>, skills=<skills ConfigMap name>
```

The snapshot ConfigMap keys are `version`, `factory` (the `factory.yaml`
settings as JSON), `agent.<name>` (one resolved agent per key), and
`mcp`/`skills` when the workspace declares them. Kubernetes ConfigMap keys
cannot contain `/`, so an agent is stored as `agent.<name>` rather than
`agents/<name>`.

When the tree came from a Git checkout, the snapshot, the skills ConfigMap and
the pointer also carry the source annotations
`agentarch/factory.source.repository` and
`agentarch/factory.source.commit`; see
[Which commit produced a version](#which-commit-produced-a-version).

`<digest>` is the SHA-256 of canonical JSON of the resolved workspace: agents
sorted, defaults applied, platform bundle values included, and the board
mapping, policy, MCP servers and skill content digests included when declared.
Comments and file order do not change it. The object name uses the first 12
characters; the run records the full digest.

Two callers use the same code path:

- `make factory-sync` publishes the repository tree for the local profile;
- the control plane's watcher re-reads `FACTORY_SOURCE_DIR` on
  `FACTORY_SYNC_INTERVAL` (default 30s). A git-sync sidecar or a mounted volume
  refreshes that directory; the loader reads files, never the Git protocol.

The platform owns the publication list: `FACTORY_WORKSPACES`, set from the
chart's `control-plane.factory.workspaces`. An empty list publishes nothing,
and a folder the list does not name is skipped, not fatal. That is the approval
step: a team's merged folder is present in Git but has no snapshot and cannot
run until the platform adds it.

### Which commit produced a version

The version stays the content digest. Provenance is recorded beside it and
never inside it, so two commits that resolve to the same content are still one
version; the object name, the data, and what a run records do not change.

- The immutable snapshot, the skills ConfigMap and the pointer carry
  `agentarch/factory.source.repository` and `agentarch/factory.source.commit`.
- `factoryctl sync` prints `source <repository>@<commit>`, and the control
  plane's watcher logs the same pair on each pass.
- Annotations are metadata. A later sync whose content digest is unchanged can
  refresh them on the existing immutable snapshot; the versioned data and the
  object name stay fixed.

```text
source git@github.com:acme/company-agentarch-config-repo.git@0123456789abcdef0123456789abcdef01234567
wrote configmap/agentarch-factory-ws-acceptance-0123456789ab (version 0123456789ab...)
```

The commit is read from the checkout, not from a hand-set value. The control
plane image has no git binary, so the loader reads the files git leaves.
Verified against `registry.k8s.io/git-sync/git-sync:v4.4.0` with the chart's
arguments (`--root=/factory --link=source`):
the sidecar keeps `/factory/.git`,
makes `/factory/source` a symlink to `.worktrees/<commit>`, and that worktree's
`.git` file names a gitdir whose `HEAD` is the commit. The repository URL comes
from the checkout's origin remote. An ordinary checkout is read the same way
(`HEAD`, then the ref, loose or packed), so running the tool against a source
subdirectory such as this repository's `factory/` also records its parent
repository and commit.

Limits: a mounted volume or copied tree with no `.git` has no checkout to read.
The sync then prints `source unknown@unknown` and writes no provenance
annotations rather than inventing a commit; the documentation does not claim
one. If the checkout exists but the commit cannot be resolved, the repository
is recorded and the commit is not: the sync prints `<repository>@unknown`.
Credentials in an HTTP(S) remote are stripped before the URL is recorded.

Rollout is two steps, matching how the reference introduces a workspace:

1. **Land the definition.** The team's pull request adds
   `factory/<workspace>/`. After it merges the folder is in Git, but the
   platform's list does not name it, so nothing is published and no run uses
   it.
2. **Enable the workspace, then switch runs.** The platform adds the workspace
   to `control-plane.factory.workspaces` (a values change); the watcher
   publishes a snapshot on its next pass. Callers then name the new agent in
   `POST /v1/runs` (or the agent that already existed gains the new behavior);
   nothing is restarted.

The sync loop runs on an interval, so a merged change reaches the next run
without a deploy. Triggering `factoryctl sync` by hand is only for the local
loop or to shorten that interval.

### What a run records

Each run returns and stores:

- `config_version`: the full digest of the workspace snapshot the create
  resolved;
- `config_source`: the checkout's `repository` and `commit` when the snapshot
  has provenance, omitted when it does not; both fields are read-only and the
  create body never accepts them;
- `model_source`: `agent` when the request omitted `model`, `request` when it
  supplied one;
- the effective `timeout_seconds` and `budget_usd`, and the create's
  `external_ref` when one was supplied;
- the resolved `compute` mode, `requested_by` principal, and, for card-started
  runs, `stage`/`role`/`claim_id`/`parent`/`attempt`;
- for a verify run, `target_run_id`, `target_commit`,
  `target_pull_request` and the structured `verification` result;
- for a pull-request follow-up run, internal `branch`, `pr_update`, and
  bounded `pr_feedback` values (hidden from the public run read) and `branch`
  plus `pr_update` in `runmeta`; the public read keeps `stage` empty and
  preserves `role` and `attempt`, and the card records the update in `pr_fixes`
  with `pr_fix_count`.

The resolved agent, the pinned board mapping, the skills ConfigMap name and the
MCP server endpoints travel in the workflow input. The workflow holds the
agent's runtime, model, image, skills, instructions and bundle env in its own
state; the adapter turns them into the pod's `AGENTARCH_*` environment. A
definition change after the create cannot alter an in-flight run; a run keeps
the version it started with.

## Failure semantics

| Situation | What happens |
| --- | --- |
| Invalid source tree | `factoryctl validate` and `sync` exit non-zero, naming every file and field. The sync writes nothing. |
| Invalid tree reaches the watcher | It logs one line and leaves every pointer where it was. A bad merge never empties the factory. |
| Workspace absent from the allow-list | Not published: no snapshot is created or moved, so a create there fails with the missing snapshot. A folder can land before the platform enables it. |
| No snapshot for the workspace | `POST /v1/runs` returns 422 naming the missing ConfigMap and the workspace. No pod is created. |
| Snapshot ConfigMap malformed or version mismatch | The create returns 422 with the parse error or the mismatched names, not a startup failure. |
| Agent absent from the snapshot | The create returns 422 naming the agent, the snapshot, and its version. |
| `external_ref` with no board mapping | The create returns 422 naming the workspace and telling the caller to add `board:` or omit `external_ref`. |
| `external_ref.board` differs from `board.project_number` | The create returns 422 naming the card, both project numbers, and the workspace. |
| Request above the workspace policy max | The create returns 422 naming the field, the requested value and the cap; no run, key or workflow is created. |
| Approval required but the snapshot has no window | The create returns 422; a malformed or pre-check snapshot cannot run unapproved. |
| Skills ConfigMap or MCP credential Secret missing | The create returns 422 naming the missing object before a key is minted. |
| `runtime.yaml` sets `compute.mode: persistent` or an unknown field | Validation and publish fail, naming the file, field, slice limit or unsupported mode/field; no run can be created from that tree. |
| Verify stage binds a non-verify agent or verify agent sits on a non-verify stage | Validation and publish fail naming `squad.yaml` and the stage field; no run starts. |
| `on_success`/`on_failure` names a missing, self, non-work failure, or cyclic edge | Validation fails naming the stage field and the column or cycle; the tree publishes nothing. |
| `members.yaml` repeats an id or login | Validation fails naming the file and field; no snapshot is published. |
| Pull-request follow-up names a branch outside `agentarch/run-*`, mismatched feedback, or a non-coding agent | The follow-up is refused with `422` (invalid); the card records a skip/stop and posts one marked comment, and no run is queued. |
| Workspace coding slot is busy during a PR feedback update | The card records a `coding_busy` skip and posts one marked comment; nothing queues or retries automatically, but the skip does not consume the head, so a later delivery for the same head can retry. |
| Definition changes while a run is in flight | The run keeps its recorded `config_version`; the next create uses the new one. |
| Source is not a Git checkout | Published normally; no repository or commit is recorded, and the sync prints `source unknown@unknown`. |
| More than five versions for one workspace | The sync retains five, ordered by creation time then object name, and never deletes the current pointer's target. |

## Ownership

| Path | Owner |
| --- | --- |
| `factory/<workspace>/**` (including `runtime.yaml`, `mcp.yaml`, `skills/`, `squad.yaml`, `members.yaml`, `lessons/`) | the workspace's team |
| `factory/catalog.yaml` | platform |
| `.github/workflows/factory-validate.yml` | platform |
| `deploy/` runtime images, model allowance, credentials | platform |
| `internal/factory`, snapshot storage, run resolution | platform |

`.github/CODEOWNERS` encodes the split (the handles are examples to replace
with the real teams):

```text
# Platform owns the catalogue and the mechanism.
/factory/catalog.yaml                  @platform-team
/.github/workflows/factory-validate.yml @platform-team
/internal/factory/                     @platform-team
/cmd/factoryctl/                       @platform-team

# A team owns its workspace folder.
/factory/ws-acceptance/                @acceptance-team
```

A company's configuration repository keeps the same shape: one folder per
workspace, CODEOWNERS naming the owning team for each folder, and the platform
as reviewer for the catalogue. Credentials are never in the tree: the board
token, MCP tokens and provider keys are Kubernetes Secrets.

A team's change to an already-enabled `factory/<workspace>/` needs no platform
file change. Adding a new workspace does: its folder alone publishes nothing,
so the platform adds it to `control-plane.factory.workspaces` (a values change)
after the folder lands. A change to `factory/catalog.yaml` also needs platform
review, because it alters every workspace's allowed images and models.

## Permissions

The control plane's service account holds namespace-wide ConfigMap write verbs
because a snapshot's name embeds the digest the sync just computed, so it
cannot be listed in `resourceNames` before it exists. This is accepted for the
single sync service account. The residual is that least privilege is not
enforced per object name: `update`, `patch`, and `delete` are allowed on every
ConfigMap in the namespace, not only `agentarch-factory-*`, and the sync's own
code is the boundary that limits which objects it writes.

## Local loop

```sh
make factory-validate           # the same loader CI runs
make factory-sync               # publish FACTORY_WORKSPACES (default ws-acceptance)
kubectl -n control-plane get configmap -l agentarch/factory=pointer
```

`make factory-sync` publishes the workspaces in `FACTORY_WORKSPACES`, which
defaults to `ws-acceptance`; an empty list publishes nothing.

To exercise the no-restart path, a control plane reads a source directory:

```sh
FACTORY_SOURCE_DIR=$PWD/factory \
FACTORY_WORKSPACES=ws-acceptance \
FACTORY_SYNC_INTERVAL=2s \
go run ./cmd/control-plane
```

`make acceptance` writes its own source tree into a temporary directory and
sets `FACTORY_SOURCE_DIR` for the control plane it starts, so exporting these
variables does not change what it reads. The hand-started process needs the
rest of its environment set the way the acceptance builds it (credentials,
Temporal, gateway, board).

Or with the chart:

```yaml
control-plane:
  factory:
    syncInterval: 30s
    workspaces:
      - ws-acceptance
      - ws-teamconfig
    allowedImageRegistries:
      - ghcr.io
    mcpAllowedHosts:
      - mcp.internal.example
    policyMaxTimeoutSeconds: 86400
    policyMaxBudgetUSD: 50
    gitSync:
      enabled: true
      repository: https://github.com/example/agentarch.git
      # A SHA pins the reviewed commit; a branch name tracks it.
      revision: 0123456789abcdef0123456789abcdef01234567
      period: 30s
```

With `gitSync.enabled`, the chart renders one dedicated single-replica
`factory-sync` Deployment (`strategy: Recreate`) whose git-sync sidecar writes
`/factory/source` and whose watcher publishes it. Leave `factory.sourceDir`
empty: it is only the legacy in-process watch path and is rejected together
with `gitSync` or `syncJob`. The API and worker pods get no source mount or git
credentials. `gitSync.image` defaults to
`registry.k8s.io/git-sync/git-sync:v4.4.0`. That version keeps the repository
at `/factory/.git`, checks the ref out into `.worktrees/<commit>`, and makes
`/factory/source` a symlink to it; the sync reads the commit from that
checkout (see
[Which commit produced a version](#which-commit-produced-a-version)). The
chart passes `--link=source`, and the watcher mounts the shared `factory`
volume read-only at `/factory` so `/factory/source` resolves to the synced
worktree. git-sync also receives a writable `/tmp` emptyDir because v4.4.0
creates its temporary gitconfig there under `readOnlyRootFilesystem`. The
factory-sync Deployment and Job set pod `fsGroup: 65532` and mount private Git
credential Secret items with mode `0440`, so UID 65532 can read the password
or SSH material without world-readable permissions. SSH repositories also get
a writable `/etc/passwd` copy with a UID 65532 entry from an init container and
`--add-user`, since OpenSSH requires a passwd entry under the read-only root
filesystem.

## Version and size limits

- **Version.** The digest covers the resolved tree: agents, defaults, the
  platform bundle's image and env, the `board:` mapping, the `policy:` block,
  the declared MCP servers, and the skill content digests. A catalogue change
  that alters an agent's resolved values versions the workspaces that use the
  bundle, even when no team file changed; a change to an allowed model or skill
  no agent uses does not. The digest pins a `secret_key_ref` or MCP credential
  slot name and key, not the Secret's contents, so rotating a Secret changes
  the pod's credentials without changing `config_version`.
- **Digest trust.** The reader compares the pointer's version with the stored
  object's version and does not recompute the content digest. It relies on
  snapshots being immutable and on the ConfigMap RBAC boundary; a cluster
  writer that can forge both objects is outside the threat model this slice
  covers.
- **Instructions.** 64 KiB per agent, carried as `AGENTARCH_INSTRUCTIONS`. The
  snapshot ConfigMap has a 1 MiB limit and shares it with the rest of the pod
  env; Kubernetes' own encoding adds overhead. A volume for larger instructions
  is deferred until an agent needs more than the cap.
- **Skills.** A skill is a bundle skill name or a workspace `skills/<name>/`
  directory. Workspace content is limited to 256 KiB per skill and 768 KiB per
  workspace, published in its own ConfigMap and mounted at `/skills`. The
  shipped stub runner does not read `AGENTARCH_SKILLS`; the acceptance proves
  the variable and its value reach the pod. A real bundle's runner resolves one
  level from `AGENTARCH_SKILLS` and does not follow skill dependencies; a
  bundle that ships a skill is responsible for its own tools.
- **Runtime images.** A team image is limited to a digest-pinned reference from
  a registry in `ALLOWED_IMAGE_REGISTRIES`. The adapter removes the template's
  command and args, so the image must provide an entrypoint that reads the pod
  contract.
- **MCP.** A workspace declares only HTTPS `http` or `sse` endpoints on hosts
  in `MCP_ALLOWED_HOSTS`. The rendered `mcp.json` is one file in the run
  Secret; a credential is a slot name, and the platform owns the Secret
  `agentarch-mcp-<workspace>-<slot>`.
- **ConfigMap keys.** Kubernetes ConfigMap keys cannot contain `/`, so one
  agent's data is stored under `agent.<name>` rather than `agents/<name>`.

## The shipped example

`factory/ws-acceptance` is the acceptance fixture: it carries the required
keys, a `board:` mapping to the acceptance's stub project, and a `policy:` with
timeout and budget bounds but no approval gate. It deliberately does not carry
`runtime.yaml`, `mcp.yaml`, `skills/`, `squad.yaml`, `members.yaml` or
`lessons/`: the acceptance generates the minimal `squad.yaml`, `members.yaml`
and `runtime.yaml` (`compute.mode: ephemeral`) it drives into a temporary
source tree, because those files would otherwise claim real board columns,
approvers and logins in the repository example. The repository fixture keeps
`runtime.yaml` out so no unpublished image or unproven execution mode is
implied. The public `agentarchdev/agentarch-config` repository is the full
reference tree, including board, policy, squad, members, lessons and workspace
skill content.

`examples/workspace/` is the copyable onboarding starter: a complete workspace
with safe defaults (`approval.required: false`, 900/1200 second timeout within
the verify cap, $5/$20 budgets), `Todo -> Verify -> Review` routing, failures
parked in `Blocked`, a `Blocked` retry that returns through `Verify`,
`limits.max_attempts: 3`, placeholder members and approver, and implementation
(`coding`) and verifier (`verify`) agents. `make factory-validate` and CI
validate it against `factory/catalog.yaml` alongside the shipped tree, and a
Go test pins its safety properties. See
[Starter workspace template](workspace-template.md).
