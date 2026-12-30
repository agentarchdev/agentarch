# Run API

The run API is one vertical slice from `POST /v1/runs` to a terminal run. The
normal path ends with the virtual key gone; the remaining crash window between
minting a key and persisting its record is stated under
[Retention, scale, and durability](#retention-scale-and-durability). The
contract is `api/openapi/control-plane.yaml`; this document records how the
implementation behaves where the contract leaves a choice to the platform.

## Lifecycle

Once a run's workflow starts, the run workflow is the only writer of
`Run.status`. The HTTP handler creates the record and starts the workflow, and
never writes a transition for a started run. A run that arrives over a
concurrency cap is stored `queued` without a key or workflow; the queue
dispatcher moves it to `pending` when a slot frees, and a queued run can be
canceled directly by the HTTP handler before dispatch. A read normally
projects the workflow's `run` query, and uses the durable Postgres store as the
bounded pre-query fallback before the workflow's query handler is ready. A run
that never started a workflow (`queued`, or canceled/failed before dispatch)
is read from the store even when Temporal reports not found. Revoke also reads
the store, so reads can require the database.

| Status | Meaning |
| --- | --- |
| `queued` | The workspace or repository concurrency cap was full. The run record is stored with its pinned dispatch data and no virtual key; a periodic dispatcher starts it in creation order when a slot frees. |
| `pending` | The run has a key and a workflow; the workflow is creating the Sandbox and waiting for it to be scheduled and become Ready. Startup time is not charged to `timeout_seconds`. |
| `waiting_for_approval` | The workspace policy requires approval. The workflow waits for a decision or the approval window; no Sandbox exists yet. |
| `running` | The Sandbox reported `Ready=True`; the execution timeout starts here. |
| `succeeded` | The pod exited successfully (`Finished=True`, reason `PodSucceeded`). |
| `failed` | The pod failed, the Sandbox did not become ready within `RUN_STARTUP_TIMEOUT`, the Sandbox disappeared before a terminal condition, or the Sandbox could not be created or watched. |
| `budget_exhausted` | The pod failed and LiteLLM reports spend at or above `max_budget`. |
| `canceled` | Cancellation was requested, the run was canceled while still queued, or the Sandbox was suspended. |

`timeout_seconds` bounds execution from the moment the Sandbox reports
`running`, not from the create request. The platform grants the pod the
startup budget and a three-minute margin on top of `timeout_seconds`; the
margin absorbs the create activity's own two-minute bound, so a slow start
never shortens the agent's execution window. The wait for Ready is bounded
separately by `RUN_STARTUP_TIMEOUT` (default `15m`): an expired readiness
budget ends `failed` with
`agent sandbox did not become ready within the <budget> startup budget`, while
any other observation failure keeps `could not observe the agent sandbox`. A
run in `pending` is waiting on the platform; that is normal, not a stall.

The workflow records `pending`, then `running`, then the terminal state.
Budget exhaustion is classified before the terminal write, so a client sees
`budget_exhausted` rather than a transient `failed`.

## Policy and approval

Create reads the workspace snapshot's `policy:` block and computes the
effective values once, before any key is minted:

- `timeout_seconds` comes from the request; an omitted value takes
  `policy.timeout.default_seconds`, and without one `RUN_KEY_TTL` applies.
- `budget_usd` comes from the request; an omitted value takes
  `policy.budget_usd.default`, and without one the key has no cap.
- A policy that sets `max_seconds` or `max` must also set its
  `default_seconds` or `default`; publish rejects a max without its default and
  names the missing field. A ceiling with no stated default would let a silent
  request fall back to `RUN_KEY_TTL` (possibly above the team's max) or, for
  budget, to an uncapped key.
- A supplied value above the workspace's `max_seconds` / `max` is refused with
  `422`, never clamped. The max binds the effective value whatever produced it,
  so an older snapshot with a max and no default cannot run over the ceiling
  either. The message names the workspace and the cap, for example
  `timeout_seconds 7200 exceeds workspace "ws-alpha" policy max_seconds 3600`.
  A silent request with a max budget and no default is
  `budget_usd is required by workspace "ws-alpha" policy max 2; set budget_usd or add budget_usd.default to factory.yaml`.
- The effective values are also checked against the platform ceilings
  (`POLICY_MAX_TIMEOUT_SECONDS`, default `86400`, and `POLICY_MAX_BUDGET_USD`,
  default `50`). Publish rejects a tree whose cap exceeds them; create checks
  the effective value too, so a snapshot written by an older release cannot
  grant an unbounded run. A value above the ceiling is
  `timeout_seconds 100000 exceeds the platform ceiling 86400`.

```yaml
policy:
  timeout:
    default_seconds: 900          # required when max_seconds is set
    max_seconds: 7200
  budget_usd:
    default: 1.00                 # required when max is set
    max: 10.00
  approval:
    required: true
    timeout_seconds: 3600         # required when required is true
```

Each block is optional. The loader rejects a max without its default, a
default above the max, a non-positive value, and a maximum above the platform
ceiling.

The effective values go on the run record (`timeout_seconds` is read-only;
`budget_usd` already existed), into the start request, and into the key's
`max_budget`. The workflow receives numbers, never the tree, so a merge during
the run cannot change it. A policy refusal creates no run: there is no run id
to look up, so the record is the `422`, one `policy_rejected` create outcome,
and one log line naming the workspace, field, requested value, and allowed
value.

`policy.concurrency` adds admission caps: `max_runs` bounds live runs in the
workspace, `max_runs_per_repository` bounds live runs for one repository, and
`reserved_verify_runs` reserves workspace slots for verify runs
(`max_runs - reserved_verify_runs` is the live coding/shell cap). Live means
`pending`, `running`, or `waiting_for_approval`; `queued`, terminal, and
budget-exhausted runs do not take a slot. A create over a cap answers `202`
with the stored run in status `queued` and no key; the minted key is revoked
and no workflow starts. The run keeps the snapshot, policy, board mapping,
lessons, card claim fence and limits it resolved at create. The Postgres store
performs the count and insert under a workspace transaction advisory lock, so
replicas cannot race the last slot. A replay of an existing idempotency key
returns the stored run and is not re-admitted.

A periodic queue dispatcher runs on `WORKFLOW_WORKER` processes (every 15s).
It lists queued runs oldest first, checks the pinned workspace/repository caps
with a pre-check, verifies a still-live card claim fence when one applies, then
mints the run key and atomically moves the run to `pending` in the same
transaction that re-enforces the caps and stores the key. A run that loses that
race, or a dispatcher whose key mint outlives the slot, revokes its minted key.
A run whose pinned claim went stale or whose workflow cannot start ends `failed`
with a bounded error and releases its claim-run link. Other create refusals
(card claim stale/held, card concurrency, idempotency conflict, invalid or
policy-rejected requests) still answer `409`/`422` and do not queue. Zero or
absent limits preserve unlimited behavior.

When `policy.approval.required` is true, the workflow sets
`waiting_for_approval` before `CreateRun` and waits on the approval signal or
a timer. A decision arrives at:

```text
POST /v1/runs/{run_id}/approval
{"decision": "approve" | "reject", "reason": "..."}
```

`approve` continues. `reject` ends `canceled` with
`rejected by an approver: <reason>`; an expired window ends `canceled` with
`approval timed out after <window>`. The deferred revoke and board handoff run
on both paths, exactly as for cancellation. The endpoint answers `202` with
the run's current state, `404` for an unknown run, `409` when the run is
terminal or already running, and `422` for a malformed body. The workflow
ignores the signal when the workspace has no gate.

When the caller authenticated with OIDC/JWT, the approval signal carries the
verified principal: the run records `approved_by` from the identity's stable
subject (`sub`) and the decision ledger appends an `approval_recorded` entry
with the approver's actor fields. Provider-asserted login, email, and display
claims do not override the stable subject for `approved_by`. The dev bearer
token has no subject, so in the dev profile any holder can approve and the run
records no approver. This is separate from a card gate, which reads the account
from the board's delivery and records it.

The key's lifetime includes the approval window because the key is minted
before the run waits: `approval.timeout_seconds + RUN_STARTUP_TIMEOUT +
timeout_seconds + 4m` (`internal/runs/lifetime.go`).

## Run provenance

A run pins `config_version` (the snapshot digest) and, when the snapshot has
provenance annotations, `config_source` with the checkout's `repository` and
`commit`. The snapshot can be pruned by retention; the run record cannot, so
the pair answers "which repository and commit produced this run" for its whole
life. A snapshot published before provenance existed has no annotations; the
field is omitted rather than filled with invented values. Both fields are
read-only and the create body never accepts them.

The same read carries the run's ownership and execution facts:

- `requested_by` is the resolved principal that asked for the work: a workspace
  member (`kind: member`, stable member id from `members.yaml`, login and
  `resolution: member_login`), the workspace itself (`kind: workspace`,
  `resolution: unknown_user`, `missing_actor` or `api_request`), a non-user
  actor (`kind: service`, id `<lower actor type>:<login>`,
  `resolution: non_user_actor`), or an OIDC-authenticated API caller
  (`kind: user`, the stable `sub` as `id`, the display/login `login`,
  `actor_type: user`, `resolution: oidc`, and the optional `email` and
  `display_name` claims). `login` trusts the provider's `preferred_username`
  claim when present; otherwise it uses the `email` claim only when
  `email_verified` is `true`, and otherwise the stable `sub`. An unverified
  email is retained in `email` but never becomes `login`, ledger `actor_login`,
  or `approved_by`. The stable `sub` in `id` / ledger `actor_id` is the
  authoritative audit identity; operators must trust their provider's
  ownership of `preferred_username` and display claims.
- `parent`, `stage`, `role`, `claim_id` and `attempt` identify the card and
  position a card-started run serves; they are empty on a direct API create.
- `compute` is the resolved `runtime.yaml` compute mode pinned at create. It is
  read-only and `ephemeral` in this slice; `persistent` is refused by the
  loader.
- `target_run_id`, `target_commit`, `target_pull_request` and `verification`
  are read-only verify-run fields. A verify run pins the implementing run,
  exact commit and pull request, and records the structured verification
  result and bounded findings. `pull_request.head_commit` is the head commit a
  coding run reported.

None of these fields are accepted on the create body; a request that names
them is rejected as an unknown field.

## Card attempt and approval

A run started by a card carries two read-only fields that say where in the
card's life it sits:

- `attempt` is the card attempt the run serves. The first round of work is 1 and
  every accepted rework adds one, so two runs of the same stage are told apart by
  their attempt rather than by their start time.
- `approved_by` on a card-started run is the login the board reported for the
  move that took the card out of a human gate, when a gate unlocked the run. It
  is the board's answer, not a verified platform identity, and a gate whose
  `approvers` list is empty records whoever the provider called a `User`. A
  card run no gate unlocked omits it.

Both fields come from the card's own delivery and are never accepted on the
create body. A run created directly through the API has no card attempt; an
OIDC-authenticated API approval records the stable subject in `approved_by`,
and a direct run that crossed no approval has neither.

## Card claims, questions, and verification

A card workflow's Temporal id is the card's claim, and the same claim is a
durable fenced lease in Postgres. The workflow acquires it before recording a
delivery or starting work, renews it while work is live, releases it at rest,
and releases it on cancellation. A direct API run naming an `external_ref`
acquires the claim as holder `run:<run_id>` or is refused with
`409 card_claimed: card <card-key> is claimed by <holder>` before a key is
minted or a run is stored. A stale fencing token refuses board writes, run
creation, pull-request links, and ledger appends; the run records
`board_move_unconfirmed: card claim <key> is stale (token <n>) ...` and leaves
the card untouched.

`issue_comment.created` deliveries on `POST /v1/hooks/github`, signed with
`GITHUB_WEBHOOK_SECRET`, wake the mapped card workflow for
`/answer <question-id> <option-id> [reason]`. The handler looks up the issue
node in the Postgres `card_issues` mapping, resolves the sender through the
workspace `members.yaml`, and ignores comments that are not `/answer` commands
or map to no card. A leader `ask` decision posts one question comment with
ordered options, parks the card on `WaitingQuestion`, starts no pod or run, and
records `question_asked`. A valid `/answer` records `answer_recorded` with
option, reason, member principal, comment and delivery, posts a confirmation
comment, clears `WaitingQuestion`, and resumes the same leader stage. Duplicate
deliveries are deduplicated by the durable delivery record; a second distinct
answer to the same question gets a refusal comment and changes no answer. An
answer never moves the card or records an approval, and a gate move never
clears a pending question or records an answer.

A verify stage (`action: verify`) starts a verifier run for the stage's role.
The target is the card's latest implementing run with a linked pull request and
a non-empty head commit; a missing target posts a fenced refusal comment and
starts no pod. The verify runner checks out the exact pinned commit read-only
together with its direct parent(s) and the target pull request's base commit
when one is recorded, runs the configured checks and an independent model
review, and emits
`agentarch-run: verification-pass` or `verification-fail`,
`verification-findings <bounded JSON>`, and `agentarch-run: head-commit <sha>`.
The adapter injects `target_pull_request.base_commit` as
`AGENTARCH_TARGET_BASE_COMMIT`; the runner fetches that commit read-only,
computes the merge-base with head (deepening the shallow fetch read-only as
needed) when possible, and computes the change summary and unified diff from
the merge-base, or the PR base when no merge-base can be found, to head. This
covers every commit in a multi-commit pull request without including base-only
changes. Without a usable PR base it falls back to the target commit's direct
parent (its first parent for a merge, or the empty tree for a root commit).
Task, summary and diff are bounded, and any truncated section carries an
explicit omitted-byte marker. Checks run without `GIT_TOKEN`,
`AGENTARCH_GIT_TOKEN_FILE`, `OPENAI_API_KEY`, or `AGENTARCH_CLAIMS_JWT` in
their environment; a context timeout or cancellation stops further checks and
records a bounded issue. An empty model review response is a verification
failure. The platform accepts verification evidence only from a complete
nonce-framed marker block, requires the framed head commit to equal the pinned
target commit, and requires a non-empty model review for a pass; otherwise it
records `verification.fail`, fails the run with the specific integrity issue,
and hands off failure. A coding-run `head-commit` marker still parses with no
verification marker, and non-verify stages keep the workspace success column.

## Workflow

The Temporal workflow ID is the run ID. Its memo carries `pod_name` and
`budget_usd`; the `run` query returns the full run view, including the status
sequence, for diagnostics.

```text
RunWorkflow(ctx, in)
  set query "run"
  status = pending
  if policy requires approval:
    status = waiting_for_approval
    wait for the approval signal or the approval window
    reject or timeout -> status = canceled, cleanup
  CreateRun(ref)          # read key, sign claims, create Secret + Sandbox
  WaitReady(ref)          # one activity, bounded by RUN_STARTUP_TIMEOUT
  status = running
  AwaitFinished(ref)      # one activity, bounded by timeout_seconds from here
  status = terminal
  defer on a disconnected context:
    CancelRun(ref)        # canceled runs only; best effort
    RevokeKey(run id)     # retries until the key is gone
    HandoffBoard(ref)     # when the run carries an external_ref
```

The two watch activities poll the runtime adapter's `Status` every two
seconds and record a heartbeat on every poll. `WaitReady` covers scheduling,
image pull, and node provisioning; it is bounded by `RUN_STARTUP_TIMEOUT`, not
by the run's `timeout_seconds`. `AwaitFinished` starts after `running`. The
adapter's condition mapping (`Finished`, then `Suspended`, then `Ready`) stays
the single source of truth; because the loop is inside one activity per phase,
workflow history stays at two activity pairs regardless of run length. A
worker restart retries the activity and it re-watches from the current Sandbox
state.

`CreateRun` is one attempt, not a retrying activity: the adapter's create is
not idempotent at the API-server level, and a retry could leave a second
Sandbox. A failed create ends the run `failed` and the deferred revoke still
runs.

## Key handling

`POST /v1/runs` mints the virtual key before starting the workflow, because
the key is returned exactly once in the 201 response. Its lifetime is the
startup budget plus the execution window plus the 3m create/scheduling margin
plus 1m for the revoke, and the approval window when the workspace has a gate.
If the workflow cannot be started, the handler revokes that key inline and
answers 500. Once the key is gone it discards the run and its idempotency
record, so a retry with the same `Idempotency-Key` starts a fresh run instead of
replaying one that no workflow will finish. If the inline revoke fails, the
record stays for a later reconciler rather than disappearing with the key.

When a create is over a concurrency cap, the key minted by the admission
attempt is revoked immediately and the response is `202` with the queued run
and no key; the dispatcher mints the key when the run actually starts, so the
key's lifetime begins at dispatch. Canceling a queued run writes `canceled`
directly (no Temporal workflow exists), ends its claim-run link, and answers
`202`. Revoking a queued run's key answers `409` because no key exists yet.

The key is never put in workflow input, activity arguments, or history. The
activities read it from the durable Postgres run store by run id, so API
replicas and separately scaled workers share the record.
`RevokeKey` calls the same idempotent delete as
`POST /v1/internal/runs/{run_id}/revoke`, on a disconnected context after
cancellation, with no attempt limit for transient failures. A missing key
record is a non-retryable error: the workflow ends instead of retrying for the
retention window. The revoke endpoint never writes run state.

## Budget

LiteLLM is configured with `budget_exceeded_status_code: 429`, but run state
does not depend on an HTTP code. When a run fails, `ClassifyBudget` reads
`GET /key/info` for the key, waits for spend accounting to settle (about one
second), reads once more if the first value is below the cap, and compares
`spend` with `max_budget` (falling back to the request's `budget_usd` when the
key has no cap). A run that exhausted its budget ends `budget_exhausted`.

## Board handoff

A run may name a GitHub Projects v2 card with an optional `external_ref` on
`POST /v1/runs`. Its fields are `provider` (must be `github`), `board` (the
project number), and `item` (the project item id). The reference is create-only:
the idempotency hash is the raw request body, so a replay with the same
`Idempotency-Key` and a different reference answers 409, and no endpoint
re-points a run. Every read returns it, because it is part of the run record.

The request answers 422 when `provider` is anything but `github`, when `board`
or `item` is empty, when the workspace has no `board:` mapping, when `board`
differs from the workspace's `project_number`, when `external_ref` carries a
field the contract does not define, or when strict decoding rejects any other
unknown field. A run without a reference makes no board calls.

When the run reaches a terminal status, the workflow's deferred cleanup lands
the handoff. It runs after `RevokeKey` on a disconnected context, so a board
that stalls cannot keep a virtual key alive and a canceled run still lands its
card. The column comes from the workspace: `succeeded` lands in
`success_column`; `failed`, `budget_exhausted`, and `canceled` land in
`failure_column`.

The service resolves the workspace, reads the card, moves it only when it is
not already in the target column, then comments. The comment names the run id,
the terminal status, the workspace, and the budget:

```text
Agent run `run-...` finished **succeeded**.

- Run: `run-...`
- Workspace: `ws-...`
- Budget: $0.5000
```

The budget line appears only when the run set `budget_usd`. Every mutation is
read back: the move by re-reading the item's `Status` single-select value, the
comment by re-reading the item's comments. The run id in the body is the
marker: before posting, the adapter looks for it in the card's first 100
comments and skips the post when it finds it.

A handoff failure does not change the run's terminal status. The workflow
appends `board_move_unconfirmed: <reason>` to the run's `error`, after any
earlier reason and separated by `; `, and logs it. The marker covers every
handoff failure, not only a move that could not be confirmed.

An unconfirmed move is permanent. The adapter writes the field, reads the card
back, and returns `ErrUnconfirmed` when the observed column is not the target;
GitHub offers no conditional write or idempotency key, so the read-back is the
only confirmation available. The service marks that error permanent and the
activity reports it non-retryable, because a second attempt could not change
the observation. The card is left where the read-back found it; the platform
does not revert it or infer that it moved. A missing card or column, a missing
workspace object, a project mismatch, and a status with no configured column
are non-retryable for the same reason. Transport failures before the read, a
workspace read that failed for any other reason, and credential-minting
failures stay retryable, under the workflow's policy of a one-minute
start-to-close timeout and at most 20 attempts.

The board mapping is pinned into the workflow input at create from the
workspace's `factory.yaml` `board:` block, so a merge during a run cannot change
the column it lands in. Create refuses (`422`) an `external_ref` when the
workspace has no mapping, or when the card's project differs from
`board.project_number`, before a key is minted.

The handoff reads the workspace's Secret in the platform namespace
(`SANDBOX_NAMESPACE`), named `agentarch-board-<workspace_id>`. It carries either
an App identity (`app_id`, `installation_id`, `private_key`, `webhook_secret`)
or a static `token`. When `token` is set, the App fields are not required and
the token is used as it is. The Secret is required even for a pinned run.

A run created before the mapping was pinned has no board values in its
workflow input and falls back, for one release, to the ConfigMap
`agentarch-board-<workspace_id>`, which carries `project_number`,
`success_column`, and `failure_column`; the fallback logs one warning per
workspace. A current run does not read that ConfigMap.

In fallback mode every ConfigMap key must be present and non-empty; every App
key must be present unless `token` replaces them. A missing object or key is a
non-retryable failure whose message names the object, and the key when one is
missing. `webhook_secret` is required by this object shape but no outbound call
reads it, and the shipped inbound routes do not read it either: the unified App
route `POST /v1/hooks/github` authenticates with the platform-level
`GITHUB_WEBHOOK_SECRET` (`githubWebhookSecret`) for both board and pull events,
and the dedicated pull route `POST /v1/hooks/github/pull` with
`GITHUB_PULL_WEBHOOK_SECRET` (`githubPullWebhookSecret`). In either mode the
run's `external_ref.board` must equal the pinned (or, for fallback, ConfigMap)
`project_number`; a card on another project is refused rather than moved.

A deployment with `BOARD_PROVIDER` empty has no handoff runner. A run that then
carries an external reference records
`board_move_unconfirmed: board handoff is not configured` and does not retry.

### Run output on the card

The handoff comment keeps its facts (run id, workspace, budget) and adds a
collapsed `<details>` block with the run's final answer. The answer comes from
the run pod's log, read through the Kubernetes API from `run-<id>` in
`SANDBOX_NAMESPACE` as two bounded reads. A head read of the first 64 KiB
finds the trace line, which the runner writes first. A tail read of the last
200 lines keeps at most 1 MiB and finds the completion. The 1 MiB bound is
larger than the 4,000-character answer cap on purpose: a long single-line
completion still has its marker in the tail, so it is parsed and cut rather
than dropped. Both reads share a five-second cap so a slow log API cannot
consume the handoff's activity budget. The parser takes the content of the
last parseable `agentarch-run: completion` line, which the stub runner prints
after the model response. The answer is trimmed and capped at 4,000
characters; a longer answer ends with `[output truncated at 4,000 characters]`
inside the same fenced block. If the retained tail dropped older bytes and no
completion is in it, the comment says the log is larger than the 1 MiB read
bound instead of claiming the completion is absent.

When `GRAFANA_URL` is set, the comment also links the run's trace. The same
log carries `agentarch-run: trace <trace_id> span <span_id>`, so the link opens
Grafana Explore on the provisioned Tempo datasource in the trace-by-id mode,
`<GRAFANA_URL>/explore?left=…"query":"<trace_id>","queryType":"traceId"…`.
Trace-by-id reads the trace regardless of the Explore time range, unlike a
TraceQL search, which is bounded by it; the range is still set to `now-72h` to
match retention. The link comes from the head read, so a long log cannot push
the trace line out of the tail. With `GRAFANA_URL` unset the comment omits the
link rather than guessing an address; it also omits the link when the log has
no trace line. The same trace id is on the run response as `trace_id`
(stub-model runs), so a caller that never sees the card can still open it.

The trace holds what the stub-model runner was given and what it read back:
`gen_ai.prompt` is `AGENTARCH_INSTRUCTIONS`, the agent definition's resolved
instructions, not the card body (the card text travels as `RunRequest.Task` and
the stub runner does not send it). `gen_ai.completion` is the whole LiteLLM
response envelope, not only the answer text. Anyone with access to this
Grafana's Tempo datasource can read that content; the deployment decides who
that is through Grafana authentication and datasource access. Redaction
replaces key-shaped strings (`sk-`, `sk_`) in prompt, completion, and tool
arguments, and nothing else, so a secret pasted into a card or emitted by a
model is stored in clear. Retention is the deployment's setting
(`tempo.tempo.retention`, `72h` in the local profile; the bare `tempo.retention`
key is silently ignored).

A coding run is out of scope for these claims: its harness
(`runtimes/coding/entrypoint/`) emits no `agentarch.run` span and prints no
trace line, so it has no trace, no `trace_id`, and no card link. Its diff and
pull request are still in the comment and the run record.

A failed run can have a `trace_id` whose trace has no `agentarch.run` span. The
runner prints the trace line before its model call; if the call fails, it exits
before exporting the run span, while gateway and LiteLLM spans can still carry
the same trace. The card link opens that partial trace as expected, and the
Generations panel has no row for it. The run response exposes the id on every
terminal path that could read the pod log, including cancellation and a failed
wait, because the workflow reads it before publishing the terminal status.

The artifact is best effort and never fails the handoff. If the log cannot be
read, is empty, or carries no parseable completion, the comment still posts its
move and facts and adds `- Output: not attached (<reason>)`. The run's status
and error are unchanged, and the missing output is not retried. Reading the log
needs only `get` on `pods/log` in the control-plane namespace; the chart's
`agentarch-run-runtime` Role grants exactly that, in addition to the objects the
run adapter already reads.

To observe GitHub's own semantics by hand, run `cmd/board-smoke`; see
[External board integration › Live board smoke check](board-integration.md#live-board-smoke-check).

### Limits

- **The card claim is a lease in Postgres, not a GitHub precondition.** A card
  workflow acquires a fenced claim before it records a delivery or starts any
  side effect, renews it while work is live, and releases it when the card is at
  rest or canceled. A direct API run with an `external_ref` acquires the same
  claim as holder `run:<run_id>` or receives `409 card_claimed` naming the
  holder. Every board write, run create, pull-request link, and ledger write
  verifies the token first. GitHub's own item update still carries no
  precondition; the platform fences its own writers through the claim.
- **Webhook ingress is limited to board signals, `/answer` comments, and
  pull-request rejection records.** None of the handlers reads a card to start a
  run, calls GitHub, or creates a pod.
- **The move and the comment are not atomic, and a retried comment can
  duplicate.** A lost response can leave a comment that the next attempt does
  not see in the first 100 comments. The run id in the body is the marker a
  reader uses to recognise the duplicate.
- **One project per workspace.**
- **GitHub records no audit entry for a project item edit.** The platform's own
  run `error` and its evidence records are the audit for who moved a card.
- **GitHub's filter escaping is unobserved.** This adapter reads by item id and
  does not filter.
- **Some GitHub App semantics remain unobserved.** Concurrent-writer behaviour,
  read-after-write visibility for comments under an App token, and rate-limit
  responses are not recorded; the automated check exercises a stub that answers
  the same GraphQL shapes. See
  [External board integration](board-integration.md) for the live smoke check
  and the remaining board limits.

## Runs list

`GET /v1/runs` is a read-only newest-first list of stored runs for agents and
operators. It requires the user bearer and accepts optional `workspace`,
`status`, `kind`, `repository`, `card`, and `limit` (`1-200`, default `50`)
query parameters. There is no cursor; the newest matching rows are returned.

Each item is the public `Run` read plus `workspace_id`, `project_id`, `spec_id`,
`agent`, `model`, `kind`, `repository`, and the derived `card_key`. It never
includes the run-scoped virtual key, agent instructions, feedback, or other
hidden execution payloads. Card filtering accepts the card key
(`card-<workspace>-<project>-<item>`). Filters and bounds are shared with the
MCP `list_runs` tool.

`factoryctl runs list` calls the same route; `factoryctl runs get <run-id>`
reads `GET /v1/runs/{run_id}` and prints the public run fields. Both accept
`--url`, `--token-env`, and `--json`.

The read-only MCP endpoint at `/mcp` exposes these reads and the decision
ledger, factory report, specialist results, and runtime builds to local agents;
see [MCP endpoint](mcp.md).

## Decision ledger

Decision entries are immutable and append-only. The control plane appends an
`intake_resolved`, `claim_acquired`/`claim_released`, `stage_started`/
`run_started`, `run_finished`, `approval_recorded`/`gate_refused`/
`rework_recorded`, `question_asked`/`answer_recorded`, `handoff_recorded`,
`verification_recorded`, or `rejection_recorded` entry at the corresponding
point. Entry ids are deterministic, so a retried activity is a no-op, and the
digest ignores the server-assigned `recorded_at`. Every entry that came from a
person or bot carries the resolved actor fields: member id, workspace fallback,
service actor, or an OIDC-authenticated caller's stable subject and login with
resolution `oidc`. A run created through the API records the authenticated
caller as its `run_started` actor, and an API approval records an
`approval_recorded` entry whose actor fields are the verified approver.

`GET /v1/decisions` is read-only and requires the user bearer. Exactly one
filter is required: `card=<card-key>`, `run=<run-id>`, or
`pull_request=<owner/repo#number>`. `limit` defaults to 50 (maximum 200) and
`cursor` is the opaque keyset cursor from a previous page. A successful
response is `200 {"entries": [...], "next_cursor": "..."}`; a missing/multiple
filter or bad cursor/limit is `400`; a missing or invalid bearer is `401`.
Entries return oldest first by `(recorded_at, id)`, and the cursor never skips
or duplicates rows.

`factoryctl ledger` calls the same route and never connects to Postgres.
Set `CONTROL_PLANE_DEV_AUTH_TOKEN` (or pass another variable with
`--token-env`) and run one of:

```text
factoryctl ledger --card <card-key> --url http://127.0.0.1:8080
factoryctl ledger --run <run-id> --url http://127.0.0.1:8080
factoryctl ledger --pr owner/repo#42 --url http://127.0.0.1:8080
```

Each entry prints as one line with timestamp, kind, actor, links, outcome, and
why. When the response has a next page, a final `next_cursor=<cursor>` line
prints after the entry lines. The bearer token is never printed. `--limit` and
`--cursor` page through larger views. There is no mutation endpoint, and the
runtime database role has no `UPDATE` or `DELETE` privilege on `decisions`.

Specialist workflow entries recorded through the same ledger:

- `specialist_started` when an advisory column trigger or blocking workflow
  stage starts a specialist workflow for a card stage and attempt;
  `specialist_skipped` when the card has no implementing run with a linked pull
  request head, a blocking stage completed after the card left its column, or a
  blocking stage had no destination column.
- `specialist_result` with id `specialist_stored:<result-id>` when the
  specialist workflow stores its bounded result (outcome carries workflow,
  version, trigger, trigger key and status), and with id
  `specialist_result:<result-id>` when the card records the result and whether
  it posted a card comment. The result reconciler uses the card receipt id to
  avoid re-signalling.
- `specialist_stage_completed` when a blocking workflow stage's results joined
  and the card was routed (outcome names the column, attempt, aggregate result
  and target column). See [Specialist workflows](specialist-workflows.md).

## Factory outcome report

`GET /v1/reports/factory` is the read-only factory scoreboard. It requires the
user bearer and accepts optional `workspace`, `since`, and `until` query
parameters (`since` and `until` are RFC 3339; the default window is the last
seven days). The response is a `FactoryReport`:

- `runs`: total, counts by kind and status, first-try coding success (terminal
  card-started non-follow-up coding runs with attempt 1), and follow-up runs.
- `cards`: distinct cards started from `stage_started`, cards with rework
  (highest observed attempt above 1), rework rate, mean attempts, accepted
  rework events, and rework stops at the cap.
- `verification`: verify runs passed, failed, pending, pass rate, and
  first-try (attempt 1) pass rate.
- `specialists`: stored specialist workflow results in the window, with total,
  passed, failed, aggregate pass rate, recorded spend (`recorded_usd`),
  `unknown_spend` and per-workflow counts, pass rates, `spend_usd` and
  `spend_known` (`by_workflow`). Per-workflow counts/spend stay in the report
  API/CLI; Prometheus gauges carry only aggregate values.
- `pull_requests`: linked PRs observed opened via the first `handoff_recorded`
  with a PR link and merged via the `card_failed` entry with the exact reason
  `PR was merged`, plus the median seconds from open handoff to merge. A merged
  PR is counted here, not as a coding failure.
- `human_gates`: human gate decisions and wait visibility. `approvals` counts
  recorded approvals, `refusals` counts refused moves, `escalations` counts
  second reminders, `median_wait_seconds` is the median from the latest handoff
  into the gate column to the approval, and `pending` /
  `median_pending_wait_seconds` cover cards still parked at a human gate at the
  query's `until` time.
- `lessons`: runs citing at least one lesson, total lesson citations,
  per-lesson citation counts (`by_lesson`), curation warnings for current
  lessons (`near_expiry` within 14 days of `until`, `expired`, and `uncited`
  after 30 days with zero citations in the window), and post-merge recurrence
  (`recurrences[]` / `recurrence_events`) counting later `rejection_recorded`
  events with the merged lesson's workspace, role and trigger. Per-lesson
  warnings/recurrences stay in the API/CLI response; Prometheus gauges carry
  only aggregate counts (`lessons_near_expiry`, `lessons_expired`,
  `lessons_uncited`, `lessons_recurrence_events`).

- `cost`: recorded model spend from terminal runs (`run_spend_recorded`
  ledger entries written before key revocation) and card leader turns
  (`leader_turn_recorded` entries). `recorded_usd` sums only priced rows;
  `budgeted_usd` sums the runs' recorded budgets; `by_run` lists every run row
  with its `spend_known`, `spend_source` (`key` or `spend_log`), and budget;
  `by_card` rolls up the card's runs including children and follow-ups plus
  its leader turns; `by_merged_pr` gives the cost of the card or linked runs
  that produced each merged pull request and `cost_per_merged_pr_usd` is
  omitted while any merged PR has unreported spend. Any run or leader turn
  without a priced reading is listed in `spend_not_reported` with
  `"spend not yet reported"` and counted in the corresponding
  `not_reported_*` field instead of being treated as zero.

Rates are `0` when the denominator is zero, and a median is omitted when there
is no pair to measure. `factoryctl stats` calls the same route and never
connects to Postgres:

```text
factoryctl stats --url http://127.0.0.1:8080
factoryctl stats --workspace ws-1 --since 7d --url http://127.0.0.1:8080
factoryctl stats --since 2026-04-01T00:00:00Z --until 2026-04-02T00:00:00Z --json
```

`--since` accepts RFC 3339 or a positive duration such as `24h` or `7d`;
`--until` is RFC 3339. Without `--json` the command prints one line per
section. The deployment also publishes the fixed metric set as
`agentarch_factory_report_value{metric="...",window="24h|7d|30d"}` for the
Grafana `agentarch-factory` dashboard; see [Observability](observability.md).
The report starts with what existing runs and ledger records can prove. Spend
is recorded at run terminal before the key is revoked and by each leader turn;
a missing or unpriced reading remains visible as `spend not yet reported`
rather than being folded into the total.

## Durable run metadata and pull-request ingress

A coding run writes a create-only, non-secret metadata ConfigMap in the
control-plane namespace before its workflow starts. The object is
`agentarch-run-<sha256(run_id)[:32]>`, labelled `agentarch/run=metadata`, with
the JSON record under the `record` key. It carries the join facts (workspace,
repository, agent, model, stage, role, claim, attempt, parent, card reference
`card_provider`/`card_project`/`card_item`, config version, resolved `compute`
mode, `requested_by` principal, budget) and bounded plan context
(`plan_summary`, `task_titles`, `brief_digest`, `turn_reason`); a verify run
also records `target_run_id`, `target_commit` and `target_pull_request`; it
holds no virtual key, token, checkout, card body, or log. The card URL is not
known when a run is created, so `card_url` is left empty at create and is not
fabricated from the reference; the workflow resolves the card URL, title and body through
`CardReader` using those refs and records them on its rejection/evidence
records. Validation applies the shared credential scanner to every stored
string field, including free text and URLs. A metadata write failure is cleaned
up like a failed workflow start: the run key is revoked and the run record
discarded; if deleting the metadata itself fails, the create reports the
retained metadata (`kept=true`) rather than claiming a clean discard. A replayed
create ensures the metadata exists without overwriting the first record.
Records are kept for 90 days and a best-effort hourly pruner deletes expired
ones by annotation.

The lesson loop's inbound pull events are handled by one pull handler reached
through two routes. `POST /v1/hooks/github` is the unified GitHub App route:
it verifies `GITHUB_WEBHOOK_SECRET` (`githubWebhookSecret`) once, dispatches
`projects_v2_item` and `issue_comment` to board intake, `pull_request` and
`pull_request_review` to the pull handler, and `check_run` to the bounded
pull-request feedback ingress, and answers 202 for any other verified event;
when that secret is absent the route answers 503. The dedicated
`POST /v1/hooks/github/pull` route remains configured with the optional
`GITHUB_PULL_WEBHOOK_SECRET` (`githubPullWebhookSecret`), verifies its own
secret, and answers 503 when that secret is absent. Either route caps a
signed delivery at 1 MiB and verifies the signature with HMAC before decoding;
a handled pull, board, or `check_run` event without `X-GitHub-Delivery`
answers 400, while any other verified event is acknowledged with 202 without a
delivery id. Only the unified route signals automatic follow-ups from a human
`CHANGES_REQUESTED` review; the dedicated pull route keeps the rejection and
lesson behavior alone. The pull handler accepts and ignores
unrelated events, other pull actions, `COMMENTED`/`APPROVED` reviews,
bot/organization authors, and pull requests it cannot join. It
also excludes configured platform-owned board logins from the human-reviewer
check on submitted reviews, dismissals and closed pull requests:
`GITHUB_BOARD_LOGINS` is a comma-separated list (chart value
`githubBoardLogins`, local umbrella default `agentarch-board`). When the list
is empty no login is excluded and only actor type and the `[bot]`/`-bot` suffix
are refused. A normal pull delivery makes no GitHub network call, model call,
or pod work; the one exception is merged-revert intake, which reads the named
target pull request once through the configured read-only client.

A merged `pull_request/closed` is joined to its card from run metadata and
signals the card's `pr_merged` event, which fails the card with the reason
`PR was merged`, moves it to the failure column when configured, records
`card_failed`, and starts no new run. It starts no lesson unless the workspace
sets `lessons.on_merge: true`; with that opt-in the handler also records a
`pull_request_merged` signal with disposition `pr_merged`, action `merged` and
the stored outcome reason, then starts the same lesson workflow as a rejection
to propose at most one reusable lesson as a draft PR.

A merged revert pull request is detected before the normal run join when its
body has a `Reverts owner/repo#<number>` line (bare `Reverts #<number>` means
the same repository). The repository must map to exactly one workspace in the
coding repository allow-list; the handler reads that target pull request once
with the read-only PR client, extracts the linked run id from its head branch
or body markers, and verifies run metadata and the workspace snapshot. It then
records a `revert` signal (disposition `pr_reverted`, action `reverted`, stored
reason carrying the revert PR URL/title/body) against the original run and
target pull request, starts the usual lesson workflow, and leaves the card and
run state untouched. A target outside the repository, a missing target, an
ambiguous workspace mapping, an unlinked target, or a missing run is accepted
and logged as `pr_not_linked` without writing a signal; a target read failure
answers 5xx so GitHub can retry. The lesson evidence reads the original pull
request's diff and card, not the inverse revert diff.

A human can report a production failure against a run with
`POST /v1/runs/{run_id}/production-failure`. The user-authenticated request
requires an `Idempotency-Key` header and a JSON body `{"reason": "...",
"pull_request": "https://github.com/owner/repo/pull/<number>"}`: `reason` is
required, flattened to one line, credential-redacted, and capped at 4,000
characters; `pull_request` must be a pull request URL in the run's repository.
The handler records a `production` signal (disposition `production_failed`,
action `reported`, trigger `production_failed`) carrying the verified caller
identity (or `api-user` under the dev bearer), starts the lesson workflow, and
answers `202` with the rejection id and run id. It creates no run, card move,
or new evidence store. Replaying the same idempotency key with the same report
returns `202` without a duplicate signal or workflow; reusing it with a
different reason or pull request answers `409`. A missing run answers `404`,
a service (non-user) principal answers `403`, a repository mismatch or invalid
body answers `422`, and an unresolved role records `role_unresolved` and
starts no lesson. The lesson turn uses the original run's pinned card and pull
request evidence.

An unmerged close does not
signal the card. `pull_request_review/submitted` with `CHANGES_REQUESTED` and a
human author, a human `pull_request_review/dismissed`, and a human
`pull_request/closed` with `merged:false` and an empty `merged_at` are joined
to a run by the head branch
`agentarch/run-<run id>` (falling back to the PR body's `- Run:` or
`Implements ... for AgentArch run` markers). The join reads run metadata, checks
that the repository matches the PR's base repository, and checks the workspace
is configured; an unknown or mismatched PR is accepted, logged as
`pr_not_linked` with its number, and writes no rejection record. A changes
request whose `commit_id` differs from the PR head is recorded with signal
disposition `stale` and logged; it starts no lesson. Role comes from metadata,
falling back to the squad's unique role for the run's agent; an unresolved role
records `role_unresolved` and starts no lesson.

An eligible delivery writes one create-only signal ConfigMap named from
`sha256(source + ":" + provider event key + ":" + action)`. The provider event
key includes the canonical lower-cased repository full name and an unambiguous
separator: `repository#review-<review id>` for review events and
`repository#pr-<number>` for a closed or merged pull request. The rejection id
`R-<uppercase hash>` hashes `source:provider event key` without the action, so
submitted and dismissed events of one repository review share a rejection id
while their signal ConfigMap names differ by action (`submitted`, `dismissed`,
`closed`, `merged`, `reverted`, `reported`). The same review id or PR number in two repositories therefore gets
distinct rejection ids and signal names. A duplicate create compares the stored
signal's event identity and answers a retryable error if it conflicts rather
than silently keeping mismatched data. The signal carries the delivery id,
workspace, run, repository, PR, review, reviewer, time, and disposition, with
no secret. A dismissal records the dismissing sender as reviewer, not the
original review author.

Board-review rejections and failed independent verifications use the same
signal and lesson path with their own sources and triggers: a human moving a
card back to an already-run stage writes a `board_review` signal (trigger
`board_rework`) carrying the reviewer's login and the bounded reason read from
the linked PR review/comments (or no reason, which yields the reasonless opt-in
comment), and a failed verify run writes a `verify` signal (trigger
`verify_failed`) for the implementing run carrying the bounded verification
findings. A merged revert and a production-failure report use the same path
with sources `revert` and `production` and triggers `pr_reverted` and
`production_failed`. All of these sources resolve the reason from the signal
itself, require the linked PR/card evidence for the lesson turn, and open only
a draft lesson PR.

The handler then starts `LessonWorkflow` (id `lesson-<rejection id>`) or, for a
dismissal, `LessonRetireWorkflow` (id `lesson-retire-<rejection id>`). A
dismissal that arrives before its submitted review still starts retirement, and
the later submitted delivery records its own action-scoped signal but starts no
lesson because the handler sees the existing dismissal signal. A repeated start
is idempotent, so a retried delivery heals a failed start without creating a
second execution. Signal and workflow failures answer 5xx so GitHub's delivery
log shows the failure; a redelivery repeats the safe create-only write and
start. Rejection signals and the records later written by the lesson workflow
are retained for 90 days and pruned hourly.

The reason/evidence client (`internal/prread`) uses a read-only App token
scoped to one repository with `pull_requests: read`, `issues: read`, and
`metadata: read`, caps responses, paginates boundedly, refuses HTTP redirects
so the bearer token is never forwarded to another origin or port, and builds a
deterministic redacted 32 KiB diff summary. The shared credential scanner
redacts complete and truncated/partial private-key and certificate PEM blocks
(including armored body fragments), and path exclusion rejects absolute paths,
traversal components, workflow/action paths, credential directories at any
depth, env files, key/certificate extensions and credential-named files while
keeping ordinary source files that merely contain a word such as key or token.
The lesson workflow resolves the rejection, assembles the bounded evidence
bundle, writes the immutable rejection record, makes one tool-free lesson turn,
and writes a create-only outcome (`noop`, `candidate`, `rejected` or `failed`).
The turn calls `LESSON_MODEL` (chart value `lessonModel`, default
`deepseek-flash`) at `LESSON_GATEWAY_URL` (chart value `lessonGatewayURL`,
falling back to `GATEWAY_URL`) with one ephemeral LiteLLM key alias
`lesson-<rejection id>`, scoped to that model, capped at $0.05 for five
minutes, and deleted on success and failure. A noop, rejected candidate and
failed turn end the workflow without a publish call.

A valid candidate proceeds to the separate `PublishLesson` activity. It uses
the `agentarch-lessons` Secret (`app_id`, `installation_id`, `private_key`; see
[Secrets › Lesson publisher credential](secrets.md#lesson-publisher-credential))
to mint a GitHub App installation token scoped only to
`agentarchdev/agentarch-config` with `contents: write`, `pull_requests: write`
and `metadata: read`. The activity validates the candidate against the current
default-branch tree (squad roles and stages, active workspace lessons, shared
root `lessons/` lessons and caps), derives
the deterministic uppercase lesson id from the rejection id, and writes at most
one file `<workspace>/lessons/<id>.yaml` on branch
`agentarch/lesson-<rejection id>` before opening one **draft** pull request in
the configuration repository. In the config repository root that path is
`agentarch/lessons/L-....yaml`; the cap message uses the actual root-relative
path, for example `agentarch/lessons: 65 lesson files, at most 64; prune before
publishing`.

The publisher never marks a PR ready, approves, merges, labels, pushes the
default branch or deletes a file; the token permissions do not allow those
calls and the client has no such methods. Before its first remote write it
re-reads the explicit review dismissal signal, and it re-reads it again right
after creating the draft PR. A dismissal seen before the write stops publish
with `rejected` and no branch, file or PR; a dismissal seen after PR creation
closes the just-created draft with the withdrawal message and records
`rejected` (or `failed` with the PR number if the close fails), never
`published`. The PR title is `lesson: <first 60 characters of the text>`. Its
body carries the card URL, workspace, role, trigger, run, review URL, reviewer,
evidence digest, model, turn key, the
`Generated by the AgentArch lesson turn. A person reviews and merges this.`
note, lesson id, rejection id, the lesson text and a blockquoted `## Why`
reviewer reason. A duplicate signature (same role, trigger and normalized text)
updates the single active lesson with a new source and later expiry; materially
different text with the same scope, or an explicit `supersedes`, adds a new
file with `supersedes: <old id>` and leaves the old file untouched; an
ambiguous scope without explicit supersedes is rejected with `supersedes
ambiguous`. An open PR for the same rejection returns `already_open` with
`lesson candidate for R-... is already open at #N; no duplicate` and writes
nothing. A workspace at 64 files or 128 KiB rejects without writes. Shared
lessons under the configuration root `lessons/` are read-only to this path:
a candidate whose text matches a shared lesson, shares its role and trigger,
names it in `supersedes`, or reuses its id is rejected without writes; a shared
lesson is edited by a reviewed human change to `lessons/`.

The workflow records one create-only publish outcome (`published` with mode
`created`/`reaffirmed`/`superseded`, `already_open`, `rejected` or `failed`)
keyed by the rejection id; a replay returns that recorded outcome and never
calls the publisher or model again. Operational failures are recorded as
`failed` and end the workflow without an automatic retry loop. A missing or
malformed publisher credential produces `failed` with the Secret and key named
in the message (never a value) and opens no PR. The immutable rejection record
keeps the candidate and evidence; the publish outcome carries the PR URL,
number, branch, lesson id, path and message.

On a `pull_request_review/dismissed` delivery, `LessonRetireWorkflow` reads the
dismissal signal by its explicit `dismissed` action key (not the latest signal
for the shared rejection id), and waits (bounded, covering the 3m turn plus 4m
publish worst case with margin) while the rejection's `LessonWorkflow` is still
running or until a publish outcome appears, so a dismissal racing an in-flight
turn or publish cannot conclude `no_candidate` prematurely. It then reads the
turn and publish outcomes and asks the publisher to close any open unmerged
draft PR for the rejection, matching the deterministic
`agentarch/lesson-<rejection id>` branch; body text alone is not sufficient,
and a stored PR number is re-checked against that identity. It appends
`Review dismissed; lesson candidate withdrawn.` to the PR body and closes the
draft; it never merges or deletes the lesson file. It records a create-only
retire record keyed by the rejection id with status `retired`, `no_candidate`
or `failed`, the review id, PR URL, message and time. A dismissal with no
lesson workflow, candidate or PR records `no_candidate`; a PR that is already
merged, closed or not a draft is left untouched and records `no_candidate`; a
lesson workflow still running after the wait bound records `failed` with
operator guidance to check the publish outcome and close any open draft lesson
PR, never `no_candidate`. Retire records are create-only and a redelivered
dismissal does not start a fresh execution, so a stored retire record is
returned without closing or checking again. Late-publish protection is the
publisher's own pre-write and post-create dismissal checks plus the retirement
wait bound, not replay healing.

The checked-in pull-delivery fixtures are synthetic/redacted GitHub-shaped
payloads. Live GitHub-signed `ping`, `installation`, and unlinked closed draft
`pull_request` deliveries were accepted through a temporary host control plane;
live App-signed `projects_v2_item`, `issue_comment`, `pull_request.opened`,
and an unlinked `COMMENTED` `pull_request_review.submitted` (ignored as
`review_state`) were accepted through the stable
`https://hooks.agentarch.dev/v1/hooks/github` edge. No live linked-run
rejection or lesson publication turn has been captured; check 16 uses signed
synthetic deliveries, including one posted to the unified App route with
`GITHUB_WEBHOOK_SECRET`. The helper edge is manual-start and stopped when not
running; GitHub does not retry while it is stopped.

### Pull-request feedback auto-fix

A verified `check_run` delivery on the unified route and a human
`CHANGES_REQUESTED` review on that same route can start at most one bounded
follow-up run on the linked coding run's existing branch and pull request.
The App must subscribe to `check_run` (with `Checks: read`); the `check_run`
handler only decodes and routes and makes no GitHub call. The card workflow
activity resolves a payload whose `pull_requests` arrays are both empty by its
managed branch and head commit, then resolves the pull request's current open
state and head with the read-only `prread` client, never in the webhook
request.

The `check_run` ingress answers `202` for a delivery it accepts or ignores and
`400` for a malformed payload. Completed `check_run` deliveries with any
conclusion (`success`, `neutral`, `skipped`, or a failing conclusion) are
recorded per repository, head commit, and check name in `check_statuses`;
`created`, `requested`, and `rerequested` deliveries record a pending status
(`queued`/`in_progress`). Only a completed check run whose conclusion is failing
(`failure`, `timed_out`, `cancelled`, `action_required`, or
`startup_failure`) signals the bounded auto-fix path. Check runs whose check
and suite Apps are the platform's own (`agentarch`, `agentarch-coding`,
`agentarch-board`) or a configured board login are ignored, and the payload
must name a same-repository pull request whose head matches the check head and
whose head branch is `agentarch/run-<run id>`.
Same-repository identity is checked between the pull request's head/base
repositories and the payload `repository` on every available `full_name`,
numeric `id`, and trailing-slash-normalized `url`; at least one signal must be
compared and every compared signal must agree, so a fork or missing repository
is ignored. A `check_run` sender may be a bot: GitHub Actions on an App-pushed
PR reports a bot sender, so sender login/type are recorded rather than treated
as a human gate. The run metadata must exist, name a card, and match the
repository. When both `check_run.pull_requests` and
`check_suite.pull_requests` are empty, the handler routes the feedback with
pull request number `0` and the managed branch and head commit; the card
workflow activity performs one bounded read-only lookup for the single open
same-repository PR at that branch and head commit. A missing, closed, fork, or
mismatched candidate, or a lookup error, is accepted and ignored without
touching card state (the head remains retryable for a later delivery).
Passing, neutral, skipped, and pending check runs are recorded for
required-check readiness and never start a follow-up. A completed check whose
`status` is not `completed`, a self or platform App check, a fork-head pull, a
stale-head check, a pull with no linked run branch, and an unknown or
mismatched run are accepted and ignored; a missing delivery id answers `400`
and a delivery already recorded in the durable delivery store answers `202`
without side effects. No model or pod call happens in the request.

A workspace's `checks.required_checks` list is pinned in its snapshot and
carried on every run. On a successful coding or verify handoff, the card
comment reports `Required checks: **ready**` only when every required name has
a completed `success` or `neutral` observation for the pull request head; a
missing, pending, skipped, or failed name renders `Required checks: **not
ready**` with the names grouped by state. A missing status store or lookup
failure also fails closed as not ready. A succeeded verify run whose
verification result is not `pass` or whose required checks are not ready is
routed to the verify stage's failure/rework column instead of the success
column, and the handoff comment records the evidence-routing reason. For other
runs the readiness line stays informational and does not change the move.

On `pull_request_review`, a human `CHANGES_REQUESTED` review still records its
rejection signal and drives the lesson workflow on both routes. Only the
unified route additionally signals the linked card workflow with the same
bounded feedback facts, best-effort. A review whose head repository differs
from the base repository is ignored at the join.

The card workflow handles `pr_feedback` before its column and gate logic, like
`issue_comment`, and never changes `Stage`, `Gate`, `Approvals`, the human
rework `Attempt`, or the stage-run map. Positive proof is required before any
comment or run: the PR must have an existing `claim_pull_requests` link owned
by this card whose branch and original run match the feedback branch and
`agentarch/run-<id>`. An unlinked PR, a fork head repository, a foreign-card
link, and a linked branch or original-run mismatch are ignored without
touching the card or PR. Feedback is keyed by
`<lower repository>#<pull number>#<lower head sha>` and tracked durably per
card up to 64 seen keys, gated by `workflow.GetVersion` so replaying an older
history keeps its recorded branch. Each eligible update may start at most one
follow-up run, scoped by the card claim fence and the idempotency key
`pr-update-<n>`. A follow-up does not consume `limits.max_attempts`: the
separate durable per-card cap is three automatic follow-ups (`PRFixCount`, with
the last 16 records kept as `pr_fixes`).

A periodic conflict detector runs on the workflow worker every two minutes for
pull requests linked in the last seven days. It reads each open linked pull
request's bounded GitHub state (read-only `pull_requests: read` token) and
signals the same `pr_feedback` path when GitHub reports `mergeable_state:
dirty` (source `pull_request_conflict`) or `behind` (source
`pull_request_base_stale`). A successful signal is remembered per pull request
head and source for ten minutes to avoid duplicate sweeps while a follow-up
runs; unknown mergeable state is skipped until GitHub resolves it. A conflicted
or stale PR follows the same head dedupe, three-follow-up card cap, linked-PR
proof, same-branch fast-forward update and reuse rules as check/review feedback
and never opens a new pull request. The follow-up wrapper fetches the base
branch as `origin/<base>` and tells the agent to merge it into the branch before
rerunning the gate.

A started follow-up and the terminal skips (`closed`, `stale_head`, `cap`)
durably consume the head key. A merged pull request fails the card with
`card_failed` and the exact reason `PR was merged` instead of posting a skip;
no follow-up run starts. Transient skips (unavailable PR state,
refused start) record their ledger entry and marked
comments but leave the head key unconsumed, so a later delivery for the same
head can retry without colliding with the earlier attempt. A PR that
is closed or has a moved head or head branch, an unavailable PR state, a card
at its cap, a refused start, or an agent that is not a coding agent stops the
update with one marked
card comment and one marked PR comment; nothing is queued or polled. A
follow-up run's terminal outcome is always recorded: a wrapper no-change
result reports `agentarch-run: stopped no_change` and `pr_fix_stopped` with
reason `no_change`; canceled, budget-exhausted, timed-out, failed, and
workflow-error follow-ups record `pr_fix_stopped` with their own stop reason
and one marked card and PR comment instead of leaving only `run_finished`. The
card mirrors the same terminal disposition in `pr_fixes` (`succeeded` when a
push linked its PR, otherwise `stopped` with the reason) and keeps the card
claim lease until the stop is recorded.

The ledger records deterministic, retry-idempotent entries:
`pr_feedback_recorded` (`id pr-feedback:<key>:<delivery-token>`),
`pr_fix_started` (`pr-fix:<key>:started:<delivery-token>`), and
`pr_fix_skipped` (`pr-fix:<key>:skipped:<delivery-token>`) for update-driven
decisions, where `<delivery-token>` is the first six SHA-256 bytes of the
delivery id (`manual` when absent), plus `pr_fix_stopped`
(`pr-fix:<key>:stopped`) for one terminal follow-up run, keyed by the linked
pull request and head rather than the run id. Entries carry the
source, repository, pull number, head, branch, actor, and check or review
facts, plus `stop_reason` on a stop. Every started, skipped, and stopped card
and PR comment body names the feedback source (failed check name and
conclusion, or changes-requested review and reviewer), the full trigger head
commit, and the disposition (`started`, `skipped <reason>`, or
`stopped <reason>`). Card and PR comments use distinct bounded
markers so a later required comment is never suppressed by an earlier one,
while a retry of the same delivery or stop stays deduped:
`<!-- pr-fix:<key> -->` for a started update,
`<!-- pr-fix-skip:<key>:<delivery-token> -->` for a transient skip,
`<!-- pr-fix-stop:<key>:<delivery-token> -->` for a terminal card skip
(`closed`, `stale_head`, `cap`), and
`<!-- pr-fix-stop:<key>:run:<run-token> -->` for a terminal follow-up run stop,
where `<run-token>` is the same 12-character SHA-256 scope token of the run
id; the stop comment marker is therefore run-scoped even though the stop
ledger id is per linked pull request and head. Markers stay within 240 runes (a long key is replaced by its SHA-256
digest). Repeated transient skips for different deliveries each post their own
comment; a terminal skip and the terminal stop of a started follow-up always
post after earlier skips or starts. The PR comment writer uses a token narrowed
to one repository with `issues: write`, `pull_requests: read`, and
`metadata: read`, reads markers back, refuses redirects, and never marks
ready, approves, merges, or dismisses a review. Platform-authored comments are
not human senders, so they never retrigger the loop.

A follow-up run records the linked branch and bounded feedback only in internal
run fields and run metadata (`branch`, `pr_update`); the public run read keeps
`stage` empty, preserves the `role` and `attempt`, and does not expose the
feedback text. The coding wrapper receives `AGENTARCH_BRANCH` only for a
validated `agentarch/run-*` branch and bounded `AGENTARCH_FEEDBACK` (at most
4,000 runes) rendered as a separate untrusted task-file section. It checks out
the linked branch head, keeps the workflow/diff guards and token permissions,
commits on top without rewriting history, fast-forward pushes the same branch,
and reuses the open pull request instead of creating one. Feedback cannot select
a repository, branch, token, or permission. The wrapper frames its result,
pull-request, branch, commit, stop, and outcome markers with a fresh random
nonce generated after the harness exits; the parser reads only the last
complete frame when a frame exists. The framed `outcome` marker names
`succeeded` or `failed stage <config|setup|harness|gate|guard|scan|commit|push|pull-request> reason <bounded reason>`;
the workflow copies a failed outcome into the run error and the card handoff
comment, while logs without a valid marker keep the generic pod failure. The
verify wrapper emits the same framed outcome marker with stage `config`,
`setup`, or `verify`. Migration `0003_pr_link_identity.sql` adds
`branch` and `original_run_id` to `claim_pull_requests` and backfills existing
links from their linked run (`original_run_id = run_id`,
`branch = 'agentarch/run-' || run_id`) so pre-upgrade links keep resolving; the
link writer fills them from the original run and preserves them as a same-card
follow-up updates the linked run and head. Cross-card links, stale tokens, changed branch or
original run, and same-run head conflicts are refused. The catalogue pins the
published `0.9.0` coding-harness image (built from commit `29c8a34` by the
`runtime-image.yml` run `52426669659`), digest
`ghcr.io/agentarchdev/agentarch/coding-harness@sha256:e72e1228d1e2932ff2118fdd57bfccb724f85e74935d6a772b3b92e6c1d17705`,
which contains the follow-up branch, bounded feedback, stop marker,
nonce-framed outcome and report markers, injected gate commands, the
configurable bounded in-pod gate-fix loop, mounted secret-value diff scanning,
the writable per-run Go module cache with its proxy fallback, AgentArch-only
baked chart injection cleaned up before staging, and case-insensitive mapping
of the workflows-permission push rejection to the named refusal; a deployment still pinned to an older image keeps the older
wrapper and cache behavior.

## Runner

`deploy/templates/sandboxtemplate.yaml` renders a shell runner, not a general
agent. The pod performs one real chat completion through agentgateway with only
the mounted virtual key, emits one OTLP span for that call, then sleeps for the
template's `runSeconds` (default 20s) so the status walk can observe `running`.
The adapter owns every per-run value the runner uses; the template itself holds
no credential and no run identifier.

The adapter injects:

| Env | Source | Use |
| --- | --- | --- |
| `OPENAI_API_KEY` | `run-<id>` Secret, `secretKeyRef` | The run's virtual key. |
| `AGENTARCH_CLAIMS_JWT` | `run-<id>` Secret, `secretKeyRef` | Short-lived claims token; not validated by the gateway in this slice. |
| `OPENAI_BASE_URL` | adapter literal from `GATEWAY_URL` | agentgateway's OpenAI-compatible base. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | adapter literal from `AGENT_OTEL_EXPORTER_OTLP_ENDPOINT` | Collector OTLP/HTTP base. |
| `OTEL_RESOURCE_ATTRIBUTES` | adapter, URL-encoded | The four run identifiers, the key alias, and `agentarch.config.version`, for any OTel-instrumented runner. |
| `AGENTARCH_OTEL_RESOURCE` | adapter, OTLP/JSON | Resource attributes as the `attributes` array the shell posts. |
| `AGENTARCH_OTEL_SPAN_ATTRS` | adapter, OTLP/JSON | Span attributes (operation, model, run id) as array contents, so the shell appends only integer usage values. |
| `AGENTARCH_MODEL` | adapter, from the resolved agent or the request override | The model the pod asks the gateway for. |
| `AGENTARCH_RUNTIME` | adapter, from the snapshot | The runtime bundle the agent resolved to. |
| `AGENTARCH_RUNNER_ROLE` | adapter, from the resolved agent kind (`coding` or `verify`) | Selects the wrapper the generic harness base dispatcher execs. Present only on coding and verify runs; a bundle or recipe cannot override it. |
| `AGENTARCH_CONFIG_VERSION` | adapter, from the run | The full digest of the workspace snapshot the create read. |
| `AGENTARCH_INSTRUCTIONS` | adapter, from the snapshot | The agent's instructions. |
| `AGENTARCH_SKILLS` | adapter, from the snapshot | Comma-separated skill names; the stub runner does not load them. |
| `AGENTARCH_SKILLS_DIR` | adapter, when the run has workspace skill content | `/skills`, the read-only mount of the version's skills ConfigMap. |
| `AGENTARCH_MCP_CONFIG` | adapter, when the workspace declares MCP servers | `/run/secrets/mcp.json`, the read-only mount of the rendered MCP document. |
| `HOME` | adapter literal | `/home/agent`, backed by an `emptyDir`; the root filesystem stays read-only. |
| bundle `env` entries | catalogue, platform-owned | Injected first; a name the adapter owns is dropped, so a bundle cannot shadow a per-run value. |

The adapter also adds a read-only `/skills` mount when the run has workspace
skill content and a read-only `/run/secrets/mcp.json` mount when it declares MCP
servers. A team image pinned in `runtime.yaml` drops the SandboxTemplate's
`command` and `args`, so the image's entrypoint runs instead of the shell
runner; a catalogue image keeps the shell runner. A config-repository runtime
bundle from `runtimes/` likewise runs its pinned image's entrypoint, with the
role env selecting coding or verification inside the same image.

The two OTLP/JSON values are built by the adapter with `encoding/json`, so an
identifier or model name cannot break or inject into the payload. The image is
`busybox:1.36`, already on the node; its `wget` sends the POST and its `od`
reads `/dev/urandom` for the hex trace and span ids. The runner:

```sh
trace_id="$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
span_id="$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
response="$(wget -q -O - \
  --header="Authorization: Bearer ${OPENAI_API_KEY}" \
  --header="Content-Type: application/json" \
  --header="traceparent: 00-${trace_id}-${span_id}-01" \
  --post-data="${payload}" \
  "${OPENAI_BASE_URL}/chat/completions")"
# then: one span named agentarch.run, kind CLIENT, with the model, the run id,
# and the usage the completion reported, posted to ${OTEL_EXPORTER_OTLP_ENDPOINT}/v1/traces
```

The span is the trace root. Its `traceparent` travels to agentgateway and on to
LiteLLM, whose FastAPI instrumentation continues the same trace, so the run's
trace holds both the pod's `agentarch.run` span and LiteLLM's `chat`/`route`/
`POST /v1/chat/completions` spans carrying the key alias. Export is best
effort: a Collector outage logs `agentarch-run-span: failed` and does not fail the
run, and the acceptance fails if the span never arrives. The pod never receives
an upstream provider key, the response line is printed, the key is not, and the
shell does not use `set -x`.

The claims JWT is mounted but not validated by the gateway in this slice; the
gateway accepts LiteLLM's virtual key on the `Authorization` header.

### Harness images and the pod contract

The runtime seam is harness-neutral, and there is no per-run `harness`
selector: `RunCreate` rejects unknown fields, `image` is not accepted on the
request, and the image comes from the resolved agent's catalogue bundle (or a
workspace `runtime.yaml` pin for that catalogue bundle), or from the matching
pin of a config-repository runtime declared under `runtimes/`. The image is
server-side and allowlisted.

One config runtime image serves both coding and verification. The agent's
`kind` sets `AGENTARCH_RUNNER_ROLE`, the generic harness base dispatcher execs
the matching wrapper (`agentarch-harness` or `agentarch-verify`), and the
workspace snapshot pins the runtime bundle's image, recipe digest, base,
platforms and egress metadata under `runtimes`. A recipe without a matching,
valid pin is not selectable and never falls back to a catalogue image. See
[Runtime recipes and the platform harness base](runtimes.md).

A team image must run its own entrypoint that reads the injected environment
contract. The OpenAI-shaped names are literal, not a generic gateway contract:
`OPENAI_BASE_URL`, `OPENAI_API_KEY`, `AGENTARCH_MODEL`, `AGENTARCH_CLAIMS_JWT`,
`OTEL_*`, and `AGENTARCH_*`. The gateway's `/v1` route reaches LiteLLM, which
serves `/v1/chat/completions`, `/v1/messages`, and `/v1/responses`; a harness
that expects `ANTHROPIC_*`, `CODEX_HOME`, a config file, or a second model needs
a wrapper entrypoint inside the image to map the environment and write its
config into a writable `$HOME`/`emptyDir` (the root filesystem stays read-only).
The run key is scoped to the one model string, so auxiliary model calls must be
pinned to that same model or a wrapper must avoid them. The template's shell
runner emits the synthetic `agentarch.run` span that feeds the run trace and
card trace link; the reference coding harness emits no `agentarch.run` span and
prints no trace line, so coding runs have no run trace or card trace link. See
[Team-owned agent configuration › Runtime image and compute](team-config.md#runtime-image-and-compute-runtimeyaml)
and [Coding harness](coding-harness.md) for the reference runner.

## End-to-end acceptance

`make acceptance` runs `scripts/acceptance/run-slice.sh`. The script starts its
own host control plane on `:18080` against the in-cluster LiteLLM and Temporal,
creates runs, and records what it observed. It is re-runnable on a cluster
where `make telemetry-install` already ran.

Preflight: `make telemetry-prereqs`; `make telemetry-install` (the umbrella;
two Helm passes because Temporal's pre-upgrade hook reads the chart-rendered
`temporal-postgresql` Secret and Service, which are normal resources created
after hooks; `scripts/dev/bootstrap-secrets.sh` creates the control-plane,
upstream and board Secrets, while the chart renders the two local Postgres
Secrets); wait for LiteLLM, Tempo, the Collector,
Temporal, agentgateway, `agentarch-postgresql-0` and `temporal-postgresql-0`;
assert Tempo answers
`/ready` and the Collector config names `otlphttp/tempo`; port-forward LiteLLM,
Temporal, Tempo, and Postgres on free local ports; read `databaseUrl` and
`migrationDatabaseUrl` from the `agentarch-control-plane` Secret, localize them
to the forward without printing them, run `cmd/migrate --runtime-role
agentarch_runtime` with the owner URL, and start the host control plane with
only `DATABASE_URL` and `DATABASE_RUNTIME_ROLE` (the owner URL is never part of
the serving environment). The script reads the
`agentarch-board-<workspace_id>` Secret and ConfigMap and fails before starting
if either is missing. It generates a temporary `ws-acceptance` `members.yaml`,
`runtime.yaml` (`compute.mode: ephemeral`), squad and agents; the repository
fixture stays unchanged.

The twenty-six checks, in order:

| # | Result |
| --- | --- |
| 1 | Create returns a key (`201`), a replay is stable with the same id, reads hide the key, `Location` set |
| 2 | One Ready Sandbox, env from the run Secret, no provider key; adapter-injected telemetry env |
| 3 | The pod log shows a completion through the gateway, token usage, trace and span ids |
| 4 | `GET` walked `pending → running → succeeded`, `pod_name`, null `error` |
| 5 | The key is gone and a second revoke returns 204; `/key/info` `status=deleted`; `/v1/models` 401 |
| 6 | The run's own trace carries its dimensions and usage; five TraceQL filters select it; a fake key reads `[REDACTED]` |
| 7 | Eight handoff scenarios pass (success, canceled, failed, injected 504, no Secret, pre-pinning missing ConfigMap, missing key, missing column); budget exhaustion is not driven |
| 8 | A bad definition names its file and field; an undefined agent is rejected before a Sandbox; create 422; pointer unchanged |
| 9 | A run without `model` uses the agent default and records `model_source=agent`; pod carries `AGENTARCH_MODEL`, `AGENTARCH_CONFIG_VERSION`, `AGENTARCH_INSTRUCTIONS`, `AGENTARCH_SKILLS` |
| 10 | An explicit model records `model_source=request`; pod `AGENTARCH_MODEL` is the requested model |
| 11 | A definition change versions the next run while the first stays pinned; pointer moves; no restart |
| 12 | A signed board delivery claims one card and starts exactly one run; replay starts no second; unsigned 401; unrouted board 202 |
| 13 | A leader turn plans one task and materializes one child card and run; redelivery starts no second child |
| 14 | A human gate requires the named approver and refuses other actors |
| 15 | A failed attempt reworks and stops at the attempt cap with `rework_stop` |
| 16 | A pull-request review creates one signal and rejection record; ignored events create none; a signed package for the unified route |
| 17 | A lesson turn produces one candidate and exactly one draft lesson PR; no ready/approve/merge call; poison/noop/429/already-open/dismissal cases |
| 18 | Lesson files publish a new snapshot and reach leader and coding selection; conflicting, expired and superseded lessons omitted |
| 19 | Card text and missing role cannot start the lesson loop |
| 20 | A signed delivery holds a fenced card claim; a direct run on the same card is refused; a duplicate adds nothing; a stale token refuses handoff |
| 21 | `GET /v1/decisions` and `factoryctl ledger` read card, run, and pull-request views in order with pagination and a user bearer |
| 22 | `members.yaml` maps delivery senders to stable member ids; unknown users and bots keep their fallback reasons |
| 23 | A leader ask parks a card, a signed `/answer` resumes it once, and a gate move stays separate |
| 24 | `compute` is strict and `ephemeral` is pinned |
| 25 | A live verify pod checks out the pinned target commit, runs the catalogue checks and an independent model review, records `verification_recorded`, and routes pass/fail |
| 26 | Signed `check_run` and changes-requested review on the unified route start bounded follow-ups on one linked branch/PR without changing card workflow fields |

The preflight also waits for the six listed workspace pointers and asserts that
a valid but unlisted folder (`ws-unlisted`) never gets one. That assertion is
not one of the twenty-six checks.

**Verify image publish and pin.** `factory/catalog.yaml` pins the published
`0.9.0` verify runner by digest (built from commit `29c8a34` by the
`runtime-image.yml` run `52426669659`):
`ghcr.io/agentarchdev/agentarch/verify-runner@sha256:305395afacdf931c757dbd473b026689e666c5edc62fb9b459b5e235f8044c6e`.
It adds the structured verifier rubric (`rubric: v1`; bounded findings,
`checked_and_fine`, `not_sure`, and fail-closed truncation/uncertainty),
verifier-model selection via `verifier_model`, and the full PR-base review diff
(`AGENTARCH_TARGET_BASE_COMMIT` with bounded merge-base deepening and parent
fallback) on top of real parent/merge/root diff context in the review prompt,
framed verification markers, exact head-commit checking, a required non-empty
model review, and writable per-run Go caches under `$HOME`. The catalogue bundle carries
`kind: verify`, `default_model`, allowed models, skills, the required `checks`
command list, `max_execution_seconds`, and resources requests and limits
including `limits.ephemeral-storage`. Check 25 runs that bundle live against a
pass commit and a fail commit and asserts board routing, findings, the ledger
decision, and read-only behavior. To publish a new verify runtime image, trigger
`.github/workflows/runtime-image.yml` (`verify-image` job), update the catalogue
digest, and run `go run ./cmd/factoryctl validate --source factory` (and `make
factory-sync` for the local profile).

Check 7 runs the handoff against `cmd/board-stub`, a host process built from
this tree that answers the same GraphQL shapes the adapter sends to GitHub. It
also serves the deterministic GitHub REST surface checks 16-17 and 26 need
(install tokens, pull reviews/comments/files, issue-comment read/post on pulls,
and the configuration repository). It exercises the platform's path, not
GitHub's semantics; no live GitHub project is involved. Checks 16-17 drive
lesson turns through the local lesson gateway stub; checks 18-19 drive leader
turns through the in-cluster model gateway. When the optional observability
release is installed, the check also port-forwards Grafana and asserts the
successful run's comment links `<GRAFANA_URL>/explore?left=…` with the `tempo`
datasource and the run's trace id; without that release it records that the
link is unchecked.

Check 7 does not drive `budget_exhausted`. The workflow classifies only a
failed pod as budget exhaustion, and the shell runner makes one model call;
the proxy allows that first call at zero spend, so the pod succeeds and the run
ends `succeeded`. The status is unit-tested, and the ordering is checked
(`ClassifyBudget` runs before the terminal write and the handoff after it), but
no cluster run ends that way.

The script writes `ledger/evidence/acceptance-<timestamp>.md` with the observed
values, not only `PASS`, and exits non-zero if any check fails. It never writes
the run key to the evidence: the evidence records the alias and a key shape
(`sk-` prefix and length).

Check 6 has two parts, on two different traces on purpose:

- **The run's own trace.** The run pod emits an `agentarch.run` span with the four
  run identifiers, the key alias, the model, the run id, the prompt, the
  completion, and the usage it read. The prompt is `AGENTARCH_INSTRUCTIONS` and
  the completion is the LiteLLM response envelope; the check requires the exact
  instruction text and a decoded choice with non-empty content. The check reads
  that trace from Tempo's HTTP API by the id the pod logged and asserts every
  dimension and the usage. It also executes both generations-dashboard queries
  against that trace, with the `trace_id` variable set and unset. It counts
  LiteLLM spans in the same trace that carry the alias, which only holds if the
  runner's `traceparent` survived agentgateway. The trace read by id carries
  the promise's five dimensions: workspace, project, agent, model (the span
  attribute `gen_ai.request.model`), and key alias. `spec` is recorded but is
  not one of the promise's five.
- **The redaction clause.** A synthetic span in its own trace, emitted through
  `scripts/dev/emit-span.sh` and the in-cluster Collector, carries a fake `sk-`
  value in `gen_ai.prompt`, `gen_ai.completion`, and `mcp.tool.arguments`. The
  check asserts Tempo stored `[REDACTED]` in all three and that the fake key is
  absent. The synthetic trace is explicitly compared against the run's trace so
  the redaction proof cannot be mistaken for the run-attribution proof.

The attribute names are a contract: `internal/telemetry/attributes.go` names
them, and `internal/telemetry/attributes_test.go` fails a unit test if one is
renamed. The Grafana generations dashboard queries the same names.

## Retention, scale, and durability

These are the slice's real limits, not placeholders:

- **Startup has its own budget.** A run can sit in `pending` while its Sandbox
  is scheduled and started, up to `RUN_STARTUP_TIMEOUT` (default `15m`). That
  time does not consume `timeout_seconds`, which starts at `running`. An
  expired startup budget ends `failed` with
  `agent sandbox did not become ready within the <budget> startup budget`;
  other observation failures keep `could not observe the agent sandbox`.
- **Temporal retention is three days.** The run workflow is the record; after
  the retention window the query target is gone and `GET /v1/runs/{id}`
  answers 404. Extend retention before relying on older runs.
- **A read does not retry a backend outage.** `GET /v1/runs/{id}` answers 5xx
  while Temporal is unavailable; only the short not-ready query window is
  retried, not a frontend membership gap or a history outage.
- **The run store is durable Postgres.** Run records (`runs`), virtual-key
  associations (`run_keys`), idempotency outcomes (`run_idempotency`), and
  cross-replica create leases (`run_create_locks`) live in the `DATABASE_URL`
  database, added by migration `0004_runs_store.sql`. A control-plane restart
  keeps the key record and idempotency outcome, and API replicas and a separate
  worker (`WORKFLOW_WORKER`) share them. `GET /v1/runs/{id}` still projects
  Temporal, so the workflow remains the status source once started; the store
  answers the short pre-query fallback, the queued/canceled-before-dispatch
  reads, and supplies keys to `RevokeKey` and the internal revoke route.
- **Creates serialize across replicas.** A create holds a database lease for
  its `Idempotency-Key` from the replay check through workflow start and any
  failed-start cleanup. An identical request waits and replays the same run and
  key without minting a second key; a different body returns 409. Before
  minting, `Create` commits a pending reservation in `run_idempotency` with a
  30s lease renewed every 10s. A concurrent create waits for the owner to
  finish; after a crash the reservation is taken over once the lease expires.
  An expired pending reservation can be reclaimed by any new request, including
  one with a different request body; a live pending reservation or a completed
  outcome still returns 409 for a different body. A mint failure, empty key,
  persistence failure, or a lost workspace lease releases the reservation;
  `Discard` and `ReleaseIdempotency` persist across restarts. When a key was
  minted before a failed persistence or lost lease, the control plane attempts
  to revoke it and logs a delete failure. Coding creates also hold a
  per-workspace database lease around the active-run check through workflow
  start, carry its fence token into the persistence transaction, and revalidate
  it immediately before starting the workflow, so a replica that lost the lease
  fails and cleans up instead of storing or starting a second coding run.
  Lease renewal failures are logged by the control plane.
- **A crash between mint and persistence can orphan one key.** If the process
  dies after LiteLLM mints a key but before `runs`/`run_keys` commit, the
  pending reservation is recoverable and a retry stores exactly one run, but
  the already-minted key's value was never persisted. That key stays live in
  LiteLLM until its TTL expires; there is no alias reconciler. A failure or
  lost lease during persistence also revokes the minted key when the process is
  still alive and the delete succeeds. A crash after the run and key commit but
  before `Workflow.Start` leaves a stored pending run with no workflow; a
  replay returns the stored creation without starting it, so operator cleanup
  or a fresh create is required.
- **A narrow lease pause edge remains around start.** A process paused after
  the pre-start lease validation returns and before Temporal accepts
  `Workflow.Start` can still race with another replica taking over the
  workspace lease and starting a second coding run. The lease fences
  persistence and is revalidated immediately before `Start`, but the external
  Temporal start call is not part of the database transaction.
- **Run rows are not pruned automatically.** `runs`, `run_keys`, and
  `run_idempotency` grow with every create and retain idle/stale records
  (including a revoked key's stored value in `run_keys`) until an operator
  adds a retention job. Expired lease rows are reclaimed by the next caller or
  deleted on release. Protect database access and backups accordingly.
- **Connection pool and shutdown.** Each control-plane process opens at most
  10 Postgres connections (`MinConns=1`, `MaxConns=10`, `MaxConnLifetime=1h`);
  replicas and separate workers multiply that, so size Postgres
  `max_connections` for the process count. Graceful shutdown drains HTTP for up
  to 10s, stops the Temporal worker, then closes the pool; do not stop
  Postgres before the control plane exits. `cmd/migrate` must run with the
  owner role before a new replica starts; the serving process never migrates.

## Runtime builds

The platform-hosted runtime builder exposes the `/v1/runtime-builds` API
contract in `api/openapi/control-plane.yaml`:

| Route | Auth | Purpose |
| --- | --- | --- |
| `POST /v1/runtime-builds` | user bearer + `RUNTIME_BUILD_ALLOWED_PRINCIPALS` | Validate the recipe at an exact commit and enqueue a multi-arch build. Requires `Idempotency-Key`; returns `202` with `Location`. |
| `GET /v1/runtime-builds` | user bearer | List builds newest first with `runtime`, `status` and opaque cursor pagination. |
| `GET /v1/runtime-builds/{build_id}` | user bearer | Read one build record, stage history, bounded/scrubbed log and pin state. |
| `POST /v1/runtime-builds/{build_id}/cancel` | user bearer | Cancel a non-terminal build and ask GitHub to cancel its workflow run (`409` when terminal). |
| `POST /v1/runtime-builds/{build_id}/pin` | user bearer | Retry the pin PR for a verified image whose pin stage failed; never rebuilds (`409` when not retryable). |
| `POST /v1/internal/runtime-builds/base-updates` | internal token | Run one configured-base-change sweep (`dry_run` supported), creating at most one base-update build per runtime. |
| `POST /v1/internal/runtime-builds/{build_id}/poll` | internal token | Run one worker cycle and return the named build. |

Only a `WORKFLOW_WORKER=true` process dispatches workflows, polls runs and
opens pin pull requests; API replicas validate, persist, cancel and read. The
build states, failure taxonomy, pin PR lifecycle, rollback, external/prebuilt
workflow, provider semantics, and limits are in
[runtimes.md › Requesting a build](runtimes.md#requesting-a-build) and
[runtimes.md › External and prebuilt builds](runtimes.md#external-and-prebuilt-builds-providernone).

A disabled builder (`RUNTIME_BUILDER_ENABLED=false`, the default, or
`RUNTIME_BUILD_PROVIDER=none` when the effective state is disabled) answers
`503` on every build route, including reads, cancel, pin retry and both internal
routes, with the exact problem detail
`runtime builder is not enabled in this deployment`. Authentication runs before
the disabled check, so a missing or invalid bearer token answers `401` first.
With `provider=none` the worker performs no GitHub, config-repository or
registry activity. An enabled `provider=github` builder without a live harness
base, config-repo reader or allowed registry fails closed at create time.
`RUNTIME_BUILDER_ENABLED=true` with `RUNTIME_BUILD_PROVIDER=none` fails startup
and chart render; the disabled builder path is also proven without live
credentials by `make prebuilt-runtime-harness`.

## Configuration

Authentication is selected by `AUTH_MODE`. The `dev` mode accepts a single
static bearer token for local development only. The `oidc` mode verifies
bearer JWTs: it fetches the provider's JWKS from `OIDC_JWKS_URL` or discovers
it at `<OIDC_ISSUER>/.well-known/openid-configuration`, validates the
signature (RS256/384/512, PS256/384/512, ES256/384/512, EdDSA), `exp`, `nbf`,
issuer, audience, and non-empty `sub`, caches keys, and refreshes on an unknown
`kid` with a bounded minimum refresh interval. Discovery/JWKS fetches serve
cached keys while a refresh is in flight, coalesce concurrent unknown-key
refreshes, and follow only a few same-origin redirects. The issuer is compared
exactly against the configured value; discovery must report that exact issuer.
In production `OIDC_ISSUER`, `OIDC_JWKS_URL`, and the discovered `jwks_uri`
must use `https`. Verified identity maps to `requested_by`, API approval
`approved_by`, and ledger actor fields; the stable `sub` is the authoritative
id/actor_id and API approval `approved_by`, and an unverified `email` claim is
never used for `login`, `actor_login`, or `approved_by`. A token that is
missing, malformed, expired, not yet valid, has the wrong issuer, audience, or
signature, or names an unknown key answers `401`. Tokens are never logged. A
client-supplied identity field on a create or approval body is an unknown field
and is rejected (`422`), so it cannot override the verified subject.

OIDC tokens may carry scopes in the standard `scope` string or Okta-style `scp`
array/string claim, and roles from dotted claim paths configured with
`OIDC_ROLES_CLAIMS` (default `roles,groups,realm_access.roles`). This covers
Keycloak realm roles (`realm_access.roles`), Keycloak client roles
(`resource_access.<client>.roles`), and Okta groups (`groups`). When
`AUTH_WRITE_SCOPES` or `AUTH_WRITE_ROLES` is non-empty, user-facing mutation
routes require at least one matching configured scope or role and otherwise
answer `403`; read routes and the read-only MCP endpoint still accept any valid
OIDC token. Both variables require `AUTH_MODE=oidc`. Keycloak and Okta can
issue tokens for clients with standard client-credentials or authorization-code
flows; `factoryctl token` acquires a client-credentials or refresh-token access
token from a configured issuer for local agents.

The control plane reads:

| Variable | Default | Purpose |
| --- | --- | --- |
| `PORT` | `8080` | HTTP listen port. Acceptance starts its own process on `:18080`. |
| `METRICS_ADDR` | empty | Second listener for the Prometheus registry, for example `:9090`. Empty turns it off. The chart key is `control-plane.metricsAddr`; the observability stack's ServiceMonitor scrapes it. |
| `AGENTARCH_ENV` | `development` | One of `development`, `staging`, `production`, case-insensitive. `production` turns on the guards: it requires `AUTH_MODE=oidc` with complete OIDC settings, refuses `AUTH_MODE=dev`, refuses a configured `CONTROL_PLANE_DEV_AUTH_TOKEN`, and refuses to start without a claims signing key. |
| `LITELLM_URL` | empty | LiteLLM management base URL. Empty keeps the key client stubbed. The chart renders `litellm.url`: the local profile points at the bundled `http://litellm.control-plane.svc:4000` Service, and production requires the external `litellm.url`. |
| `LITELLM_MASTER_KEY` | empty | Admin credential for `/key/*`, read from Secret key `litellmMasterKey`. Empty leaves the key client stubbed. |
| `RUN_KEY_TTL` | `24h` | Default execution window when a run sets no `timeout_seconds` and the workspace policy declares no default; the window starts at `running`. The key is minted at create, before the pod exists, so its lifetime is `RUN_STARTUP_TIMEOUT` + the execution window + `4m`: a 3m create-and-scheduling margin plus 1m so the revoke still authenticates. An approval gate adds its window (`internal/runs/lifetime.go`). |
| `RUN_STARTUP_TIMEOUT` | `15m` | Readiness budget for the Sandbox to report `Ready=True`. Chart key `runtime.runStartupTimeout`. Startup time is not charged to `timeout_seconds`. |
| `RUNTIME_MODE` | `sandbox` | Runtime adapter. `kagent` is accepted by parsing but not implemented. |
| `BOARD_PROVIDER` | empty | Board handoff provider. Empty lands no cards. `github` is the only accepted value; any other value fails startup. |
| `BOARD_API_URL` | `https://api.github.com` | Board API base. The adapter appends `/graphql`, and the App token source appends its installation token path. A stub endpoint works the same way. |
| `BOARD_OUTBOX_ENABLED` | `true` | Route board moves and comments through the Postgres outbox with coalescing, marker deduplication, per-workspace pacing, and backoff. `false` keeps writes inline. |
| `BOARD_OUTBOX_RATE_PER_SECOND` | `2` | Per-workspace board write pacing the outbox worker applies, with a burst of 5. Must be above 0 and at most 100. |
| `BOARD_PULLER_ENABLED` | `false` | Optional cross-card backlog puller worker. Workspaces also opt in with `board.pull.columns`; the puller selects Todo/backlog cards in priority order and signals the existing card workflow. See `docs/design/cross-card-puller.md`. |
| `BOARD_PULLER_INTERVAL` | `30s` | Sweep interval for the backlog puller. Must be at least `1s`. |
| `INTAKE_SIGNAL_SECRET` | empty | HMAC-SHA256 secret for `POST /v1/intake/signal` (header `X-Hub-Signature-256`). Empty leaves the route answering 503. Chart secret key `intakeSignalSecret`. |
| `GRAFANA_URL` | empty | Grafana web UI base for the card comment's trace link. The link opens the provisioned Tempo datasource (uid `tempo`). Empty omits the link. Chart key `control-plane.grafanaURL` (subchart `grafanaURL`). |
| `SANDBOX_NAMESPACE` | `control-plane` | Namespace for the run Sandbox and its Secret. |
| `SANDBOX_TEMPLATE` | `agent-run` | SandboxTemplate blueprint for a run. |
| `SANDBOX_INIT_IMAGE` | `busybox:1.36` | Image for the `agentarch-egress-settle` init container. Must be digest-pinned (`name@sha256:<64 hex>`) or tagged (`name:tag`); a bare or malformed reference fails startup naming this variable. |
| `GATEWAY_URL` | `http://agentgateway.agentgateway-system.svc/v1` | The gateway the control plane itself calls, for a leader turn. |
| `RUN_GATEWAY_URL` | `GATEWAY_URL` | Injected into the pod as `OPENAI_BASE_URL`. Separate from `GATEWAY_URL` because a control plane outside the cluster reaches the gateway on a forwarded address while its pods reach it on the service name. |
| `AGENT_OTEL_EXPORTER_OTLP_ENDPOINT` | `http://agentarch-otel-collector.control-plane.svc:4318` | Injected into the pod as `OTEL_EXPORTER_OTLP_ENDPOINT`. |
| `TEMPORAL_HOSTPORT` | `localhost:7233` | Temporal frontend. In-cluster: `temporal-frontend:7233`. |
| `TEMPORAL_NAMESPACE` | `default` | Temporal namespace. |
| `TEMPORAL_TASK_QUEUE` | `agentarch-runs` | Queue shared by the starter and worker. |
| `TEMPORAL_TLS` | `false` | Enable TLS on the Temporal gRPC connection (`true` or `false`). TLS settings below require `TEMPORAL_TLS=true`. |
| `TEMPORAL_TLS_SERVER_NAME` | empty | Expected TLS server name (SNI and certificate verification). |
| `TEMPORAL_TLS_CA_FILE` | empty | PEM CA bundle for verifying the Temporal server. When unset, Go system roots apply (including a mounted bundle through `SSL_CERT_FILE`/`SSL_CERT_DIR`). When set, the certificates are added to the system pool. Unreadable or invalid files fail startup naming this variable. |
| `TEMPORAL_TLS_CERT_FILE` / `TEMPORAL_TLS_KEY_FILE` | empty | mTLS client certificate and key. They must be set together, and unreadable or mismatched files fail startup naming both variables. |
| `TEMPORAL_API_KEY` | empty | Temporal API key for the `authorization: Bearer` gRPC metadata; may coexist with mTLS. The value is never logged or included in errors. |
| `TEMPORAL_API_KEY_FILE` | empty | Path to a file containing the API key, as an alternative to `TEMPORAL_API_KEY`; set at most one. |
| `WORKFLOW_WORKER` | `false` | Start the Temporal worker in this process. Set `false` on API replicas when a dedicated worker runs, and `true` on worker replicas. |
| `FACTORY_SOURCE_DIR` | empty | Directory of team-owned definitions to publish. Empty disables the in-process sync, and `factoryctl sync` is the writer. |
| `FACTORY_SYNC_INTERVAL` | `30s` | How often the in-process sync republishes. A failed sync leaves the previous pointer in place. |
| `FACTORY_WORKSPACES` | empty | Comma-separated publication allow-list. Empty publishes nothing: a folder a team merged cannot run until the platform names it here. A non-empty list publishes exactly those folders and skips the rest. |
| `ALLOWED_IMAGE_REGISTRIES` | empty | Comma-separated registries a `runtime.yaml` image or runtime pin image may come from (host or host/path prefix, including `host:port`). Empty refuses every team or pinned image; a catalogue-only tree still loads. Chart key `control-plane.runtimeRegistries.allowedHosts` (legacy `control-plane.factory.allowedImageRegistries` accepted; values must match when both are set). |
| `RUNTIME_HARNESS_BASE` | empty | Current platform harness base reference `<repository>@sha256:<64 hex>` that every `runtimes/<name>.yaml` recipe must build from; set it to the published digest in `runtimes/harness-base.yaml` when running runtime recipes. Empty refuses a tree containing recipes; a tree without `runtimes/` still loads. An all-zero/all-`f` placeholder is rejected. Chart key `control-plane.factory.runtimeHarnessBase`. |
| `RUNTIME_BUILDER_ENABLED` | `false` | Enable the platform-hosted runtime builder routes and worker. Requires `RUNTIME_BUILD_PROVIDER=github` when true; `true` with `none` fails startup. Chart key `control-plane.runtimeBuilder.enabled`. |
| `RUNTIME_BUILD_PROVIDER` | `none` when disabled, `github` when enabled and omitted | Build provider: `none` (external/prebuilt workflow, no worker or push credential) or `github` (platform-hosted workflow dispatch). Chart key `control-plane.runtimeBuilder.provider`; `enabled=false` with `provider=none` is the default, and `enabled=true` with `provider=none` fails closed. |
| `RUNTIME_IMAGE_REGISTRY` / `RUNTIME_IMAGE_PREFIX` | `ghcr.io` / `agentarchdev/agentarch/runtimes` | Canonical registry and path prefix for derived runtime images (`<registry>/<prefix>/<runtime>`), rendered from `control-plane.runtimeRegistries.defaultRegistry` / `defaultImagePrefix`. The registry must be in `ALLOWED_IMAGE_REGISTRIES`. |
| `RUNTIME_BUILD_REGISTRY` / `RUNTIME_BUILD_IMAGE_PREFIX` | inherit the canonical effective value (`ghcr.io` / `agentarchdev/agentarch/runtimes` when both are unset) | Legacy aliases for `RUNTIME_IMAGE_REGISTRY` / `RUNTIME_IMAGE_PREFIX`; still read when the canonical key is empty. The current chart renders both canonical and legacy keys with the same resolved value, and rejects conflicting canonical and legacy values. |
| `RUNTIME_BUILD_PLATFORM_REPOSITORY` | `agentarchdev/agentarch` | Platform repository hosting the build workflow (`owner/repo`). |
| `RUNTIME_BUILD_WORKFLOW_REF` / `RUNTIME_BUILD_WORKFLOW_FILE` | `main` / `runtime-build.yml` | Workflow ref and file dispatched by the control plane. |
| `RUNTIME_BUILD_CONFIG_REPOSITORY` | `agentarchdev/agentarch-config` | Default configured config repository; `RUNTIME_BUILD_CONFIG_REPOSITORIES` adds comma-separated alternatives. |
| `RUNTIME_BUILD_CONCURRENCY` | `1` | Maximum concurrent active builds dispatched by the worker. |
| `RUNTIME_BUILD_TIMEOUT` / `RUNTIME_BUILD_POLL_INTERVAL` | `45m` / `10s` | Bounded build timeout (capped at `60m`) and workflow polling cadence. |
| `RUNTIME_BUILD_ALLOWED_PRINCIPALS` | empty | Comma-separated subjects, logins (`login:<name>`), or `*` allowed to call the user build routes. Empty denies real principals; `*` is an explicit allow-all opt-in. |
| `RUNTIME_BUILD_APP_SECRET` | `agentarch-builder` | Name of the Kubernetes Secret in the control-plane namespace holding the `agentarch-builder` App credentials. Never a ConfigMap value. |
| `MCP_ALLOWED_HOSTS` | empty | Comma-separated hosts an `mcp.yaml` endpoint may name. Empty approves no host. Chart key `control-plane.factory.mcpAllowedHosts`. |
| `POLICY_MAX_TIMEOUT_SECONDS` | `86400` | Platform ceiling on a workspace's `policy.timeout` maximum. Chart key `control-plane.factory.policyMaxTimeoutSeconds`. |
| `POLICY_MAX_BUDGET_USD` | `50` | Platform ceiling on a workspace's `policy.budget_usd` maximum. Chart key `control-plane.factory.policyMaxBudgetUSD`. |
| `AGENTARCH_CLAIMS_PRIVATE_KEY` | empty | PEM-encoded P-256 claims signing key, inline. Set at most one of this and `_FILE`. Empty generates an ephemeral key in development and is a startup error when `AGENTARCH_ENV=production`. |
| `AGENTARCH_CLAIMS_PRIVATE_KEY_FILE` | empty | Path to the same PEM key, for a mounted Secret volume. |
| `AGENTARCH_CLAIMS_ISSUER` | `agentarch-control-plane` | `iss` claim on every run token. |
| `AGENTARCH_CLAIMS_AUDIENCE` | `agentarch-agent` | `aud` claim on every run token. |
| `DATABASE_URL` | required | Runtime-role Postgres URL for the durable run store (runs, keys, idempotency, create leases), claims, claim runs, card issues, pull-request links, and the decision ledger, read from Secret key `databaseUrl`. Missing or unreachable fails startup fast. |
| `MIGRATION_DATABASE_URL` | empty | Owner/admin Postgres URL used by `cmd/migrate` and the Helm migrate hook, read from Secret key `migrationDatabaseUrl`. The control plane itself does not run migrations. |
| `DATABASE_RUNTIME_ROLE` | `agentarch_runtime` | Runtime role the migrator grants `SELECT`/`INSERT` on `decisions`, claim-table privileges, and `SELECT`/`INSERT`/`UPDATE`/`DELETE` on the run-store tables. Chart key `database.runtimeRole`. |
| `AUTH_MODE` | `dev` outside production | User authentication mode: `dev` or `oidc`. Optional outside production; `AGENTARCH_ENV=production` requires `oidc` and fails startup when missing or `dev`. |
| `OIDC_ISSUER` | empty | OIDC issuer URL, required when `AUTH_MODE=oidc`. The token's `iss` must match it exactly and discovery must report the same exact issuer. Must use `https` in production. Validation errors never echo the value. |
| `OIDC_AUDIENCE` | empty | OIDC audience, required when `AUTH_MODE=oidc`. The token's `aud` must include it. Validation errors never echo the value. |
| `OIDC_JWKS_URL` | empty | Optional explicit JWKS URL. Empty discovers `jwks_uri` from `<OIDC_ISSUER>/.well-known/openid-configuration`. Must use `https` in production; validation errors never echo the value. |
| `OIDC_ROLES_CLAIMS` | empty | Optional comma-separated dotted claim paths for roles; empty uses `roles,groups,realm_access.roles`. Values may be a string or array of strings. |
| `TEMPO_URL` | empty | Optional Tempo HTTP query base for the MCP `get_run_trace` tool, for example `http://tempo.control-plane.svc:3200`. The chart derives it for the bundled Tempo when `telemetry.tempo.enabled=true`, or reads `telemetry.tempo.queryURL`; empty makes trace reads report that Tempo is not configured. |
| `PROMETHEUS_URL` | empty | Optional Prometheus HTTP API base for the MCP `query_metrics` tool, for example `http://agentarch-observability-ku-prometheus.observability.svc:9090`. Chart key `control-plane.prometheusURL`; empty disables metric queries. |
| `AUTH_WRITE_SCOPES` | empty | Optional comma-separated scopes accepted for user-facing mutation routes. Empty with `AUTH_WRITE_ROLES` empty imposes no extra restriction. Requires `AUTH_MODE=oidc`. |
| `AUTH_WRITE_ROLES` | empty | Optional comma-separated roles accepted for user-facing mutation routes; any configured scope or role grants write access. Requires `AUTH_MODE=oidc`. |
| `CONTROL_PLANE_DEV_AUTH_TOKEN` | empty | Dev-only bearer for user-facing routes, read from Secret key `devAuthToken`. Empty rejects every user-facing request. Refused in production and when `AUTH_MODE=oidc`. |
| `INTERNAL_SERVICE_TOKEN` | empty | Bearer for the internal revoke route, read from Secret key `internalToken`. |

The chart also sets `OTEL_EXPORTER_OTLP_ENDPOINT` and
`TELEMETRY_ALLOW_UNSCRUBBED` in the control-plane ConfigMap. The current
control plane emits no telemetry of its own and reads neither; the keys are
reserved for that exporter. Scrubbing is enforced by the Collector on every
agent span. Which of these values come from Secrets or ConfigMaps, and how the
Secrets are created, is in
[Secrets › Control-plane environment](secrets.md#control-plane-environment).

The chart exposes the Temporal client values at the top level as
`temporal.hostPort`, `temporal.namespace`, `temporal.taskQueue`,
`temporal.tls.*`, and `temporal.apiKey.*`; the startup budget is
`runtime.runStartupTimeout`. API and worker scaling is configured with
`control-plane.replicaCount`, `control-plane.workflowWorker`, and
`control-plane.worker.enabled` / `replicaCount`. The chart renders the LiteLLM
URL, key TTL, startup budget, run runtime, gateway, and agent telemetry
endpoints into the control-plane ConfigMap, which the Deployments consume with
`envFrom`. The board handoff is `control-plane.board.provider` and
`control-plane.board.apiURL`; the per-workspace Secret and ConfigMap are not
chart objects, because a team provisions them. `FACTORY_SOURCE_DIR` remains
empty on API and worker pods: `control-plane.factory.gitSync` renders one
single-replica `factory-sync` Deployment (Recreate) with the git-sync sidecar
and watcher, or `control-plane.factory.syncJob` runs the one-shot `factoryctl
sync` Job. `docs/secrets.md` lists the credential keys; the
`agentarch-control-plane` Secret supplies the master key, the internal token,
and the dev bearer token.

### Temporal TLS and API-key configuration

`TEMPORAL_TLS=true` builds a TLS 1.2+ gRPC transport. `TEMPORAL_TLS_SERVER_NAME`
sets the expected server name; `TEMPORAL_TLS_CA_FILE` supplies a private CA
bundle; `TEMPORAL_TLS_CERT_FILE` and `TEMPORAL_TLS_KEY_FILE` supply an mTLS
client certificate and must be set together. Files are read and validated at
startup: a missing/unreadable file, malformed PEM, or mismatched key pair fails
startup with an error naming the environment variable, before the process
serves traffic. `TEMPORAL_API_KEY` (or `TEMPORAL_API_KEY_FILE`) adds API-key
credentials and may be combined with mTLS; setting both API-key sources is an
error. The API key is never logged, and config errors never echo it. An API key
without `TEMPORAL_TLS=true` still gets the Temporal SDK's default TLS transport
with system roots.

### CA trust for external HTTPS and gRPC

Go's standard TLS roots honor `SSL_CERT_FILE` and `SSL_CERT_DIR`. The chart
mounts a CA bundle at `/etc/agentarch/ca/ca-bundle.crt` and sets
`SSL_CERT_FILE` to that path (plus `SSL_CERT_DIR` when applicable). All
control-plane HTTP clients (LiteLLM management, leader/lesson model gateway,
board/GitHub API clients) use Go's default transport and therefore trust the
mounted bundle; the Temporal gRPC client leaves `RootCAs` nil when
`TEMPORAL_TLS_CA_FILE` is empty, so it also trusts the same system roots. When
`TEMPORAL_TLS_CA_FILE` is set, those certificates are appended to the system
pool. No custom CA environment variable is required.

### Readiness and liveness

- `GET /healthz` is local liveness only: it answers `200 {"status":"ok"}`
  without calling any dependency, so a Postgres or Temporal outage cannot
  restart the pod through the liveness probe.
- `GET /readyz` checks the configured dependencies and answers
  `200 {"status":"ready"}` when all pass, or
  `503 {"status":"not_ready","reasons":["postgres: ...", "temporal: ..."]}`
  when one or more are unreachable. Checks are bounded by a 2s timeout and a
  panicking check is reported as a failure; the handler never exits the
  process.

### API and worker topology

`WORKFLOW_WORKER` selects whether the process registers the Temporal worker
and the queued-run dispatcher. API replicas can run with `WORKFLOW_WORKER=false`
and serve only HTTP; worker replicas run with `WORKFLOW_WORKER=true` and need
not be exposed by the API
Service (they still serve HTTP locally for probes, and `/readyz` reports their
own Postgres and Temporal reachability). On SIGINT/SIGTERM the process stops
listening, drains HTTP for up to 10s, and stops the Temporal worker gracefully
before exiting.
