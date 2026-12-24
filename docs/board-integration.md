# External board integration

The platform's board integration is implemented for GitHub Projects v2 in both
directions. Outbound, a run may name a project item, and its terminal status
moves the card to the workspace's success or failure column and posts one
comment naming the run, reading each mutation back. Inbound, the unified App
webhook route `POST /v1/hooks/github` verifies one signature and dispatches
board deliveries to the workspace's squad card workflow, pull-request
deliveries to the review lesson loop, completed/pending `check_run` statuses
for required-check readiness, and failed `check_run` deliveries to
bounded pull-request feedback auto-fix; a dedicated pull route remains. Neither
inbound handler reads a card body to start work, and only GitHub Projects is
adapted.

## Contract and routing

The board is the system of record for a card's column and the platform is the
system of record for the run. One writer per fact: the platform never infers a
move from run state. If a read-back does not show the intended column, the
run's `error` records `board_move_unconfirmed:` and the card stays where the
board says it is. The workspace's mapping comes from `factory.yaml` `board:` and
is pinned into the run at create; the credential comes from the Secret
`agentarch-board-<workspace_id>`, read at handoff time. The ConfigMap of the
same name is a one-release fallback for a run created before the mapping was
pinned; a current run does not read it. When a card stage starts a run, the
card posts one start comment naming the agent, run id, stage, attempt, and
repository; a failed terminal run's outcome comment carries the bounded failure
reason from the wrapper's structured outcome or its final stderr line. The
terminal comment also renders the bounded text-only report from the run's report
spool (`Agent report`, `Checks`, `Changes`, `Commits`, `Agent notes`), redacted
and HTML-escaped, with checks extracted from the pod log when an older wrapper
emits no report marker.

### Outbound handoff

A run may carry `external_ref` (`provider: github`, `board` project number,
`item` item id), accepted only at create. The workflow moves the card to the
workspace's `success_column` on `succeeded`, or `failure_column` on `failed`,
`budget_exhausted`, or `canceled`; it moves only when the card is not already
in the target column, then posts one comment naming the run id, terminal
status, workspace, and budget (and linking the pull request for a coding run).
Each mutation is read back. The handoff runs after key revocation, so a stalled
board cannot keep a credential alive. A failed handoff does not change the
run's terminal status; the workflow appends `board_move_unconfirmed: <reason>`
to `error`. A draft issue cannot be commented on; see
[Draft issues cannot be commented on](#draft-issues-cannot-be-commented-on).

### Inbound routes and card workflow

- **Unified App hook.** `POST /v1/hooks/github` verifies `X-Hub-Signature-256`
  (HMAC-SHA256 over the raw body) against `GITHUB_WEBHOOK_SECRET` (Secret key
  `githubWebhookSecret`), caps the body at 1 MiB, answers `503` when the secret
  is unset and `401` when the signature does not match. It dispatches
  `pull_request` and `pull_request_review` to pull-request intake, `check_run`
  to status recording and bounded PR feedback ingress, and `projects_v2_item`
  and `issue_comment` to the board path; any other verified event is
  acknowledged with `202`. The
  handler returns `400` for an unreadable or oversized body and for a handled
  event without `X-GitHub-Delivery`.
- **Board path.** The handler deduplicates by `X-GitHub-Delivery` in a durable
  delivery record, decodes a `projects_v2_item` column change or an
  `issue_comment` `/answer` command, and resolves the project number to the
  workspace whose published squad owns that board. Unrouted boards are
  acknowledged with `202`. It signals the card's Temporal workflow (workflow id
  `card-<workspace>-<project>-<item>`, the claim) and returns `202` without
  reading the card, calling GitHub, calling a model, or creating a pod. The
  card workflow maps columns through `squad.yaml`; see
  [Squad configuration](squad.md) for stages, gates, rework, children, and
  questions. A card claim is a durable fenced lease in Postgres: a direct API
  run naming the same card is refused with `409 card_claimed`, and a stale
  holder cannot move or comment on the card.
- **Signed comment intake and question answers.** `issue_comment` `/answer
  <question-id> <option> [reason]` records an answer to a parked leader
  question, posts one confirmation, starts no pod or model, and refuses a
  second distinct answer; a gate move never records an answer and an answer
  never moves the card.
