# The coding harness image

`ghcr.io/agentarchdev/agentarch/coding-harness` is the runtime a `coding` bundle
names. It contains `opencode` (MIT, pinned `v2.5.1`) and the toolchain the
platform repository's gate needs, and its `ENTRYPOINT` is
`/usr/local/bin/agentarch-harness`, the wrapper built from `entrypoint/`.

The image is public. It contains no credential; the run's LiteLLM key and its
GitHub App installation token arrive in the pod's per-run Secret.

## What the wrapper reads

The platform adapter injects these into the pod (see
`internal/sandbox/k8s/adapter.go`). A missing required value fails with the
variable named, before any clone.

In the generic platform harness base, `agentarch-dispatcher` is the
entrypoint. It reads `AGENTARCH_RUNNER_ROLE` (`coding` or `verify`) and execs
`/usr/local/bin/agentarch-harness` or `/usr/local/bin/agentarch-verify`; the
coding wrapper itself does not read the role variable. A missing or unknown
role fails before either wrapper starts. Runtime recipes and the shared image
contract are in [docs/runtimes.md](../../docs/runtimes.md).

It also injects `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`: the run pod has no
public route, so every internet client the wrapper runs (git, `go`, and the
GitHub REST calls) goes through the egress proxy. The proxy forwards only the
hosts in `deploy/values.yaml` → `egressProxy.hosts` and refuses the rest; the
gateway and the Collector stay on the direct path through `NO_PROXY`.

| Variable | Meaning | Required |
| --- | --- | --- |
| `AGENTARCH_RUN_ID` | The run's UUID; names the branch `agentarch/run-<id>` | yes |
| `AGENTARCH_WORKSPACE` | Workspace id, for the pull request body | yes |
| `AGENTARCH_AGENT` | Agent name, for the pull request body | yes |
| `AGENTARCH_REPOSITORY` | `owner/name`, platform configuration | yes |
| `AGENTARCH_CARD_TITLE` | Card title, untrusted input | one of title/body |
| `AGENTARCH_TASK` | Card body, untrusted input | one of title/body |
| `AGENTARCH_CARD_URL` | Card URL, linked from the pull request | no |
| `AGENTARCH_INSTRUCTIONS` | The agent's trusted workspace prompt | no |
| `AGENTARCH_SKILLS_DIR` | `/skills` when skill content is mounted | no |
| `AGENTARCH_SKILLS` | Comma-separated skill names the agent selected | no |
| `AGENTARCH_MCP_CONFIG` | `/run/secrets/mcp.json` when MCP servers are declared | no |
| `AGENTARCH_MODEL` | The one model the run key is scoped to | yes |
| `OPENAI_BASE_URL` | The platform's LiteLLM gateway | yes |
| `OPENAI_API_KEY` | The run's virtual key | yes |
| `GIT_TOKEN` | The run's narrowed GitHub App installation token | yes |
| `AGENTARCH_CONFIG_VERSION` | Snapshot digest, linked from the pull request | no |
| `HOME` | A writable `emptyDir`, `/home/agent` | yes |
| `AGENTARCH_GITHUB_API` | REST base for the pull request; default `https://api.github.com`. The golden-set harness points it at a local fake server; the production adapter never sets it | no |
| `AGENTARCH_CLONE_URL` | Clone URL override; default `https://github.com/<repository>.git`. The golden-set harness points it at a mounted local bare origin | no |
| `AGENTARCH_BRANCH` | Linked `agentarch/run-*` branch for a bounded pull-request follow-up; the adapter sets it only for a coding follow-up and it must match the original run's branch | no |
| `AGENTARCH_FEEDBACK` | Bounded pull-request feedback text (at most 4,000 runes), untrusted and rendered as a separate task section | no |
| `AGENTARCH_GATE_COMMANDS` | JSON array or newline-separated gate commands from workspace `checks.coding.gate` or the bundle's `gate_commands`, pinned in the snapshot; the wrapper refuses to run without a non-empty list | yes |
| `AGENTARCH_VERIFY_COMMANDS` | JSON array or newline-separated acceptance commands from workspace `checks.verify` or the verify bundle's `checks`; rendered as acceptance criteria in `task.md`, not executed by the coding wrapper | no |

The adapter does not inject `AGENTARCH_GITHUB_API` or `AGENTARCH_CLONE_URL`, so
production keeps the defaults above. Both exist for local evaluation runs that
must not write GitHub. The adapter injects `AGENTARCH_BRANCH` and
`AGENTARCH_FEEDBACK` only for a coding follow-up; the wrapper validates the
branch against the `agentarch/run-*` namespace and rejects any other value
before cloning. A follow-up clones and confirms the linked branch, keeps all
guards, commits on top, fast-forward pushes that same branch, and reuses its
open pull request rather than creating one. If the feedback needs no change it
pushes nothing, prints `agentarch-run: stopped no_change`, and exits 0 without
calling GitHub.

## What it does

