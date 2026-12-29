# Specialist workflows

A workspace can declare bounded, team-owned specialist workflows and trigger
them from a squad column, either as an advisory column trigger or as a blocking
`action: workflow` stage. A specialist workflow runs one or more read-only
verify agents on the card's linked pull request head, stores one fail-closed
result, optionally comments on the card and pull request, and adds the result
to review-gate evidence. A specialist workflow itself never moves a card,
approves a gate or starts a coding run; a blocking stage routes the card
through the card workflow's own fenced completion write.

See [team configuration](team-config.md#specialist-workflows-workflows) for the
file format and validation rules, and
[the implementation plan](plans/specialist-workflows.md) for the design
history.

## Configuration

`factory/<workspace>/workflows/<name>.yaml`:

```yaml
name: security-review
description: Security review of the linked pull request head.
agents:
  - agent-security
limits:
  timeout_seconds: 900
  budget_usd: 0.50
outputs:
  card_comment: true
  pr_comment: true
  gate_evidence: true
triggers:
  - on: column
    column: Review
    mode: advisory
```

`agents` binds one to four unique `kind: verify` agents from the workspace.
`limits.budget_usd` bounds the whole workflow and is split equally across its
bound agents. `outputs` controls the card comment, linked PR comment and gate
evidence; the result itself is always stored.

`triggers` supports advisory column triggers: when a card enters or parks at
the named column, the workflow starts once per stage and attempt. `mode` is
`advisory` (the default). A pull-request trigger has no card requirement:

```yaml
triggers:
  - on: pull_request
    actions: [opened, synchronize]   # default; reopened/ready_for_review allowed
```

The unified App hook matches the delivery's repository against the workspace
repository allow-list, requires a same-repository head (forks are skipped), and
starts each matching workflow once per repository, pull request, head commit
and action. Results are cardless (`card_key` empty), linked to the repository,
pull request and head commit, posted to the PR when `outputs.pr_comment` is on,
and included in gate evidence for a linked card at that head.

An on-request start is declared with `on: manual`:

```yaml
triggers:
  - on: manual
```

`POST /v1/specialist-workflows/runs` (user bearer) with workspace, workflow,
repository, pull_request_number, head_sha and optional branch/base_sha/
pull_request_url starts the same cardless workflow once per repository, pull
request, head and `manual` action, provided the repository is allow-listed for
the workspace and the workflow declares the manual trigger.

A squad stage can instead run one or more workflows as a blocking stage:

```yaml
# factory/<workspace>/squad.yaml
stages:
  - column: Security
    action: workflow
    workflow: security-review      # or workflows: [security-review, qa-review]
    priority: 25
    on_success: Review
    on_failure: Blocked
```

`workflow` names one workflow; `workflows` names up to four whose results join
before the stage routes. Use one form or the other, not both. Each named
workflow must exist under `workflows/` in the same workspace. A workflow stage
takes no `role`.

## Behaviour

- The card pins the workspace's workflow definitions from its snapshot at
  start, so a publish during the card's life does not change what an advisory
  trigger starts.
- Trigger start is fenced by the card claim and deduplicated per
  stage/attempt/workflow. A card with no implementing run and linked pull
  request head records `specialist_skipped` and starts nothing.
- Each bound agent runs as a normal standalone read-only verify run on the
  pinned target run, commit and pull request. These analysis runs carry no card
  `external_ref`, so they never hand off or move a card, and they do not emit
  rejection or lesson signals for the implementing run.
- One workflow result contains one bounded step per agent using the verifier's
  `rubric: v1` shape (review, findings, checked_and_fine, not_sure, truncated).
  Any non-pass, uncertain, truncated or malformed step makes the aggregate
  result `fail`; a failed or non-succeeded analysis run also fails closed.
- Results are stored in Postgres (`workflow_results`, migration `0010`) and
  appended to the decision ledger. Runtime Postgres access is append-only.
- If `outputs.card_comment` is on, the card workflow posts one marker-deduped
  comment with a claim fence. If `outputs.pr_comment` is on, the specialist
  workflow posts one marker-deduped PR comment with read-back.
- If `outputs.request_rework` is on and a failed result belongs to a card with
  a linked `agentarch/run-*` pull request and implementing run, the card
  delivers the bounded result summary through the existing PR-feedback path:
  same per-card cap, per-head dedupe, branch fast-forward rules, closed/merged
  stops and rework rails apply. Blocking workflow stages route failures through
  their normal stage failure/rework path instead, and cardless results without
  a linked card do not start a coding run.
- Review-gate evidence includes the latest stored result per workflow for the
  linked pull request, marks older-head results stale, and fails the advisory
  evidence verdict on a non-stale specialist failure.
- A periodic reconciler re-signals stored results older than the sweep whose
  card receipt (`specialist_result:<id>` ledger entry) is missing, healing a
  dropped card signal.

## Blocking workflow stage

- When a card enters a stage with `action: workflow`, the card workflow resolves
  the implementing run and linked pull request head once, then starts every
  bound workflow with trigger key `stage:<stage>` (and `stage:<stage>/<attempt>`
  on rework attempts).
- The card waits until every bound workflow has a stored result. One non-pass
  result fails the stage; all pass advances it. Advisory triggers on the same
  column can still run independently.
- When all results are in, the card workflow performs the governed completion
  write: a claim-fenced board `Move` to the stage's `on_success`/`on_failure`
  column (falling back to the workspace success/failure columns) with read-back,
  plus one marker-deduped summary comment. If a person already moved the card
  out of the workflow column, the card is kept where the person put it.
- The card then applies the move locally as a completed stage delivery, so the
  destination stage, human gate or rework starts even if the board webhook for
  the move is dropped. The later real delivery is a no-op. Failure routing uses
  the normal rework attempt bump, comments and `limits.max_attempts` cap, and a
  workflow stage counts as run for classification on return.
- A stage with no linked implementing run/head records `specialist_skipped` and
  posts one refusal comment; a stage with no configured destination comment
  also records `specialist_skipped` and does not move the card.

## Scheduled runs

A workflow can run on a deterministic schedule for a repository ref:

```yaml
triggers:
  - on: schedule
    every: 24h
    repository: owner/repo
    ref: main
```

`every` must be a duration between `1h` and `168h`; `ref` defaults to `main`.
The worker scheduler checks due slots every minute, requires the repository to
be in the workspace allow-list, resolves the ref head commit with the
workspace's read-only App token, and starts one cardless workflow per
workspace/workflow/repository/ref/time slot. The stored result carries the
repository, head commit and slot trigger key; with no pull request the PR
comment output is skipped.

## Reading results

`GET /v1/specialist-results?card=<card-key>&limit=<1..200>` (user bearer)
returns the card's stored results newest first, including the bounded rubric
per step. Cardless results are read with
`?repository=owner/repo&pull_request=<n>&head=<sha>` (filters are mutually
exclusive with `card`). Recent results across cards and pull requests use
`?recent=true&workspace=<id>&since=<RFC 3339>&limit=<1..200>`; omitting `since`
uses the last seven days and `since` or `workspace` alone implies the recent
view. Results are stored when the workflow finishes, so in-flight specialist
work is visible through its run records, not as a partial result. They are also
visible through the decision ledger
(`/v1/decisions?pull_request=owner/repo#n`), gate evidence and the factory
report. The factory report (`GET /v1/reports/factory`) also carries a `specialists`
section with total/passed/failed/pass_rate, recorded spend, unknown-spend count
and per-workflow counts, pass rates, spend (`spend_usd`) and whether all step
runs reported known spend (`spend_known`). Spend joins the result's step run
ids with `run_spend_recorded` ledger rows; unknown spend is never estimated.
`factoryctl stats` prints the same summary and Prometheus exposes only
aggregate specialist metrics and spend. `factoryctl specialist-results` reads
the result route for `--card`, `--repository/--pull-request/--head`, or
`--recent` with optional `--workspace` and `--since`, with `--url` and
`--token-env`. The read-only MCP endpoint (see [MCP endpoint](mcp.md)) exposes
the same reads as `list_specialist_results`.

## Ledger and API

`GET /v1/decisions?card=...` (and `factoryctl ledger --card ...`) shows:

- `specialist_started`: an advisory or blocking workflow started for a
  stage/attempt.
- `specialist_skipped`: no linked implementing run/head target was available,
  a blocking workflow stage completed after the card left its column, or a
  stage had no destination column.
- `specialist_result` (`specialist_stored:<id>`): the workflow stored a
  result and its summary.
- `specialist_result` (`specialist_result:<id>`): the card recorded the result
  and whether it posted a card comment.
- `specialist_stage_completed`: a blocking workflow stage settled and routed
  the card (outcome lists column, attempt, aggregate outcome and target).

## Limits in this slice

- Advisory column triggers, blocking `action: workflow` stages, `pull_request`
  triggers, `on: manual` on-request starts, `on: schedule` interval triggers,
  optional carded rework requests and per-workflow spend reporting exist.
- A blocking stage's completion write uses the workspace board credential
  through the card workflow and confirms the move and comment by read-back; it
  never moves a card out of a human stage column.
