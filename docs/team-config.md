# Team-owned agent configuration

A team owns the agents its workspace runs: their instructions, model choice,
skills, and the optional board mapping, run policy, runtime image and MCP
servers. A configuration repository may also declare runtime recipes and pins
under `runtimes/`; the platform builds them from its generic harness base (or a
deployment uses the external/prebuilt workflow with `provider=none`). The
platform owns the harness base it publishes, the model catalogue, the
credentials, and the store that versions a workspace's configuration. Teams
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
  can copy `examples/workspace/`; see
  [Starter workspace template](#starter-workspace-template).
- **CODEOWNERS per folder is ownership.** A team owns its workspace folder;
  the platform owns the catalogue, the loader, the workflow file, and the
  deployment. See [Ownership](#ownership).
- **The platform's allow-list is the publish switch.** The platform's
  `control-plane.factory.workspaces` names the workspaces it publishes. A
  merged folder the list does not name is skipped, not fatal, so a definition
  waits for approval instead of going live. See
  [Publish and roll out](#publish-and-roll-out).

The platform keeps what a team must not control. The catalogue file,
`factory/catalog.yaml`, is in the tree but platform-owned: a team file may only
name entries the catalogue declares, and the model allowance and bundle
environment behind those names come from the platform release, not from the
team's file. A team may pin the image for a catalogue bundle in `runtime.yaml`,
but only to a digest-pinned image from a registry the platform's
`ALLOWED_IMAGE_REGISTRIES` names. Credentials stay in Kubernetes Secrets and
never enter the repository. The platform's own release is not a team artifact.

### What the tree expresses today

| Item | Today |
| --- | --- |
| Agent and instructions | Yes; `instructions` is required and capped at 64 KiB |
| Runtime | A bundle name from `factory/catalog.yaml`, or a config-repository runtime recipe name under `runtimes/` once its pin activates it; the image is the bundle's, the pin's, or for a catalogue bundle the workspace's `runtime.yaml` override |
| Runtime recipe and pin | Yes; `runtimes/<name>.yaml` builds from the pinned platform harness base and serves coding and verification; `runtimes/pins/<name>.yaml` activates one digest-pinned image; see [Runtime recipes and the platform harness base](runtimes.md) |
| Model | A name from the catalogue and the bundle's allowed list |
| Skills | Names the bundle ships, plus optional workspace skill content under `skills/` |
| Workspace defaults | `runtime` and `model` for its agents |
| Team | No entity; the workspace folder is the unit |
| Project and board settings | `board:` in `factory.yaml`; the mapping is pinned into a run at create |
| Per-team run policy | `policy:` in `factory.yaml`; create enforces timeout and budget bounds, and the workflow runs an approval gate |
| Gate, verification, and required-check names | `checks:` in `factory.yaml`, overriding the catalogue defaults and naming GitHub required checks; pinned in the snapshot |
| A runtime image pinned by a team | Yes; `runtime.yaml`, digest-pinned and checked against the platform registry allow-list |
| Execution compute slot | Yes; `runtime.yaml` `compute.mode`, strict and `ephemeral` only in this slice |
| Squad and stage routing | Yes; `squad.yaml` maps board columns to leader, agent, verify, human or none stages, optional success/failure destinations, and child-card limits |
| Workspace members | Yes; `members.yaml` maps GitHub logins to stable member ids for attribution |
| Lessons | Yes; workspace `lessons/*.yaml` plus company-wide root `lessons/*.yaml`, selected by role/stage, expiry and supersession and omitted when conflicting |
| Skill content | Yes; `skills/<name>/` published as an immutable ConfigMap and mounted at `/skills` |
| MCP servers | Yes; `mcp.yaml`, rendered into `mcp.json` in the run Secret and mounted at `/run/secrets` |
| Specialist workflow definitions | Yes; `workflows/<name>.yaml` is validated, pinned in the snapshot, and run by advisory column triggers or blocking `action: workflow` stages |

All the optional shapes ship: `board:`, `policy:`, `runtime.yaml`, `mcp.yaml`,
`skills/`, `workflows/`, `squad.yaml`, `members.yaml`, `lessons/` (workspace and shared), and `runtimes/`. A tree
that uses none keeps the behaviour it had before they existed, and existing
catalogue bundles keep working unchanged. Per-team policy is enforced:
create computes the effective timeout and budget, refuses an over-cap request
with `422`, and the workflow waits for an approval decision when the workspace
requires one. A `max_seconds` or `max` must be paired with its
`default_seconds` or `default`: publish rejects a max without one, because a
silent request would otherwise fall back to the platform's timeout or to an
uncapped key instead of staying under the team's ceiling
([Run API › Policy and approval](run-api.md#policy-and-approval)).

Team-pinned runtime images, skill content and MCP servers are part of the
run's pod contract: a team image runs its own entrypoint, skill content is
mounted read-only at `/skills`, and MCP configuration reaches the pod only as
the rendered `mcp.json` in its Secret. The registry allow-list and the MCP host
allow-list both fail closed: an empty `ALLOWED_IMAGE_REGISTRIES` refuses every
`runtime.yaml` image, and an empty `MCP_ALLOWED_HOSTS` approves no MCP host.

The source tree is:

```text
<config-repo>/                    source root (the platform repository uses factory/)
├── catalog.yaml                  platform-owned: runtime bundles, model catalogue
├── runtimes/                     optional config-repository runtimes
│   ├── <name>.yaml               runtime recipe built from the harness base
│   └── pins/<name>.yaml          platform-built pin that activates the recipe
├── lessons/                      optional company-wide lessons (workspace: "*")
│   └── <lesson>.yaml             copied into every published workspace snapshot
└── <workspace>/                  workspace slug; the folder name is the workspace id
    ├── factory.yaml              team defaults, optional board: and policy:
    ├── runtime.yaml              optional: digest-pinned images and compute mode
    ├── mcp.yaml                  optional: MCP servers and credential slots
    ├── squad.yaml                optional: leader, members, stages, limits, children
    ├── members.yaml              optional: stable member ids and GitHub logins
    ├── workflows/                optional: specialist workflow definitions
    │   └── <name>.yaml           bounded read-only analysis agents and outputs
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

The pinned `v0.4.0` `factoryctl` image digest (`sha256:d8b02585…`) includes
`init` and `board-init`, so steps 1 and 3 can run directly from the published
image or binary. Older digests such as `v0.3.1` remain valid for `validate` and
for the generated validation workflow, but lack those two commands.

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
   [Scaffold with `factoryctl init`](#scaffold-with-factoryctl-init).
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
[External board integration › Creating a board view](board-integration.md#creating-a-board-view)).
The starter workspace in `examples/workspace/` is the single canonical source
both `init` and manual copies use; `make factory-validate` validates it along
with the shipped tree. `board-init` creates the project, Status options and
view; `board-view` writes only a view, never columns.

### Starter workspace template

`examples/workspace/` is a copyable, safe starter for a new workspace. It ships
the defaults, policy, squad routing, member directory, and two agents a new team
needs, with placeholders to replace for the board, logins, approver, and
instructions. The platform's CI validates it with the same loader that
publishes a configuration repository, so the example cannot drift out of the
accepted shapes.

| File | Purpose |
| --- | --- |
| `factory.yaml` | Defaults (`coding`, `deepseek-flash`), a placeholder `board:` mapping, and a `policy:` with a 900/1200 second timeout window, a $5/$20 budget window, and `approval.required: false`; omits `checks:` and inherits the catalogue's Go gate and verify commands |
| `squad.yaml` | `Todo` runs the implementation agent and succeeds to `Verify`; `Verify` runs the verifier and succeeds to `Review`; failures land in `Blocked` (explicitly from `Todo`, and through the workspace `failure_column` from `Verify`); a successful `Blocked` retry returns to `Verify`; `Review` is a human gate; `limits.max_attempts: 3` |
| `members.yaml` | Placeholder stable member ids and GitHub logins, including the `Review` approver |
| `agents/implementation.yaml` | A `coding` bundle agent with placeholder instructions |
| `agents/verifier.yaml` | A `verify` bundle agent with placeholder instructions |

The starter deliberately leaves `approval.required: false`. A new workspace
that requires approval before anyone has configured the approvers would
deadlock its first run. Turn it on with a `timeout_seconds` (at most 3600) once
the people answering approvals are ready.

The starter's `squad.yaml` has no static success/failure cycle: the loader
rejects any cycle across `on_success` and `on_failure` edges outright.
`Todo` fails explicitly to `Blocked`, while `Verify` omits `on_failure` so a
failed verification still lands in `Blocked` through the workspace
`failure_column` without forming a static `Verify -> Blocked -> Verify` cycle.
`Blocked` retry success routes back through `Verify`, and
`limits.max_attempts: 3` bounds how many times a card can rework.

To add the workspace by hand, copy the directory into the configuration
repository root, rename it to the workspace id (lowercase letters, digits, dot,
underscore, or dash, at most 63 characters), and replace every placeholder:

1. **Workspace id.** The folder name is the workspace id. It is the name
   `POST /v1/runs` and the board route resolve, and the suffix of the
   platform-owned Secret `agentarch-board-<workspace-id>`.
2. **Board.** In `factory.yaml`, set `board.project_number` (a quoted string)
   and `success_column` / `failure_column` to columns in your GitHub Projects
   v2 project; `squad.yaml` column names must match the project's Status
   options too. The credential stays in the platform-owned Secret.
3. **Members and reviewer.** In `members.yaml`, replace the ids, display names
   and GitHub logins with real people. In `squad.yaml`, replace
   `replace-with-reviewer` with the login of the person or team allowed to
   answer the `Review` gate; that login must also appear in `members.yaml`.
   Keep `limits.max_attempts: 3` unless your team has a reason within the
   platform ceiling of 8.
4. **Agents.** Replace the instructions in the two agent files with your
   repository's expectations. Keep the implementation agent on the `coding`
   bundle and the verifier on the `verify` bundle; the loader refuses swapped
   agents. `policy.timeout.max_seconds` is 1200 because the verify runner's
   execution cap is 1200 seconds; raise the workspace maximum only if your
   catalogue's verify bundle allows it.
5. **Ownership and CI.** Add a `CODEOWNERS` rule for `/<workspace-id>/`, and
   call `.github/workflows/factory-validate.yml` with a digest-pinned validator
   image (see [In the configuration repository](#in-the-configuration-repository)).
   `factoryctl init` writes both files.

Then provision the board with `factoryctl board-init` and follow the steps in
[Starting a new workspace and its board](#starting-a-new-workspace-and-its-board)
above.
Validate from the configuration repository root:

```sh
docker run --rm --network none \
  -v "$PWD:/config:ro" \
  ghcr.io/agentarchdev/agentarch/factoryctl@sha256:df8a5f397f8a939775ffd4b0c5ae98c93ce22c98e4af246910ea2a2ac4604829 \
  validate --source /config
```

or, from this platform repository, `go run ./cmd/factoryctl validate --source
/path/to/config-repo`. `make factory-validate` validates both the shipped
`factory/` tree and the starter (`go run ./cmd/factoryctl validate --source
examples --catalog factory/catalog.yaml`); a valid starter prints `factory: 1
workspace and 2 agents valid`. `make recipe-validate` validates the shipped
Go/Helm runtime recipe against `runtimes/harness-base.yaml`.

### Scaffold with `factoryctl init`

```sh
factoryctl init --dir ./company-agentarch-config-repo --workspace my-workspace
```

The command uses the starter workspace and platform catalogue embedded in the
`factoryctl` binary, so the published CLI or container image works without a
checkout of this repository. By default `catalog.yaml` is the catalogue shipped
with the CLI version. Pass `--catalog <path>` to copy a supplied platform
catalogue verbatim, for example the `factory/catalog.yaml` from the platform
release you are installing.

`--runtime <name>` also writes
`runtimes/<name>.yaml` (`go-helm` uses the built-in Go/Helm recipe, any other
name a generic starter); adding
`--runtime-image ghcr.io/...@sha256:<64 hex>` writes the matching
`runtimes/pins/<name>.yaml` and binds the workspace and both agents to it with
`kind: coding` and `kind: verify`. A recipe without `--runtime-image` is not
selectable until a pin exists. `--harness-base` (or `RUNTIME_HARNESS_BASE`) is
required when `--runtime` is used, and `--runtime-image` also requires its
registry in `--allowed-registries` (or `ALLOWED_IMAGE_REGISTRIES`; `ghcr.io`
for platform-built images). Both fail closed when missing:

```sh
factoryctl init --dir ./company-agentarch-config-repo --workspace my-workspace \
  --runtime go-helm \
  --runtime-image ghcr.io/agentarchdev/agentarch/runtimes/go-helm@sha256:<64 hex> \
  --harness-base ghcr.io/agentarchdev/agentarch/harness-base@sha256:<64 hex> \
  --allowed-registries ghcr.io
```

Use the published harness base digest from `runtimes/harness-base.yaml`. An
all-zero/all-`f` placeholder is accepted only for pre-publication manifest
validation, never as a live `--harness-base` / `RUNTIME_HARNESS_BASE` or chart
`runtimeHarnessBase`. A runtime scaffold renders `runtime-harness-base` (and,
when a pin is rendered, `allowed-registries`) into the generated workflow and
defaults `validator-image` to `source` with `validator-ref: main` until a
factoryctl release after `0.4.0` supports runtime recipes.

The generated tree is:

```text
<dir>/
├── catalog.yaml                     platform-owned catalogue copied verbatim
├── runtimes/                        optional: --runtime recipe and --runtime-image pin
│   ├── <name>.yaml                  runtime recipe
│   └── pins/<name>.yaml             matching pin (only with --runtime-image)
├── <workspace-id>/                  seeded from examples/workspace/
│   ├── factory.yaml                 defaults, placeholder board mapping, policy
│   ├── squad.yaml                   routing and placeholder approver
│   ├── members.yaml                 placeholder member ids and logins
│   └── agents/
│       ├── implementation.yaml      placeholder coding instructions
│       └── verifier.yaml            placeholder verify instructions
└── .github/
    ├── CODEOWNERS                   catalogue/platform and workspace/team rules
    └── workflows/factory.yml        calls the reusable factory-validate workflow
```

The generated workflow calls
`agentarchdev/agentarch/.github/workflows/factory-validate.yml` and pins the
validator image by digest. Replacements and next steps printed by the command
cover every placeholder:

- workspace id: the folder name is the workspace id (pass `--workspace`; the
  default is `workspace`);
- board: `factory.yaml` `board.project_number` (initially `"1"`),
  `success_column` and `failure_column`, and the matching `squad.yaml` stage
  column names;
- members and approver: `members.yaml` logins and display names and the
  `Review` approver in `squad.yaml` (initially `replace-with-maintainer` and
  `replace-with-reviewer`);
- instructions: the placeholder text in both agent files;
- CODEOWNERS: the `@replace-with-team` and `@platform-team` handles;
- validation workflow: pin `--validator-ref` to a platform release commit.
  For a catalogue-only tree keep `--validator-image` on the digest that release
  publishes. For a runtime recipe tree the generated workflow defaults to
  `validator-image: source` with `validator-ref: main` and wires the same
  `runtime-harness-base` input, because the published `v0.4.0` image predates
  runtime recipe support; pass a newer release digest and pinned commit once
  available;
- config runtime (when `--runtime` is used): edit `runtimes/<name>.yaml`
  setup commands, defaults and egress metadata. Without `--runtime-image` the
  runtime is not selected until a matching pin exists; with it, confirm the pin
  image is the reviewed digest from the platform builder (`provider=github`)
  or external CI (`factoryctl runtime-context` + `runtime-pin`,
  `builder: external`, no `build_id`) and that the platform registry allow-list
  permits its repository.

`factoryctl init` refuses an existing non-empty directory or any existing
generated file unless `--force` is passed; unrelated files are preserved.
`--dry-run` lists the files it would write without touching the directory. The
command validates the generated tree with the same loader and platform limits
`factoryctl validate` applies before reporting success, and it never writes
secrets. The container image entrypoint is `factoryctl`; mount the parent
directory and pass the container path:

```sh
docker run --rm -v "$PWD:/work" \
  ghcr.io/agentarchdev/agentarch/factoryctl:<release-tag-or-digest> \
  init --dir /work/company-agentarch-config-repo --workspace my-workspace
```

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
carries the optional `board:`, `policy:`, `checks:` and `lessons:` blocks. Every
block is optional; a file that omits them keeps the behaviour the platform had
before they existed.

```yaml
# factory/<workspace>/factory.yaml
runtime: stub-shell
model: deepseek-flash

board:
  provider: github
  project_number: "7"            # quoted: the loader rejects an unquoted number
  success_column: Review
  failure_column: Blocked
  pull:                          # optional; requires BOARD_PULLER_ENABLED=true
    columns: [Todo]              # must be non-human squad stages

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
  concurrency:
    max_runs: 4                  # live runs in this workspace; 0/omitted is unlimited
    max_runs_per_repository: 2   # live runs for one repository; 0/omitted is unlimited
    reserved_verify_runs: 1      # workspace slots coding cannot take; must be < max_runs

checks:
  coding:
    gate:
      - npm ci
      - npm test
    gate_fix_attempts: 2         # optional bounded retries, default 0, max 5
  verify:
    - npm test
  required_checks:
    - test
    - lint

lessons:
  on_merge: true                 # default false; opt in to outcome lessons

intake:                          # optional card intake paths
  issues:
    labels: [agentarch]          # opened/labeled issue must carry one
    stage: Todo                  # non-human squad stage
  signal:
    stage: Todo                  # enables POST /v1/intake/signal
  revert:
    stage: Todo                  # optional fix card on merged revert
```

Rules the loader enforces:

- `board.provider` must be `github`; `project_number` must be a quoted string;
  `success_column` and `failure_column` are required and must differ.
- `board.pull.columns` opts a workspace into the optional cross-card backlog
  puller. Each named column must exist in `squad.yaml` with action `agent`,
  `leader`, or `verify`; `human`/`none` columns and unknown columns are
  rejected at load. The platform worker is off by default
  (`BOARD_PULLER_ENABLED=true` to run it).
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
- `policy.concurrency.max_runs` caps live runs (pending, waiting for approval,
  or running) in the workspace; `max_runs_per_repository` caps live runs for
  one repository. Zero or an omitted field means unlimited. `reserved_verify_runs`
  requires `max_runs` and must be less than it; coding/shell runs may occupy at
  most `max_runs - reserved_verify_runs` live slots, while verify runs may use
  the full `max_runs`. A create over a cap is stored `queued` (HTTP `202`, no
  key yet) and started in creation order by the workflow worker's queue
  dispatcher when a slot frees; admission is checked in the run-persistence
  transaction under a workspace advisory lock so concurrent API replicas cannot
  both take the last slot.
- Create applies the request's value, then the workspace default, then the
  platform fallback. A supplied value above the workspace max is refused with
  `422`, never clamped, and the effective value is checked against the platform
  ceilings too.
- `verifier_model` is an optional model catalog entry used by verify agents
  instead of their agent model. Omitted keeps the existing verifier agent
  model and the normal workspace/bundle default chain. An unknown model is a
  publish error naming `verifier_model`.
- `intake.*.stage` must name a squad stage with action `agent`, `leader`, or
  `verify`; human/none or unknown stages are rejected. `intake.issues.labels`
  must list one to twenty unique non-empty labels. Issue and generic-signal
  intake require the repository to be in `GIT_REPOSITORIES` for the workspace
  and the matching intake block to be enabled.
- `lessons.on_merge: true` opts the workspace into outcome lessons: a merged
  linked pull request records a `pull_request_merged` / `pr_merged` signal and
  runs the same one-call lesson turn used for rejections. Omitting it keeps
  merged pull requests on the existing card-only path. An unknown key under
  `lessons` fails validation naming the key.

### Gate and verification commands (`checks`)

A workspace may declare the commands its coding agent must pass before pushing
and the commands an independent verifier runs against the pushed commit:

```yaml
checks:
  coding:
    gate:
      - npm ci
      - npm test
    gate_fix_attempts: 2         # optional bounded retries, default 0, max 5
  verify:
    - npm test
  required_checks:
    - test
    - lint
```

- `checks.required_checks` names the GitHub `check_run` results that must be
  completed `success` or `neutral` on the linked pull request head before the
  card comment reports the work ready. A missing, pending (queued or
  in-progress), skipped, or failed required check is listed as **not ready**;
  a check is never silently treated as skipped-passed. The list accepts at most
  32 names of at most 200 characters each, has no leading/trailing whitespace
  or control characters, and is case-insensitively unique. Omitting it keeps
  the old behavior: no readiness line in the card comment. For a succeeded
  verify run, not-ready required checks route the card to the verify stage's
  failure/rework column (falling back to the workspace `failure_column`) with an
  evidence-routing line in the handoff comment; coding runs still report the
  readiness line without being routed by it.
- `checks.coding.gate_fix_attempts` is the bounded number of in-pod gate-fix
  retries the coding wrapper may run after a failing gate. Omitted or 0 (the
  default) runs the gate once and fails on a failure; the platform ceiling is
  5 and negative/oversized values are publish errors.
- `checks.coding.gate` is the coding agent's gate. When omitted, a coding
  bundle's optional catalogue `gate_commands`, or a config runtime recipe's
  `defaults.gate_commands`, supplies the default. The shipped Go bundle
  declares `go build ./...` and `make verify` (with an inline shell step for
  AgentArch's baked chart archives, scoped to the AgentArch repository); other
  repositories can override the list here or through their own platform
  catalogue or runtime recipe. A coding workspace with neither a workspace gate
  nor a bundle/recipe default is refused at publish naming `checks.coding.gate`;
  the wrapper never invents a gate.
- `checks.verify` overrides the verify bundle's catalogue `checks`, or a config
  runtime recipe's `defaults.verify_commands`, for all verify agents in the
  workspace. When omitted, verification uses the verify bundle's `checks` or the
  recipe default. A verify agent always has a non-empty list.
- A declared `checks.coding` must carry a non-empty `gate`; a declared
  `checks.verify` must be non-empty. Every command must be non-blank, at most
  4,096 characters, and each list holds at most 32 entries. An empty list, a
  blank command, or an unknown key under `checks` is a publish error naming the
  field.
- The resolved lists and `required_checks` are pinned in the workspace snapshot
  with the rest of the resolved agent values, so a later change versions the
  workspace and cannot alter an in-flight run. The handoff records each
  observed `check_run` against the pull request head (repository, head commit,
  and check name) and includes the required-check readiness line in the card
  comment for successful coding and verify runs. The coding agent's effective gate is delivered as
  `AGENTARCH_GATE_COMMANDS` and the acceptance list as
  `AGENTARCH_VERIFY_COMMANDS`; the verify runner receives its `checks` as
  `AGENTARCH_VERIFY_COMMANDS`. Both wrappers refuse a missing required list
  instead of guessing. Acceptance commands are also rendered as criteria in the
  coding agent's task file.
- A catalogue `gate_commands` entry is accepted only on a `kind: coding` bundle
  and is optional there; `checks` remains required only on `kind: verify` and
  rejected elsewhere. A config runtime recipe's `defaults` have the same
  meaning for both roles. The verify runner reads workspace overrides through
  the injected environment, so changing `checks.verify` does not require a new
  verify image.

### Lessons (`lessons/`)

A workspace may carry reviewed lessons under `<workspace>/lessons/<id>.yaml`
with `workspace` equal to the workspace folder, and the configuration root may
carry company-wide lessons under `lessons/<id>.yaml` with `workspace: "*"`.
The loader copies shared lessons into every published workspace snapshot, so
leader and coding selection see both scopes without extra configuration. Shared
lessons are validated against the roles and stages declared by the loaded
workspaces, and each directory enforces the same schema, lint, 64-file and
128 KiB limits as a workspace. A shared lesson id that collides with a
workspace lesson id is rejected, and `supersedes` must name a lesson in the same
directory. Expired, superseded, wrong-role, wrong-stage and policy-conflicting
lessons are omitted at selection time.

The automated lesson publisher writes only `<workspace>/lessons/<id>.yaml`.
It reads the root `lessons/` directory to avoid duplicating or superseding a
shared lesson and rejects a workspace candidate that matches a shared lesson's
text, shares its role and trigger, or names a shared lesson in `supersedes`.
Shared lessons are curated by a reviewed change to `lessons/`; the model turn
cannot edit them. `lessons.on_merge` controls whether a merged linked pull
request may propose an outcome lesson as the usual draft PR.

The board mapping is pinned into the workflow input at create, so a merge
during a run cannot move its card to a different column. The platform reads the
workspace's credentials from the Secret `agentarch-board-<workspace_id>` at
handoff time. A run created before the mapping was pinned falls back to the
ConfigMap of the same name for one release; the ConfigMap is not the primary
mapping for a current run.

### Runtime recipes and pins (`runtimes/`)

A configuration repository may define its own runtime instead of choosing a
catalogue bundle. A recipe at `runtimes/<name>.yaml` installs languages and
tools on top of the platform's generic harness base; a pin at
`runtimes/pins/<name>.yaml` activates it with one digest-pinned image that
serves both coding and verification.

```yaml
# runtimes/workbench.yaml
name: workbench
base: ghcr.io/agentarchdev/agentarch/harness-base@sha256:<64 hex>
setup:
  - apt-get update && apt-get install -y --no-install-recommends make
env: {}
defaults:
  gate_commands:
    - make test
  verify_commands:
    - make test
egress_hosts:
  - deb.debian.org
platforms:
  - linux/amd64
  - linux/arm64
```

An agent selects it by name and declares its runner role with `kind`:

```yaml
# <workspace>/agents/implementation.yaml
agent: implementation
runtime: workbench
kind: coding
instructions: |
  ...
```

Rules enforced by the loader (full schema and lifecycle in
[Runtime recipes and the platform harness base](runtimes.md)):

- strict YAML with unknown fields rejected, at most 32 KiB; `base` must be
  digest-pinned and equal the platform's current harness base
  (`RUNTIME_HARNESS_BASE`); setup and env have bounded sizes and may not carry
  secret-like literals;
- a recipe is selectable only while a pin matches its exact bytes digest,
  base, platforms and name, and the pin image is digest-pinned from a registry
  (host or host/path prefix, including `host:port`) in
  `ALLOWED_IMAGE_REGISTRIES`; a missing, stale or disallowed pin makes the
  runtime unavailable with a named reason and never falls back to a catalogue
  image;
- the platform builder is disabled by default (`RUNTIME_BUILDER_ENABLED=false`,
  `RUNTIME_BUILD_PROVIDER=none`). A company CI can instead render the context
  with `factoryctl runtime-context`, build/push by digest, and write a reviewed
  pin with `factoryctl runtime-pin`: an external pin uses `builder: external`,
  omits `build_id`, and may record optional `built_from_commit`, `built_at`,
  `provenance`, `sbom` and `signature` metadata, all bounded and secret-screened
  but advisory (not enforced for activation). The reviewed pin pull request
  and image allow-list are the trust controls;
- a deployment with `provider=github` builds and proposes pins; a
  `provider=none` deployment holds no registry push credential. Runtime pull
  secrets are operator-managed Kubernetes Secrets referenced by name through
  `control-plane.runtimeRegistries.pullSecrets` (merged with
  `images.pullSecrets` only on the runtime `SandboxTemplate`); never put secret
  values in the configuration repository or chart values;
- `kind: coding` or `kind: verify` is required on an agent that uses a config
  runtime and rejected on a catalogue bundle; both roles use the same pinned
  image via the dispatcher;
- recipe env is injected, recipe defaults fill absent `checks:`, and workspace
  `checks:` still overrides. A config runtime has no default model or skills of
  its own: name a catalogue model and use workspace skills;
- `runtime.yaml` cannot override a config runtime's pinned image;
- recipe names may not conflict with a catalogue bundle name. Existing
  catalogue bundles and trees without `runtimes/` keep working unchanged.

The first built-in recipe is `runtimes/recipes/go-helm.yaml` (scaffolded with
`factoryctl init --runtime go-helm --harness-base <published ref>`). Its base
is the published harness-base `0.1.0` digest pinned in
`runtimes/harness-base.yaml`. Use that published reference for a live
`RUNTIME_HARNESS_BASE`; all-zero/all-`f` placeholder digests are rejected for
live configuration. The loader, recipe, and pin checks require exact equality
with the configured `RUNTIME_HARNESS_BASE` and do not read the manifest
`mirrors` list. For an internal mirror, set `RUNTIME_HARNESS_BASE` / chart
`control-plane.factory.runtimeHarnessBase` to the mirror repository at that
exact digest, set the manifest `repository` (or list the mirror under
`mirrors` for the platform builder workflow), and update recipe and pin `base`
values to the same mirror reference. The platform builder workflow
(`runtime-build-context`/`build.sh`) accepts the manifest `repository` or a
listed mirror at the manifest digest; a mirror becomes the configured base
only when the operator sets `RUNTIME_HARNESS_BASE` to it. A mirror that
serves different bytes at the digest fails closed.

### Runtime image and compute (`runtime.yaml`)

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
it. A config runtime under `runtimes/` is different: its image comes only from
its pin, so `runtime.yaml` naming that runtime is refused. Runtime image
allow-list and registry defaults come from the platform chart
(`control-plane.runtimeRegistries.allowedHosts`, `defaultRegistry`,
`defaultImagePrefix`; legacy `control-plane.factory.allowedImageRegistries` and
`control-plane.runtimeBuilder.registry`/`imagePrefix` remain accepted), and
runtime pull secrets are referenced by name under
`control-plane.runtimeRegistries.pullSecrets`; teams never supply secret
values or registry credentials.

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

`squad.yaml` routes a card's board columns. The full stage, gate, rework, child
and pull-request feedback semantics are in [Squad configuration](squad.md);
the loader rules and example are here.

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
- Pull-request feedback is a non-column card event handled by the card workflow
  without changing the card's stage, gate, approvals, attempt, or stage-run
  map. It can start at most three automatic follow-ups per card on the linked
  `agentarch/run-*` branch and pull request; the full rules are in
  [Squad configuration › Pull-request feedback](squad.md#pull-request-feedback)
  and [Run API › Pull-request feedback auto-fix](run-api.md#pull-request-feedback-auto-fix).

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
by digest to the published `0.8.2` verify runner:
`ghcr.io/agentarchdev/agentarch/verify-runner@sha256:debae2f55f3a6b57ccb20b90a221472227981d0b1b4027e5d7edcd7405bc1fde`.
The runner computes the full PR-base review diff with bounded merge-base
deepening and parent fallback, emits framed verification markers with an exact
head-commit check and required non-empty model review, and returns the bounded
structured rubric (`findings`, `checked_and_fine`, `not_sure`, fail-closed
truncation/uncertainty) using the workspace's optional `verifier_model`. It carries `kind: verify`,
allowed models, a non-empty `checks` list of command lines, positive
`max_execution_seconds`, and resources requests/limits including
`limits.ephemeral-storage`. `checks` is required for a `kind: verify` bundle
and rejected on other kinds, and `gate_commands` is accepted only on a
`kind: coding` bundle. The platform injects the effective verify list into the
verify pod as `AGENTARCH_VERIFY_COMMANDS`; the runner refuses to guess a
default command. A workspace's `checks.verify` override replaces the bundle
list for its verify agents, and a coding bundle's `gate_commands` supplies the
default `checks.coding.gate` (see
[Gate and verification commands](#gate-and-verification-commands-checks)).
When the target run recorded a pull request base commit, the adapter also
injects it as `AGENTARCH_TARGET_BASE_COMMIT` so the review covers the full PR
diff rather than only the head commit. A workspace adds a verify agent
(`runtime: verify`), a verifier member role, and a verify stage with
`on_success`/`on_failure` destinations. To publish a new verify runtime image,
trigger the `runtime-image.yml` `verify-image` job to push and cosign a
multi-arch digest, then update the catalogue digest and run `go run
./cmd/factoryctl validate --source factory`.

### Specialist workflows (`workflows/`)

A workspace may declare bounded specialist workflow definitions under
`workflows/<name>.yaml`. The definition names only read-only verify agents and
the limits and outputs the platform may use:

```yaml
# factory/<workspace>/workflows/security-review.yaml
name: security-review
description: Security review of the linked pull request head.
agents:
  - agent-security
limits:
  timeout_seconds: 900
  budget_usd: 0.50
outputs:
  card_comment: true
  pr_comment: true
  gate_evidence: true
triggers:
  - on: column
    column: Review
    mode: advisory
```

Rules the loader enforces:

- `name` matches the file name and platform name grammar; two files with one
  workflow name fail, naming both files;
- `description` is optional and capped at 1,024 bytes;
- `agents` lists one to four unique agents defined in the same workspace, and
  every one must be a `kind: verify` agent; coding and shell agents are
  refused because a specialist workflow is read-only;
- `limits.timeout_seconds` and `limits.budget_usd` are required positive values
  within the deployment's platform policy ceilings;
- `outputs` enables at least one of `card_comment`, `pr_comment`,
  `gate_evidence` or `request_rework`; `request_rework` turns a failed carded
  result into a bounded PR-feedback follow-up through the existing per-card
  cap, per-head dedupe and branch guards;
- `triggers` is optional and lists at most four triggers. A column trigger has
  `on: column`, a `column` that is a configured squad stage, and `mode:
  advisory` (the default); it starts when a card enters or parks at that column
  and never moves the card. A pull-request trigger has `on: pull_request` and
  optional `actions` (bounded subset of `opened`, `synchronize`, `reopened`,
  `ready_for_review`, default `[opened, synchronize]`); the unified App hook
  starts it for a same-repository pull request in an allow-listed workspace
  repository, with no card required. A manual trigger is just `on: manual` and
  allows `POST /v1/specialist-workflows/runs` to start it on request for an
  allowed repository and pull request head.

The definitions travel in the snapshot (`workflows` data key) and change its
digest only when a workspace declares them. Full behavior and limits are in
[specialist workflows](specialist-workflows.md). An advisory column trigger starts
the workflow when a card enters or parks at that column, resolves the linked
implementing run and pull request head, runs each bound verify agent in
parallel with an equal share of `limits.budget_usd`, stores one fail-closed
result (`GET /v1/decisions?card=...` shows `specialist_started`,
`specialist_result` and `specialist_skipped` entries), optionally comments on
the card and pull request, and adds the result to review-gate evidence. It
never moves a card or changes a gate. A squad stage with `action: workflow`
and `workflow: <name>` or `workflows: [<name>, ...]` (up to four, mutually
exclusive; every name must exist under `workflows/`) runs the bound workflows
as a blocking stage: the card waits for all results, any non-pass routes to
`on_failure` (or the workspace failure column), all pass routes to `on_success`
(or the workspace success column), through the card workflow's fenced board
move and read-back comment. A workflow stage takes no `role`. PR-event and
scheduled triggers are not built yet; see
[the specialist workflow plan](plans/specialist-workflows.md).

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
allow-list. A config runtime recipe may not reuse a catalogue bundle name; it
is a separate bundle resolved from `runtimes/` and its pin.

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
`allowed-registries`, `harness-base`, `mcp-hosts`,
`policy-max-timeout-seconds` and `policy-max-budget-usd` default from
`ALLOWED_IMAGE_REGISTRIES`, `RUNTIME_HARNESS_BASE`, `MCP_ALLOWED_HOSTS`,
`POLICY_MAX_TIMEOUT_SECONDS` and `POLICY_MAX_BUDGET_USD`. `harness-base` is
required whenever the tree has `runtimes/` recipes: without the current base
digest a recipe cannot be validated and fails closed. CI runs with its own
defaults, so it reports the same findings unless the deployment narrows an
allow-list or lowers a ceiling; those limits always apply at publish.

To validate one recipe on its own, use `factoryctl validate-recipe` (and
`make recipe-validate` in the platform repository); see
[Runtime recipes and the platform harness base](runtimes.md).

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
allow-list. [Validator image](#validator-image) covers the image, how to pin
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
      validator-image: ghcr.io/agentarchdev/agentarch/factoryctl@sha256:df8a5f397f8a939775ffd4b0c5ae98c93ce22c98e4af246910ea2a2ac4604829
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
and the fallback checkout fails:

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

### Validator image

`factoryctl` is published as a container image so a configuration repository
can run the platform's own loader over its tree without cloning the platform,
installing Go, or holding a token. CI in the configuration repository and a
developer on a laptop run the same binary at the same version.

The image is a static binary on distroless, running as a non-root user
(UID/GID 65532), with no shell and no credentials. Its entrypoint is
`factoryctl`, so its arguments are `factoryctl` arguments. The same image also
carries `/migrate` for the control-plane chart's pre-install/pre-upgrade
migration Job, which overrides the command.

```text
ghcr.io/agentarchdev/agentarch/factoryctl
```

- `:0.1.0`, `:0.1.1`, `:0.2.0`, `:0.3.0`, `:0.3.1`, `:0.4.0`, ...: one tag per `v*` release tag.
- `0.4.0` includes `/factoryctl` with `init` and `board-init`, and `/migrate` with migrations `0001` through `0004` (`0004_runs_store.sql` adds the durable run/key store tables; migrations are unchanged since `df13140`).
- `0.3.1` remains valid for `validate` and `/migrate` but predates `init` and `board-init`.
- Runtime recipe support (`runtimes/`, `validate-recipe`, `--harness-base`, `init --runtime`) is in the source tree and ships in the next `factoryctl` release after `0.4.0`; the pinned `0.4.0` image predates it. Validate a tree containing recipes with a release that supports them or the workflow's `validator-image: source` fallback; scaffolds created with `--runtime` already wire `runtime-harness-base` and default to `source`. The chart's syncJob must also use a newer factoryctl image when `runtimeHarnessBase` is set, because it passes `--harness-base`.
- `:latest`: the newest release; `linux/amd64` and `linux/arm64`.

Each release records the manifest digest in its GitHub release notes. Resolve
it yourself with:

```sh
docker buildx imagetools inspect ghcr.io/agentarchdev/agentarch/factoryctl:0.4.0
```

Validate a configuration tree from its root (the directory holding
`catalog.yaml`):

```sh
docker run --rm --network none \
  -v "$PWD:/config:ro" \
  ghcr.io/agentarchdev/agentarch/factoryctl:0.4.0 \
  validate --source /config
```

A valid tree prints its counts and exits 0 (`factory: 1 workspace and 1 agent
valid`); an invalid tree names the file and the field and exits 1, writing
nothing. The mount is read-only and the container runs as a non-root user. Make
sure the checkout is world-readable; on a host with SELinux, add `:z` to the
mount (`-v "$PWD:/config:ro,z"`).

`validate` accepts the platform limits the loader applies. Pass them when the
configuration repository is reviewed against the same limits the control plane
uses, so review and publish agree.

| Flag | Meaning | When omitted |
| --- | --- | --- |
| `--source` | Path to the tree inside the container. | `factory`, relative to `/`; always pass it. |
| `--policy-max-timeout-seconds` | Ceiling on a workspace's `policy.timeout.max_seconds`. An integer. | `POLICY_MAX_TIMEOUT_SECONDS` in the image (unset), then the loader default, 86400. |
| `--policy-max-budget-usd` | Ceiling on a workspace's `policy.budget_usd.max`. A number. | `POLICY_MAX_BUDGET_USD` in the image (unset), then the loader default, 50. |
| `--allowed-registries` | Comma-separated registries a `runtime.yaml` image or runtime pin image may come from. `docker.io` is the registry for a reference with no host. | `ALLOWED_IMAGE_REGISTRIES` in the image (unset), an empty list: no team or pinned image is allowed. |
| `--harness-base` | Current platform harness base reference `<repository>@sha256:<64 hex>` that every `runtimes/<name>.yaml` recipe and pin must match exactly (repository and digest). The loader does not read the manifest `mirrors` list; the platform builder workflow accepts the manifest `repository` or a listed mirror at the manifest digest when dispatching a build. An all-zero/all-`f` placeholder digest is rejected. | `RUNTIME_HARNESS_BASE` in the process; if unset, a tree with recipes fails closed. |
| `--harness-base-manifest` | Path to the platform's `runtimes/harness-base.yaml`, used when `--harness-base` and `RUNTIME_HARNESS_BASE` are empty. The manifest's `repository` becomes the configured base; `mirrors` entries are validated as digest-less equivalent repositories for platform-builder checks and are not consulted by loader equality checks. With `validate-recipe` this also accepts a pre-publication placeholder digest; live configured bases never do. | No manifest: the base comes from the flag or environment. |
| `--mcp-hosts` | Comma-separated MCP endpoint hosts an `mcp.yaml` may name. | `MCP_ALLOWED_HOSTS` in the image (unset), an empty list: no host is allowed. |

The two allow-lists fail closed: an empty list refuses the definition rather
than approving everything. A tree that declares no team image or MCP server
loads either way. List entries may not contain whitespace, and an empty entry
is an error rather than dropped. A flag sets the limit for that run; the
process environment can supply the same defaults without a flag, and a flag
overrides the environment.

```sh
docker run --rm --network none \
  -v "$PWD:/config:ro" \
  ghcr.io/agentarchdev/agentarch/factoryctl:0.4.0 \
  validate --source /config \
    --policy-max-timeout-seconds 7200 \
    --policy-max-budget-usd 10 \
    --allowed-registries ghcr.io,docker.io \
    --mcp-hosts mcp.example.com
```

`sync --dry-run` prints the ConfigMaps the platform would write, without a
Kubernetes client:

```sh
docker run --rm --network none \
  -v "$PWD:/config:ro" \
  ghcr.io/agentarchdev/agentarch/factoryctl:0.4.0 \
  sync --dry-run --source /config --workspaces agentarch
```

`--workspaces` is the platform's publication allow-list; with no list the
command publishes nothing. A tree mounted without `.git` reports that snapshots
record no commit; mount a full clone and the dry run records its origin and
commit.

**Pin by digest.** A tag can move; a digest cannot. Pin the digest in CI so a
review validates against exactly the loader that will publish the tree:

```sh
docker run --rm --network none \
  -v "$PWD:/config:ro" \
  ghcr.io/agentarchdev/agentarch/factoryctl@sha256:df8a5f397f8a939775ffd4b0c5ae98c93ce22c98e4af246910ea2a2ac4604829 \
  validate --source /config
```

The reusable workflow's inputs map to the flags above:
`policy-max-timeout-seconds`, `policy-max-budget-usd`, `allowed-registries`,
`runtime-harness-base`, and `mcp-hosts`; leave one unset to use the loader
default (or, for `runtime-harness-base`, to fail closed only when a tree
contains `runtimes/`). For a mirrored or internal harness base, pass the mirror
repository at the platform manifest digest in `runtime-harness-base` and allow
the runtime image registry in `allowed-registries`; a recipe or pin using a
different repository or digest fails validation. To run an
unreleased commit of the platform instead of a published image, set
`validator-image: source`; the workflow checks out `validator-repository` at
`validator-ref` and runs `go run ./cmd/factoryctl` (needs Go and the module
proxy; `validator-token` is only for a private mirror).

**If GHCR visibility changes.** The image is published from a public repository
and is intended to be pulled anonymously. Package visibility is a package
setting, not a property of the source repository. Check it with:

```sh
docker pull ghcr.io/agentarchdev/agentarch/factoryctl:0.4.0
```

On a machine without a prior `docker login`, that succeeds only when the
package is public. If it fails with `unauthorized` or `denied`:

1. **The package is private.** An organization owner can change it in the
   package settings
   (`https://github.com/orgs/agentarchdev/packages/container/agentarch%2Ffactoryctl/settings`)
   → Danger Zone → Change visibility → Public. Publishing does not set
   visibility.
2. **Pull with a credential instead.** Create a token with `read:packages`,
   log in before running the image, or use `docker/login-action` with that
   token in GitHub Actions. The token is then a secret the configuration
   repository must hold; prefer the source fallback or a mirror if a
   long-lived credential is unwanted.
3. **Mirror the image.** Copy it to a registry the caller can reach and pass
   that reference as `validator-image`:

   ```sh
   docker buildx imagetools create \
     --tag registry.example.com/agentarch/factoryctl:0.4.0 \
     ghcr.io/agentarchdev/agentarch/factoryctl:0.4.0
   ```

4. **Build it from the platform checkout.** The image is two stages and needs
   no private input: `git clone https://github.com/agentarchdev/agentarch.git`,
   `cd agentarch`, `make factoryctl-image-check`.

`make factoryctl-image` builds the image for the local platform.
`make factoryctl-image-check` also runs it against this repository's `factory/`
tree, the same smoke test the publish workflow runs. Override the tag with
`FACTORYCTL_IMAGE=factoryctl:local`. The publish workflow is
`.github/workflows/publish-factoryctl.yml`: a `v*` tag builds both
architectures, pushes the version and `latest` tags, pulls the image back by
digest, validates this repository's `factory/` tree with it, and records the
digest in the job summary and release notes.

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
arguments (`--root=/factory --link=source`): the sidecar keeps
`/factory/.git`, makes `/factory/source` a symlink to `.worktrees/<commit>`,
and that worktree's `.git` file names a gitdir whose `HEAD` is the commit. The
repository URL comes from the checkout's origin remote. An ordinary checkout is
read the same way (`HEAD`, then the ref, loose or packed), so running the tool
against a source subdirectory such as this repository's `factory/` also records
its parent repository and commit.

Limits: a mounted volume or copied tree with no `.git` has no checkout to read.
The sync then prints `source unknown@unknown` and writes no provenance
annotations rather than inventing a commit. If the checkout exists but the
commit cannot be resolved, the repository is recorded and the commit is not:
the sync prints `<repository>@unknown`. Credentials in an HTTP(S) remote are
stripped before the URL is recorded.

Rollout is two steps:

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
| Workspace `checks` is empty, blank, oversized, or has an unknown key | Validation and publish fail naming the `checks` field; no snapshot is published. |
| Coding agent has no gate from `checks.coding.gate` or its bundle's `gate_commands` | Validation and publish fail naming `checks.coding.gate`; the wrapper also refuses to run without its injected gate list. |
| `on_success`/`on_failure` names a missing, self, non-work failure, or cyclic edge | Validation fails naming the stage field and the column or cycle; the tree publishes nothing. |
| `members.yaml` repeats an id or login | Validation fails naming the file and field; no snapshot is published. |
| Shared lesson uses a workspace other than `"*"`, an undeclared role/stage, or an id already used by a workspace lesson | Validation fails naming the shared lesson file and field; no snapshot is published. |
| Pull-request follow-up names a branch outside `agentarch/run-*`, mismatched feedback, or a non-coding agent | The follow-up is refused with `422` (invalid); the card records a skip/stop and posts one marked comment, and no run is queued. |
| A transient start refusal happens during a PR feedback update | The card records a skip and posts one marked comment; nothing queues or retries automatically, but the skip does not consume the head, so a later delivery for the same head can retry. |
| Definition changes while a run is in flight | The run keeps its recorded `config_version`; the next create uses the new one. |
| Source is not a Git checkout | Published normally; no repository or commit is recorded, and the sync prints `source unknown@unknown`. |
| More than five versions for one workspace | The sync retains five, ordered by creation time then object name, and never deletes the current pointer's target. |

## Ownership

| Path | Owner |
| --- | --- |
| `factory/<workspace>/**` (including `runtime.yaml`, `mcp.yaml`, `skills/`, `squad.yaml`, `members.yaml`, `lessons/`) | the workspace's team |
| `lessons/**` (company-wide shared lessons) | workspace owners and platform review |
| `runtimes/<name>.yaml` (recipe) | the requesting team, with platform review and build |
| `runtimes/pins/<name>.yaml` (pin) | platform review; opened by the runtime builder when `provider=github`, or by reviewed company CI/external build when `provider=none` |
| `runtimes/harness-base.yaml` and `runtimes/harness-base/` (platform repository) | platform |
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
as reviewer for the catalogue and for runtime pins. Recipe files under
`runtimes/` are reviewed configuration, and a pin's `image` digest comes from
the platform builder or a reviewed external CI build, never hand-picked from a
mutable tag by a team. Credentials are never in the tree: the board token, MCP
tokens, provider keys, registry push credentials and runtime pull secrets are
Kubernetes Secrets or workflow-side credentials.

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
  the resolved `checks` gate and acceptance lists, the declared MCP servers,
  and the skill content digests. A catalogue change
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
approvers and logins in the repository example. The public
`agentarchdev/agentarch-config` repository is the full reference tree, including
board, policy, squad, members, lessons and workspace skill content.

`examples/workspace/` is the copyable onboarding starter described under
[Starter workspace template](#starter-workspace-template). `make
factory-validate` and CI validate it against `factory/catalog.yaml` alongside
the shipped tree, and a Go test pins its safety properties.
