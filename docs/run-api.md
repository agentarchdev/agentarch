# Run API

The run API is one vertical slice from `POST /v1/runs` to a terminal run. The
normal path ends with the virtual key gone; the remaining crash window between
minting a key and persisting its record is stated under
[Retention, scale, and durability](#retention-scale-and-durability). The
contract is `api/openapi/control-plane.yaml`; this document records how the
implementation behaves where the contract leaves a choice to the platform.

## Lifecycle

The run workflow is the only writer of `Run.status`. The HTTP handler creates
the record and starts the workflow; it never writes a transition. A read
normally projects the workflow's `run` query, and uses the durable Postgres
store as the bounded pre-query fallback before the workflow's query handler is
ready. Revoke also reads the store, so reads can require the database.

| Status | Meaning |
| --- | --- |
| `pending` | The run record exists; the workflow is creating the Sandbox and waiting for it to be scheduled and become Ready. Startup time is not charged to `timeout_seconds`. |
| `waiting_for_approval` | The workspace policy requires approval. The workflow waits for a decision or the approval window; no Sandbox exists yet. |
| `running` | The Sandbox reported `Ready=True`; the execution timeout starts here. |
| `succeeded` | The pod exited successfully (`Finished=True`, reason `PodSucceeded`). |
| `failed` | The pod failed, the Sandbox did not become ready within `RUN_STARTUP_TIMEOUT`, the Sandbox disappeared before a terminal condition, or the Sandbox could not be created or watched. |
| `budget_exhausted` | The pod failed and LiteLLM reports spend at or above `max_budget`. |
| `canceled` | Cancellation was requested, or the Sandbox was suspended. |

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
  budget, to an uncapped key. A team that sets a ceiling states the value it
  wants when the request is silent.
- A supplied value above the workspace's `max_seconds` / `max` is refused with
  `422`, never clamped: a caller that asked for two hours and silently got one
  has been lied to. The max binds the effective value whatever produced it, so
  an older snapshot with a max and no default cannot run over the ceiling
  either, and a max budget with no default cannot hand out an uncapped key.
  The message names the workspace and the cap, for example
  `timeout_seconds 7200 exceeds workspace "ws-alpha" policy max_seconds 3600`.
  A silent request with a max budget and no default is
  `budget_usd is required by workspace "ws-alpha" policy max 2; set budget_usd or add budget_usd.default to factory.yaml`.
- The effective values are also checked against the platform ceilings
  (`POLICY_MAX_TIMEOUT_SECONDS`, default `86400`, and `POLICY_MAX_BUDGET_USD`,
  default `50`). Publish rejects a tree whose cap exceeds them; create checks
  the effective value too, so a snapshot written by an older release cannot
  grant an unbounded run. A value above the ceiling is
  `timeout_seconds 100000 exceeds the platform ceiling 86400`.

The shape the tree uses is:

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
from the board's delivery and records it (see "Card attempt and approval").

The key's lifetime includes the approval window because the key is minted
before the run waits: `approval.timeout_seconds + RUN_STARTUP_TIMEOUT +
timeout_seconds + 4m` (`internal/runs/lifetime.go`). Without it, a long
approval would expire the key before the pod ever starts.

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
OIDC-authenticated API approval records the stable subject in `approved_by`
(see "Approval"), and a direct run that crossed no approval has neither.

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
`/answer <question-id> <option-id> [reason]`. The
handler looks up the issue node in the Postgres `card_issues` mapping, resolves
the sender through the workspace `members.yaml`, and ignores comments that are
not `/answer` commands or map to no card. A leader `ask` decision posts one
question comment with ordered options, parks the card on `WaitingQuestion`,
starts no pod or run, and records `question_asked`. A valid `/answer` records
`answer_recorded` with option, reason, member principal, comment and delivery,
posts a confirmation comment, clears `WaitingQuestion`, and resumes the same
leader stage. Duplicate deliveries are deduplicated by the durable delivery
record; a second distinct answer to the same question gets a refusal comment
and changes no answer. An answer never moves the card or records an approval,
and a gate move never clears a pending question or records an answer.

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
explicit omitted-byte marker. A coding-run `head-commit` marker still parses
with no verification marker, and non-verify stages keep the workspace success
column.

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
by the run's `timeout_seconds`. `AwaitFinished` starts after `running`, so the
execution budget counts from Ready. The adapter's condition mapping
(`Finished`, then `Suspended`, then `Ready`) stays the single source of truth;
an informer would duplicate it and pull client-go into the workflow package.
Because the loop is inside one activity per phase, workflow history stays at
two activity pairs regardless of run length. A worker restart retries the
activity and it re-watches from the current Sandbox state.

`CreateRun` is one attempt, not a retrying activity: the adapter's create is
not idempotent at the API-server level, and a retry could leave a second
Sandbox. A failed create ends the run `failed` and the deferred revoke still
runs.

## Key handling

`POST /v1/runs` mints the virtual key before starting the workflow, because
the key is returned exactly once in the 201 response. Its lifetime is the
startup budget plus the execution window plus the 3m create/scheduling margin
plus 1m for the revoke, and the approval window when the workspace has a gate.
If the workflow cannot be
started, the handler revokes that key inline and answers 500. Once the key is
gone it discards the run and its idempotency record, so a retry with the same
`Idempotency-Key` starts a fresh run instead of replaying one that no workflow
will finish. If the inline revoke fails, the record stays for a later
reconciler rather than disappearing with the key.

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
missing, because only the operator can create it. `webhook_secret` is required
by this object shape but no outbound call reads it, and the shipped inbound
routes do not read it either: the unified App route `POST /v1/hooks/github`
authenticates with the platform-level `GITHUB_WEBHOOK_SECRET`
(`githubWebhookSecret`) for both board and pull events, and the dedicated
pull route `POST /v1/hooks/github/pull` with `GITHUB_PULL_WEBHOOK_SECRET`
(`githubPullWebhookSecret`). In either
mode the run's `external_ref.board` must equal the
pinned (or, for fallback, ConfigMap) `project_number`; a card on another
project is refused rather than moved.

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
key is silently ignored); the content lives as long as the deployment keeps it.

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

