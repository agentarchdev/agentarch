# Specialist workflows

Status: in progress. Phases 1-4 and part of Phase 5 are implemented: results
read route, factory report specialist summary and PR-event triggers are done;
scheduled/on-request triggers, optional rework requests and per-workflow spend
reporting remain.

## Goal

Let a team publish bounded specialist workflows in its configuration repository
(a security review, a compliance scan, a QA pass) and trigger them without
changing the card workflow's code. A specialist workflow produces a durable,
bounded result, comments on the card and/or its linked pull request, and feeds
gate evidence. It never moves a column, approves a gate or starts a coding run.

## Invariants

- The card workflow remains the only owner of column moves, attempts, gates and
  caps. A blocking specialist stage routes through a governed completion write
  using the same claim fence, comment markers, read-back and ledger as the run
  handoff.
- Specialist analysis runs use the normal run path (Sandbox pod, run-scoped
  virtual key, egress allow-list, telemetry, budget), pinned to the target run,
  commit and pull request. Each step binds a `kind: verify` agent.
- Results are stored in Postgres and appended to the ledger under a system
  principal. Card and pull-request comments are bounded renderings of the stored
  result, never the source of truth. Result validation fails closed: unknown,
  uncertain or truncated findings are not a pass.
- Definitions and triggers travel in the immutable snapshot and are pinned at
  workflow start. Old snapshots, cards and histories keep their behavior; new
  workflow branches are gated with `workflow.GetVersion`.
- Workflows are a closed schema: agents, limits, outputs and triggers. No
  arbitrary graph, loops, conditionals or HTTP actions.

## Configuration