1. Writes a credential helper that reads `GIT_TOKEN` at call time and a git
   identity (`AgentArch <agentarch-runner@users.noreply.github.com>`). The
   token is never written into `.git/config`.
2. Clones `https://github.com/<repository>.git` at depth 50 into
   `/workspace/repo` and records the base commit. A follow-up clones the linked
   `AGENTARCH_BRANCH` instead and confirms the checkout is on that branch.
3. Creates the one branch it may push, `agentarch/run-<id>` (or keeps the
   linked follow-up branch), and a pre-push hook that rejects `main` and tags.
4. Materializes the selected skills. The mounted volume is not a directory per
   skill: it holds `index.json` and content-addressed blobs. For each name in
   `AGENTARCH_SKILLS` the wrapper reads the index, writes that skill's files to
   `/workspace/skills/<name>/`, and fails the run when a selected skill is
   missing from the index or has no `SKILL.md`. An unselected skill is never
   exposed.
5. Renders `$HOME/.config/opencode/opencode.json`: a `litellm` provider on the
   platform gateway with `OPENAI_API_KEY`, the model named explicitly (so a
   single-model key needs no discovery), `skills: ["/workspace/skills"]` when
   skills were materialized, the platform `mcpServers` document translated to
   remote MCP servers, and edit/shell permissions inside the pod.
6. Writes `/workspace/task.md`: the workspace instructions, the run's rules
   (branch, never push, never open the pull request, never touch
   `.github/workflows`), the configured gate commands and the acceptance
   commands rendered as criteria, then the card in a delimited untrusted
   section. A follow-up adds a rule to commit on top of the existing branch and
   renders `AGENTARCH_FEEDBACK` in a separate `## Pull-request feedback
   (untrusted input)` section after the card; the feedback never changes the
   rules, repository, branch, credentials, or permissions.
7. Runs `opencode --standalone run --model litellm/<model> ...` with a scrubbed
   environment: `GIT_TOKEN`, `GITHUB_TOKEN`, `GH_TOKEN` and
   `AGENTARCH_CLAIMS_JWT` are removed. The harness can use git locally; it
   cannot authenticate a push.
8. Runs the injected `AGENTARCH_GATE_COMMANDS` in the checkout with a scrubbed
   environment and refuses to run when the list is missing or empty. The
   wrapper has no built-in Go, Make, or AgentArch chart logic; the shipped
   catalogue's coding bundle supplies the Go and chart gate as configuration.
9. Refuses a change under `.github/workflows/` (the token has no `workflows`
   permission) and a diff matching a credential shape.
10. Commits anything left uncommitted, accepts commits the harness made
    itself, pushes `HEAD:refs/heads/agentarch/run-<id>`, and opens a **draft**
    pull request against `main` through the REST API. An open pull request for
    the branch is reused, not duplicated. A follow-up refuses a head that is
    not a descendant of the clone's base commit, pushes fast-forward only to
    the linked branch, and requires and reuses its existing open pull request;
    a no-change follow-up skips this step and prints the stopped marker below.
11. Prints the markers the platform parses inside a fresh nonce frame:

```text
agentarch-run: markers-begin <nonce>
agentarch-run: outcome succeeded
agentarch-run: result <one line>
agentarch-run: pull-request https://github.com/owner/repo/pull/123
agentarch-run: branch agentarch/run-<id>
agentarch-run: base-commit <sha>
agentarch-run: stopped no_change
agentarch-run: markers-end <nonce>
```

A failure prints its own framed block with `outcome failed stage <stage>
reason <bounded single-line reason>`, where the stage is `config`, `setup`,
`harness`, `gate`, `guard`, `scan`, `commit`, `push`, or `pull-request`. The
nonce is generated after the harness and gate exit; it keeps untrusted harness
output in the same pod log from forging a result, pull-request, stop, or outcome
marker. The platform reads the last complete frame when a frame is present,
records the failed stage and reason in the run error and card comment, and
falls back to a generic message for old logs with no frame.

Exit `0` means the branch was pushed and the pull request exists (or, for a
follow-up, that the stop was recorded with nothing pushed). A gate failure, a
first-run no change, a workflow-file change, or a credential in the diff exits
non-zero, and no pull request is opened.

## The toolchain