To observe GitHub's own semantics by hand, run `cmd/board-smoke`;
`docs/board-smoke.md` is the runbook.

### Limits

- **The card claim is a lease in Postgres, not a GitHub precondition.** A card
  workflow acquires a fenced claim before it records a delivery or starts any
  side effect, renews it while work is live, and releases it when the card is at
  rest or canceled. A direct API run with an `external_ref` acquires the same
  claim as holder `run:<run_id>` or receives `409 card_claimed` naming the
  holder; no key is minted and no run is stored on refusal. Every board write,
  run create, pull-request link, and ledger write verifies the token first, so
  an expired or taken-over claim is refused. GitHub's own item update still
  carries no precondition; the platform fences its own writers through the
  claim.
- **Webhook ingress is limited to board signals, `/answer` comments, and
  pull-request rejection records.** The unified App route verifies one HMAC,
  wakes a card workflow for board moves, maps the issue node to a card and
  wakes it only for a signed `/answer` command, and dispatches pull events to
  the pull handler; the dedicated pull route keeps its own HMAC check. The
  pull handler records a rejection signal and starts a lesson or retirement
  workflow by a deterministic id. None of the handlers reads a card to start a
  run, calls GitHub, or creates a pod.
- **The move and the comment are not atomic, and a retried comment can
  duplicate.** A lost response can leave a comment that the next attempt does
  not see in the first 100 comments. The run id in the body is the marker a
  reader uses to recognise the duplicate.
- **One project per workspace.** The ConfigMap holds one `project_number`; a
  workspace that uses several projects is not supported.
- **GitHub records no audit entry for a project item edit.** The platform's own
  run `error` and its evidence records are the audit for who moved a card;
  there is no GitHub audit entry for the edit to consult.
- **GitHub's filter escaping is unobserved.** This adapter reads by item id and
  does not filter, so the limit does not bite here; a future lookup that
  filters on a field value has to settle it first.
- **Some GitHub App semantics remain unobserved.** A static-token handoff ran
  against a live project on 2026-12-11 (move, read-back, comment, read-back,
  restore). On 2026-12-15 an App credential pilot and the live App-path capture
  verified the `agentarch-coding` App with `agentarch-board-agentarch-live` App
  fields against project 1 (scratch issue create/add, Status read/move,
  App-authored comment, cleanup). Concurrent-writer behaviour, read-after-write
  visibility for comments under an App token, and rate-limit responses are not
  recorded; the automated check exercises a stub that answers the same GraphQL
  shapes.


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
`--cursor` page through larger views. The policy for who may read the ledger is the user bearer; there
is no mutation endpoint, and the runtime database role has no `UPDATE` or
`DELETE` privilege on `decisions`.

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
holds no virtual key, token, checkout, card body, or log.
 The card URL is not