`factory/<workspace>/workflows/<name>.yaml`, team-owned, validated by the same
loader and CODEOWNERS flow as agents and `squad.yaml`:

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
```

Validation rules (Phase 1):

- `name` matches the file name, uses the platform name grammar, and is unique.
- `description` is optional and bounded to 1,024 bytes.
- `agents` holds 1-4 unique verify agents defined in the same workspace.
  Coding and shell agents are refused: a specialist workflow is read-only.
- `limits.timeout_seconds` and `limits.budget_usd` are required positive values
  within the deployment's platform ceilings.
- `outputs` enables at least one of `card_comment`, `pr_comment` or
  `gate_evidence`.

The workflow map is part of the snapshot digest only when the workspace
declares workflows, so untouched trees keep their existing version.

## Phases

### Phase 1 - Definitions and snapshot (done)

- `internal/factory/workflow.go`: strict `workflows/*.yaml` loader and
  validation; workspace entry allow-list includes `workflows/`.
- `Workspace.Workflows` and `Snapshot.Workflows`; canonical digest payload and
  snapshot ConfigMap data key `workflows`; K8s read-back decodes it.
- Unknown-key, unresolved-agent, wrong-kind, duplicate, bounds and digest tests.

### Phase 2 - Durable result record (done)

- New migration `0010_workflow_results.sql` and `internal/specialist` package:
  deterministic result id keyed by workspace, workflow name/version, trigger
  and trigger key, card/PR/head linkage, derived fail-closed status, bounded
  rubric-style result JSON, timestamp.
- Result schema is the bounded `rubric: v1` step shape (agent, run id, result,
  review, findings, checked_and_fine, not_sure, truncated); any non-pass,
  uncertain or truncated step aggregates to `fail`.
- Memory and Postgres stores with idempotent insert, conflict on differing
  content, card and PR-head listings; runtime role is append-only
  (SELECT, INSERT only).
- Deferred to Phase 3: ledger entry append from the workflow and an OpenAPI
  read route once there is an execution path that writes results.

### Phase 3 - Advisory column trigger (done)

- Workflow definitions carry `triggers:` (bounded, advisory column triggers
  validated against configured squad columns); board-route entries and card
  inputs pin the workspace's workflow definitions.
- Card workflow (new `workflow.GetVersion` branches) resolves triggers on column
  entry, starts a deterministic `SpecialistWorkflow` id through the fenced
  `SpecialistStarter` activity, records `specialist_started` /
  `specialist_skipped` decisions, and handles the specialist result event by
  posting one marked card comment and a `specialist_result` decision.
- `SpecialistWorkflow` (registered on the worker): runs each bound verify agent
  in parallel as an ordinary standalone read-only run (no card ExternalRef, so
  no handoff or card move), with an equal share of the workflow budget and no
  rejection/lesson signal, waits for terminal results, validates and stores one
  fail-closed result, appends the ledger entry, optionally posts the marked PR
  comment with read-back, and signals the card.
- Gate evidence (`CollectGateEvidence`) includes the latest specialist results
  for the linked pull request, marks stale-head results stale, contributes
  non-stale failures to the verdict, and renders a bounded summary.
- Result signal reconciler (`internal/specialistreconcile`): every 30s scans
  results from the last 24h, skips any with a `specialist_result:<id>` ledger
  receipt, and re-signals the rest (10m in-memory cooldown) through the same
  idempotent card event; migration `0011` indexes the lookback, and
  `ledger.Store.Has` checks the receipt.

### Phase 4 - Blocking workflow stage (done)

- `action: workflow` in `squad.yaml` with `workflow` or `workflows` (up to four,
  mutually exclusive, names validated against workspace workflows), no `role`,
  optional `on_success`/`on_failure`; workflow stages are also allowed as
  pull/intake destinations.
- Card workflow state tracks blocking stages and pending joins; on stage entry
  it resolves the linked target once, starts each bound workflow with trigger
  key `stage:<stage>/<attempt>`, and records starts/refusals in the ledger.
- Results join in card state; any non-pass fails the stage closed. The
  card workflow settles once through `CompleteSpecialistStage` (claim fenced,
  board read check, move with read-back, marker-deduped summary comment), keeps
  the card if a person already moved it, records `specialist_stage_completed`,
  and applies the move locally so the destination stage/gate/rework starts even
  without the board webhook; the later real delivery is a no-op.
- Existing attempt bump, rework comment, lesson/rejection hooks and attempt cap
  apply to a failed blocking stage; a workflow stage counts as run for rework
  classification.
- Tests cover config validation, pass routing, failure routing/attempt bump,
  multi-workflow join, and the person-moved keep path.

### Phase 5 - Broader triggers and reporting (partial)

Done:
- `GET /v1/specialist-results?card=...&limit=...` reads stored results for a
  card newest first, with OpenAPI path and schemas.
- Factory report `specialists` section: total, passed, failed, pass rate and
  per-workflow counts/pass rates from `workflow_results`; aggregate Prometheus
  metrics (`specialists_total`, `specialists_passed`, `specialists_failed`,
  `specialists_pass_rate`); docs updated.

Done since:
- PR-event triggers (`on: pull_request`, bounded actions opened/synchronize/
  reopened/ready_for_review, default opened/synchronize) validated in workflow
  definitions; unified App hook dispatches same-repository allow-listed PR
  deliveries to cardless deterministic specialist workflows; cardless run path
  allows no target run, stores repo/PR/head results, posts PR comments, and gate
  evidence falls back to `ListForHead` for linked cards.

Done since:
- On-request (manual) trigger (`on: manual`) and `POST /v1/specialist-workflows/runs`
  for allow-listed repository/PR-head starts.

Remaining:
- Schedule triggers.
- Optional bounded rework request through the existing PR-feedback cap.
- Per-workflow spend reporting and dedicated Grafana specialist tiles.

## Acceptance

- Loader tests for every validation rule and an unchanged digest when no
  workflow is declared.
- Postgres-backed result store tests including idempotent replay.
- Card workflow replay tests: pre-existing histories unchanged, new trigger
  branch deterministic.
- Acceptance check driving a real verify agent through one advisory column
  trigger, verifying the stored result, card comment, PR comment marker and
  gate evidence.
- Negative checks: a coding agent bound to a workflow is refused; a workflow
  cannot move a column or approve a gate; uncertain/truncated result is not a
  pass; comment text is escaped and bounded; stale head results are not counted.
