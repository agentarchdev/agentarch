# Squad configuration

A workspace's `squad.yaml` says who acts on a card and what a leader's plan may
turn into. It is one file per workspace folder, next to `factory.yaml`:

```text
factory/<workspace>/
  factory.yaml        # runtime, model, board, run policy
  squad.yaml          # roster, stages, limits, children
  agents/<agent>.yaml
```

A workspace without `squad.yaml` has no squad, and no column starts work.

## The file

```yaml
leader: agent-lead
members:
  - role: writer
    agent: agent-dev
stages:
  - column: Todo
    action: leader
    priority: 5
  - column: In Progress
    action: agent
    role: writer
    priority: 20
    on_failure: Blocked
  - column: Blocked
    action: agent
    role: fixer
    priority: 30
    on_failure: In Progress
  - column: Review
    action: human
    approvers:
      - octocat
    priority: 40
  - column: Security
    action: workflow
    workflow: security-review     # or workflows: [security-review, qa-review]
    priority: 35
    on_success: Review
    on_failure: Blocked
limits:
  max_concurrency: 2
  max_children: 4
  budget_usd: 1.00
  max_attempts: 3
  human_timeout_seconds: 86400
children:
  enabled: true
```

A `workflow` stage names one definition with `workflow:` (or up to four with
`workflows:`) from the workspace's `workflows/` folder and takes no `role`; the
card waits for every bound workflow result, then routes once to `on_success`
when all pass or `on_failure` on any failure. `leader` and every
`members[].agent` must name an agent defined in the same workspace's `agents/`
folder. The loader refuses a squad that names an agent it
cannot find, a stage whose role no member plays, or a duplicate role or column.

## Stages

Each column names exactly one actor:

| `action` | What the card does |
|---|---|
| `leader` | runs one leader turn, which may produce a plan |
| `agent` | starts one run for the stage's `role` |
| `verify` | starts one read-only verification run for the stage's `role` |
| `workflow` | starts one or more blocking specialist workflows (`workflow:` or `workflows:`) and routes on their joined result |
| `human` | parks the card until a person moves it |
| `none` | does nothing with the column |

A column name is the board's, with one rule: it must not contain `/`. Every
per-attempt record is keyed `<column>/<attempt>`, so a column called
`Review/2` would be read as the second attempt of `Review`, and one of the two
would answer for the other's run. `squad.yaml` refuses such a name when it is
published, rather than letting a card find it at its first rework. This refusal
is new in this slice: a squad that published before with `/` in a column name
fails to publish until the column is renamed.

`approvers` names are compared without case, and a list that repeats a name
(`alice`, `Alice`) is refused when the file is published: the file said the same
thing twice, and the digest should say it once.

`priority` orders the stages a card could move to; `on_failure` names the column
a failed stage sends the card back to. Every edge must point at a configured
column, must name a stage that starts work (an `agent` or `leader` stage), and
the edges must not cycle. A `human` or `none` column has no run to fail, so it
cannot declare an edge of its own and an edge cannot point at one: the card
would land somewhere with nothing to pick it up.

## Limits

`limits` bounds one card: `max_concurrency` and `max_children` bound live work,
`budget_usd` bounds the whole card (leader turns plus every child), `max_depth`
bounds nesting, and `max_attempts` bounds rework. A zero limit means the
workspace declares none, except `max_attempts`, which defaults to 3 and cannot
exceed 8: a card that has been sent back twice needs a person to read it, not a
third round trip.

## Human gates

A stage with `action: human` parks the card. Moving a card into that column
starts nothing: the card records the park and posts one comment naming who can
let it through. The move *out* is the approval.

The park comment also carries a bounded review-evidence block assembled from
the card's latest linked pull request, verify run and pinned required checks:
the verification result and bounded findings, required-check readiness, a
redacted bounded diff summary (at most 2,000 characters, with a details block),
and an evidence verdict (`pass`, `fail` or `unknown`). The evidence route is
advisory: `pass` names the advance option(s), `fail` names the rework option(s),
and `unknown` asks for manual review; the person's move out of the gate remains
the only approval. The approval decision records the evidence verdict and the
route it took. A succeed verify handoff routes to its failure/rework column
rather than the review gate when its verification result is not `pass` or a
required check is not ready. Cards recorded before this evidence block existed
replay their old park comment unchanged.