known when a run is created, so `card_url` is left empty at create and is not
fabricated from the reference; P4 resolves the card URL, title and body through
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
bot/organization authors, merged closes, and pull requests it cannot join. It
also excludes configured
platform-owned board logins from the human-reviewer check on submitted reviews,
dismissals and closed pull requests: `GITHUB_BOARD_LOGINS` is a comma-separated
list (chart value `githubBoardLogins`, local umbrella default
`agentarch-board`) because a token-workspace board account appears as GitHub
type `User`. When the list is empty no login is excluded and only actor type
and the `[bot]`/`-bot` suffix are refused; a token-board `User` account can then
be accepted as a reviewer (the same residual described in `docs/squad.md`). It
does no GitHub network call, model call, or pod work.

`pull_request_review/submitted` with `CHANGES_REQUESTED` and a human author, a
human `pull_request_review/dismissed`, and a human `pull_request/closed` with
`merged:false` and an empty `merged_at` are joined to a run by the head branch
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
`repository#pr-<number>` for a closed pull request. The rejection id
`R-<uppercase hash>` hashes `source:provider event key` without the action, so
submitted and dismissed events of one repository review share a rejection id
while their signal ConfigMap names differ by action (`submitted`, `dismissed`,
`closed`). The same review id or PR number in two repositories therefore gets
distinct rejection ids and signal names. A duplicate create compares the stored
signal's event identity and answers a retryable error if it conflicts rather
than silently keeping mismatched data. The signal carries the delivery id,
workspace, run, repository, PR, review, reviewer, time, and disposition, with
no secret. A dismissal records the dismissing sender as reviewer, not the
original review author.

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
`docs/secrets.md`) to mint a GitHub App installation token scoped only to
`agentarchdev/agentarch-config` with `contents: write`, `pull_requests: write`
and `metadata: read`. The activity validates the candidate against the current
default-branch tree (squad roles and stages, active lessons and caps), derives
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
`published`. The PR title is `lesson: <first 60
characters of the text>`. Its body carries the card URL, workspace, role,
trigger, run, review URL, reviewer, evidence digest, model, turn key, the
`Generated by the AgentArch lesson turn. A person reviews and merges this.`
note, lesson id, rejection id, the lesson text and a blockquoted `## Why`
reviewer reason. A duplicate signature (same role, trigger and normalized text)
updates the single active lesson with a new source and later expiry; materially
different text with the same scope, or an explicit `supersedes`, adds a new
file with `supersedes: <old id>` and leaves the old file untouched; an
ambiguous scope without explicit supersedes is rejected with `supersedes
ambiguous`. An open PR for the same rejection returns `already_open` with
`lesson candidate for R-... is already open at #N; no duplicate` and writes
nothing. A workspace at 64 files or 128 KiB rejects without writes.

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
payloads, not recorded live deliveries. A live check on 2026-12-14 verified
GitHub-signed deliveries with the real cluster secret against a temporary host
control plane — a `ping`, an `installation`, and an unlinked closed draft
`pull_request` — which were HMAC-verified and accepted. A live check on
2026-12-15 delivered real `projects_v2_item` and `issue_comment` payloads
through a temporary organization webhook. Later on 2026-12-15 the
`agentarch-coding` App webhook URL was pointed at the stable edge
`https://hooks.agentarch.dev/v1/hooks/github` (JSON content type, secret
matching cluster `githubWebhookSecret` and `githubPullWebhookSecret`) with
events `issues`, `issue_comment`, `projects_v2_item`, `pull_request`, and
`pull_request_review` and permissions including `issues: write`,
`repository_projects: write`, and `organization_projects: write`; a live
App-path capture through that edge delivered a signed `projects_v2_item` move
(HTTP 202, leader question comment authored by `agentarch-coding[bot]`), a
signed `issue_comment` `/answer` (HTTP 202, App-bot confirmation, answer
recorded for `member-bolacha`, one `answer_recorded`, board `Todo`), and a
second distinct `/answer` (HTTP 202, App-bot refusal with state, ledger, and
board unchanged). It also delivered a signed `pull_request.opened` for a
draft PR (HTTP 202, accepted and ignored) and a signed
`pull_request_review.submitted` for an unlinked `COMMENTED` review submitted
after marking the PR ready (GitHub refuses `REQUEST_CHANGES` on one's own PR;
HTTP 202, accepted and ignored as `review_state`, with no rejection, lesson,
runmeta, or decisions row); scratch cleanup was verified. That live review was
`COMMENTED` on an unlinked PR, so no live linked-run rejection or lesson
publication turn has been captured; check 16 uses signed synthetic deliveries,
including one posted to the unified App route with `GITHUB_WEBHOOK_SECRET`. The
helper edge is manual-start and stopped when not running; GitHub does not
retry while it is stopped, and App delivery history remains in GitHub. See
`ledger/evidence/live-app-path-capture.md`.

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
`400` for a malformed payload. It acts only on a completed check run whose
conclusion is failing (`failure`, `timed_out`, `cancelled`, `action_required`,
or `startup_failure`), whose check and suite Apps are not the platform's own
(`agentarch`, `agentarch-coding`, `agentarch-board`) or a configured board
login, and whose payload names a same-repository pull request whose head
matches the check head and whose head branch is `agentarch/run-<run id>`.
Same-repository identity is checked between the pull request's head/base
repositories and the payload `repository` on every available `full_name`,
numeric `id`, and trailing-slash-normalized `url`; at least one signal must be
compared and every compared signal must agree, so a fork or missing repository
is ignored. A `check_run` sender may be a bot: GitHub Actions on an App-pushed
PR reports a bot sender, so sender login/type are recorded rather than treated
as a human gate. The run metadata must exist, name a card, and match the
repository. When both `check_run.pull_requests` and
`check_suite.pull_requests` are empty, the
handler routes the feedback with pull request number `0` and the managed
branch and head commit; the card workflow activity performs one bounded
read-only lookup for the single open same-repository PR at that branch and
head commit. A missing, closed, fork, or mismatched candidate, or a lookup
error, is accepted and ignored without touching card state (the head remains
retryable for a later delivery). Non-completed actions or status, passing or
neutral conclusions, self or platform App checks, fork-head pulls, stale-head
checks, pulls with no linked run branch, and unknown or mismatched runs are
accepted and ignored; a missing delivery id answers `400` and a delivery
already recorded in the durable delivery store answers `202` without side
effects. No model or pod call happens in the request.

