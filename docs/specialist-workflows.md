# Specialist workflows

A workspace can declare bounded, team-owned specialist workflows and trigger
them when a card enters or parks at a squad column. A specialist workflow runs
one or more read-only verify agents on the card's linked pull request head,
stores one fail-closed result, optionally comments on the card and pull
request, and adds the result to review-gate evidence. It never moves a card,
approves a gate or starts a coding run.

See [team configuration](team-config.md#specialist-workflows-workflows) for the
file format and validation rules, and
[the implementation plan](plans/specialist-workflows.md) for the remaining
phases (blocking workflow stages and PR-event/scheduled triggers).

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

`triggers` currently supports advisory column triggers only: when a card enters
or parks at the named column, the workflow starts once per stage and attempt.
`mode` is `advisory` (the default).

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
- Review-gate evidence includes the latest stored result per workflow for the
  linked pull request, marks older-head results stale, and fails the advisory
  evidence verdict on a non-stale specialist failure.
- A periodic reconciler re-signals stored results older than the sweep whose
  card receipt (`specialist_result:<id>` ledger entry) is missing, healing a
  dropped card signal.

## Ledger and API

`GET /v1/decisions?card=...` (and `factoryctl ledger --card ...`) shows:

- `specialist_started`: advisory workflow started for a stage/attempt.
- `specialist_skipped`: no linked implementing run/head target was available.
- `specialist_result` (`specialist_stored:<id>`): the workflow stored a
  result and its summary.
- `specialist_result` (`specialist_result:<id>`): the card recorded the result
  and whether it posted a card comment.

## Limits in this slice

- Only advisory column triggers exist; blocking stages (`action: workflow`),
  PR-event triggers, scheduled triggers and per-workflow run counts/spend
  reporting are not built yet.
- A stored result has no public read route yet; the ledger and gate evidence
  expose its summary and outcome.
