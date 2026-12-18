# Second-repository coding-harness check

`make second-repo-harness` (CI job `second-repo-harness`) runs the published,
digest-pinned coding-harness image from `factory/catalog.yaml` with Docker
against a fresh, small, non-AgentArch Go repository. It makes no model call.

`make custom-runtime-harness` (CI job `custom-runtime-harness`) runs the same
harness with a **custom non-Go runtime** built from a Node.js recipe; see
[Custom-runtime check](#custom-runtime-check) below.

`make prebuilt-runtime-harness` (CI job `prebuilt-runtime-harness`) runs the
harness with a **prebuilt/external runtime** proof: `factoryctl runtime-context`
and `runtime-pin` build the local context and external pin, a local registry
serves the digest-pinned image, the builder is disabled/provider none, chart
pull secrets and disabled build API `503`/`401` behavior are checked, and the
dispatcher, wrappers and handoff scenarios run; see
[Prebuilt-runtime check](#prebuilt-runtime-check) below.

## What it does

- Builds `fixture/repo/` into a deterministic local bare origin (`main` base
  commit) and starts a local fake GitHub REST API that implements the two
  pull-request endpoints the wrapper uses.
- Starts the digest-pinned `egress-proxy` image from `deploy/values.yaml` with
  the chart's **unchanged** `egressProxy.hosts` allow-list and points the
  harness container's `HTTP_PROXY`/`HTTPS_PROXY` at it.
- Runs the pinned coding-harness image as uid 65534 with a read-only root
  filesystem, a writable `/tmp`, a fresh writable `/home/agent` HOME per run,
  and a bind-mounted `/workspace`. It does **not** mask
  `/opt/agentarch/charts`: the baked chart archives remain visible, and the
  check asserts they are never copied into the non-AgentArch checkout or its
  commit.
- Mounts `fixture/fake-harness/opencode` over `/usr/local/bin/opencode` so the
  wrapper still clones, renders config/task, runs the harness, runs its gate,
  scans the diff, commits, pushes, and opens/reuses the pull request.
- The fixture's `make verify` gate builds and tests a package that imports
  `github.com/google/go-cmp v0.7.0`, which is not in the image's baked module
  cache. The check verifies the module is fetched through the image's
  `GOPROXY` path into `/home/agent/go/pkg/mod`, with `GOSUMDB=sum.golang.org`
  and `GOMODCACHE` under the writable HOME.

## Runs and assertions

1. **Initial run** from `main`: gate passes, one draft pull request is opened,
   and the branch contains exactly one commit adding `calc/sub.go`. The tree
   has no `deploy/charts/*.tgz`, `ledger/`, or wrapper artifact, and `main` is
   unchanged.
2. **Follow-up run** on the linked `agentarch/run-*` branch with
   `AGENTARCH_BRANCH`/`AGENTARCH_FEEDBACK`: the branch is fast-forwarded by one
   commit adding only `calc/mul.go`, and the existing pull request is reused
   (one more GET, no new POST).
3. **No-change follow-up**: exits 0 with `agentarch-run: stopped no_change`,
   pushes nothing, moves no ref, and makes no GitHub call.

The fake harness records `uid`, rootfs read-only probe, HOME writable probe,
`GOMODCACHE`, `GOCACHE`, `GOPROXY`, `GOSUMDB`, the visible baked chart count,
that the baked cache lacks go-cmp, and that `GIT_TOKEN` was scrubbed. Every
assertion is checked from those diagnostics, the bare origin, the fake GitHub
requests, and the per-run module cache on disk.

## Requirements and limits

- Needs Docker, the pinned image digests (the runner pulls them if absent),
  and network access from the host and egress-proxy container to
  `proxy.golang.org`, `sum.golang.org`, and `github.com`.
- The work directory is created under `$HOME/.cache/agentarch-second-repo-check`
  so it is visible to Docker on macOS with Colima. `--keep` retains it.
- This is a deterministic fake-harness check: it proves the image and wrapper
  behavior against a second repository, not model behavior. Live model runs
  are covered separately by the golden-set evaluation harness.
- The golden-set evaluation runner still masks `/opt/agentarch/charts` for its
  older matrix; this check deliberately does not mask them so the
  AgentArch-only chart injection is proven at the image boundary.

## Custom-runtime check

`make custom-runtime-harness` runs
`go run ./scripts/acceptance/second-repo --root . --custom-runtime`. It proves
that a configuration repository can declare a non-Go runtime, have it built
and pinned, and drive both coding and verification through the platform
dispatcher and workspace-declared commands.

The fixture tree lives in `fixture/custom-runtime/`:

- `recipe.yaml` is a `node-workbench` recipe built on the published
  `runtimes/harness-base.yaml` digest. Setup installs Debian `nodejs`; there is
  no Go toolchain. It declares `ACCEPTANCE_RUNTIME=node-workbench`, deliberately
  distinct default gate/verify commands (`recipe-default-...`) and
  `platforms: [linux/amd64]`.
- `workspace/ws/` declares a Node.js workspace whose `checks:` override those
  recipe defaults (`node --test`, `node scripts/gate-check.js`,
  `node scripts/verify-check.js`). `ws-gatefail/` and `ws-verifyfail/` carry
  failing workspace-declared gate and verify commands.
- `repo/` is a tiny Node.js repository; `fake-harness/opencode` records the
  container constraints and injected commands, and writes the requested
  `src/sub.js` / `test/sub.test.js` change.

What is real:

- recipe validation against `runtimes/harness-base.yaml`;
- generation of the Dockerfile and setup script, and a real `docker build
  --platform linux/amd64` from the published base digest;
- an ephemeral local `registry:2` push and a real digest-pinned image
  reference;
- `runtimebuild.RenderPin` and `factory.Load` pin activation, including the
  registry allow-list and base-digest checks, plus the workspace snapshots;
- the platform dispatcher (missing/unknown role exits 2), the image toolchain
  probe (Node present, Go absent, `opencode` present), and the real coding and
  verify wrapper binaries with the production container constraints
  (`--read-only`, `--user 65534:65534`, writable `/tmp` and per-run HOME);
- the real `handoff.Service` moving cards to the workspace's `Review` or
  `Blocked` columns and rendering verification evidence.

What is simulated or local-only:

- a fake model gateway replaces the verifier model (one review request per
  verify run);
- a fake GitHub REST server and fake board replace GitHub;
- a fake `/usr/local/bin/opencode` replaces the harness/model for coding;
- the image is built locally for `linux/amd64` and pushed to an ephemeral local
  registry, not built by the platform runtime builder or published to GHCR;
- no Kubernetes/Temporal cluster is involved.

Scenarios:

1. coding role via the dispatcher runs the workspace-declared Node gate, opens
   one draft pull request, and preserves the container constraints;
2. a no-change follow-up prints `stopped no_change`, pushes nothing, and makes
   no GitHub call;
3. a workspace-declared failing gate emits `outcome failed stage gate`, pushes
   no branch or PR, and handoff lands `Blocked`;
4. verify role via the dispatcher checks out the exact target commit, runs the
   workspace-declared Node checks, asks the fake model for a review, emits
   `verification-pass`, and handoff moves `Verify -> Review` with verification
   evidence;
5. a workspace-declared failing verify command emits `verification-fail` and
   handoff lands `Blocked`;
6. final invariants: `main` is unchanged, exactly one draft PR exists, and two
   model requests were made.

Requirements and limits: Docker with `linux/amd64` build support (QEMU-emulated
on arm64 hosts), the published harness-base/proxy/`registry:2` images (pulled
if absent), and network access during the image build for the Debian package
mirror. The run uses `$HOME/.cache/agentarch-second-repo-custom-check` as its
work directory (visible to Docker on macOS Colima); `--keep` retains it. Each
custom container run mounts a fresh `/workspace` with the shared bare origin
mounted at `/workspace/origin.git`, so runs do not share a checkout.

## Prebuilt-runtime check

`make prebuilt-runtime-harness` runs
`go run ./scripts/acceptance/second-repo --root . --prebuilt-runtime`. It reuses
the `fixture/custom-runtime/` recipe, workspaces, repository and fake harness,
but proves the external/prebuilt path with the builder disabled:

- builds `factoryctl` from the checkout and runs `factoryctl runtime-context`
  against the fixture recipe and published `runtimes/harness-base.yaml` to
  render `Dockerfile` and `setup.sh`; builds `--platform linux/amd64`, pushes
  to an ephemeral `registry:2` under
  `localhost:<port>/team/runtimes/node-workbench`, resolves the digest, and
  runs `factoryctl runtime-pin` to write and `--check` an external pin
  (`builder: external`, no `build_id`, recipe digest and base matching);
- loads the config tree with `factory.Load` using
  `ALLOWED_IMAGE_REGISTRIES=localhost:<port>`, confirms the effective
  configuration from `RUNTIME_BUILDER_ENABLED=false` and
  `RUNTIME_BUILD_PROVIDER=none` with the shared harness base, and confirms
  workspace snapshots/agent bindings;
- renders the chart (`deploy/values-production.example.yaml`, prod namespace)
  with staged `images.pullSecrets` and
  `control-plane.runtimeRegistries.pullSecrets`, asserting the merged,
  deduplicated `imagePullSecrets` appear on the runtime `SandboxTemplate` only
  and that platform Deployments keep only `images.pullSecrets`;
- seeds a queued build and drives all seven runtime-build routes through the
  real `httpapi.New` router for both `enabled=false` and
  `enabled=true/provider=none`, asserting `503` with the exact detail
  `runtime builder is not enabled in this deployment`, `401` for missing/wrong
  tokens (auth before disabled check), zero builder calls and unchanged build
  and base state after `RunOnce`;
- runs the image contract/dispatcher/toolchain assertions and the same six
  coding, no-change, failing gate, verify-pass and verify-fail handoff
  scenarios as the custom-runtime check;
- removes the ephemeral registry container, local image tags, network, egress
  proxy and work directory, and never prints secret values.

Requirements and limits: Docker with `linux/amd64` build support, Helm with
`make helm-deps` resolved (the CI job installs Helm and runs `make helm-deps`),
the published harness-base/proxy/`registry:2` images (pulled if absent), and
network access during the image build for the Debian package mirror. The work
directory is `$HOME/.cache/agentarch-second-repo-prebuilt-check`; `--keep`
retains it. The image is local and ephemeral, and no live model, GitHub App,
registry credential, Kubernetes or Temporal cluster is exercised; the company
registry login hook is covered by host-free builder tests instead.