On `pull_request_review`, a human `CHANGES_REQUESTED` review still records its
rejection signal and drives the lesson workflow on both routes. Only the
unified route additionally signals the linked card workflow with the same
bounded feedback facts, best-effort, so the dedicated `/v1/hooks/github/pull`
route keeps its rejection/lesson behavior unchanged. A review whose head
repository differs from the base repository is ignored at the join.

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

A started follow-up and the terminal skips (`closed`, `merged`, `stale_head`,
`cap`) durably consume the head key. Transient skips (`coding_busy`,
unavailable PR state, refused start) record their ledger entry and marked
comments but leave the head key unconsumed, so a later delivery for the same
head can retry without colliding with the earlier attempt. A PR that
is closed, merged, or has a moved head or head branch, an unavailable PR
state, a card at its cap, a workspace whose coding slot is busy, a refused
start, or an agent that is not a coding agent stops the update with one marked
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
(`closed`, `merged`, `stale_head`, `cap`), and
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
pull-request, branch, commit, and stop markers with a fresh random nonce
generated after the harness exits; the parser reads only the last complete
frame when a frame exists. Migration `0003_pr_link_identity.sql` adds
`branch` and `original_run_id` to `claim_pull_requests` and backfills existing
links from their linked run (`original_run_id = run_id`,
`branch = 'agentarch/run-' || run_id`) so pre-upgrade links keep resolving; the
link writer fills them from the original run and preserves them as a same-card
follow-up updates the linked run and head. Cross-card links, stale tokens, changed branch or
original run, and same-run head conflicts are refused. The catalogue pins the
published `0.6.0` coding-harness image, the multi-arch digest built from commit
`091c582` by the `runtime-image.yml` `workflow_dispatch` run `49941715888`,
which contains the follow-up branch, bounded feedback, stop marker,
nonce-framed markers, the writable per-run Go module cache with its proxy
fallback, AgentArch-only baked chart injection cleaned up before staging, and
case-insensitive mapping of the workflows-permission push rejection to the
named refusal; a deployment still pinned to an older image keeps the older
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
runner; a catalogue image keeps the shell runner.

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
gateway accepts LiteLLM's virtual key on the `Authorization` header. A real
agent runner that emits richer `gen_ai.*` spans replaces this shell in a later
phase; it would consume the same adapter-injected contract.

## End-to-end acceptance

`make acceptance` runs `scripts/acceptance/run-slice.sh`. The script starts its
own host control plane on `:18080` against the in-cluster LiteLLM and Temporal,
creates a run, and records what it observed; the board handoff is the one part
that runs against a stub, described under check 7. It is re-runnable on a
cluster where `make telemetry-install` already ran.

Preflight:

- `make telemetry-prereqs` (Gateway API and agentgateway CRDs).
- `make telemetry-install` (the umbrella; two Helm passes because Temporal's
  pre-upgrade hook reads the LiteLLM database Secret). It creates the three
  Secrets the stack mounts through `scripts/dev/bootstrap-secrets.sh`; the
  first run needs `OPENAI_COMPATIBLE_KEY` (from the environment or
  `dev/.env.local`), and later runs keep the existing Secrets.
