# Runtime recipes and the platform harness base

A runtime is the image a coding or verification run executes. Instead of one
image per language or one image per role, a configuration repository declares a
**runtime recipe** and the platform builds it on top of one **platform harness
base**. The resulting image serves both coding and verification: the adapter
sets the runner role, and the dispatcher entrypoint starts the matching wrapper.
The workspace's `checks:` (or the recipe's defaults) supplies the language
commands, so there is no per-language runtime matrix.

This document covers the recipe schema, the harness base, egress metadata, the
platform-hosted and external/prebuilt build and pin lifecycle, registry and
pull-secret configuration, and local validation. Team configuration authoring
is in [Team-owned agent configuration](team-config.md).

## The platform harness base

The generic base is defined in `runtimes/harness-base/Dockerfile` and published
by `.github/workflows/harness-base-image.yml` as
`ghcr.io/agentarchdev/agentarch/harness-base`. A recipe must build from the
platform's configured harness base reference at its exact digest; it cannot
name any other base image. The loader, recipe, and pin checks require exact
repository-and-digest equality with the configured `RUNTIME_HARNESS_BASE`; they
do not read the manifest `mirrors` list. The platform builder workflow
(`runtime-build-context`/`build.sh`) checks that a dispatched `base_image` is
the manifest `repository` or a listed mirror at the exact manifest digest. A
mirror becomes the configured base only when the operator sets
`RUNTIME_HARNESS_BASE` to it.

What it carries:

- both wrappers (`agentarch-harness` for coding, `agentarch-verify` for
  verification) and the `agentarch-dispatcher` entrypoint;
- `opencode`, `git`, `curl`, `jq`, `bash`, `ca-certificates`, `gzip`, `tar` and
  `xz-utils`;
- the non-root/read-only sandbox contract: `USER 65534:65534`,
  `HOME=/home/agent` backed by the pod's writable `emptyDir`, no baked
  repository caches and no baked chart archives.

What it deliberately does **not** carry: Go, Helm, Python, Node, language
toolchains, or project caches. A recipe installs whatever a workspace needs at
image build time.

The dispatcher reads `AGENTARCH_RUNNER_ROLE`. The adapter injects `coding` for a
coding run and `verify` for a verification run, and the dispatcher execs
`/usr/local/bin/agentarch-harness` or `/usr/local/bin/agentarch-verify`
respectively. A missing or unknown role exits non-zero instead of guessing;
running the wrong wrapper would either edit a checkout during verification or
verify during coding. A bundle or runtime recipe cannot set the role: the
adapter owns that variable and drops any bundle attempt to shadow it.

### Base pin

The platform's current base is pinned in `runtimes/harness-base.yaml` at the
platform repository root:

```yaml
repository: ghcr.io/agentarchdev/agentarch/harness-base
digest: sha256:904522942f1fdb7205110f5e6bcdb8318a3014f8aaa33e0dacd16beabc9bce25
version: 0.1.0
platforms:
  - linux/amd64
  - linux/arm64
published_commit: 378f119f23dabc27f53fa5eb82ecf57a6ae7f7b6
# Optional equivalent repositories serving the same digest, for example an
# internal mirror in an air-gapped or private-registry cluster:
# mirrors:
#   - registry.internal.example.com:5000/team/harness-base
```

The validator compares a recipe's `base` field against the configured
`RUNTIME_HARNESS_BASE` reference exactly (repository and digest). Version
`0.1.0` was published from main `378f119` by `harness-base-image.yml` run
`50145497681` (multi-arch index with provenance and an SBOM);
`runtimes/recipes/go-helm.yaml` carries the same digest. Set
`RUNTIME_HARNESS_BASE` (chart key `control-plane.factory.runtimeHarnessBase`,
or its alias `control-plane.runtimeBuilder.harnessBase`) to the same reference
when running runtime recipes. The builder and factory validation share this
single configuration value, so they cannot drift.

A platform repository holding its base in an internal registry sets
`repository` to that internal path and may list upstream or other equivalent
paths under `mirrors`. The manifest `repository` names the canonical base
repository, while `mirrors` is the platform builder's list of equivalent
repositories accepted as `base_image` at the manifest digest; the loader does
not read `mirrors`. To make a mirror the configured base, set
`RUNTIME_HARNESS_BASE` to the mirror reference, update `repository` (or list
the mirror under `mirrors` for the platform builder), and merge reviewed
recipe and pin updates that carry the same repository at the exact same
digest. A re-tag or a proxy that serves different bytes at the digest is
rejected; the loader never falls back from a digest to a tag. Until the
recipe and pin updates merge and a new snapshot publishes, recipes on the old
repository are not selectable. The base-update sweep tracks the digest only.

**Never set `RUNTIME_HARNESS_BASE`, `--harness-base`, or the chart's
`runtimeHarnessBase` to an all-zero/all-`f` placeholder digest.** The loader
rejects a placeholder digest on the configured base and on a live recipe or
pin, so it cannot activate a pin with a hand-picked image. A placeholder is
accepted only when validating a recipe against a pre-publication platform
manifest (`factoryctl validate-recipe --harness-base-manifest ...`). Exact
equality to the published digest above is enforced for live configuration.

