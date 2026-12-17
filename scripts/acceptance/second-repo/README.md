# Second-repository coding-harness check

`make second-repo-harness` (CI job `second-repo-harness`) runs the published,
digest-pinned coding-harness image from `factory/catalog.yaml` with Docker
against a fresh, small, non-AgentArch Go repository. It makes no model call.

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
