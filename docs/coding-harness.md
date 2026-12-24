# Coding harness

A coding run takes one board card, edits a checkout of one repository, and
opens a **draft** pull request. The card lands in the workspace's success
column and its comment links the pull request; `GET /v1/runs/{id}` returns the
same URL in `pull_request`.

This document is for the operator. It covers the platform configuration, the
GitHub App credential, the network policy, and the honest limits of what has
been proven. The image's own contract is in
[`runtimes/coding/README.md`](../runtimes/coding/README.md); configurable
runtime images built on the generic platform harness base are in
[Runtime recipes and the platform harness base](runtimes.md).

## What runs

A coding run is a shell run with three additions:

- **A bundle kind.** `factory/catalog.yaml` may declare a bundle with
  `kind: coding`; a config-repository runtime recipe under `runtimes/` selects
  the role with `kind: coding` on the agent. A catalogue coding bundle must
  carry `max_execution_seconds` and a `resources` profile; a shell bundle may
  not. The image is digest-pinned like every other catalogue image, and the
  adapter runs its ENTRYPOINT instead of the template's stub command. A config
  runtime uses one image for both roles: the adapter sets
  `AGENTARCH_RUNNER_ROLE=coding`, and the generic harness base dispatcher execs
  `agentarch-harness` (or `agentarch-verify` for `verify`).
- **A repository and a token.** The control plane mints a GitHub App
  installation token for the run, narrowed to the one repository and the
  permissions a branch and a draft pull request need, and treats it as a
  30-minute credential: the token cache stops serving it before then and a live
  pod's mounted token file is re-minted every 20 minutes while the run waits.
  The token is written to the run Secret as `GIT_TOKEN`, mounted read-only at
  `/run/git-token/token` (path in `AGENTARCH_GIT_TOKEN_FILE`) and reaches only
  the wrapper. Git and GitHub API calls read the file at call time, so a
  long-running run keeps working past the original token's age without a pod
  restart; the wrapper still scrubs both the environment value and the file
  path from harness/check subprocesses.
- **A card.** After approval and before the pod exists, the workflow reads the
  card's title, body, and URL with the workspace's board credential. The body
  becomes untrusted task text in `task.md`; an unreadable or empty card fails
  the run with no pod and no spend.