- Wait for LiteLLM, Tempo, the Collector, Temporal, agentgateway, and the
  bundled Postgres pod (`agentarch-postgresql-0`).
- Assert that Tempo answers `/ready` and that the Collector's rendered config
  names `otlphttp/tempo` before any run starts.
- Port-forward LiteLLM, Temporal, Tempo, and Postgres on free local ports. The
  in-cluster LiteLLM is the one agentgateway uses; the optional compose proxy
  on port 4000 is not involved.
- Read `migrationDatabaseUrl` and `databaseUrl` from the
  `agentarch-control-plane` Secret, rewrite them to the forwarded Postgres port
  without printing them, ensure the `agentarch_runtime` role matches the
  runtime URL, and run `cmd/migrate --runtime-role agentarch_runtime` with the
  owner URL. The host control plane receives `DATABASE_URL` and
  `DATABASE_RUNTIME_ROLE` through a private env file; the owner URL is used
  only by `cmd/migrate`. The script never records either URL or passes one in a
  process argument list.
- Read the `agentarch-board-<workspace_id>` Secret and ConfigMap that
  `scripts/dev/bootstrap-secrets.sh` writes. The local stub accepts any token;
  the script fails before starting the control plane if either object is
  missing.
- Generate the temporary `ws-acceptance` `members.yaml` and `runtime.yaml`
  (`compute.mode: ephemeral`) plus the squad, agents, and board mapping the card
  checks drive. The repository fixture stays unchanged.

The twenty-six checks, in order:

| # | Result | What the script records |
| --- | --- | --- |
| 1 | Create returns a key, a replay is stable, reads hide it | `201` with `sk-` key; replay `201` with the same `id`; `GET` has no `key` field; `Location` |
| 2 | One Ready Sandbox, env from the run Secret, no provider key | `Ready=True`; `OPENAI_API_KEY`/`AGENTARCH_CLAIMS_JWT` refs; adapter-injected telemetry env; pod spec search for provider key names |
| 3 | The pod log shows a completion through the gateway | `agentarch-run: calling http://agentgateway...`; completion content, model, token usage; the trace and span ids the pod announced; `agentarch-run-span:` |
| 4 | `GET` walked `pending → running → succeeded` | status timeline, `pod_name`, null `error` |
| 5 | The key is gone and a second revoke returns 204 | first and second revoke `204`; `/key/info` `status=deleted`; `/v1/models` `401` |
| 6 | The run's own trace carries its dimensions and content; five TraceQL filters select it; a fake key reads `[REDACTED]` | run span name and trace id, the four resource dimensions, the key alias, the model, usage tokens, prompt equal to `AGENTARCH_INSTRUCTIONS`, a completion that decodes to non-empty choice content, LiteLLM spans in the same trace, five TraceQL searches that each return the trace, both generations-panel queries with `trace_id` set and unset, then a synthetic fake-key span read back from Tempo with `[REDACTED]` |
| 7 | Eight handoff scenarios pass; budget exhaustion is not driven | successful run: card `Review`, one comment naming the run, `succeeded`, and `Budget: $0.1000`; canceled run: card `Blocked` and its own comment; failed run from a model the local proxy has no deployment for: card `Blocked`, its own comment, and no `board_move_unconfirmed:`; injected 504 on the move: run stays `succeeded`, `error` carries `board_move_unconfirmed: … HTTP 504`, card `Todo`, no comment; no Secret: error names `Secret control-plane/agentarch-board-ws-nosecret`; a pre-pinning run with no ConfigMap: the fallback error names `ConfigMap control-plane/agentarch-board-ws-unconfigured`; Secret without `private_key` and an absent `Deployed` column: error names the key or the column, card untouched |
| 8 | A bad definition names its file and field; an undefined agent is rejected before a Sandbox | validator and sync exit 1 naming `unknown_field`; the pointer digest is unchanged; create returns `422` naming the agent, the snapshot, and its version, and the Sandbox count does not change |
| 9 | A run without `model` uses the agent's default and records `model_source=agent` | `config_version` equals the pointer digest; the pod carries `AGENTARCH_MODEL=deepseek-flash`, `AGENTARCH_CONFIG_VERSION`, `AGENTARCH_INSTRUCTIONS`, and `AGENTARCH_SKILLS`; the read echoes `model_source=agent` |
| 10 | An explicit model records `model_source=request` | create and read `model_source=request`; the pod's `AGENTARCH_MODEL` is the requested model |
| 11 | A definition change versions the next run while the first run stays pinned | the pointer moves after the source edit; the second run's `config_version` and instructions are the new ones; the first run still reads its original version; the control plane was not restarted |
| 12 | A signed board delivery claims one card and starts exactly one run | signed delivery `202`; claim and run ids; replay starts no second run; unsigned `401`; unrouted board `202` |
| 13 | A leader turn plans one task and materializes one child card and run | plan applied; one board child with marker; child run reaches `succeeded`; redelivery starts no second child |
| 14 | A human gate requires the named approver and refuses other actors | gate parks the card; strangers and bots refused; named approver passes |
| 15 | A failed attempt reworks and stops at the attempt cap | failure edge returns the card; rejection reworks; cap records `rework_stop` |
| 16 | A pull-request review creates one signal and rejection record; ignored events create none | signed review with body and inline comment records run, stage, role, reviewer and reason; replay adds nothing; `COMMENTED`, `APPROVED`, stale head, bot, merged close and unknown run add no signal; commented close records; reasonless close comments once |
| 17 | A lesson turn produces one candidate and exactly one draft lesson PR | publisher branch has one file; PR body names run, review URL, reviewer, evidence digest, model and turn key; no ready/approve/merge call; poison rejected, noop writes none, `429` fails once with no retry; existing open candidate returns `already_open`; dismissal retires before and after publish |
| 18 | Lesson files publish a new snapshot and reach leader and coding selection | snapshot digest matches each file; leader turn records the lesson ref and source URL with changed `brief_digest`; matching coding run records `lessons`; conflicting, expired and superseded lessons are omitted and logged |
| 19 | Card text and missing role cannot start the lesson loop | card text asking to skip tests creates no signal, candidate or PR; a workspace without a squad records `role_unresolved` and proposes nothing |
| 20 | A signed delivery holds a fenced card claim; a direct run on the same card is refused; a duplicate delivery adds nothing; a stale token refuses the handoff | signed delivery `202` and one run; direct create `409 card_claimed` naming `card:<card-key>`; replay keeps one run and one `intake_resolved`/`claim_acquired`; bumping `card_claims.fencing_token` before handoff records `board_move_unconfirmed: … card claim … is stale (token <n>)` and leaves the card `Todo`, zero moves, zero comments |
| 21 | `GET /v1/decisions` and `factoryctl ledger` read card, run, and pull-request views in order with pagination and a user bearer | missing bearer `401`; two filters or bad cursor `400`; card page 1 has two oldest-first entries and a `next_cursor`, page 2 repeats none; run view names `run_started`/`run_finished`; PR view names `rejection_recorded`; CLI prints the same views, respects `--limit`, never prints the bearer, and exits 1 with an empty token env |
| 22 | `members.yaml` maps delivery senders to stable member ids; unknown users and bots keep their fallback reasons | coding run read and runmeta carry `requested_by` `member-acceptance`/`acceptance`/`member_login` and `compute: ephemeral`; coding intake ledger names the member; gate ledger shows `workspace`/`ws-acceptance`/`mallory`/`unknown_user` and `service`/`bot:dependabot[bot]`/`non_user_actor` with no `answer_recorded` |
| 23 | A leader ask parks a card, a signed `/answer` resumes it once, and a gate move stays separate | question comment lists `fast`/`safe`/`other`; signed `issue_comment` records `other` + reason + member-alice, posts confirmation naming the member, clears `WaitingQuestion`, reaches a second `noop` leader turn with no run or approval; ledger has one `question_asked` and one `answer_recorded`; replay adds no comment/answer; a second distinct answer is refused as already answered; a later gate park keeps the answer and records no approval |
| 24 | `compute` is strict and ephemeral is pinned | `factoryctl validate` accepts `compute.mode: ephemeral`; `persistent` fails naming `ws-acceptance/runtime.yaml`, `compute.mode`, the slice limit and supported mode; unknown `compute.backend` fails naming the file/field as not found; earlier checks prove the mode reaches the run and runmeta |
| 25 | A live verify pod checks out the pinned target commit, runs the catalogue checks and an independent model review, records `verification_recorded`, and routes pass/fail | pass and fail cards each get a synthetic implementing target (a shell implementer stage prints the PR/head-commit markers without touching GitHub), then a verify run starts from the repository catalogue's digest-pinned verify image; the pod checks out the exact commit, runs `go test ./runtimes/verify/entrypoint` and `bash -n scripts/acceptance/run-slice.sh`, calls the verifier model, prints no pull-request marker, mints only a read-only token, and records `verification_recorded` naming implementer/verifier models, images, commit, PR, result and findings; pass lands on `Review`, fail lands on `Blocked`; the real verify bundle validates and a verify stage bound to a non-verify agent fails naming `squad.yaml` and `not a verify bundle` |
| 26 | Signed `check_run` and changes-requested review on the unified route start bounded follow-ups on one linked branch/PR without changing card workflow fields | a card parked at `Review` and approved into coding starts one original coding run, and the check seeds the card-owned `claim_pull_requests` link (branch and original run) that feedback positively verifies; a self-App check run is accepted and ignored; a bot-sender check from an allowed external CI App is accepted, and two distinct deliveries for that busy head each record `coding_busy` and post their own delivery-scoped marked skip comment; stale/closed/merged heads record terminal skips; three heads start three follow-ups on the same branch and PR (the first arrives with empty `pull_requests` arrays and the card activity resolves the linked PR by managed branch/head; the second comes from a signed review that also records the rejection and noop lesson), and a fourth hits the `cap`; a synthetic framed wrapper no-change result on the third follow-up and cancellation of the first two settle each `pr_fixes` record and post `pr_fix_stopped` entries with `no_change`/`canceled` reasons and run-scoped marked card and PR comments; the card's column, gate, approvals, attempt, and stage-run map are unchanged, duplicate/replayed deliveries add no run, ledger entry, or comment, and run metadata plus Sandbox env carry the linked branch and bounded untrusted feedback; the ledger records 9 `pr_feedback_recorded`, 3 `pr_fix_started`, 6 `pr_fix_skipped`, and 3 `pr_fix_stopped` entries with delivery-scoped deterministic trigger/start/skip ids, per-linked-PR/head deterministic stop ledger ids, source/check/review facts, and 12 marked card/PR comments whose bodies are checked for source, full head commit, and disposition |