- **Pull-request hook and lesson loop.** Pull events may arrive on the unified
  App route above, signed with `GITHUB_WEBHOOK_SECRET`, or on the dedicated
  `POST /v1/hooks/github/pull` route, which keeps its own
  `GITHUB_PULL_WEBHOOK_SECRET` (`githubPullWebhookSecret`) check and answers
  `503` when that secret is unset. Both routes use the same pull handler, cap
  the body at 1 MiB, and return `202` without a GitHub call, model call, or pod.
  A human `CHANGES_REQUESTED` review, a review dismissal, or an unmerged closed
  pull request is joined to its coding run by branch/body markers and durable
  run metadata; stale-head reviews and unresolved roles start no lesson, and
  configured platform board logins (`GITHUB_BOARD_LOGINS`, chart
  `githubBoardLogins`) are excluded from the human-reviewer check. A merged
  pull request is also joined to its card from run metadata and signals the
  card on a non-column `pr_merged` event; the card fails with a marked comment
  and the exact reason `PR was merged`, moves to its failure column when one is
  configured, records `card_failed` in the ledger, and starts no new run. A
  merge does not create a rejection signal or lesson. A human board rejection
  (Review→Todo or another already-run stage) writes a `board_review` signal
  (trigger `board_rework`) with the best-effort human reason from the linked
  PR review/comments; an independent verify failure writes a `verify` signal
  (trigger `verify_failed`) with the bounded findings against the implementing
  run. All lesson signals start `lesson-<rejection id>` by deterministic
  workflow id. An eligible PR delivery writes one create-only rejection signal
  and starts
  `lesson-<rejection id>`, or on dismissal `lesson-retire-<rejection id>`, by
  deterministic workflow id. The lesson turn makes one tool-free model call
  through a capped ephemeral key and writes one create-only outcome; a valid
  candidate opens at most one **draft** lesson PR in the configuration
  repository through the separate `agentarch-lessons` App, which has no ready,
  approve, merge, or label path. Dismissal retires an open draft by closing it
  with a withdrawal comment. Only the unified route also signals PR feedback
  auto-fix from a human changes-requested review.
