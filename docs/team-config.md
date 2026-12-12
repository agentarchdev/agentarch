# Team-owned agent configuration

A team owns the agents its workspace runs: their instructions, model choice,
and skills. The platform owns the runtime images, the model catalogue, the
credentials, and the store that versions a workspace's configuration. Teams
write YAML in this repository; the platform publishes it as an immutable
snapshot, and every run records which snapshot it used.

The source tree is:

```text
factory/
├── catalog.yaml                  platform-owned: runtime bundles, model catalogue
└── <workspace>/                  workspace slug; the folder name is the workspace id
    ├── factory.yaml              team defaults: runtime, model
    └── agents/
        └── <agent>.yaml          one agent: bundle, model, skills, instructions
```

## Authoring

An agent file is strict YAML: an unknown key is an error, not something the
loader ignores. Every key below is required except `runtime`, `model`, and
`skills`.

```yaml
# factory/ws-acceptance/agents/agent-acceptance.yaml
agent: agent-acceptance
runtime: stub-shell              # bundle name from catalog.yaml
model: deepseek-chat             # optional; see the model order below
skills:
  - go-testing                   # must appear in the bundle's skills list
instructions: |
  Reply with exactly: agento-run-ok
```

`factory.yaml` sets the defaults an agent inherits when it names nothing:

```yaml
# factory/ws-acceptance/factory.yaml
runtime: stub-shell
model: deepseek-chat
```

A workspace default is a fallback, not a constraint. An agent may name any
bundle and model the catalogue allows. A default that is unused still has to
reference something the catalogue knows, so a typo is caught before an agent
inherits it.

Rules the loader enforces:

- the file and the field are named in every finding, and the loader returns
  every finding at once, so one pull request fixes all of them;
- two agents with one name in a workspace fail, naming both files;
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
    image: busybox:1.36
    default_model: deepseek-chat
    models:
      - deepseek-chat
    skills:
      - go-testing
    env:
      - name: AGENTO_RUNNER
        value: stub-shell
models:
  deepseek-chat:
    provider: deepseek