Chart syncJob caveat: setting `control-plane.factory.runtimeHarnessBase` makes
the Job pass `--harness-base` to its `factoryctl` image. The chart default
`v0.4.0` image predates that flag, so override `control-plane.factory.syncJob.image`
to a released `factoryctl` that supports runtime recipes (after `0.4.0`), or
leave the value empty until that release is installed.

Build the base locally from the repository root:

```sh
docker build -f runtimes/harness-base/Dockerfile -t agentarch-harness-base:local .
```

Publishing is a release action: tag `harness-base-v<version>` or run
`harness-base-image.yml` with `workflow_dispatch`. The workflow pushes a
`linux/amd64,linux/arm64` index, records provenance and an SBOM, refuses a
single-arch result, prints the digest, and signs it with cosign when its OIDC
identity can. **Pin the digest, never a tag**; a tag is mutable.

## Configuration repository layout

A configuration repository holds recipes and pins next to its workspaces:

```text
<config-repo>/
├── catalog.yaml                 platform-owned catalogue bundles and models
├── runtimes/
│   ├── <name>.yaml              runtime recipe
│   └── pins/
│       └── <name>.yaml          platform-built pin that activates the recipe
└── <workspace>/                 workspace folder (factory.yaml, agents/, ...)
```

`runtimes/` is not a workspace folder. A recipe name that matches a catalogue
bundle name is rejected, so a config runtime can never accidentally shadow an
existing catalogue bundle. A tree with no `runtimes/` directory loads exactly
as before, and existing catalogue bundles keep working unchanged.

## Recipe schema

Every recipe is strict YAML: an unknown key is an error naming the file and the
field. The file is capped at 32 KiB.

```yaml
name: workbench                    # must match runtimes/<name>.yaml
base: ghcr.io/agentarchdev/agentarch/harness-base@sha256:<64 hex>
setup:                             # ordered build-time shell commands
  - apt-get update && apt-get install -y --no-install-recommends make
  - rm -rf /var/lib/apt/lists/*
env:                               # environment injected into every run pod
  TOOL_HOME: /opt/tools
defaults:                          # optional, inherited by workspaces
  gate_commands:
    - make test
  verify_commands:
    - make test
egress_hosts:                      # optional metadata, not enforced
  - deb.debian.org
platforms:                         # optional; default amd64 + arm64
  - linux/amd64
  - linux/arm64
```

| Field | Rules |
| --- | --- |
| `name` | Required; lowercase letters, digits, dot, underscore or dash; must equal the file stem. |
| `base` | Required; digest-pinned reference that must equal the configured `RUNTIME_HARNESS_BASE` exactly (repository and digest). The loader does not read `runtimes/harness-base.yaml` `mirrors`; the platform builder workflow accepts the manifest `repository` or a listed mirror at the manifest digest when dispatching a build. A tag, a different repository or digest, an all-zero/all-`f` placeholder in a live load, or an unconfigured platform base is rejected. |
| `setup` | Ordered command list; at most 64 entries, each at most 4,096 bytes and non-blank. Commands run during the image build; they are not run per pod. |
| `env` | Map of at most 64 entries; names match `[A-Za-z_][A-Za-z0-9_]*`, at most 128 bytes; values at most 4,096 bytes. Injected into the run pod. Names reserved by the adapter (`AGENTARCH_*`, `OPENAI_*`, `GIT_TOKEN`, `HOME`, proxy variables) are rejected. |
| `defaults.gate_commands` | Optional coding gate commands; each list entry follows the same non-blank, 4,096-byte, 32-entry bounds as workspace `checks:`. |
| `defaults.verify_commands` | Optional verification/acceptance commands, same bounds. |
| `egress_hosts` | Optional metadata; at most 64 bare lowercase hostnames, each at most 253 bytes, no scheme, path, port or duplicates. |
| `platforms` | Optional; only `linux/amd64` and `linux/arm64` are supported, `linux/amd64` is required, duplicates are rejected. Empty means both. |

A recipe cannot declare another base image, `USER`, `ENTRYPOINT`, `CMD`,
privileged mode, mounts, secrets or extra build context. Those belong to the
platform base and the builder. Secret-like literals (API keys, GitHub tokens,
bearer tokens, private keys, cloud keys) in setup commands, env values,
defaults, metadata or names are rejected without echoing the value: recipes
are public and reviewed. Put credentials in Kubernetes Secrets, never in a
recipe.

### Canonical recipe digest

The recipe digest is `sha256:<64 hex>` over the **exact bytes** of
`runtimes/<name>.yaml`. It is the canonical identity a pin records and compares
against. Any byte change, including a comment, invalidates the existing pin
until the recipe is rebuilt and repinned.

### Egress hosts are metadata

`egress_hosts` records the hosts a recipe's build and runtime access needs so
reviewers and operators can see the requirement in one place. It does not widen
the run pod's network policy or the egress proxy allow-list: those remain
platform deployment configuration (`egressProxy.hosts` in `deploy/values.yaml`).
A host missing from the deployment allow-list still fails closed at runtime.

## Activation: pins

A recipe alone is **not selectable**. The platform builder builds the recipe
from the pinned base, publishes a multi-arch digest, and opens a reviewed pull
request adding `runtimes/pins/<name>.yaml`:

```yaml
runtime: workbench
recipe: runtimes/workbench.yaml
recipe_digest: sha256:<64 hex>       # exact digest of the recipe bytes
base: ghcr.io/agentarchdev/agentarch/harness-base@sha256:<64 hex>
image: ghcr.io/agentarchdev/agentarch/runtimes/workbench@sha256:<64 hex>
platforms:
  - linux/amd64
  - linux/arm64
build_id: rb_...                     # optional build metadata
built_from_commit: <commit>          # optional
built_at: <timestamp>                # optional
provenance: <reference>              # optional
sbom: <reference>                    # optional
signature: unsigned                  # optional: signed, unsigned or failed
builder: external                    # optional advisory: agentarch or external
```

`builder` is advisory provenance metadata and is ignored for activation; the
platform builder pins keep emitting `build_id` without `builder`. External pins
from reviewed company CI builds use `builder: external`, omit `build_id`, and
may name any digest-pinned repository whose host or host/path prefix (including
`host:port`) is in the image allow-list:

```yaml
runtime: workbench
recipe: runtimes/workbench.yaml
recipe_digest: sha256:<64 hex>
base: registry.internal.example.com:5000/team/harness-base@sha256:<64 hex>
image: registry.internal.example.com:5000/team/runtimes/workbench@sha256:<64 hex>
platforms:
  - linux/amd64
  - linux/arm64
built_from_commit: <40-hex commit or 64-hex sha256>   # optional
built_at: 2026-12-17T00:00:00Z                       # optional
provenance: <reference>                              # optional
sbom: <reference>                                    # optional
signature: unsigned                                  # optional: signed, unsigned or failed
builder: external
```

