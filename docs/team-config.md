# Team-owned agent configuration

A team owns the agents its workspace runs: their instructions, model choice,
and skills. The platform owns the runtime images, the model catalogue, the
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
  yet.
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
name what it declares, and the images and model allowance behind those names
come from the platform release, not from the team's file. Credentials stay in
Kubernetes Secrets and never enter the repository. The platform's own release
is not a team artifact.

### What the tree expresses today

| Item | Today |
| --- | --- |
| Agent and instructions | Yes; `instructions` is required and capped at 64 KiB |
| Runtime | A bundle name from `factory/catalog.yaml`; the image is the bundle's, not the team's |
| Model | A name from the catalogue and the bundle's allowed list |
| Skills | Names the bundle already ships; no skill content |
| Workspace defaults | `runtime` and `model` for its agents |
| Team | No entity; the workspace folder is the unit |
| Project and board settings | YAML and snapshot shipped; the run pins the mapping at create |
| Per-team run policy | YAML and snapshot shipped; create enforces timeout and budget bounds, and the workflow runs an approval gate |
| A runtime image pinned by a team | Yes; `runtime.yaml`, digest-pinned and checked against the platform registry allow-list |
| Skill content | Yes; `skills/<name>/` published as an immutable ConfigMap and mounted at `/skills` |
| MCP servers | Yes; `mcp.yaml`, rendered into `mcp.json` in the run Secret and mounted at `/run/secrets` |
| Workflows | No; the run workflow is platform code |