- **Pull-request feedback auto-fix.** A verified completed failing `check_run`
  or a human `CHANGES_REQUESTED` review on the unified route signals the linked
  card on a non-column `pr_feedback` event. The card preserves its column, gate,
  approvals, and rework attempt, deduplicates per repository, pull request, and
  head commit, and starts at most three follow-up coding runs per card
  (independent of `max_attempts`) on the linked `agentarch/run-*` branch and
  existing open pull request, after verifying a same-repository head and a
  card-owned pull-request link whose branch and original run match. A merged
  pull request fails the card with reason `PR was merged` instead of starting a
  follow-up. Transient busy, unavailable, or refused skips leave the head
  retryable; started follow-ups and terminal skips consume it. The full ingress, ledger, comment,
  and wrapper rules are in
  [Run API › Pull-request feedback auto-fix](run-api.md#pull-request-feedback-auto-fix)
  and [Coding harness](coding-harness.md).
- **Run output on the card.** The handoff comment also carries the run's own
  output: a collapsed `<details>` block with the final answer from the run
  pod's log, capped at 4,000 characters, plus a Grafana trace link when
  `GRAFANA_URL` is set. The reads are bounded (64 KiB head, 1 MiB tail) and a
  missing or unreadable log still posts the facts with why the output is
  absent.

### The stub proves

`cmd/board-stub` is an in-memory GitHub Projects endpoint plus the
deterministic GitHub REST surface used by pull-request, review, and PR-feedback
checks. It answers the same GraphQL shapes the adapter sends and drives the
real adapter and workflows, but not GitHub. Acceptance check 7 covers the
handoff scenarios (success, canceled, failed, injected 504, missing Secret,
missing key, missing column, missing ConfigMap). Check 26 drives signed
`check_run` and changes-requested review deliveries against the same stub. What
the stub cannot prove is GitHub's semantics: schema and field ids, installation
tokens, comment visibility, concurrent writers, and rate limits. The outbound
path has been proven against a live project with both a static token and an
App installation credential.

## Batched, paced board writes

When `BOARD_PROVIDER=github`, the control plane routes board moves and comments
through a Postgres-backed outbox (`board_outbox`, migration
`0006_board_outbox.sql`) instead of calling GitHub inline from every activity:

- A pending move for one card is coalesced into a single job whose payload is
  the newest column, so a burst of stage updates costs one GraphQL read/write/
  read sequence.
- A comment is keyed by its marker (and card item), so a retried handoff or
  repeated webhook reuses the same queued job instead of posting again. A
  transient terminal failure is reopened by the next retry.
- One worker per `WORKFLOW_WORKER` process claims due jobs with
  `FOR UPDATE SKIP LOCKED`, applies a per-workspace token bucket (default 2
  writes/second, burst 5), and retries transient failures with exponential
  backoff (2s doubling to a 1-minute cap, up to 5 attempts). GitHub's 403/429
  rate-limit responses are recognized separately from permission denials and
  honor `Retry-After` / `X-RateLimit-Reset` up to 5 minutes.
- The adapter still performs the same read-before-write and read-back
  confirmation for every move and comment; the outbox only schedules the work
  and preserves claim fencing in the workflow before enqueueing. A workflow
  activity waits for the job result, including the board error classification
  (`ErrAccessDenied`, `ErrColumnAbsent`, `ErrItemAbsent`, `ErrUnconfirmed`).

`BOARD_OUTBOX_ENABLED=false` returns to inline writes. `BOARD_OUTBOX_RATE_PER_SECOND`
sets the per-workspace pacing (default `2`, range above 0 through 100). The
outbox worker starts only with `WORKFLOW_WORKER=true` and a configured board;
API-only replicas still enqueue nothing because they run no activities. Reads
(`Read`, `ReadCard`, `ResolveColumns`) remain direct so handoff and claim
decisions never rely on a stale local cache.

## Optional cross-card backlog puller

When the platform sets `BOARD_PULLER_ENABLED=true` (default off) and a
workspace declares `board.pull.columns` in `factory.yaml`, a worker on the
`WORKFLOW_WORKER` process lists those columns in priority order, acquires each
card's durable claim, and signals the card workflow with a system-owned
`backlog_pull` event. The workspace must also be on `FACTORY_WORKSPACES`, and a
candidate card's repository must be in `GIT_REPOSITORIES` for that workspace.
Priority comes from the project's `Priority` field (single-select, number, or
text) or a `priority:<value>` label (`P0`–`P9`, `high`/`medium`/`low`, lower
first; unprioritised last), with creation time then item id as tie-breakers.
The puller respects pinned workspace/repository concurrency slots and never
creates runs, keys, or human approvals. `docs/design/cross-card-puller.md`
records the full query, claim, idempotency, queue, and crash-behavior contract.

## Creating a board view

`factoryctl board-view` creates or updates one saved view on a GitHub Projects
v2 project, so a new workspace gets its board layout without opening the GitHub
UI. It is the only board write the command performs.

```sh
factoryctl board-view --project 1 --name "AgentArch status view" \
  --layout board --filter "label:demo"
```

| Flag | Meaning |
| --- | --- |
| `--project` | GitHub project number, required |
| `--name` | View name, required; also the idempotency key |
| `--layout` | `board`, `table`, or `roadmap`; default `board` |
| `--filter` | Optional GitHub project filter for the view |
| `--token-env` | Environment variable holding the token; default `GITHUB_TOKEN` |
| `--dry-run` | Print the GraphQL operations without calling GitHub |

The command looks up the project's views and updates the view whose name
matches, or creates one when no view has that name. Running it twice leaves one
view, not two. It prints the view id and number. It never creates fields,
options, or columns: a board's columns are the project's existing `Status`
single-select options. GitHub's `CreateProjectV2ViewInput` has no `groupBy`
input, so a board view groups by `Status` by default. The command does not
touch the handoff path.

The project is resolved through `viewer`, so it must belong to the token's own
user; organization-owned projects need `factoryctl board-init`, which takes an
explicit owner. The token needs the `project` scope. A missing project, a token
without project write permission, and a GraphQL error each print the named
error and exit non-zero. `--dry-run` sends nothing and prints the lookup plus
the create and update mutations the real run would choose between.