| Sender | Accepted when |
|---|---|
| a person on `approvers` | always |
| a person, with `approvers` empty | always: an empty list means any person with write access to the board |
| a person not listed | never; the card stays parked and says so |
| a bot, an `Organization`, a `Mannequin` | only when `approvers` names it (for example `dependabot[bot]`) |
| any of the above with no `approvers` | never, unless it is a person |
| no sender, or a sender whose type the delivery omits | never: the platform cannot say who moved the card, so the card parks and asks |

"Person" is the provider's own answer, `sender.type` = `User`; nothing else is
read as one. A login is not evidence on its own: every automation that writes
through a token has one, and so does this platform (see below). A login ending
in `[bot]` is a bot whatever type arrived with it. An empty `approvers` list is
deliberately not "any sender": an account that crosses a gate by default is not
a gate.

The gate judges the move, not the park. A delivery that leaves a human column is
checked against that column's approvers whether or not the card recorded the
park: a park delivery the hook dropped, and a card the platform first saw already
sitting in a human column, are judged by the column the card itself records. A
refused move on one of those records the park it found and asks, so the board and
the card agree about where the card is waiting.

A refused move posts one comment and changes nothing else. The card is not moved
back, because a board write on an unverified decision is the thing the gate
exists to prevent, and an unapproved move may be a mistake or a revert someone
meant. A delivery whose `from` is not the parked column is refused the same way:
the card is waiting for the gate column to be left, not for any delivery to
arrive.

### A card recorded before this slice

A card whose history was recorded before the gate existed is gated from its
next delivery. The version question is asked once per delivery: a delivery the
history already holds was answered by the old code and keeps the branch that
history recorded - a human column recorded the stage, started nothing and said
nothing, and the move out was an ordinary delivery - while a delivery that
arrives now gets the gate: a move out of a human column is checked against that
column's approvers, and a move into one parks the card and names them.

Why per delivery: the old history already holds a delivery into a human column
with no comment after it, and a gate answering that same delivery would post a
park comment the replay cannot find. The workflow would fail with a
non-determinism error and the card would wedge with no way forward. The
per-delivery version marker is what lets the recorded deliveries replay exactly
as they were recorded while a delivery no history holds yet is judged.
Replaying `internal/cardworkflow/testdata/pre-slice-human-history.json` - a
pre-slice capture of a card that entered and left a human column - is part of
the test suite for that reason.

So a card sitting at a human column when the slice lands is gated on its next
move out, which is the migration row: a card whose `Stage` is a human column but
has no `Gate` is read as parked. Its next handoff also writes the decision into
the carried state, and from that execution on the gate is the bit every new
card carries. A card that never moves again is not judged by anything.

`limits.human_timeout_seconds` arms one reminder. The reminder is a status line
in the card's comment thread: it never advances the card, never records an
approval, and never starts anything. A squad that declares no timeout waits
quietly. `limits.human_escalation_seconds` optionally arms a second bounded
reminder (must be greater than `human_timeout_seconds` and at most 30 days)
whose comment names the stage's `escalation` contacts (or approvers when none
are listed); it also never advances the card or counts as an approval.

A human stage may set `reviewers: members` or `reviewers: codeowners` (with
optional `reviewer_paths`, default `*`) to choose and name an advisory reviewer
in the park comment. Assignment is deterministic and never changes the gate:
`approvers` still decides every move out, so an assigned reviewer or bot that
the approvers do not allow is refused like any other sender.

When the approval is accepted, the person who made it is recorded as
`approved_by` on the run the approval starts, and the card's `card` query keeps
the decision log.

### Telling the platform's move from a person's move

The platform moves cards too, and it does it with the workspace's board
credential. In a workspace using a static token that credential belongs to a
person's account, so the board reports the platform's move as
`actor_type: User` under that login: the board alone cannot tell a person's move
from the platform's, and neither can the gate.

What makes that safe is that, within one pinned snapshot, the platform's own
move never crosses a gate:

- The board movers in the platform are the run handoff and the card workflow's
  fenced completion write for a blocking `action: workflow` stage. The
  completion write reads the item first, moves only while the card is still in
  the workflow column, confirms the move by read-back, and posts one
  marker-deduped summary comment; it never moves a card out of a human stage
  column.
- The handoff never moves a card out of a human stage column. Every run carries
  the workspace's human columns, pinned at create - a run a card started, a
  public create through the run API, and a child run - and a card sitting at a
  human column is left where it is, whether or not the run carries a started
  column. A run never starts in a human column either, because a human stage
  parks the card instead of starting work.
- For a run a card started, the handoff moves a card only while the card is
  still in the column the run started in. A card a person moved is left where
  the person put it, whatever column that is, and the comment says which column
  that was. This holds in every workspace that serves a card stage, not only in
  workspaces with human stages: before this slice the run's landing column won
  a person's mid-run move, and now the person's column does.

Both ends of that snapshot are pinned, at different moments: a run takes the
workspace's human columns when it is created, and a card takes the squad - and
so which columns are human stages - when its workflow starts. A squad
republished to add or rename a human column while an older run is live leaves
that run without the new column. The exposure is narrow: it takes a run with no
started column (a public create through the run API, or a child run) created
before the republish, a card that started after it and parked at the new
column, and the older run's handoff running while the card sits there. On a
token workspace that move arrives as the token's owner. A run a card started is
not exposed this way: its started-column guard leaves any card a person moved,
whatever column, so a card parked at a new human column is left where it is.
Pinning both sides at create and start is what keeps a merge from changing
where a live run may move a card; this cross-republish window is its cost.

A person can read those facts off the card: the platform's move arrives with a
comment on the card naming the run, its status and the column it moved the card
to; a move the platform declined says "the run moved nothing" and says why -
the column a person used, or the human stage the card sits at; and a card that
left the column its run started in has a comment from that run saying so.
Anything else that moves a card is someone's own action on the board.