The image pins what the platform's CI pins: Go `1.27.5`, Helm `3.22.0`,
Python 3.12 with PyYAML, `git`, `make`, `jq`, and `opencode` `v2.5.1`
(linux-x64 and linux-arm64, each verified against the release's `SHA256SUMS`).
The base is `debian:bookworm-slim` by digest. The published index has both a
`linux/amd64` and a `linux/arm64` manifest; the cluster that runs the harness
may be either.

**The chart dependencies are baked in.** `helm dependency build` runs at image
build time and the resulting `deploy/charts/*.tgz` files live in
`/opt/agentarch/charts`. The shipped catalogue's coding `gate_commands` include
an inline shell step that, only on the AgentArch checkout, copies them into the
checkout for `make verify` and removes or restores them before staging, because
the repository does not commit them and the pod's egress policy does not admit
Helm repositories. Other target repositories never see the baked archives, so
their commits and pull requests cannot pick them up. A change that edits
`Chart.lock` needs a rebuilt image; the pull request still gets full CI either
way.

`make second-repo-harness` exercises this image against a fresh non-AgentArch
Go repository with a fake harness, no chart mask, and a dependency absent from
the baked seed (see `scripts/acceptance/second-repo/README.md`).
`make custom-runtime-harness` exercises the generic harness base plus a
recipe-built Node.js image through the same dispatcher and wrappers with
workspace-declared commands; see
[docs/runtimes.md](../../docs/runtimes.md#local-custom-runtime-acceptance-proof).

The Go module cache for the committed `go.sum` is baked at
`/opt/agentarch/gomodcache` as a read-only module-proxy seed. The pod's root
filesystem is read-only and runs as uid 65534, so `GOMODCACHE` points at the
writable per-run emptyDir under `/home/agent`; Go restores AgentArch
dependencies from the seed through
`file:///opt/agentarch/gomodcache/cache/download` and downloads any other
repository's dependencies into that per-run cache. `GOPROXY` then falls
through to `https://proxy.golang.org` and, on any proxy error such as a
download redirect to `storage.googleapis.com` that the egress allow-list does
not admit, to a direct VCS fetch over the already-allowed GitHub hosts. The
pipe fallback does not widen `egressProxy.hosts`; `GOSUMDB` stays enabled, so
every module is still checked against `go.sum` and `sum.golang.org`, and a
dependency hosted only on a host outside the allow-list still fails closed.

## Build and publish

```sh
docker build -f runtimes/coding/Dockerfile -t coding-harness .
```

Publishing is `.github/workflows/runtime-image.yml`, triggered by a
`runtime-v*` tag (never a merge). It pushes a `linux/amd64,linux/arm64` index
to `ghcr.io/agentarchdev/agentarch/coding-harness:<version>`, asserts that both
manifests are present, prints the digest, and signs it with cosign keyless when
the workflow's OIDC identity can. A single-arch image is refused at publish
time: it would only fail later, inside a run pod on the other architecture.
The catalogues name the image by **digest**, never by tag.

## Follow-up runs

A follow-up run is a normal coding run created by the card workflow for a
verified pull-request failure or human changes-requested review. Its public run
read hides the feedback, and its stage is empty, but the adapter injects
`AGENTARCH_BRANCH` and `AGENTARCH_FEEDBACK` into the pod. The branch is
restricted to the linked `agentarch/run-*` branch, feedback is treated as
untrusted text, and the wrapper keeps every guard it applies to a first run.
No-change follow-ups report `agentarch-run: stopped no_change`; the platform
records the stop and comments on the card and pull request.

The behaviour lives in the image's wrapper source. The `0.6.0` coding-harness
image pinned in `factory/catalog.yaml` was built from commit `091c582` by
`runtime-image.yml` workflow_dispatch run `49941715888` and contains this
wrapper behavior, the AgentArch-only baked chart injection cleanup, the
case-insensitive workflows-permission push refusal mapping, and the writable
per-run Go module cache and proxy fallback. It predates the injected-command
contract: it still runs its built-in gate and ignores `AGENTARCH_GATE_COMMANDS`
and the new outcome markers. The catalogue therefore carries an equivalent Go
and chart `gate_commands` recipe so the pinned image and a future image agree;
publishing a base image with the new wrapper belongs to the runtime-image
phase. A deployment still pinned to an older digest keeps the older wrapper and
cache behavior.

## Limits

- One live run has proved the path end to end: run
  `edda35c3-4d5e-44ee-bf2e-5ef522d5d005` on config `35b999d`, card
  `agentarchdev/agentarch` issue #20 in `Review`, draft pull request #23, one
  commit `415be035` changing one file (`internal/httpapi/coding_test.go`, +58),
  and five green checks. That run exercised `opencode`'s non-interactive
  permissions, single-model discovery, skills materialization, the in-pod gate,
  the push, and the draft pull request. Its OTel export is still unverified.
- One run of one small change is not a workload. The 1800 s default and $5
  default were used but not approached; the 2400 s maximum and $20 budget
  maximum, and a run that hits either limit, are unexercised.
- The draft-card refusal is covered by tests, not by a live run. A GitHub
  Projects draft issue cannot be commented on, so the platform refuses one at
  handoff; the live run used a real issue.
- The wrapper and the harness run as the same uid, so the harness can read the
  wrapper's `/proc/<pid>/environ`. The egress policy and the one-hour,
  one-repository token bound that; a git sidecar with a different uid is the
  hardening step if it matters.
- The pod has no Helm repository access by design. A chart-dependency change
  needs a new image.
- A run clones its base branch once and does not fetch or rebase later. If the
  base branch advances while the run is active and the new base changes a
  `.github/workflows/` file, GitHub can reject pushing the stale branch even
  when the model did not touch workflows. The wrapper returns the named
  workflow-permission refusal and leaves recovery to a fresh run started
  against the current base branch.