The preflight, before the numbered checks, also waits for the six listed
workspace pointers and asserts that a valid but unlisted folder (`ws-unlisted`)
never gets one. That assertion is not one of the twenty-six checks.

**Verify image publish and pin.** `factory/catalog.yaml` pins the published
`0.6.0` verify runner by digest:
`ghcr.io/agentarchdev/agentarch/verify-runner@sha256:bf38fc2c139aada70aa981bf3c35989b6023f604b7e5b4ee06627f762f7cbefe`.
It was built from commit `091c582` by the `runtime-image.yml`
`workflow_dispatch` run `49941715888`, and adds the full PR-base review diff
(`AGENTARCH_TARGET_BASE_COMMIT` with bounded merge-base deepening and parent
fallback) on top of real parent/merge/root diff context in the review prompt
and writable per-run Go caches under `$HOME`.
The catalogue bundle carries `kind: verify`, `default_model`, allowed models,
skills, the required `checks` command list, `max_execution_seconds`, and
resources requests and limits including `limits.ephemeral-storage`. Check 25
runs that bundle live: a pass commit
(`a8f6148faa3ce5b4dffe99d1151c58223c1022ed`) and a fail commit
(`7277e2298e84c90b75c5881d6deb062ce22abf75`) each run a real verify pod and
assert board routing, findings, the ledger decision, and read-only behavior.
To publish a new verify runtime image, trigger
`.github/workflows/runtime-image.yml` (`verify-image` job), update the catalogue
digest, and run `go run ./cmd/factoryctl validate --source factory` (and `make
factory-sync` for the local profile). A workspace still supplies its own
verify agent (`runtime: verify`), verifier member, and `stage: {action:
verify}` with `on_success`/`on_failure`.

Check 7 runs the handoff against `cmd/board-stub`, a host process built from
this tree that answers the same GraphQL shapes the adapter sends to GitHub. It
also serves the deterministic GitHub REST surface checks 16-17 and 26 need
(install tokens, pull reviews/comments/files, issue-comment read/post on pulls,
and the configuration repository). It
exercises the platform's path, not GitHub's semantics; no live GitHub project
is involved. Checks 16-17 drive lesson turns through the local lesson gateway
stub instead of a real model; checks 18-19 drive leader turns through the
in-cluster model gateway. When the optional observability release is installed, the check
also port-forwards Grafana and asserts the successful run's comment links
`<GRAFANA_URL>/explore?left=…` with the `tempo` datasource and the run's trace
id; without that release it records that the link is unchecked.

Check 7 does not drive `budget_exhausted`. The workflow classifies only a
failed pod as budget exhaustion, and the shell runner makes one model call;
the proxy allows that first call at zero spend, so the pod succeeds and the run
ends `succeeded`. The status is unit-tested, and the ordering is checked
(`ClassifyBudget` runs before the terminal write and the handoff after it, so
the handoff sees the final status), but no cluster run ends that way. The user
accepted this gap on 2026-12-11T19:31Z.