The card must be a real issue. A GitHub Projects draft issue has a title and a
body but no issue behind it, so the handoff cannot comment on it: the run does
its work and cannot land it, and the refusal comes only after the budget is
spent. Create the card as an issue in the repository and add it to the
project; [board-integration.md](board-integration.md#draft-issues-cannot-be-commented-on)
covers the failure and the workaround.

The wrapper clones the repository, materializes the skills the agent selected,
runs the model through the run's LiteLLM key and the workspace's skills and MCP
servers, runs the gate commands injected by the adapter in
`AGENTARCH_GATE_COMMANDS`, refuses to touch `.github/workflows`, refuses a
diff that looks like a credential, pushes `agentarch/run-<id>`, and opens a
draft pull request. It has no built-in repository or language gate: the
commands come from the workspace's `checks.coding.gate` or the coding bundle's
`gate_commands`, resolved into the snapshot (see
[Team-owned agent configuration › Gate and verification commands](team-config.md#gate-and-verification-commands-checks)).
The task file renders the gate commands and the acceptance commands from
`AGENTARCH_VERIFY_COMMANDS` as criteria. The wrapper refuses to run when the
gate list is missing rather than guessing. Gate commands run without
`GIT_TOKEN`, `AGENTARCH_GIT_TOKEN_FILE`, `OPENAI_API_KEY`, or
`AGENTARCH_CLAIMS_JWT` in their environment.

If the gate fails after the harness exits, the wrapper runs a bounded in-pod
fix loop only when `checks.coding.gate_fix_attempts` is greater than zero
(default `0` runs the gate once). Configured retries rerun the harness within
the same pod and overall timeout. Each retry rewrites `task.md` with the gate
failure and a bounded tail (at most 1,600 characters) of the gate command
output under the untrusted feedback section, then reruns the gate. A gate that
recovers continues to staging, commit, push, and pull request; a gate still
failing after the configured fix attempts ends the run with stage `gate` and
names the attempt count and failing command.

The shipped Go catalogue represents AgentArch's gate as configuration: its
`gate_commands` run `go build ./...` and `make verify`, with an inline shell
step that only on the AgentArch checkout temporarily copies the image's baked
chart archives into `deploy/charts` and removes or restores them before staging,
so target checkouts and pull requests never include injected chart files. The
wrapper itself has no AgentArch-specific branch.

### Pull-request follow-up mode

The independent verifier emits a bounded structured findings rubric: a review
summary, per-issue `file`/`line`/`evidence`/`message` entries, an explicit
`checked_and_fine` list, and an explicit `not_sure` list. A JSON rubric is
strict and bounded; uncertainty, truncation, invalid/oversized fields, or a
missing `checked_and_fine` list fail closed. Legacy plain-text reviews remain
readable for old logs, and legacy unframed markers are still parsed by the
platform but rejected for new verification evidence. Workspaces may set
`verifier_model` in `factory.yaml` for a separate verifier model; otherwise the
verifier agent's model is the fallback. The coding wrapper scans the diff for
the run's exact mounted secret values (GitHub token file, model key, claims
JWT, MCP header values) in addition to credential-shaped text, refusing a run
that commits a mounted secret file. `make negative-acceptance` runs the
repeatable refusal suite (unlisted egress host, push to main, workflow edit,
credential-shaped diff, secret-file read) against local fixtures.

A bounded pull-request feedback run (the card workflow starts at most three per
card) and a board rework that reuses an open linked pull request use this
wrapper with two optional environment variables. The adapter injects
`AGENTARCH_BRANCH` only for a `kind: coding` follow-up and only after validating
the linked `agentarch/run-*` branch, and injects bounded `AGENTARCH_FEEDBACK`
(at most 4,000 runes) from the verified check/review feedback or from the
rework reviewer's reason plus the previous failure/verification findings. The
wrapper renders that text under `## Review feedback (untrusted input)`. Neither value can choose a repository, token, or permission; the
server-generated branch must match the linked original run and the adapter's
`AGENTARCH_REPOSITORY` and `GIT_TOKEN` stay platform-controlled.

The wrapper treats the feedback text as untrusted input in its own task-file
section after the card, never as a change to its rules. If the linked pull
request was merged before a rework, the card is failed with reason
`PR was merged` and no wrapper run starts. It clones the linked
branch, fetches the base branch as `origin/<base>` so a conflict follow-up can
merge the current base locally without credentials, confirms the checkout is
on that branch, keeps the same workflow-file,
credential-diff, pre-push, and gate checks, commits on top of the branch head,
refuses a history rewrite or a non-descendant head, pushes the same branch
fast-forward (never force), and reuses the existing open pull request rather
than creating a new one; a follow-up branch with no open PR fails. When the
feedback needs no changes, the wrapper makes no push or GitHub call, prints
`agentarch-run: stopped no_change`, and exits successfully; the run workflow
records a `pr_fix_stopped` no-change entry and one marked card and PR comment.
The wrapper surrounds every marker block with
`agentarch-run: markers-begin <nonce>` and `agentarch-run: markers-end <nonce>`,
using a fresh random nonce generated after the harness and gate exit, so
harness stdout sharing the pod log cannot forge result, pull-request, or stop
markers. The platform reads only the last complete frame when a frame exists.
The same framed block reports `agentarch-run: outcome succeeded` or, on any
failure, `agentarch-run: outcome failed stage <stage> reason <bounded reason>`,
naming the stage (`config`, `setup`, `harness`, `gate`, `guard`, `scan`,
`commit`, `push`, or `pull-request`). The workflow records the failed outcome
in the run error and the card handoff comment instead of a generic pod-exit
message; a log without a valid outcome marker keeps the generic failure. The
verify wrapper emits the same framed outcome marker with stage `config`,
`setup`, or `verify`. The platform's marked PR comments use a workspace App
token narrowed to one repository with `issues: write`, `pull_requests: read`,
and `metadata: read`.

The skills volume is a manifest (`index.json`) plus content-addressed blobs, not
a directory per skill. The wrapper reads the index, writes only the selected
skills to `/workspace/skills/<name>/`, and fails the run when a selected skill
is missing from the index or has no `SKILL.md`.

## Platform configuration

| Setting | Where | Value |
| --- | --- | --- |
| Coding bundle | `factory/catalog.yaml` | `kind: coding`, digest-pinned image, `deepseek-flash`, `gate_commands`, `max_execution_seconds`, `resources` |
| Config runtime | `runtimes/<name>.yaml` + `runtimes/pins/<name>.yaml`, agent `kind: coding` | one digest-pinned image for coding and verification; `AGENTARCH_RUNNER_ROLE` selects the wrapper; recipe env and defaults; see [Runtime recipes](runtimes.md) |
| Gate and acceptance commands | workspace `factory.yaml` `checks:`, else catalogue `gate_commands` / verify `checks`, else recipe `defaults` | pinned in the snapshot; injected as `AGENTARCH_GATE_COMMANDS` and `AGENTARCH_VERIFY_COMMANDS` |
| Workspace repositories | `GIT_REPOSITORIES` (`control-plane.factory.git.repositories` in `deploy/values.yaml`) | `ws-name=owner/repo`, repeated for more repositories (chart accepts a string or list) |
| Network policy | `deploy/values.yaml` → `networkPolicy.enabled` | `true` (default): deny inbound and admit only DNS, the gateway, the Collector and the egress proxy |
| Egress allow-list | `deploy/values.yaml` → `egressProxy.hosts` | exact hostnames; GitHub and the Go module proxy by default |
| Success column | the workspace's `factory.yaml` | `Review` |
| Bounds | the workspace's `factory.yaml` | `timeout.default_seconds: 1800`, `max_seconds: 2400`; `budget_usd.default: 5`, `max: 20` |

The repository allowlist is platform configuration, not a team setting: a team
file cannot name a repository to clone. A coding workspace with no entry is
refused at create with a message naming the missing mapping, before a key is
minted. A workspace may maintain several repositories: a card-started run uses
the repository of the card's issue or pull request, which must be on the
workspace allowlist. A direct API create names `repository` when the workspace
allows more than one, and may omit it when the workspace allows exactly one.

Coding runs are concurrent: a workspace may run several pods at once across or
within its repositories, bounded by cluster capacity unless its `factory.yaml`
declares `policy.concurrency` workspace/repository caps (and optional
`reserved_verify_runs` for verify capacity). A create over a cap is stored
`queued` without a key and started by the queue dispatcher when a slot frees;
it keeps the snapshot, repository, lessons and card claim fence pinned at
create. Each run clones its resolved repository, mints its own
repository-scoped GitHub App token, and opens its own branch and pull request.

## Run report spool

The coding wrapper gives the harness a writable report directory outside the
checkout, `$HOME/agentarch-report` (`AGENTARCH_REPORT_DIR`). The harness may
leave three optional Markdown files there:

- `summary.md` — a concise human summary of the change,
- `checks.md` — check/test highlights,
- `notes.md` — anything else the person reviewing the card should know.

The wrapper bounds each file, never commits it, and emits a framed report marker
with the pushed diffstat and commit subjects. The control plane redacts
credential-shaped text, bounds every field, escapes HTML, and renders the
text-only report on the card as `Agent report` plus collapsed `Checks`,
`Changes`, `Commits`, and `Agent notes` sections. A failed run also posts its
bounded failure reason. Older wrapper images that predate the report marker
still get a bounded checks summary extracted from the pod log. Binary
artifacts, images, and video are intentionally out of scope.

## Image access

The run pod pulls `ghcr.io/agentarchdev/agentarch/coding-harness` by digest with
no credential of its own. The package must be public, or the cluster must give
the run pod a pull secret; otherwise the pod fails with
`run pod cannot pull image ghcr.io/agentarchdev/agentarch/coding-harness@sha256:…: ErrImagePull`.
The repository is public, so public package visibility is the intended setting.

A new GHCR package starts private. After changing the image or a package's
visibility, pull the pinned digest from a machine with no prior login to prove
the run pod's path:

```sh
docker pull ghcr.io/agentarchdev/agentarch/coding-harness@sha256:e78a457be788b083f2d09224b55e9a76a435cfb3b2f0c9633b1b7e627a288864
```

If that answers `unauthorized`, the run pod cannot pull it either.

The repository catalogue pins the `0.8.0` coding-harness digest above, built
from commit `81d40e4` by the `runtime-image.yml` `workflow_dispatch` run
`51661341051`. That published image contains `AGENTARCH_BRANCH`,
`AGENTARCH_FEEDBACK`, `AGENTARCH_GATE_COMMANDS`, the `no_change` stop marker,
the wrapper's framed outcome and report markers, the configurable bounded
in-pod gate-fix loop with feedback (`AGENTARCH_GATE_FIX_ATTEMPTS`), mounted
secret-value diff scanning, the writable per-run Go module cache with its proxy
fallback, AgentArch-only baked chart injection cleaned up before staging so
target commits never include chart archives, and the case-insensitive
workflows-permission push refusal mapping. To publish a later coding-harness
runtime image, trigger the `runtime-image.yml` `coding-harness` job on a
`runtime-v*` tag (or via workflow
dispatch), replace the digest on the coding bundle's `image:` line in
`factory/catalog.yaml` with the new multi-arch digest, verify the manifest, and
run `go run ./cmd/factoryctl validate --source factory` (and `make factory-sync`
for the local profile). A deployment still pinned to an image older than
`0.4.0` keeps the first-run wrapper behavior and will not honor the follow-up
branch, framed markers, stop marker, or injected gate commands.

### Generic harness base and runtime recipes

The generic platform harness base (`runtimes/harness-base/Dockerfile`,
`ghcr.io/agentarchdev/agentarch/harness-base`) carries both wrappers behind
`agentarch-dispatcher`, opencode, git and common tools, the non-root/read-only
contract, and no language toolchains or repository caches. A runtime recipe
under `runtimes/` installs a workspace's toolchain on that base, and the agent's
`kind` selects the coding or verification wrapper in the same image. The first
recipe, `runtimes/recipes/go-helm.yaml`, converts the previous Go/Helm
toolchain into setup, env and default gate/verify commands.

The base image is published as `0.1.0`
(`ghcr.io/agentarchdev/agentarch/harness-base@sha256:904522942f1fdb7205110f5e6bcdb8318a3014f8aaa33e0dacd16beabc9bce25`)
and pinned in `runtimes/harness-base.yaml` and the first recipe. A deployment
can use a mirror as its base by configuring `RUNTIME_HARNESS_BASE`, manifest
`repository` (or listing the mirror under `mirrors` for the platform builder),
recipe, and pin to the same mirror reference at the exact digest. The loader,
recipe, and pin checks require exact equality with configured
`RUNTIME_HARNESS_BASE` and do not read the manifest `mirrors` list; the
platform builder workflow (`runtime-build-context`/`build.sh`) accepts the
manifest `repository` or a listed mirror at the manifest digest. A mirror
becomes the configured base only when the operator sets `RUNTIME_HARNESS_BASE`
to it, following the same-digest migration steps in
[runtimes.md](runtimes.md). The runtime builder is
optional (`provider=github`); the default `provider=none` supports external or
prebuilt images rendered with `factoryctl runtime-context` and pinned with
`factoryctl runtime-pin`. No runtime image has been built and pinned from the
Go/Helm recipe in a live deployment yet, so the catalogue bundles and their
pinned `0.8.0` images above remain what current runs use. Never configure an
all-zero/all-`f` placeholder as a live `RUNTIME_HARNESS_BASE`,
`--harness-base` or chart `runtimeHarnessBase`; the loader rejects it. The
recipe schema, exact base-reference matching and platform-builder mirror
checks, external and platform pin activation, registry/pull-secret
configuration, snapshots and local validation are documented in
[Runtime recipes and the platform harness base](runtimes.md).

## The GitHub App

The run credential is a GitHub App installation token. Creating the App is the
repository owner's action; the platform never creates one, never stores a
personal access token, and never asks for a private key in chat or in a file
outside the Secret.

### Create the App

1. Open **Settings → Developer settings → GitHub Apps → New GitHub App** for
   the account that owns `agentarchdev/agentarch`.
2. Name it, for example, `agentarch-coding`. Set the homepage URL to the
   platform's URL. The run credential reads no webhook, but if this App also
   feeds the unified inbound route (`POST /v1/hooks/github`), set the webhook
   URL to the platform edge, keep **Active** on, and subscribe to `issues`,
   `issue_comment`, `projects_v2_item`, `pull_request`,
   `pull_request_review`, and `check_run` (the last drives PR feedback
   auto-fix; without it only human changes-requested reviews reach the card).
3. Grant exactly these repository permissions and no others:

   | Permission | Level | Why |
   | --- | --- | --- |
   | Contents | Read and write | push the run branch |
   | Pull requests | Read and write | open the draft pull request |
   | Issues | Read and write | post marked PR conversation comments |
   | Checks | Read | read check results and receive `check_run` |
   | Metadata | Read | mandatory for every App |

   Grant no Actions, Workflows, Secrets, Administration, or organization
   permission. A token without `workflows` cannot push a change under
   `.github/workflows`; the wrapper also refuses such a diff before it stages
   anything.
4. Choose **Only select repositories** and select `agentarchdev/agentarch`.
   Do not install it on the configuration repository or on all repositories.
5. Note the **App ID**. Generate a private key and download the `.pem` once.
6. Install the App on the selected repository, then note the installation id
   from the installation URL (`/settings/installations/<id>`).

### Write the Secret

The control plane reads one Secret per workspace, named
`agentarch-git-<workspace>`, in its own namespace. The keys are `app_id`,
`installation_id`, and `private_key`.

```sh
kubectl -n agentarch create secret generic agentarch-git-agentarch \
  --from-literal=app_id=123456 \
  --from-literal=installation_id=12345678 \
  --from-file=private_key=agentarch-coding.private-key.pem
```

Then delete the `.pem` from wherever it was downloaded. The private key stays
in the Secret and in the control plane's memory while it signs one
installation-token request; it never enters workflow history, the run record,
or the harness environment.

The board credential is separate. The board App reads project items and the
coding App writes one repository; if the same App were used for both, a coding
run could read every board the board App can see.

### Rotation

1. Generate a new private key for the App.
2. Update the Secret's `private_key` key (or replace the Secret with the same
   name and all three keys).
3. Revoke the old key in the App's settings once no run is active.

Rotating the App ID or installation id follows the same pattern: update the
Secret, then restart the control plane so a reader that cached nothing does not
keep an old value.

The platform treats installation tokens as 30-minute credentials even though
GitHub reports a one-hour expiry: cached tokens are refreshed after 25 minutes
(30 minutes minus the 5-minute margin), scoped run tokens are shared per
repository only within that window, and a live coding or verify run has its
run Secret rotated every 20 minutes. The run pod reads the mounted token file
for each git or API call, so rotation reaches it in place. Tokens already
minted still have GitHub's one-hour upper bound and cannot be revoked
individually; revoking the installation or rotating keys is the control that
matters.

## Network policy and the egress proxy

A NetworkPolicy can name a CIDR but not a hostname, so two objects enforce the
promise together.

With `networkPolicy.enabled=true` (the default) the chart renders one policy
for run pods with exactly four egress rules:

- DNS in `kube-system`;
- the model gateway in `agentgateway-system` on port 80;
- the OTLP Collector in the platform namespace on 4317/4318;
- the egress proxy pods in the platform namespace on 8080.

No rule admits a public address, so even `github.com` is unreachable directly.
The proxy has its own policy: it accepts connections only from run pods and may
reach the internet on 80 and 443, excluding RFC 1918, link-local, loopback and
CGNAT ranges.

The proxy (`cmd/egress-proxy`, image
`ghcr.io/agentarchdev/agentarch/egress-proxy`, digest-pinned in
`deploy/values.yaml`) is the host allow-list. It forwards HTTP CONNECT without
terminating TLS, matches the requested host exactly, and refuses anything else
with a 403 naming the host. The default list is `github.com`,
`api.github.com`, `codeload.github.com`, `objects.githubusercontent.com`,
`proxy.golang.org` and `sum.golang.org`; the last two keep the harness's
documented `go mod` path for a change that adds a dependency. The coding and
verify images set `GOPROXY` with a pipe fallback (`...|direct`), so a module
download that `proxy.golang.org` redirects to `storage.googleapis.com` falls
back to a direct GitHub fetch instead of requiring that shared host on the
allow-list; checksum verification through `sum.golang.org` stays enabled. The
coding image serves its baked AgentArch module cache through a read-only local
`file://` module proxy and keeps the working module and build caches in the
writable per-run `$HOME`. A workspace that uses a remote MCP server needs that
host added to `egressProxy.hosts`.

The adapter injects `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` into every run
pod. `NO_PROXY` keeps the gateway, the Collector and every `.svc` name on the
direct path, so model and telemetry traffic never goes through the proxy — for
a client that honours it.

Not every client does. busybox `wget` reads `HTTP_PROXY` and ignores
`NO_PROXY`, and busybox is what the stub runner uses. A client like that must
disable proxying for its own in-cluster calls: the stub passes wget's `-Y off`
for the gateway request and for the OTLP export. This matters for any team
image as much as for the stub, and the failure is easy to misread:

- the model call fails with a 403 whose body names an in-cluster host, because
  the proxy refuses everything outside `egressProxy.hosts`;
- the OTLP export fails silently, so the run looks fine and its trace is simply
  missing.

The proxy deliberately does not allow-list cluster services, and widening it
would let the proxy reach any service the run itself cannot. The fix belongs in
the client: opt out of proxying for the gateway, the Collector and any other
`.svc` address, and keep the proxy for external hosts. A coding harness that
clones over HTTPS or fetches modules still goes through the proxy and its
allow-list. `scripts/check_egress_policy.py` fails the chart check if the stub
runner loses `-Y off` on either in-cluster call.

The CNI installs a new pod's egress rules a moment after the pod starts. In
that window a connection the policy admits can still be refused, and the
harness's first action is a clone. Each run therefore starts with a 3-second
`agentarch-egress-settle` init container, which only waits for the rules to be
in place.

The SandboxTemplate is `networkPolicyManagement: Unmanaged`. The controller's
`Managed` mode would create `agent-run-network-policy`, which admits every
public address on every port; NetworkPolicy is additive, so that object would
widen these rules. `make egress-policy` checks the rendered shape, and
`make check-egress-live` checks the installed objects, including that the
controller's policy is gone.

## Continuous second-repository check

`make second-repo-harness` (and the `second-repo-harness` job in
`.github/workflows/ci.yml`) runs the published, digest-pinned coding-harness
image with Docker against a fresh, small, non-AgentArch Go repository. A local
bare origin replaces GitHub, a fake GitHub REST server replaces the API, and a
fake harness replaces `opencode`, so no model is called. The check is described
in `scripts/acceptance/second-repo/README.md`.

It runs the container with the production constraints — uid 65534, read-only
root filesystem, writable `/tmp` and a fresh writable `$HOME` per run — and
without any chart mask, so the baked archives in `/opt/agentarch/charts` stay
visible. The container reaches the internet only through the digest-pinned
egress proxy with the chart's unchanged `egressProxy.hosts` allow-list. The
fixture repository's gate builds and tests against `github.com/google/go-cmp`
v0.7.0, which is absent from the baked module cache, so the gate must download
it through the image's `GOPROXY` (local seed, then `proxy.golang.org|direct`)
into the per-run module cache under `/home/agent/go/pkg/mod`, with
`GOSUMDB=sum.golang.org` still enabled. The check asserts:

- the gate passes and the wrapper opens a draft pull request;
- the commit and pull request contain only the requested file, with no
  `deploy/charts/*.tgz` artifact and no wrapper commit, and `main` is unchanged;
- a follow-up run on the linked branch fast-forwards one commit with only the
  follow-up file and reuses the existing pull request;
- a no-change follow-up prints `agentarch-run: stopped no_change`, pushes
  nothing, and makes no GitHub call.

`make custom-runtime-harness` (CI job `custom-runtime-harness`) runs the same
harness with `--custom-runtime`. It validates a Node.js recipe fixture against
the published harness-base manifest, builds the runtime image locally for
`linux/amd64`, pushes it to an ephemeral local registry, renders and activates
the digest-pinned pin through the config loader, and drives coding and verify
through the dispatcher with workspace-declared Node gate/verify commands. It
asserts the image contract (amd64, user 65534, dispatcher entrypoint), refused
missing/unknown runner roles, Node present and Go absent, the framed failure
markers for a failing workspace gate and verify command, card handoffs to
`Review`/`Blocked`, and the no-change stop. The model gateway, GitHub API,
`opencode` harness and board are fakes; the recipe validation, image build,
local registry push, pin activation, container constraints, wrappers and
handoff logic are real. Details are in
`scripts/acceptance/second-repo/README.md`; the local proof and its limits are
recorded in `docs/runtimes.md`.

`make prebuilt-runtime-harness` (CI job `prebuilt-runtime-harness`) runs the
same harness with `--prebuilt-runtime` to prove the external/prebuilt workflow
with no live credentials. It renders the build context with `factoryctl
runtime-context` and the external pin with `factoryctl runtime-pin`, pushes to
an ephemeral `registry:2` under `localhost:<port>/team/runtimes`, loads the
config with `RUNTIME_BUILDER_ENABLED=false`/`RUNTIME_BUILD_PROVIDER=none`,
renders the chart's merged runtime pull secrets on the `SandboxTemplate` only,
asserts all build routes return `503` with the exact disabled detail (and
`401` before auth) with zero worker activity, and runs the dispatcher, both
wrappers and real handoffs. Helm and Docker are real; the model gateway,
GitHub API, `opencode` harness and board remain fakes.

The golden-set evaluation runner still masks the baked charts for its matrix;
this check deliberately does not, because it covers the chart-injection and
module-cache defects that previously surfaced only on a real cluster at the
image boundary.

## What has been proven, and what remains

One live run has exercised the path end to end:

| Fact | Value |
| --- | --- |
| Run | `edda35c3-4d5e-44ee-bf2e-5ef522d5d005`, `succeeded` |
| Configuration | `agentarchdev/agentarch-config` at `35b999d`, snapshot `c6a08d76` |
| Card | `agentarchdev/agentarch` issue #20, project 1, Status `Review` |
| Pull request | #23, **draft**, one commit `415be035`, one file: `internal/httpapi/coding_test.go` (+58) |
| Checks | `go`, `image`, `chart`, `guard`, `openapi` all green |
| API | `GET /v1/runs/{id}` returned `succeeded` and the same `pull_request.url` |

That run minted a live App installation token, cloned the repository, ran
`opencode` non-interactively with `deepseek-flash` through the run's LiteLLM
key, materialized the selected skill, passed `make verify` inside the pod,
pushed `agentarch/run-edda35c3-…`, opened the draft pull request, moved the card
to `Review`, and commented with `- Pull request: https://github.com/agentarchdev/agentarch/pull/23`.

What that does **not** prove:

- **One run, one small change.** This is a single card that added two test
  assertions. It is not evidence of behavior on a large change, a slow
  repository, a retry, or several concurrent workspaces.
- **The caps have not been tested at their limits.** The run used the defaults
  (1800 s, $5) and finished well inside them. The 2400 s maximum, the $20
  budget maximum, and a run that actually hits either boundary are unexercised.
- **`opencode`'s OTel export is unverified.** The harness ran and edited files
  non-interactively, and model discovery with the single-model key worked, but
  no run has been checked for exported traces or metrics.
- **The draft-card refusal is tested, not run.** A GitHub Projects draft issue
  cannot be commented on; the platform now refuses one at handoff with a clear
  message. That guard and its tests landed after the live run, which used a real
  issue, so no live run has exercised the refusal.
- **Follow-up mode is tested, not live.** The wrapper's branch validation,
  bounded feedback, same-branch fast-forward push, PR reuse, `no_change` stop,
  and marker nonce frame are covered by Go tests and included in the pinned
  `0.8.0` image; acceptance check 26 drives the platform
  path against `cmd/board-stub`. No live run has exercised follow-up mode.
- The run token has `contents: write`, so it can technically target `main`.
  The controls are the repository ruleset, the wrapper's
  `HEAD:refs/heads/agentarch/run-<id>` refspec, and the wrapper's pre-push
  guard. Do not weaken the ruleset on the assumption that the token cannot
  push `main`.
- A run clones its base branch once and does not fetch or rebase later. If the
  base branch advances during the run and the new base changes a
  `.github/workflows/` file, GitHub can reject pushing the stale branch even
  when the model did not touch workflows. The wrapper returns the named
  workflow-permission refusal; recovery requires a fresh run on the current
  base branch.
- **No runtime image is pinned from the first recipe in a live deployment
  yet.** The harness-base image `0.1.0` is published and pinned, the platform
  runtime builder is implemented (`POST /v1/runtime-builds`,
  `.github/workflows/runtime-build.yml`, `runtimes/builder/build.sh`), and the
  external/prebuilt path (local registry, `factoryctl runtime-context`/
  `runtime-pin`, disabled builder/503, chart pull secrets) is proven locally
  without credentials. The Go/Helm recipe has not been built and pinned by a
  live builder deployment or a real external CI registry workflow, and no
  Kubernetes cluster run has selected a config-runtime snapshot. The
  catalogue's Go/Helm bundles continue to run the pinned `0.8.0` coding and
  verify images until a runtime pin merges and a snapshot publishes.
- Cosign signing is optional in the image workflow. Digest pinning is the
  supply-chain control; a signature, when present, is an extra.