All five capabilities ship. Per-team policy is enforced: create computes the
effective timeout and budget, refuses an over-cap request with `422`, and the
workflow waits for an approval decision when the workspace requires one. A
`max_seconds` or `max` must be paired with its `default_seconds` or `default`:
publish rejects a max without one, because a silent request would otherwise
fall back to the platform's timeout or to an uncapped key instead of staying
under the team's ceiling
([Run API › Policy and approval](run-api.md#policy-and-approval)).
Team-pinned runtime images, skill content and MCP servers are part of the
run's pod contract: a team image runs its own entrypoint, skill content is
mounted read-only at `/skills`, and MCP configuration reaches the pod only as
the rendered `mcp.json` in its Secret. The registry allow-list fails closed: an
empty `ALLOWED_IMAGE_REGISTRIES` refuses every `runtime.yaml` image, so a
deployment that enables team images must name the registries it trusts.

The source tree is:

```text
factory/
├── catalog.yaml                  platform-owned: runtime bundles, model catalogue
└── <workspace>/                  workspace slug; the folder name is the workspace id
    ├── factory.yaml              team defaults: runtime, model
    ├── runtime.yaml              optional: digest-pinned image per bundle
    ├── mcp.yaml                  optional: MCP servers and credential slots
    ├── agents/
    │   └── <agent>.yaml          one agent: bundle, model, skills, instructions
    └── skills/
        └── <skill>/SKILL.md      optional: workspace skill content
```

## Authoring

An agent file is strict YAML: an unknown key is an error, not something the
loader ignores. Every key below is required except `runtime`, `model`, and
`skills`.

```yaml
# factory/ws-acceptance/agents/agent-acceptance.yaml
agent: agent-acceptance
runtime: stub-shell              # bundle name from catalog.yaml
model: deepseek-flash            # optional; see the model order below
skills:
  - go-testing                   # must appear in the bundle's skills list
instructions: |
  Reply with exactly: agentarch-run-ok
```

`factory.yaml` sets the defaults an agent inherits when it names nothing:

```yaml
# factory/ws-acceptance/factory.yaml
runtime: stub-shell
model: deepseek-flash
```

A workspace default is a fallback, not a constraint. An agent may name any
bundle and model the catalogue allows. A default that is unused still has to
reference something the catalogue knows, so a typo is caught before an agent
inherits it.

Rules the loader enforces:

- the file and the field are named in every finding, and the loader returns
  every finding at once, so one pull request fixes all of them;
- two agents with one name in a workspace fail, naming both files. The
  duplicate is reported once both files decode strictly; a file that also has
  an unknown key reports that decode error first;
- a runtime bundle, model, or skill not in `catalog.yaml` is an error;
- an agent's model must be in both the catalogue and the bundle's `models`
  list;
- `instructions` is required and capped at 64 KiB;
- workspace and agent names are lowercase letters, digits, dot, underscore, or
  dash, at most 63 characters.

The catalogue is platform-owned. A team file may name what appears there and
nothing else; images, credentials, and the model allowance stay with the
platform.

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

### In the configuration repository

A company's configuration repository does not copy the loader: it calls
`.github/workflows/factory-validate.yml` in the platform repository, which is
a `workflow_call` workflow. The caller's tree is checked out, the validator is
checked out at a ref the caller pins, and the same command runs.

```yaml
# .github/workflows/factory.yml in company-agentarch-config-repo
name: factory
on:
  pull_request:
  push:
    branches: [main]
jobs:
  validate:
    uses: acme/agentarch/.github/workflows/factory-validate.yml@0123456789abcdef0123456789abcdef01234567
    with:
      source-path: .                         # the tree root in the caller
      validator-repository: acme/agentarch      # the platform repository
      validator-ref: 0123456789abcdef0123456789abcdef01234567
    secrets:
      validator-token: ${{ secrets.VALIDATOR_TOKEN }}   # Contents: Read on acme/agentarch
```

`acme/agentarch` stands for the platform repository: the company's copy of this
repository, in the same organization as the config repository.

Inputs:

| Input | Default | Meaning |
| --- | --- | --- |
| `source-path` | `.` | The tree inside the caller repository. |
| `validator-ref` | `main` | The validator commit or branch. Pin a commit so review and publish run the same loader. |
| `validator-repository` | `agentarchdev/agentarch` | Defaults to this repository. A company copy passes its own platform repository. |
| `go-version` | `1.27.x` | Toolchain for the validator module. |

The workflow needs a GitHub-hosted Ubuntu runner, Go 1.27 through
`actions/setup-go`, and network access to `github.com` and
`proxy.golang.org` for the validator's module graph.

**Access to the validator.** Two things must be true before a caller in another
repository can use this workflow.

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

With access allowed and no token, the job starts and the validator checkout
fails (observed):

```text
remote: Repository not found.
##[error]fatal: repository 'https://github.com/agentarchdev/agentarch/' not found
The process '/usr/bin/git' failed with exit code 128
```

Where the token comes from depends on who owns the two repositories:

- **Same organization.** Store it once as an organization secret and grant it
  to the config repositories that call the workflow.
- **Different organizations.** A private validator cannot be shared with an
  unrelated organization: the access policy has no cross-organization setting,
  and organization secrets do not cross organizations either. Use a public
  mirror or fork of the platform repository, vendor the validator, or copy the
  four steps. A public mirror needs no `validator-token`.

`permissions: contents: read` is enough for the caller's tree and the run; the
workflow accepts no other secrets. A caller in the validator repository itself
may omit the secret, because the step falls back to the caller's `GITHUB_TOKEN`.
There is no published `factoryctl` image, and a reusable workflow cannot target
a self-hosted runner. A config repository with no egress to the Go proxy must
vendor the module cache or copy the steps.

A tree that would not load fails the pull request with the same file-and-field
finding `make factory-validate` prints, so the bad definition never reaches the
platform's allow-list.

## Publish and roll out

`factoryctl sync` validates the tree, then writes one immutable ConfigMap per
workspace version plus one pointer per listed workspace:

```text
agentarch-factory-<workspace>-<digest12>   immutable: version=<digest>, factory=<workspace settings JSON>, agent.<name>=<json>
agentarch-factory-<workspace>              pointer: current=<name>, version=<digest>
```

When the tree came from a Git checkout, both objects also carry the source
annotations `agentarch/factory.source.repository` and
`agentarch/factory.source.commit`; see
[Which commit produced a version](#which-commit-produced-a-version).

`<digest>` is the SHA-256 of canonical JSON of the resolved workspace: agents
sorted, defaults applied, platform bundle values included. Comments and file
order do not change it. The object name uses the first 12 characters; the run
records the full digest.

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

- The immutable snapshot and the pointer carry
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
arguments (`--root=/factory --dest=source`, which v4 maps to `--link=source`):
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
- `model_source`: `agent` when the request omitted `model`, `request` when it
  supplied one.

The workflow copies the resolved agent into its own state at start
(`AGENTARCH_RUNTIME`, `AGENTARCH_MODEL`, `AGENTARCH_CONFIG_VERSION`,
`AGENTARCH_INSTRUCTIONS`, `AGENTARCH_SKILLS`, plus the bundle's env). A definition
change after the create cannot alter an in-flight run; a run keeps the version
it started with.

## Failure semantics

| Situation | What happens |
| --- | --- |
| Invalid source tree | `factoryctl validate` and `sync` exit non-zero, naming every file and field. The sync writes nothing. |
| Invalid tree reaches the watcher | It logs one line and leaves every pointer where it was. A bad merge never empties the factory. |
| Workspace absent from the allow-list | Not published: no snapshot is created or moved, so a create there fails with the missing snapshot. A folder can land before the platform enables it. |
| No snapshot for the workspace | `POST /v1/runs` returns 422 naming the missing ConfigMap and the workspace. No pod is created. |
| Snapshot ConfigMap malformed or version mismatch | The create returns 422 with the parse error or the mismatched names, not a startup failure. |
| Agent absent from the snapshot | The create returns 422 naming the agent, the snapshot, and its version. |
| Definition changes while a run is in flight | The run keeps its recorded `config_version`; the next create uses the new one. |
| Source is not a Git checkout | Published normally; no repository or commit is recorded, and the sync prints `source unknown@unknown`. |
| More than five versions for one workspace | The sync retains five, ordered by creation time then object name, and never deletes the current pointer's target. |

## Ownership

| Path | Owner |
| --- | --- |
| `factory/<workspace>/**` | the workspace's team |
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
token and provider keys are Kubernetes Secrets.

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
    sourceDir: /factory/source
    syncInterval: 30s
    workspaces:
      - ws-acceptance
      - ws-teamconfig
    gitSync:
      enabled: true
      repository: https://github.com/example/agentarch.git
      # A SHA pins the reviewed commit; a branch name tracks it.
      revision: 0123456789abcdef0123456789abcdef01234567
      period: 30s
```

With `gitSync.enabled`, the sidecar writes `/factory/source`; the control
plane's watcher publishes it. `gitSync.image` defaults to
`registry.k8s.io/git-sync/git-sync:v4.4.0`. That version keeps the repository
at `/factory/.git`, checks the ref out into `.worktrees/<commit>`, and makes
`/factory/source` a symlink to it; the sync reads the commit from that
checkout (see
[Which commit produced a version](#which-commit-produced-a-version)). The
image's `--dest` flag is deprecated in favour of `--link`, and the chart's
`--dest=source` still sets the same path.

## Version and size limits

- **Version.** The digest covers the resolved tree, including the platform
  bundle's image and env. A catalogue change that alters an agent's resolved
  values versions the workspaces that use the bundle, even when no team file
  changed; a change to an allowed model or skill no agent uses does not. The
  digest pins a `secret_key_ref` name and key, not the Secret's contents, so
  rotating a Secret changes the pod's credentials without changing
  `config_version`.
- **Digest trust.** The reader compares the pointer's version with the stored
  object's version and does not recompute the content digest. It relies on
  snapshots being immutable and on the ConfigMap RBAC boundary; a cluster
  writer that can forge both objects is outside the threat model this slice
  covers.
- **Instructions.** 64 KiB per agent, carried as `AGENTARCH_INSTRUCTIONS`. The
  snapshot ConfigMap has a 1 MiB limit and shares it with the rest of the pod
  env; Kubernetes' own encoding adds overhead. A volume for larger instructions
  is deferred until an agent needs more than the cap.
- **Skills.** A skill is a name in the bundle's `skills` list. The shipped stub
  runner does not read `AGENTARCH_SKILLS`; the acceptance proves the variable and
  its value reach the pod. A real bundle's runner resolves one level from
  `AGENTARCH_SKILLS` and does not follow skill dependencies; a bundle that ships a
  skill is responsible for its own tools.
- **ConfigMap keys.** Kubernetes ConfigMap keys cannot contain `/`, so one
  agent's data is stored under `agent.<name>` rather than `agents/<name>`.