The script writes `ledger/evidence/acceptance-<timestamp>.md` with the observed
values, not only `PASS`, and exits non-zero if any check fails. It never writes
the run key to the evidence: the evidence records the alias and a key shape
(`sk-` prefix and length).

Check 6 has two parts, and they use two different traces on purpose:

- **The run's own trace.** The run pod emits an `agentarch.run` span with the four
  run identifiers, the key alias, the model, the run id, the prompt, the
  completion, and the usage it read. The prompt is `AGENTARCH_INSTRUCTIONS` and
  the completion is the LiteLLM response envelope; the check requires the exact
  instruction text and a decoded choice with non-empty content. The check reads
  that trace from Tempo's HTTP API by the id the pod logged and asserts every
  dimension and the usage. It also executes both generations-dashboard queries
  against that trace, with the `trace_id` variable set and unset.
  It counts LiteLLM spans in the same trace that carry the alias, which only
  holds if the runner's `traceparent` survived agentgateway. The trace read by
  id carries the promise's five dimensions: workspace, project, agent, model
  (the span attribute `gen_ai.request.model`), and key alias. `spec` is
  recorded but is not one of the promise's five.
- **The redaction clause.** A synthetic span in its own trace, emitted through
  `scripts/dev/emit-span.sh` and the in-cluster Collector, carries a fake `sk-`
  value in `gen_ai.prompt`, `gen_ai.completion`, and `mcp.tool.arguments`. The
  check asserts Tempo stored `[REDACTED]` in all three and that the fake key is
  absent. The synthetic trace is explicitly compared against the run's trace so
  the redaction proof cannot be mistaken for the run-attribution proof.

The attribute names are a contract: `internal/telemetry/attributes.go` names
them, and `internal/telemetry/attributes_test.go` fails a unit test if one is
renamed. The Grafana generations dashboard queries the same names. The
redaction boundary is documented in the telemetry evidence kept outside this
repository.

## Retention, scale, and durability

These are the slice's real limits, not placeholders:

- **Startup has its own budget.** A run can sit in `pending` while its Sandbox
  is scheduled and started, up to `RUN_STARTUP_TIMEOUT` (default `15m`). That
  time does not consume `timeout_seconds`, which starts at `running`. An
  expired startup budget ends `failed` with
  `agent sandbox did not become ready within the <budget> startup budget`;
  other observation failures keep `could not observe the agent sandbox`. A
  slow node is therefore a startup problem, not an agent failure.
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
  Temporal, so the workflow remains the status source; the store answers the
  short pre-query fallback and supplies keys to `RevokeKey` and the internal
  revoke route.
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
  Lease renewal failures are logged by the control plane; see
  [Retention, scale, and durability](#retention-scale-and-durability) for the
  remaining pause-after-validation edge.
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
  `max_connections` for the process count. Graceful shutdown drains HTTP for
  up to 10s, stops the Temporal worker, then closes the pool; do not stop
  Postgres before the control plane exits. `cmd/migrate` must run with the
  owner role before a new replica starts; the serving process never migrates.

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
| `ALLOWED_IMAGE_REGISTRIES` | empty | Comma-separated registries a `runtime.yaml` image may come from. Empty refuses every team image; a catalogue-only tree still loads. Chart key `control-plane.factory.allowedImageRegistries`. |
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
| `CONTROL_PLANE_DEV_AUTH_TOKEN` | empty | Dev-only bearer for user-facing routes, read from Secret key `devAuthToken`. Empty rejects every user-facing request. Refused in production and when `AUTH_MODE=oidc`. |
| `INTERNAL_SERVICE_TOKEN` | empty | Bearer for the internal revoke route, read from Secret key `internalToken`. |

The chart also sets `OTEL_EXPORTER_OTLP_ENDPOINT` and
`TELEMETRY_ALLOW_UNSCRUBBED` in the control-plane ConfigMap. The current
control plane emits no telemetry of its own and reads neither; the keys are
reserved for that exporter. Scrubbing is enforced by the Collector on every
agent span, so the acceptance does not depend on an application-side switch.
Which of these values come from Secrets or ConfigMaps, and how the Secrets are
created, is in [secrets.md](secrets.md#control-plane-environment).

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

`WORKFLOW_WORKER` selects whether the process registers the Temporal worker.
API replicas can run with `WORKFLOW_WORKER=false` and serve only HTTP; worker
replicas run with `WORKFLOW_WORKER=true` and need not be exposed by the API
Service (they still serve HTTP locally for probes, and `/readyz` reports their
own Postgres and Temporal reachability). On SIGINT/SIGTERM the process stops
listening, drains HTTP for up to 10s, and stops the Temporal worker gracefully
before exiting.