For a new board, use `factoryctl board-init` (`--owner`, `--owner-type`,
`--title`, `--source`, `--workspace`): it creates or ensures the project,
`Status` options, and board view idempotently and never deletes or renames a
column. See
[Team-owned agent configuration › Starting a new workspace and its board](team-config.md#starting-a-new-workspace-and-its-board).

## Live board smoke check

`cmd/board-smoke` performs the board handoff once against a live GitHub
project. It is the manual companion to the automated acceptance: that check
drives real runs against a stub that answers the adapter's GraphQL shapes, and
this one asks GitHub whether those shapes and the credential actually work.

Run it from the repository root with a scratch project and a scratch card. It
moves the card, comments on it, reads both back, and returns the card to where
it started unless told otherwise.

### What the check proves

- GitHub accepts the GraphQL the adapter sends: the item node, the project's
  `Status` single-select field and its option ids, the field-value mutation,
  and the comment mutation.
- The credential works against a real installation: an App id, installation
  id, and private key, or a static token with project write.
- Read-after-write holds for both changes: the column reads back as the target
  after the move, and the card reports a comment after the post.
- The item id and the column names name real things on one project.

### What it does not prove

- Concurrency. GitHub's update carries no precondition, so two writers on one
  item are not exercised and cannot be detected by this adapter.
- Rate limits, secondary limits, or backoff from the live GitHub API. The
  adapter maps 403/429 rate-limit responses and the outbox paces and backs off
  writes, but the live smoke check does not trigger a real limit.
- Webhooks, signature verification, or a card that starts a run. This tool
  exercises only the outbound handoff; the signed inbound board and
  pull-request webhooks are described above.
- Card creation, field creation, or a project the token cannot already see.
  The card must exist before the run.
- Any tracker other than GitHub, or more than one project per workspace.

### Before you start

You need:

- A scratch GitHub project with a single-select `Status` field. A project
  created from GitHub's default template has one, with `Todo`,
  `In Progress`, and `Done`.
- One card on that project that is an issue or a pull request. A draft issue
  will not do: the adapter's comments query only covers `Issue` and
  `PullRequest`, and a draft card fails at the comment step.
- The GitHub CLI, authenticated with the `project` scope so you can look up
  ids: `gh auth refresh -s project`.
- A GitHub App, or a personal access token as the fallback below.
- The App's private key on disk, outside this repository. The runbook uses
  `~/.config/agentarch/board-smoke.pem`.

### Create the App and give it access

1. Create a GitHub App under **Settings → Developer settings → GitHub Apps**
   with **Organization permissions → Projects: Read and write** and
   **Repository permissions → Issues: Read and write**. The comment is an issue
   comment, so the repo holding the card matters too.
2. Install the App on the account that owns the project. The installation id
   is the number in the installation's settings URL,
   `.../settings/installations/<id>`.
3. Generate a private key and save it:

   ```bash
   mkdir -p ~/.config/agentarch
   mv ~/Downloads/<app-name>.*.private-key.pem ~/.config/agentarch/board-smoke.pem
   chmod 600 ~/.config/agentarch/board-smoke.pem
   ```

4. Open the project, then **Settings → Manage access → Invite collaborators**
   and look for the App.

GitHub's project access list contains users and teams, and the GraphQL
`ProjectV2Actor` union has no `Bot` member, so the App may not appear in that
search at all. Install it anyway and run the check: step 2 is what tells you
whether the installation token can see the card. A token that sees the project
but none of its items reports the card as absent, which is the first failure
listed below.

#### Personal access token fallback

If you only need the one-off check, a classic PAT with the `project` and
`repo` scopes (or a fine-grained PAT with Projects read and write plus Issues
read and write on the card's repository) works with `SMOKE_TOKEN`. It is a
fallback, not the deployment shape: the actions appear in GitHub's audit trail
as the person who minted it, and it outlives the check.

### Find the project number and the item id

The project number is the last segment of the project URL:

```text
https://github.com/orgs/<owner>/projects/<number>
https://github.com/users/<owner>/projects/<number>
```

List the project's items and take the `PVTI_` id of the scratch card:

```bash
gh project item-list <number> --owner <owner> --limit 100 --format json \
  | jq -r '.items[] | [.id, .content.number, .content.title] | @tsv'
```

Or ask GraphQL directly. For an organization project:

```bash
gh api graphql -f query='
  query($owner: String!, $number: Int!) {
    organization(login: $owner) {
      projectV2(number: $number) {
        items(first: 50) {
          nodes {
            id
            content { ... on Issue { number title } }
          }
        }
      }
    }
  }' -f owner=<owner> -F number=<number>
```

For a user project, replace `organization` with `user`. The item id is the
`PVTI_...` value. It is not the issue number and not the issue node id.

Confirm the column names against the project's `Status` options in the project
UI, or read them from `gh`:

```bash
gh project field-list <number> --owner <owner> --format json \
  | jq -r '.fields[] | select(.name == "Status") | .options[].name'
```

Names are exact and case-sensitive. `In Progress` is not `in progress`.

### Run the check

With the App:

```bash
export SMOKE_PROJECT=<number>
export SMOKE_ITEM=PVTI_<item-id>
export SMOKE_COLUMN="In Progress"
export SMOKE_APP_ID=<app-id>
export SMOKE_INSTALLATION_ID=<installation-id>
export SMOKE_PRIVATE_KEY_FILE="$HOME/.config/agentarch/board-smoke.pem"

go run ./cmd/board-smoke
```

With a token:

```bash
unset SMOKE_APP_ID SMOKE_INSTALLATION_ID SMOKE_PRIVATE_KEY_FILE
export SMOKE_TOKEN=<token>

go run ./cmd/board-smoke
```

Both runs use the same `SMOKE_PROJECT`, `SMOKE_ITEM`, and `SMOKE_COLUMN`.
If a token and the App fields are both set, the token wins and the tool says
so on stderr.

Optional settings:

| Variable | Default | Meaning |
| --- | --- | --- |
| `SMOKE_MARKER` | `board-smoke-<UTC timestamp>` | String the comment must contain. A fixed marker from an earlier run makes the adapter skip its post. |
| `SMOKE_RESTORE_COLUMN` | the column read at the start | Column to return the card to. `none` leaves it in `SMOKE_COLUMN`. |
| `BOARD_API_URL` | `https://api.github.com` | REST base; the tool appends `/graphql` for the adapter and uses the base itself for an installation token. |

### What it does

The run reports seven steps on stderr as it goes:

1. Resolve a credential. The private key is read from the file and never
   printed; with a token, nothing is minted.
2. Read the card. The output is its current column and whether it already has
   a comment.
3. Move the card to `SMOKE_COLUMN`.
4. Read the card again and fail unless the observed column is the target.
5. Comment with a short body naming the marker, the card, the project, and the
   column.
6. Read the card again and fail unless it reports a comment.
7. Restore the original column unless `SMOKE_RESTORE_COLUMN` is `none`, then
   read once more for the final column.

There are no retries beyond the adapter's own reads. Each HTTP call has a
30-second timeout; a timeout on a mutation is ambiguous, so the adapter
reports it as unconfirmed rather than retrying.

### What it prints

stdout is one JSON object, with the values the tool observed:

```json
{"api":"https://api.github.com","project":"12","item":"PVTI_...","column_before":"Todo","moved_to":"In Progress","column_after":"In Progress","has_comment_before":false,"has_comment_after":true,"restored_to":"Todo","column_final":"Todo","marker":"board-smoke-20261211T101500Z"}
```

| Field | Meaning |
| --- | --- |
| `api` | API base the tool used. |
| `project`, `item` | The project number and item id from the environment. |
| `column_before` | Column observed at step 2. Empty if step 2 did not run. |
| `moved_to` | Column requested at step 3. |
| `column_after` | Column observed at step 4. |
| `has_comment_before` | Whether the card had any comment at step 2. |
| `has_comment_after` | Whether the card had any comment at step 6. |
| `restored_to` | Column requested for the restore; `none` when the card was left in place; empty when it had no column to return to. |
| `column_final` | Column observed by the last read. |
| `marker` | String the comment carries. |

A failure still prints the object, with the fields the run reached; everything
after the failed step stays empty. The reason goes to stderr and names the
step, for example `step 3/7 move to "In Progress": board: column not found on
the board: "In Progress"`.

### What to paste back

Paste the JSON line from stdout, the project URL, and, if the run failed, the
stderr line that names the step. The tool never prints the token, the private
key, or any part of either, so a straight copy is safe. Do not paste the PEM or
the token itself.

For a passing run, `column_after` should equal `moved_to`, `has_comment_after`
should be `true`, and `column_final` should equal `restored_to` unless the
restore was skipped.

### Failure meanings

| Message | Meaning | What to do |
| --- | --- | --- |
| `step 1/7 credentials: github app: exchange installation token: 401` | The App id and private key do not match. | Regenerate the key and re-download it. A 404 here usually means the installation id is wrong or the App is not installed. |
| `step 1/7 credentials: read SMOKE_PRIVATE_KEY_FILE` | The PEM path is wrong or unreadable. | Fix the path; the file needs no passphrase. |
| `step 2/7 read: board: item not found` | The item id belongs to another project, the item was deleted, or the credential cannot see it. An App that cannot see project items looks exactly like this. | Re-check the id with `gh` and a token. If the token sees the item and the App does not, use `SMOKE_TOKEN`. |
| `step 2/7 read: github: HTTP 403` | The token lacks project read, or the installation lost access to the project. | Grant Projects read and write to the App, or reinstall it. |
| `step 3/7 move to "...": board: column not found on the board` | No `Status` option has that exact name, the name is duplicated, or the project has no single-select `Status` field. | Compare with `gh project field-list`. The card is unchanged, so this failure is safe to repeat. |
| `step 3/7 move ...: github: HTTP 403` | The credential can read but not write projects. | Install with Projects read and write, or add the project write role. |
| `step 4/7 read after move: column is "..."` | GitHub accepted the mutation but the read did not show it. | Record it as the finding; do not assume the card moved. |
| `step 5/7 comment: board: item not found` or `has no commentable content` | The card is a draft issue, or the token cannot see the issue or pull request behind it. | Use an issue or pull request card, and let the App cover that repository with Issues read and write. |
| `step 6/7 read after comment: card reports no comment` | The comment was confirmed once by the adapter and is not visible on the next read. | Record it; it is a read-after-write finding about the project's visibility. |
| `step 7/7 restore to "...": board: column not found` | The restore column name is wrong. | The card stays in `SMOKE_COLUMN`; move it back by hand or re-run with `SMOKE_RESTORE_COLUMN=<original>`. |

After a failure between steps 3 and 7, check where the card is. A failure
leaves it wherever the board says it is; the tool does not revert it. An
earlier partial run can also have left the smoke comment on the card, which is
harmless: the marker stops a re-run from posting the same comment twice when
the comment is among the card's first 100.

### Relation to the automated acceptance

Check 7 of `scripts/acceptance/run-slice.sh` drives real runs through the host
control plane, the workflow, and the adapter against `cmd/board-stub`. It
proves the platform's path: workspace resolution, column choice, the move, the
comment, and the read-backs. This check replaces the stub with GitHub and
nothing else, so a difference between the two is GitHub's semantics, not the
workflow's.

## Draft issues cannot be commented on

A GitHub Projects *draft issue* is a card that exists only on the project. It
has a title and a body but no issue in any repository. GitHub's `addComment`
takes the id of an issue or a pull request, and a draft issue is neither, so
the platform cannot post on it.

A run whose `external_ref` names a draft issue is accepted at create and does
its work, but it cannot land: the handoff detects the card's type on the read it
already makes and refuses before the move, so the card stays where the board has
it. The run's `error` records `board_move_unconfirmed:` followed by the sentence
that names the cause and the workaround.

The workaround is a real issue: create the issue in the repository, add it to
the project, and name that item in `external_ref`. The refusal happens at
handoff, not at create, so the run still spends its budget first.

## Limits

- **GitHub records no audit entry for a project item edit.** The platform's own
  run `error` and evidence records are the audit for who moved a card.
- **GitHub's filter escaping is unobserved.** This adapter reads by item id and
  does not filter; a future lookup that filters on a field value has to settle
  it first.
- **A board is routed only when its workspace publishes a squad.** The inbound
  route table maps (provider, project number) to the workspace whose squad owns
  the board. A workspace with a `board:` block but no `squad.yaml` contributes
  no route, so its deliveries are verified, recorded, and ignored as unrouted
  (`202`). The index is loaded at start and rebuilt on the factory sync
  cadence; a failed reload keeps the routes that already worked.
- **A reused connection to GitHub can fail once.** Go's default transport keeps
  an idle connection for 90 seconds while GitHub's edge closes earlier, so a
  mutation can fail as a transport error. It is retryable, and both `Move` and
  `Comment` re-read before acting, so a retry cannot move a card twice or post
  its comment twice; if retries run out, the run records
  `board_move_unconfirmed:`.
- **PR feedback has no queue, automatic redelivery, or approval path.** An
  unavailable PR state or refused start stops the update without consuming the
  head; a later delivery can retry. The edge receives no automatic
  GitHub redelivery, and a manual redelivery with the same delivery id is
  acknowledged without side effects. Follow-ups never mark a PR ready, approve,
  merge, or dismiss a review. The App must subscribe to `check_run` with
  `Checks: read` and `Issues: write` for the marked PR comments. The wrapper
  changes are in the published `0.8.0` coding-harness image.
- **The move and the comment are not atomic** and a retried comment can
  duplicate. The run id in the body is the marker a reader uses to recognise
  the duplicate.
- **One project per workspace.**
- **GitHub's check-run and review feedback is only as current as the webhook
  delivery.** No live linked-run rejection, lesson publication turn, or
  PR-feedback auto-fix has been captured; signed synthetic deliveries cover
  them in acceptance checks 16 and 26, while live App-signed
  `projects_v2_item`, `issue_comment`, `pull_request.opened`, and unlinked
  `pull_request_review.submitted` deliveries were accepted through the stable
  edge.

## The App credential question

The per-workspace board Secret accepts either an App installation or a static
token. The App path is settled: with `issues: write`,
`repository_projects: write`, and `organization_projects: write`, an App
installation can read and write a project, and a workspace board Secret
carrying `app_id`, `installation_id`, `private_key`, `webhook_secret` (no
`token`) works end to end. The static token remains a supported fallback but is
not the recommended shape for a workspace that owns human gates: with a static
token the platform's own move appears as the token owner, so a gate is only as
strong as the credential's distinctness.

The unified App route uses one platform-level secret (`GITHUB_WEBHOOK_SECRET`)
for board, pull, and `check_run` events; the dedicated pull route keeps a
separate `GITHUB_PULL_WEBHOOK_SECRET`; both exclude token-board logins from
human-reviewer checks through `GITHUB_BOARD_LOGINS`. The per-workspace board
Secret's `webhook_secret` is part of the App key shape but is not read by the
shipped inbound routes; the helper enforces that it equals
`githubWebhookSecret`. The outbound adapter is unaffected either way: the
credential is a Secret field, not a second code path.

## What stays unbuilt

- **No labels or properties, Jira or Linear, or card-body startup.** Board and
  pull-request deliveries never read a card body to start work: a board delivery
  starts work only by moving a card among the columns of a workspace squad's
  configured stages, pull deliveries record rejection signals and (on the
  unified route) bounded feedback follow-ups, and signed comment deliveries only
  record command answers. Labels, properties, Jira and Linear are not adapted.
- **No Slack notifications, questions, or approval buttons.**
- **Persistent compute is not built.** Card claims and fencing are durable in
  Postgres, but `compute.mode: persistent` is refused; the catalogue carries a
  digest-pinned verify bundle and check 25 exercises the live verify pod.
- **No card creation or id field from the outbound half.** The outbound half
  creates child cards when a squad opts into children, but does not create the
  parent card and does not write the run id onto a card as a field; the comment
  and run metadata are the link in this direction.
- **No artifacts attachment.** Run output is carried in the handoff comment
  from the pod log; there is no object store or attachment path.