Render the platform-controlled build context with
`factoryctl runtime-context --file runtimes/<name>.yaml --harness-base <base> --out <dir>`
and write or drift-check the pin with
`factoryctl runtime-pin --source <repo> --runtime <name> --image <repo>@sha256:<64 hex> --harness-base <base> --allowed-registries <entry> [--check]`.
`runtime-pin` validates the recipe bytes, base digest, platforms and image
allow-list before writing `runtimes/pins/<name>.yaml`; `--check` prints a diff
and exits non-zero on drift. Metadata values are single-line, bounded and
secret-screened; the pin file is at most 4096 bytes. External pin approval is
the reviewed configuration-repository pull request; AgentArch records the
declared provenance/SBOM/signature metadata but cannot verify that an external
image was actually built from the recipe or base (see
[Limits and operational notes](#pin-pr-lifecycle-rollback-and-limits)).

The loader activates a runtime only when every condition holds:

- the recipe validates and its digest equals the pin's `recipe_digest`;
- the pin's `base` equals the recipe's `base` and the current platform harness
  base;
- the pin's `image` is digest-pinned and its registry is in
  `ALLOWED_IMAGE_REGISTRIES` (an empty allow-list refuses every pin);
- the pin's `runtime` equals the file stem, the recipe name and the pin's
  `recipe` path (`runtimes/<name>.yaml`);
- the pin's `platforms` match the recipe's effective platforms and include
  `linux/amd64`.

Missing, stale, mutable or disallowed pins are never silently selectable and
never fall back to a catalogue image. A recipe with no pin is recorded as
unavailable; a workspace or workspace setting that names it fails with that
reason. An invalid pin is a validation error naming the field. A pin value for
`signature` outside `signed`, `unsigned` or `failed` is rejected, as is a
`builder` outside `agentarch` or `external`; metadata bounds and control
character checks apply to both builder and external pins.

When a runtime is selectable, the resolved bundle records the pinned image,
recipe digest, base, platforms, egress hosts (metadata) and build id. The
workspace snapshot stores the referenced runtime bundles under `runtimes`, so a
snapshot digest and the run's pinned configuration identify exactly which
recipe and image it was built from.

## Using a recipe in a workspace

A workspace selects a config runtime by naming it as an agent's `runtime`, just
like a catalogue bundle, but each agent must also declare its runner `kind`:

```yaml
# <workspace>/factory.yaml
runtime: workbench
model: deepseek-flash

# <workspace>/agents/implementation.yaml
agent: implementation
runtime: workbench
kind: coding
instructions: |
  ...

# <workspace>/agents/verifier.yaml
agent: verifier
runtime: workbench
kind: verify
instructions: |
  ...
```

- `kind` is required (`coding` or `verify`) for a config runtime bundle and
  rejected on a catalogue bundle. The adapter injects it as
  `AGENTARCH_RUNNER_ROLE`; both agents use the same pinned image.
- The recipe `env` entries are injected into the pod, except names the adapter
  owns.
- The recipe's `defaults.gate_commands` and `defaults.verify_commands` are the
  fallback when the workspace declares no `checks:`. Workspace `checks:`
  overrides them exactly as it overrides catalogue defaults.
- A config runtime has no default model, model allowance or skills of its own:
  the workspace or agent must name a model in the catalogue, and skills may
  only be workspace skills.
- A config runtime uses the default resources profile and fixed role execution
  caps (2,400 s coding, 1,200 s verification); the recipe cannot declare
  separate images or per-kind limits.
- `runtime.yaml` cannot override the image of a config runtime: the pin is the
  only image source.

The existing catalogue bundles (`coding`, `verify`, `stub-shell`) continue to
work unchanged through `factory/catalog.yaml`; a workspace that names none of
the config runtimes keeps its previous behavior and snapshot shape.

## First recipe: Go and Helm

The built-in first recipe is `runtimes/recipes/go-helm.yaml` and the matching
scaffold template `internal/scaffold/templates/recipe-go-helm.yaml`
(name `go-helm`). It converts the previous Go/Helm harness toolchain into a
recipe built from the generic base:

- setup installs `make`, `python3`, `python3-yaml`, Go `1.27.5` from its
  published tarball (layout checked, not checksum-verified, matching the
  existing coding and verify images), and Helm `3.22.0` verified against its
  published SHA256;
- env sets `PATH`, `GOTOOLCHAIN=local`, and per-run caches under the writable
  `/home/agent` (`GOMODCACHE`, `GOCACHE`) with `GOPROXY` fallback;
- defaults are `go build ./...` and `make verify` for the coding gate, and
  `go test ./...` for verification;
- `egress_hosts` names the Debian, Go, Helm and GitHub hosts the build and
  modules need.

The recipe's `base` is the published harness-base `0.1.0` digest pinned in
`runtimes/harness-base.yaml`. Building and pinning a runtime image from this
recipe is the runtime builder's job; the bundled Go/Helm behavior also remains
in the shipped catalogue, whose pinned images are unchanged.

## Scaffolding and local validation

Create a repository with a config runtime. A runtime recipe needs the
published platform harness base; `--runtime-image` also needs its registry in
the allow-list. The loader fails closed when either is missing:

```sh
# Recipe + pin + workspace binding to one digest-pinned image:
factoryctl init --dir ./config-repo --workspace ws \
  --runtime go-helm \
  --runtime-image ghcr.io/agentarchdev/agentarch/runtimes/go-helm@sha256:<64 hex> \
  --harness-base ghcr.io/agentarchdev/agentarch/harness-base@sha256:<64 hex> \
  --allowed-registries ghcr.io

# Recipe only (not selectable until a matching pin is added):
factoryctl init --dir ./config-repo --workspace ws \
  --runtime rust-tools \
  --harness-base ghcr.io/agentarchdev/agentarch/harness-base@sha256:<64 hex>
```

The environment variables `RUNTIME_HARNESS_BASE` and
`ALLOWED_IMAGE_REGISTRIES=ghcr.io` can supply the same two settings instead of
the flags. Use the published base digest from `runtimes/harness-base.yaml`; an
all-zero/all-`f` placeholder digest is rejected for a live scaffold.

- `--runtime catalog` (the default) keeps the shipped catalogue bundles.
- `--runtime <name>` renders `runtimes/<name>.yaml` from the embedded template
  (`go-helm` uses the Go/Helm recipe, any other name gets a generic starter)
  and requires `--harness-base` or `RUNTIME_HARNESS_BASE`.
- `--runtime-image <digest-pinned ref>` additionally renders
  `runtimes/pins/<name>.yaml` and binds the workspace and both agents to the
  runtime with `kind: coding` and `kind: verify`; the image registry must be
  allowed by `--allowed-registries` or `ALLOWED_IMAGE_REGISTRIES`.
- When a runtime recipe is scaffolded, the generated
  `.github/workflows/factory.yml` passes the same `runtime-harness-base` input
  to `factory-validate.yml` (and `allowed-registries` when a pin is rendered)
  and pins `validator-ref`. Its default `validator-image` is `source` and
  `validator-ref` is `main` because the published `v0.4.0` `factoryctl` image
  predates runtime recipe support. Pass `--validator-ref <commit>` and either
  keep `source` or pass `--validator-image <digest>` for a newer factoryctl
  release, and keep the generated `runtime-harness-base` aligned with the base
  the platform uses.

Validate locally before opening a pull request. In a configuration repository
a recipe lives at `runtimes/<name>.yaml`; the platform repository's shipped
first recipe lives at `runtimes/recipes/go-helm.yaml`.

```sh
# One recipe in a configuration repository against the configured base:
factoryctl validate-recipe --file runtimes/go-helm.yaml --harness-base \
  ghcr.io/agentarchdev/agentarch/harness-base@sha256:<64 hex>

# Or against the platform repository's base manifest:
factoryctl validate-recipe --file runtimes/workbench.yaml \
  --harness-base-manifest /path/to/agentarch/runtimes/harness-base.yaml

# The whole configuration tree (recipes, pins and workspaces):
RUNTIME_HARNESS_BASE=ghcr.io/agentarchdev/agentarch/harness-base@sha256:<64 hex> \
ALLOWED_IMAGE_REGISTRIES=ghcr.io \
factoryctl validate --source ./config-repo

# In the platform repository, validate the shipped recipe and Go/Helm tree:
make recipe-validate
make verify
```

`factoryctl validate-recipe` prints the recipe name, base and canonical digest
on success, and every field finding on failure, exiting non-zero. In the
platform repository, `make recipe-validate` validates
`runtimes/recipes/go-helm.yaml` against `runtimes/harness-base.yaml`; CI runs
the same command. The reusable `factory-validate.yml` workflow accepts a
`runtime-harness-base` input for configuration repositories that contain
`runtimes/`; it requires a validator image that supports `--harness-base` or
`validator-image: source` at a ref that supports it. For an internal or
mirrored harness base, set `--harness-base` / `runtime-harness-base` to the
mirror repository at the manifest digest; recipe and pin bytes still use that
exact repository and digest, and the deployment's `RUNTIME_HARNESS_BASE` must
match it. `factoryctl` validation checks exact equality with the supplied or
configured base and does not read the manifest `mirrors` list; the platform
builder's context step separately accepts the manifest `repository` or a
repository listed under `mirrors` at the same digest. The generated scaffold
workflow inputs and `factoryctl init --harness-base` accept the same mirror
reference.

## Local custom-runtime acceptance proof

`make custom-runtime-harness` runs
`go run ./scripts/acceptance/second-repo --root . --custom-runtime` (CI job
`custom-runtime-harness`). It is a local, Docker-based proof that a
configuration repository can declare a non-Go runtime, have it built and
pinned, and use it for both coding and verification. The fixture lives in
`scripts/acceptance/second-repo/fixture/custom-runtime/`; the flow is described
in `scripts/acceptance/second-repo/README.md`.

What it exercises for real:

- validates `recipe.yaml` (runtime `node-workbench`, Debian `nodejs`, no Go,
  workspace-overridable default commands, `platforms: [linux/amd64]`) against
  the published `runtimes/harness-base.yaml` digest;
- generates the Dockerfile and setup script with `internal/runtimebuild` and
  builds a `linux/amd64` image from the published base digest; on an arm64 host
  this build and the container runs are QEMU-emulated;
- pushes the image to an ephemeral local `registry:2` and uses the resulting
  digest-pinned reference, then renders `runtimes/pins/node-workbench.yaml` and
  loads the materialized config tree with `factory.Load` using that local
  registry as the allowed registry;
- runs the image's dispatcher and both real wrapper binaries with the
  production sandbox constraints (`--read-only`, uid 65534, writable `/tmp` and
  per-run HOME, egress proxy) and the workspace's declared Node gate/verify
  commands, proving they override the recipe defaults;
- checks the framed outcome/verification markers, a no-change stop, the
  workspace-declared gate and verify failure paths, and the real
  `handoff.Service` moving a card to `Review` or `Blocked`.

What is simulated or local-only:

- a fake `opencode` replaces the coding harness/model; a fake model gateway
  returns the verifier review; a fake GitHub REST server and in-memory board
  replace GitHub;
- the image is built and pushed locally; the platform runtime builder, GHCR
  publication, the control-plane API and a Kubernetes/Temporal cluster are not
  involved, and no live model or GitHub App credential is used;
- the local registry is available only for the duration of the run, so the
  pinned image is proven by the loader and container runs, not published for
  other machines.

This proof complements, and does not replace, the builder and pin-lifecycle
tests that cover the platform-hosted build and pin pull-request flow.

## Local prebuilt-runtime proof

`make prebuilt-runtime-harness` runs
`go run ./scripts/acceptance/second-repo --root . --prebuilt-runtime` (CI job
`prebuilt-runtime-harness`, which installs Helm and runs `make helm-deps`). It
is the credential-free local proof for the external/prebuilt path:

- renders the build context with `factoryctl runtime-context` against the
  fixture recipe and published harness-base manifest, builds `linux/amd64`
  locally, pushes to an ephemeral local `registry:2` under
  `localhost:<port>/team/runtimes/node-workbench`, resolves the digest, and
  generates and drift-checks the external pin (`builder: external`, no
  `build_id`) with `factoryctl runtime-pin` using the host/path allow-list
  entry `localhost:<port>/team`, rejecting a non-matching path prefix;
- loads the config tree with `factory.Load` using the published harness base
  and that host/path registry allow-list entry, proving the runtime is
  selectable with the builder disabled (`RUNTIME_BUILDER_ENABLED=false`,
  `RUNTIME_BUILD_PROVIDER=none`) and that a non-matching path is rejected;
- renders the production-example chart with staged
  `control-plane.runtimeRegistries.pullSecrets` and legacy
  `images.pullSecrets`, and asserts the merged/deduplicated
  `imagePullSecrets` appear only on the runtime `SandboxTemplate` pod spec
  while platform Deployments keep only `images.pullSecrets`;
- drives all seven `/v1/runtime-builds` routes (create, read, list, cancel,
  pin, internal poll, internal base-update) through the real HTTP router for
  both disabled and `enabled=true`/`provider=none` configurations, asserting
  `503` with the exact detail `runtime builder is not enabled in this
  deployment`, `401` when unauthenticated or using the wrong token, and no
  builder dispatch, build mutation or base-state change from `RunOnce`;
- runs the image dispatcher, both wrappers with production sandbox
  constraints and workspace-declared commands, the fake model/GitHub/opencode
  fixtures, and the real handoff service to `Review` and `Blocked`, as in the
  custom-runtime proof;
- removes the ephemeral registry container, image tags and scratch files, and
  prints no secret values.

Limits: the image is built and pushed to a local ephemeral registry and the
cluster, real registry auth, real harness base recipe install (the fixture
uses the published base) and any live credential or model are not involved.
The proof does not validate a company-specific registry login hook; the
host-free builder tests cover the hook and `runtimes/builder/image-policy.yaml`
contract.

## External and prebuilt builds (`provider=none`)

The platform-hosted builder is optional. A deployment that builds runtime
images in its own CI (or imports externally built images) runs with
`RUNTIME_BUILDER_ENABLED=false` and `RUNTIME_BUILD_PROVIDER=none` (the default;
`provider=none` is also accepted with `enabled=false`). In that mode the control
plane holds no registry push credential and dispatches no build workflow. The
external workflow is:

1. Render the platform-controlled Dockerfile and setup script in company CI:

   ```sh
   factoryctl runtime-context \
     --file runtimes/workbench.yaml \
     --harness-base registry.internal.example.com:5000/team/harness-base@sha256:<64 hex> \
     --out build-context
   ```

   Use the deployment's configured `RUNTIME_HARNESS_BASE` exactly; the
   platform builder context step additionally accepts the manifest
   `repository` or a listed mirror at the manifest digest, and
   `factoryctl runtime-context` requires the recipe `base` to equal the
   `--harness-base` you pass. The generated `Dockerfile` builds
   `FROM <base>@sha256:<digest>` and runs `setup.sh` with the same generator
   and bounds as the platform builder.
2. Build the image with company CI, push it by digest only to a registry
   allowed by the platform's `ALLOWED_IMAGE_REGISTRIES` (chart
   `control-plane.runtimeRegistries.allowedHosts` or legacy
   `control-plane.factory.allowedImageRegistries`), and capture the resulting
   digest. Registry authentication stays in the company CI job (workflow
   secrets or OIDC); the image digest is the only output AgentArch needs.
3. Write the reviewed external pin with `builder: external` and no `build_id`:

   ```sh
   factoryctl runtime-pin \
     --source . \
     --runtime workbench \
     --image registry.internal.example.com:5000/team/runtimes/workbench@sha256:<64 hex> \
     --harness-base registry.internal.example.com:5000/team/harness-base@sha256:<64 hex> \
     --allowed-registries registry.internal.example.com:5000/team \
     --built-from-commit <commit> \
     --built-at 2026-12-17T00:00:00Z \
     --signature unsigned
   ```

   Commit the recipe and `runtimes/pins/workbench.yaml` in a reviewed
   configuration-repository pull request. `factoryctl runtime-pin --check`
   verifies a CI-produced pin stays in sync with the recipe, image, base and
   allow-list.
4. The config loader activates the runtime exactly as for a platform-built pin:
   recipe digest, base digest, platforms and allow-list must match. The next
   published snapshot makes the runtime selectable for workspaces. The
   builder-disabled API still answers `503` on every `/v1/runtime-builds`
   route; no worker activity occurs.

For a private registry, create pull secrets as Kubernetes Secrets in the
runtime sandbox namespace and reference them by name in the chart. Pull
secrets never belong in values or the configuration repository. The chart
accepts `control-plane.runtimeRegistries.pullSecrets` (runtime-only) and merges
it with `images.pullSecrets` on the runtime `SandboxTemplate` pod spec only;
platform Deployments keep `images.pullSecrets`. Registry configuration is
rendered regardless of builder state:

```yaml
images:
  pullSecrets:
    - name: shared-pull
control-plane:
  runtimeRegistries:
    allowedHosts:
      - registry.internal.example.com:5000/team
    defaultRegistry: registry.internal.example.com:5000
    defaultImagePrefix: team/runtimes
    pullSecrets:
      - runtime-pull
```

Canonical `control-plane.runtimeRegistries.defaultRegistry`,
`defaultImagePrefix` and `allowedHosts` replace the legacy
`control-plane.runtimeBuilder.registry`, `imagePrefix` and
`control-plane.factory.allowedImageRegistries`; set only one form of each
(they must match if both are set). Built-in defaults remain `ghcr.io` and
`agentarchdev/agentarch/runtimes`. The runtime builder's `RUNTIME_IMAGE_REGISTRY`
and `RUNTIME_IMAGE_PREFIX` environment keys are the canonical names, with the
legacy `RUNTIME_BUILD_REGISTRY` and `RUNTIME_BUILD_IMAGE_PREFIX` still read.

Provider semantics:

- `provider=none` (or `RUNTIME_BUILDER_ENABLED=false`, the default): the build
  API and worker are effectively disabled. All build routes answer `503` with
  the exact message `runtime builder is not enabled in this deployment` after
  authentication runs (unauthenticated requests answer `401` first). The
  worker makes no GitHub, config-repository or registry calls.
- `provider=github`: the platform-hosted build path below is enabled and
  requires the `agentarch-builder` App Secret, a live harness base, the builder
  registry in the allow-list, a worker, and migration `0005`. `enabled=true`
  with `provider=none` fails closed at chart render and process startup.

## Build and pin lifecycle (platform-hosted provider)

1. A team or platform author opens a reviewed pull request adding or editing
   `runtimes/<name>.yaml`. `factory-validate.yml` or `factoryctl
   validate-recipe` checks the schema, base digest, bounds and secret-like
   literals.
2. With `provider=github`, a caller authorized by
   `RUNTIME_BUILD_ALLOWED_PRINCIPALS` asks the platform to build the recipe at
   an exact config-repository commit through `POST /v1/runtime-builds` (or the
   worker sweeps configured base changes through
   `POST /v1/internal/runtime-builds/base-updates`). The platform validates
   the recipe and base digest, fetches the recipe bytes with the builder App's
   read-only config-repo token, and dispatches the platform-repository workflow
   `.github/workflows/runtime-build.yml` with those bytes only. The workflow
   runs `runtimes/builder/build.sh` from the pinned harness-base digest, builds
   `linux/amd64` and `linux/arm64`, pushes both by digest only (never a mutable
   tag), records max provenance and an SBOM, and attempts keyless cosign
   signing best-effort. The builder owns build execution and registry
   credentials; config repositories and the AgentArch control plane hold no
   registry push credential, and teams do not publish images through
   AgentArch.
3. The platform downloads the bounded result artifact, verifies the digest,
   then opens a reviewed, non-draft pull request adding or updating
   `runtimes/pins/<name>.yaml` for that recipe digest, base and image digest
   through the dedicated `agentarch-builder` GitHub App. A newer pin proposal
   for the same runtime closes the superseded open pin PR. Until the pin
   merges, the recipe is not selectable. A deployment using `provider=none`
   instead follows [External and prebuilt builds](#external-and-prebuilt-builds-providernone).
4. Editing a recipe changes its digest and invalidates the pin; the runtime is
   not selectable again until a new pin for the new digest and image merges.
   Updating the platform harness base detects recipes still on the old base
   once per base change and queues rebuilds; recipes remain unavailable on the
   old base until they are rebuilt and repinned against the new digest.
5. Workspaces select the runtime by name and `kind`; the next published
   snapshot records the pinned runtime bundle, its image digest and recipe
   digest.

## Requesting a build

The build endpoints are part of the control-plane API and OpenAPI contract:

- `POST /v1/runtime-builds` creates a build from `{repository?, commit,
  runtime, recipe_path?, platforms?}`. `runtime` must be a lowercase runtime
  name, `commit` a full 40-character SHA, and the recipe at
  `runtimes/<runtime>.yaml` in a platform-configured config repository.
  Omitted `repository` uses the default config repository, omitted
  `recipe_path` uses `runtimes/<runtime>.yaml`, and omitted `platforms` uses
  the recipe's declared platforms, or both defaults when the recipe declares
  none. The request requires an `Idempotency-Key` header:
  replaying the same key and body returns the same build (`202` with
  `Location`), reusing it with a different body is `409`, and a duplicate
  identical build under another key returns the existing record (with its
  own idempotency alias so replaying that key also works). One active build
  per config repository and runtime is allowed; another is `409`.
- `GET /v1/runtime-builds` lists builds newest first with bounded `runtime`,
  `status` and cursor pagination filters. `GET /v1/runtime-builds/{build_id}`
  returns one record including bounded/scrubbed log text and stage history.
- `POST /v1/runtime-builds/{build_id}/cancel` cancels a non-terminal build and
  asks GitHub to cancel a dispatched run; terminal builds return `409`.
- `POST /v1/runtime-builds/{build_id}/pin` retries the pin pull request for a
  build whose verified image succeeded but whose pin stage failed; it never
  rebuilds the image. On an API process without `WORKFLOW_WORKER=true` it
  queues the retry for the worker without calling the pin proposer.
- Internal worker endpoints `POST /v1/internal/runtime-builds/base-updates` and
  `POST /v1/internal/runtime-builds/{build_id}/poll` accept the internal
  service token only. A base-update sweep that skips a runtime for a
  retryable reason (recipe fetch, pin check, active build or build creation
  failure) leaves the recorded base unchanged so the next sweep retries;
  permanent skips such as never-pinned or invalid recipes do not block
  advancing state.
- A disabled builder (including `provider=none`, whose effective state is
  disabled) answers `503` on every build route, including reads and internal
  endpoints, with the exact detail
  `runtime builder is not enabled in this deployment`. Authentication runs
  before the disabled check, so a missing or invalid bearer token answers `401`
  first. An enabled builder without a live harness base, config-repo reader or
  allowed registry fails closed at create time.

User-facing build routes require an authenticated principal listed in
`RUNTIME_BUILD_ALLOWED_PRINCIPALS` (chart
`control-plane.runtimeBuilder.allowedPrincipals`); an empty list denies every
real principal in production, while `*` is an explicit allow-all opt-in. The
API process validates and records requests; only a process with
`WORKFLOW_WORKER=true` (the chart worker or API with `workflowWorker: true`)
dispatches, polls, and emits pin PRs. Pin-retry, read and list routes enforce
the same allow-list as creation.

Build statuses are `queued`, `dispatching`, `building`, `pinning`,
`succeeded`, `failed`, and `canceled`. Lifecycle stages are `queued`,
`validation`, `recipe_fetch`, `dispatch`, `runner`, `base`, `setup`, `build`,
`push`, `manifest`, `poll`, `pin`, `sign`, and `complete`; failures use the
bounded stage/reason taxonomy in the runtime-builder spec, with an optional
setup command index and platform. The runner log retained in Postgres is
scrubbed of credential-like values and bounded; full logs remain in the GitHub
Actions run, which is linked from the build record.

The builder is configured with `control-plane.runtimeBuilder.*` chart values
(non-secret ConfigMap environment): `enabled`, `provider`, `platformRepository`,
`workflowRef`, `workflowFile`, legacy `registry` and `imagePrefix`,
`harnessBase`, `configRepository`, `configRepositories`, `concurrency`,
`buildTimeout`, `pollInterval`, `allowedPrincipals`, and `appSecret`. Registry
configuration is owned by `control-plane.runtimeRegistries.*` (`allowedHosts`,
`defaultRegistry`, `defaultImagePrefix`, `pullSecrets`) and rendered as
`ALLOWED_IMAGE_REGISTRIES`, `RUNTIME_IMAGE_REGISTRY` and
`RUNTIME_IMAGE_PREFIX`; legacy `control-plane.factory.allowedImageRegistries`
and `control-plane.runtimeBuilder.registry`/`imagePrefix` are accepted and must
match the canonical keys when both are set. `RUNTIME_BUILD_REGISTRY` and
`RUNTIME_BUILD_IMAGE_PREFIX` remain readable environment aliases. The builder
is disabled by default (`provider=none` when disabled). Enabling it with
`provider=github` requires a live harness base, the builder registry in the
allow-list, a workflow worker, and the `agentarch-builder` App Secret in the
release namespace; the chart validates these combinations before rendering.
`enabled=true` with `provider=none` fails closed. The workflow must exist at
`<platformRepository>:<workflowRef>/.github/workflows/<workflowFile>` (default
`agentarchdev/agentarch`, `main`, `runtime-build.yml`).

Registry push authentication for the platform workflow is the platform
repository's hook (`REGISTRY_LOGIN_HOOK`, default
`runtimes/builder/registry-login.sh`). The default hook logs in only to
`ghcr.io` with the job-scoped `GITHUB_TOKEN`; replace or wrap it in the
platform repository for ECR/GCR/ACR/Artifactory or private registries using
workflow secrets or short-lived OIDC credentials. The hook must not print
credentials or push images, and the workflow still checks the requested image
repository against the checked-out `runtimes/builder/image-policy.yaml`
(`registry` and `image_prefix`) before login. Change the policy file and the
control-plane registry values together. AgentArch itself holds no registry
push credential; pull secrets for runtime pods are operator-managed Kubernetes
Secrets referenced by name, never values in the configuration repository or
chart values.

### Pin PR lifecycle, rollback and limits

A successful build reaches `succeeded` only after its pin PR is open (or its
pin was already open). Merging that PR activates the runtime; closing it
leaves the recipe unselectable. A later build supersedes and closes the older
open pin PR for the same runtime and records the older build's pin state as
`superseded` (scoped by config repository and PR number). Rollback is a
reviewed Git operation: revert
the pin commit to the last known-good pin (only valid while it still matches
the current recipe digest and base) or merge a new pin from a rebuild of the
desired recipe. If the current recipe or base has no matching pin, the runtime
is unavailable; the loader never falls back to a mutable tag or an older image.

Limits and operational notes:

- Builds with `provider=github` require GitHub Actions availability, quota and
  outbound internet from the platform repository. `provider=none` removes that
  dependency for prebuilt images; an air-gapped or GitHub-less install can use
  the external/prebuilt workflow with mirrored base/runtime images and pull
  secrets instead.
- External pins trust the reviewed configuration-repository pull request and
  the configured image allow-list. AgentArch cannot verify that an external
  image was actually built from the recipe/base or that its registry digest
  corresponds to the claimed provenance or SBOM; `provenance`, `sbom`,
  `signature` and `built_from_commit` are recorded metadata, not enforced.
  CODEOWNERS and review are the control. Rollback for an external pin is the
  same reviewed Git revert or new pin merge described above.
- A company-customized platform workflow or registry login hook is the trust
  root for pushes and can drift from upstream. The control plane still
  validates the recipe, base, path and requested repository, and the workflow
  still enforces its checked-out image policy, but changes to the workflow or
  hook must be reviewed in the platform repository.
- A mirrored base repository must serve the exact expected digest. A re-tag or
  non-mirroring proxy fails validation/verification closed, and switching
  repository or mirror is an operator migration with reviewed recipe+pin PRs.
- Pull secrets apply to runtime pods in the sandbox namespace and can grant
  access to any registry they cover; scope each secret per registry/host and
  keep least privilege. Chart values contain secret names only; manage secret
  contents with External Secrets, Sealed Secrets or your GitOps secret flow.
- `linux/arm64` is QEMU-emulated and slower; the workflow bounds CPUs, memory,
  loop-mounted BuildKit state disk and stage time, and the control plane caps
  build timeout at one hour. The configured `buildTimeout` is passed as the
  workflow job `timeout_minutes`; `build.sh` derives its stage timeout from it.
  The workflow checks the requested image repository against the trusted
  platform `runtimes/builder/image-policy.yaml` and uses that policy's
  registry host for login, rejecting any other repository.
- Recipe setup is arbitrary reviewed code. Isolation relies on ephemeral
  GitHub-hosted runners, pinned action commits and the absence of platform
  secrets in the build job; the platform repository is the trust root.
- Keyless cosign signing is best-effort and recorded as `signed`, `unsigned`
  or `failed`; a signature failure does not fail the build, and verification
  at use is not enforced.
- The `agentarch-builder` GitHub App is a privileged credential. Create and
  install it out of band with the exact permissions in
  [secrets.md › Runtime builder App credential](secrets.md#runtime-builder-app-credential).
  It never merges or pushes to the default branch and opens normal non-draft
  pin PRs only.
- Multi-arch image digests are immutable and are the only pin source. No
  mutable tag is written or accepted by validation or the builder.