```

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

## Publish and roll out

`factoryctl sync` validates the tree, then writes one immutable ConfigMap per
workspace version plus one pointer per workspace:

```text
agento-factory-<workspace>-<digest12>   immutable: version=<digest>, factory=<json>, agent.<name>=<json>
agento-factory-<workspace>              pointer: current=<name>, version=<digest>
```

`<digest>` is the SHA-256 of canonical JSON of the resolved workspace: agents
sorted, defaults applied, platform bundle values included. Comments and file
order do not change it. The object name uses the first 12 characters; the run
records the full digest.

Two callers use the same code path:

- `make factory-sync` publishes the repository tree for the local profile;
- the control plane's watcher re-reads `FACTORY_SOURCE_DIR` on
  `FACTORY_SYNC_INTERVAL` (default 30s). A git-sync sidecar or a mounted volume
  refreshes that directory; the Go code never speaks Git.

A workspace folder that is not in the `FACTORY_WORKSPACES` allow-list is
skipped, not fatal, so a folder can land before the platform switches runs to
it. An empty allow-list means every folder.

Rollout is two steps, matching how the reference introduces a workspace:

1. **Land the definition.** The team's pull request adds
   `factory/<workspace>/`; the platform adds the workspace to the sync
   allow-list and the chart values. After the merge, the snapshot exists but
   no run uses it.
2. **Switch runs.** Callers name the new agent in `POST /v1/runs` (or the agent
   that already existed gains the new behavior). The next create after the
   merge resolves the new version; nothing is restarted.

The `factory/v1` sync loop runs on an interval, so a merged change reaches the
next run without a deploy. Triggering `factoryctl sync` by hand is only for the
local loop or to shorten that interval.

### What a run records

Each run returns and stores:

- `config_version`: the full digest of the workspace snapshot the create
  resolved;
- `model_source`: `agent` when the request omitted `model`, `request` when it
  supplied one.

The workflow copies the resolved agent into its own state at start
(`AGENTO_RUNTIME`, `AGENTO_MODEL`, `AGENTO_CONFIG_VERSION`,
`AGENTO_INSTRUCTIONS`, `AGENTO_SKILLS`, plus the bundle's env). A definition
change after the create cannot alter an in-flight run; a run keeps the version
it started with.

## Failure semantics

| Situation | What happens |
| --- | --- |
| Invalid source tree | `factoryctl validate` and `sync` exit non-zero, naming every file and field. The sync writes nothing. |
| Invalid tree reaches the watcher | It logs one line and leaves every pointer where it was. A bad merge never empties the factory. |
| Workspace absent from the allow-list | Skipped. Its existing pointer, if any, is left alone. |
| No snapshot for the workspace | `POST /v1/runs` returns 422 naming the missing ConfigMap and the workspace. No pod is created. |
| Snapshot ConfigMap malformed or version mismatch | The create returns 422 with the parse error or the mismatched names, not a startup failure. |
| Agent absent from the snapshot | The create returns 422 naming the agent, the snapshot, and its version. |
| Definition changes while a run is in flight | The run keeps its recorded `config_version`; the next create uses the new one. |
| More than five versions for one workspace | The sync keeps the five newest and never deletes the current pointer's target. |

## Ownership

| Path | Owner |
| --- | --- |
| `factory/<workspace>/**` | the workspace's team |
| `factory/catalog.yaml` | platform |
| `deploy/` runtime images, model allowance, credentials | platform |
| `internal/factory`, snapshot storage, run resolution | platform |

`.github/CODEOWNERS` encodes the split:

```text
# Platform owns the catalogue and the mechanism.
/factory/catalog.yaml          @platform-team
/internal/factory/             @platform-team
/cmd/factoryctl/               @platform-team

# A team owns its workspace folder.
/factory/ws-acceptance/        @acceptance-team
```

A team's change to `factory/<workspace>/` needs no platform file change. A
change to `factory/catalog.yaml` does, because it alters every workspace's
allowed images and models.

## Local loop

```sh
make factory-validate           # the same loader CI runs
make factory-sync               # publish the tree to the cluster
kubectl -n control-plane get configmap -l agento/factory=pointer
```

To exercise the no-restart path, run the control plane with a source
directory:

```sh
FACTORY_SOURCE_DIR=$PWD/factory FACTORY_SYNC_INTERVAL=2s make acceptance
```

or with the chart:

```yaml
control-plane:
  factory:
    sourceDir: /factory/source
    syncInterval: 30s
    workspaces: ws-acceptance,ws-teamconfig
    gitSync:
      enabled: true
      repository: https://github.com/example/agento.git
      revision: main
      period: 30s
```

With `gitSync.enabled`, the sidecar writes `/factory/source`; the control
plane's watcher publishes it. `gitSync.image` defaults to
`registry.k8s.io/git-sync/git-sync:v4.4.0`.

## Version and size limits

- **Version.** The digest covers the resolved tree, including the platform
  bundle's image and env. A catalogue change therefore versions every workspace
  that uses the bundle, even when no team file changed. That is intentional:
  the run's recorded version must reproduce the image and env it received.
- **Instructions.** 64 KiB per agent, carried as `AGENTO_INSTRUCTIONS`. The
  snapshot ConfigMap has a 1 MiB limit and shares it with the rest of the pod
  env; Kubernetes' own encoding adds overhead. A volume for larger instructions
  is deferred until an agent needs more than the cap.
- **Skills.** A skill is a name in the bundle's `skills` list. The runner
  resolves one level, from `AGENTO_SKILLS`, and does not follow skill
  dependencies; a bundle that ships a skill is responsible for its own tools.
- **ConfigMap keys.** Kubernetes ConfigMap keys cannot contain `/`, so one
  agent's data is stored under `agent.<name>` rather than `agents/<name>`.