The limit that follows: where the workspace's board credential is a person's
token, the account a gate records is that person. A gate is then only as strong
as the distinctness of the credentials - anyone who can use that token can move
a card out of a gate and be recorded as the token's owner. A workspace that owns
human gates should give the platform its own App credential ("the App credential
question" in `docs/board-integration.md`), so a person's approval and the
platform's move are different accounts and both can be read off the board. The
platform does not require it: a token workspace gets a gate that still refuses
bots, unknown senders and unlisted people, and it records the token's owner.
For the pull-request lesson hook, the same token-owned board account appears as
GitHub type `User`; configure its login in `GITHUB_BOARD_LOGINS` (chart value
`githubBoardLogins`) so it is never accepted as a human reviewer. When the list
is unset, the hook cannot distinguish that account from a person.

### What the gate does not do

- It does not read approvals recorded on the run. The run API can report a
  `waiting_for_approval` window with its own approver, and that is separate: a
  card gate is decided only by the board move that leaves the gate column.
- It does not reopen a closed claim. A card whose workflow has ended is not
  restarted by a later move, and the gate does not change that.
- It does not rework a child card. A child's run ending badly is reported to the
  parent's children ledger; attempts and gates apply to the card the board
  carries.

## Rework and attempts

A card's *attempt* is one round of work: 1 for the first, one more for every
accepted rework. The card carries it in its state, so a rework starts fresh
runs, leader turns and children without colliding with the work it replaces.
Run keys and leader-turn keys become `<column>/<attempt>` from the second attempt
on, and a child's marker becomes `<claim>/<attempt>/<key>` the same way. The
first attempt keeps the bare `<column>` key and the `<claim>/<key>` marker, which
is the shape every card and issue created before this existed already has, so
those still resolve and a retried first start replays the run it made. A record
written before attempts reads as attempt 1; nothing is rewritten.

A run's failure lands the card on its stage's effective failure column: the
stage's `on_failure` when it names one, and the workspace's `failure_column`
otherwise. A verify run that succeeded but reports a non-`pass` result or
not-ready required checks uses that same failure/rework route, with an
evidence-routing line on the card comment. The card passes the column it will classify the run's outcome against
in the request that starts the run, and the run pins that value instead of
resolving it from the snapshot it is created with. So a squad published between
the card's first delivery and the run's create cannot make the card and the run
read different failure columns: they pin one value, at one moment, and both
carry it. A create that no card asked for - the public run API - pins the stage's
value from the snapshot it resolves.

The delivery that follows a stage is classified as data, in this order:

1. **The failure edge.** A move from a stage to that stage's failure column is a
   failure rework, even when the target stage has not run this attempt.
2. **A stage this attempt already ran.** A move back to a stage whose run or
   leader turn this attempt already started is a rejection: a person sent the
   work back.
3. **Anything else** advances the card into the target stage.

Either rework bumps the attempt and starts the target stage under the new one.
Before starting, the card resolves its newest linked pull request from the
claim's pull-request links. An open same-repository pull request is reused:
the next attempt is a follow-up on the same `agentarch/run-*` branch and pull
request, keeping the PR, commit history, and review thread together, and the
run carries the latest human review/comment text plus the previous failure or
verification findings into `task.md` as bounded untrusted **Review feedback**.
A merged linked pull request does not start another run: the card is failed on
the board with a marked comment whose reason is `PR was merged`, records a
`card_failed` ledger entry, and starts nothing. A closed or absent pull request
falls back to a fresh run with the same feedback text.

For a human rejection from a gate column, the reason is read best-effort from
the latest human review or comment on the linked pull request; when no written
reason exists the next run still names the reviewer and columns, and the lesson
loop posts its one reasonless opt-in comment instead of inventing a reason. A
board rejection also writes a `board_review` rejection signal (trigger
`board_rework`) and starts `LessonWorkflow`. An independent verify failure
writes a `verify` rejection signal (trigger `verify_failed`) against the
implementing run and starts the same lesson workflow; a failed verify still
lands on the failure column and starts its rework attempt under the same rules.

At `limits.max_attempts` the card refuses before any side effect: nothing
starts, the run that asked for the rework has already been paid for, one comment
says which stage and cap stopped it, and the card records `ReworkStop`. A card
that stopped does not rework again: a later delivery that would be a rework
starts nothing and says nothing new. It can still advance: a person who moves
the card on to a stage this attempt has not run gets that stage's run, because
moving forward is a person's decision rather than another round trip.

The cap is pinned on the card when it starts, with the squad it was started
with, so raising `limits.max_attempts` in `squad.yaml` does not lift it for a
card that is already running. The way out for a stopped card is the one above:
a person moves it on.

### The card reads its outcome from the board, not from the run store

A child card's outcome is different: the card starts each child run, keeps its
id in the children ledger, and reads that run's status from the run store
(`children.go`, the ledger's `runs` entry). It knows how a child ended without
asking the board.

A card's own stage run is not like that. The card starts the run and stops
watching; the run's handoff moves the card, and the delivery that move produces
is normally what advances the card. Nothing in the card workflow polls the run
it started.

A separate periodic reconciler in the control plane heals the common case where
that delivery never arrives (for example a webhook outage, a misconfigured
filter, or a dropped platform-actor delivery). Every 30 seconds it scans
terminal card stage runs updated in the last 24 hours, queries the card
workflow state, and signals `EventReconcile` only when the run still owns the
card's current stage and attempt. The card converts that signal into the same
success or failure column move the delivery would have carried, including
normal classification, rework, and cap handling; the signal uses a deterministic
delivery id so a repeated sweep is a no-op. A run whose age at reconciliation is
at least five minutes is logged as a stale card run. The reconciler never
synthesizes a human gate move: an approval requires the sender identity from a
real delivery, so a dropped approval delivery still leaves the card parked even
though the board moved it. A missed delivery outside the lookback window also
still waits for a person to move the card.

The delivery is also the board's *report* of a move, not the move itself: the
card never writes the column a delivery names, so an arrival it has to record
it records only in its own state. That is why an acceptance check asserts the
board's column after a refusal, not the column the refused delivery named.

## Pull-request feedback

A verified failing `check_run`, a human changes-requested review on the
unified App route, or the periodic conflict detector reporting a conflicted or
behind-base linked pull request signals the card as a non-column `pr_feedback`
event. It is
handled before the column and gate logic, never changes the card's stage, gate,
approvals, or human rework attempt, and never adds a run to the stage-run map.
The card validates the linked open pull request, its same-repository head/base
repositories, current head, and card-owned `claim_pull_requests` link (branch
and original run must match) with a read-only client, deduplicates durably per
`(repository, pull request, head SHA)`, and starts at most one follow-up
coding run per update on the same `agentarch/run-*` branch and pull request.
A started follow-up and terminal skips (closed, stale, cap) consume the
head; transient skips (busy, unavailable, refused start) leave it retryable. A
merged pull request fails the card with reason `PR was merged` and no follow-up
run is started. A separate durable per-card cap of three automatic follow-ups
applies regardless of `limits.max_attempts`; closed, stale, unavailable,
capped, busy, refused, no-change, failed, canceled, timed-out,
budget-exhausted, and workflow-error updates are recorded as skips or stops
with one marked card comment and one marked PR comment, and nothing is queued
or polled. The card
settles each started follow-up record to `succeeded` or `stopped` when its run
ends. The follow-up reuses the linked
original run's role and agent (falling back to the current stage policy, then
the first squad member), must resolve to a `kind: coding` agent, and preserves
the card's attempt while leaving its own `stage` empty. Feedback is untrusted
text for the wrapper; it cannot change the repository, branch, token, or
permissions.

## Children

`children.enabled` decides whether the tasks in a leader plan become child
cards and runs. **It defaults to false.** With children off, the plan stays in
the card's workflow state and in the card comment: no issue is created, no
project item is added, and no run starts. That is the shipped default, so
publishing a squad never creates cards on a board nobody expected.

With children on, each task gets a child issue under the parent's project, a
`Child-Key` marker, and one run for its role, bounded by the card's budget:

- A task starts only when the tasks it depends on have succeeded, a child slot
  is free, and the card's remaining budget covers it. A task that can never
  start — a failed dependency, a role no member plays, a budget the card cannot
  meet — is recorded as blocked with a sentence that says which.
- A child ends when its run ends. Its reservation is charged to the card then,
  once: the charge is the reservation, not a re-measurement of what the run
  spent, so it can never exceed the card's cap.
- A child that ends without a run — blocked by a failed dependency, dropped from
  the plan, or started without one — releases its reservation. Whatever ends a
  child charges or releases, so no reservation outlives the work it reserved.
- A child whose run has not ended keeps its reservation. The card's child record
  names the run and the call that settles it:
  `POST /v1/runs/<id>/cancel`. Cancelling terminates the run, the next poll
  charges the child, and the card moves on. A card holding a child therefore
  shows which run it waits on instead of hiding a reservation. A run the
  platform cannot read is held the same way, never released on an unknown.
- A record that names a run is settled by reading that run, whatever status the
  record carries: the run is the only thing that says whether its money was
  spent. A record read as live is marked running, so no second run starts for
  the same task; one read as gone is released only then.
- A start the platform refuses, or one that fails with the key still empty,
  returns the reservation and is retried on the card's poll timer up to a small
  attempt cap. Nothing is charged for a run that was never written.
- A start that did not answer is settled by its idempotency key: a run under the
  key is adopted, a key that is empty is the case above, and a key that cannot be
  read is not an absence. An adopted run, and a start that kept hitting an
  unreadable key, keep their reservation for a person and say so in the record,
  with the run and the key named. The record then promises no call: whether a
  workflow owns the run is exactly what nobody knows.
- A kept run is released only when the start was rejected before the cluster
  could accept it, which is the one case that proves no workflow exists. A start
  that timed out or lost its response keeps the reservation, because the cluster
  may have accepted it: the record holds, names the run and the key, and says a
  person must reconcile it. When the release applies it says so: nothing can
  spend the money and the run's key was not revoked, so the record remains.

The card's `card` query returns the children ledger — each child's status, run
id and note — so a held child can be found without reading logs. The run API's
cancel endpoint is in [run-api.md](run-api.md).
