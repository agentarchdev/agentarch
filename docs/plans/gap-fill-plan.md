# Gap-fill plan after F-01–F-12

Current baseline: `main` at `dfae29e` (F-12 cost roll-up committed). F-01 through F-12 are implemented in the repository with the scoped differences noted in history; use this file as the working checklist across compactions.

## Working agreement

- Work one phase at a time; commit each phase separately.
- Do not push unless asked.
- Every phase exits only after:
  - `go test ./...`
  - `make verify`
  - Postgres-backed tests with `TEST_DATABASE_URL` set when available
  - the phase's acceptance/live checks
- Keep card claim fencing, board read-back confirmation, human gate semantics, history retention, PR follow-up bounds, lesson safety, and the no-external-dependencies reporting rule intact.
- Parked unless asked: embedding artifacts/images/videos in PR descriptions; per-team telemetry/logging opt-out.

## Test environment

- k3s cluster is reachable at `ssh agentarch@192.168.0.108`. It runs an AgentArch deployment whose factory points at the public `repocompanion` repository (which contains additional repositories such as `agentarch-config`). Inspect its current deployment, values, and image pins before assuming they match this checkout.
- Local unit/acceptance tests run on this workstation. Postgres integration tests under `TEST_DATABASE_URL` are currently skipped when unset.
- A disposable Postgres with `TEST_DATABASE_URL` set is required to exercise the durable stores end to end.
- Rebuild/redeploy the control-plane binary and harness images from the current commit before running live checks; the previously observed remote binary/images predate recent phases.

## Progress checklist

- [x] F-01 scoreboard baseline
- [x] F-02 required checks
- [x] F-03 concurrency + verify capacity
- [x] F-04 card reconciler
- [x] F-05 conflict follow-up
- [x] F-06 shared/outcome lessons + citations (partial gap remains in P7)
- [x] F-07 revert + production-failure intake (partial gap remains in P3)
- [x] F-08 gate evidence/routing (partial gap remains in P4)
- [x] F-09 verification hardening (partial gap remains in P5)
- [x] F-10 in-pod gate-fix loop (partial gap remains in P6)
- [x] F-11 over-cap run queue/dispatcher (original cross-card puller remains in P2)
- [x] F-12 cost accounting roll-up
- [x] **P0** Verification environment ready
- [x] **P1** Reporting/operations gaps (F-01/F-03/F-04/F-06)
- [x] **P2** Original F-11 cross-card priority puller (design first)
- [x] **P3** F-07 issue and alert intake
- [x] **P4** F-08 reviewer assignment/escalation/wait visibility
- [x] **P5** F-09 verification rubric/model separation/negative acceptance suite
- [x] **P6** F-10 configurable gate-fix loop default 0
- [x] **P7** F-06 lesson effectiveness and curation warnings
- [x] **P8** F-13 multiplayer steering design spike

## P0 — Verification environment ready

Status: complete (2026-12-24).

Done:
- Disposable Postgres running locally at `127.0.0.1:55432` (`postgres:16` container
  `agentarch-pg-test`, user `postgres`, db `agentarch_test`). Full
  `TEST_DATABASE_URL=postgres://postgres:test@127.0.0.1:55432/agentarch_test?sslmode=disable go test ./... -count=1`
  passes. Fixed the Postgres cost fixture's workspace attribution in
  `f9077dc` (the test was skipped before this phase).
- k3s access uses local kubeconfig `~/.kube/agentarch.yaml` (context `agentarch`,
  namespace `control-plane`). Current `main` binaries (`control-plane`,
  `migrate`) were built for linux/amd64 and deployed to `/var/tmp/agentarch-bin`;
  both `agentarch-control-plane` and `agentarch-control-plane-factory-sync`
  now run that current binary via the hostPath volume.
- Published multi-arch runtime images `0.7.0` to GHCR:
  - coding-harness: `ghcr.io/agentarchdev/agentarch/coding-harness@sha256:10fd6ad6452d58c2284f3ba64de2672c040fbcc1da4ae4122c5110fdbeecb1da`
  - verify-runner: `ghcr.io/agentarchdev/agentarch/verify-runner@sha256:ef1fe9f1910d7b1f2e9eb9ffd08f0f5c90d7d9a2533829017530e8175ae6bf54`
- Updated `repocompanion/agentarch-config` on `main` (`31c2fd1`) with the new
  catalog digests and workspace `checks.coding.gate` / `checks.verify`; validation
  passes and factory-sync publishes snapshot
  `agentarch-factory-companion-c2558c33b4e6` (version
  `c2558c33b4e6932ff10f0a6646d44d572986a6c8bcec798c0f8dcb38a440c8e6`).
- Pinned the same `0.7.0` digests and docs in the main repository (`f28617d`).
- Live end-to-end published-image smoke passed: card/issue
  repocompanion/companion#65 → coding run `717731f1-...` pulled the published
  coding image and opened PR #66 → verify run `32ea385d-...` pulled the
  published verify-runner image and passed with framed markers, head-commit
  check, structured findings, and model review → card moved to `Review`. Test
  issue/PR #65/#66 were closed and the card moved to Done.

Known observations/risks:
- Old card workflows recorded by the pre-upgrade binary can fail replay
  (`Timer command expected at history event position 127`) under current code;
  fresh cards work. Old card #52's workflow was terminated during the earlier
  live attempt and the card restored to Blocked.
- The running control-plane logs a warning that `AGENTARCH_CLAIMS_PRIVATE_KEY`
  is unset (ephemeral signing key); worth provisioning for stable claims
  verification outside throwaway tests.

## P1 — Reporting and operations gaps

Status: complete (2026-12-24).

Done:
- Queue observability: dispatcher metrics `agentarch_run_queue_depth`,
  `agentarch_run_queue_oldest_age_seconds`, and
  `agentarch_run_queue_wait_seconds`; dispatcher writes a durable
  `queue_dispatched` ledger entry with `wait_seconds`; factory report gains a
  `queue` section (`queued`, `dispatched`, `median_wait_seconds`,
  `oldest_queued_seconds`) and fixed gauge metrics `queue_queued`,
  `queue_dispatched`, `queue_median_wait_seconds`,
  `queue_oldest_queued_age_seconds`.
- Stuck-card SLA: reconciler publishes `agentarch_card_reconcile_total{result}`
  (`healed`/`stale`) and `agentarch_card_reconcile_age_seconds`; stale warning
  log remains.
- Policy/cap stops: existing `agentarch_run_creates_total{outcome}` covers
  `policy_rejected`, `workspace_concurrency_limit`, `repository_concurrency_limit`,
  `card_concurrency_limit`, `card_claim_stale`, `card_claimed`, and `queued`;
  documented and added to the Grafana factory dashboard.
- Grafana `agentarch-factory` dashboard gains cost tiles (recorded spend, cost
  per merged PR, spend-not-reported rows), queue depth/oldest/wait tiles,
  stale-card reconciliation rate, and cap/policy stop rate.
- `factoryctl stats`, OpenAPI `FactoryReport.queue`, docs/observability, and
  Postgres/report tests updated.
- Deployed the current control-plane binary to k3s and verified the new metrics
  appear on `/metrics`, including live cost gauges from the smoke run.
- Updated `agentarchdev/agentarch-config` (PR #6, merge `905f558`) with the
  `0.7.0` coding image digest, workspace coding gate, and README digest note.

Tests: full `go test ./...`, `TEST_DATABASE_URL=... go test ./... -count=1`,
and `make verify` all pass.

## P2 — Original F-11 cross-card priority puller (design first)

Status: complete (2026-12-24).

Done:
- Wrote and followed the design proposal in `docs/design/cross-card-puller.md`
  (board query contract, priority ordering, claim/idempotency rules, queue
  interaction, feature flag default off, crash behavior).
- Added optional `board.pull.columns` config; loader accepts only squad stages
  with actions `agent`, `leader`, or `verify` and rejects `human`/`none` or
  unknown columns, so the puller can never synthesize an approval.
- Added GitHub Projects item listing (`board.ItemLister`/`ListItems`) with
  bounded pagination, Status column filtering, Priority field/number/text and
  `priority:<value>` label extraction.
- Added `internal/boardpuller`: orders by priority (P0–P9/numeric/high-medium-low,
  unprioritised last, createdAt/item tie-breaks), filters by workspace/repository
  allow-lists and drafts, checks live workspace/repository concurrency capacity,
  acquires a per-instance durable claim (released after signalling), and sends a
  system-owned `backlog_pull` event with deterministic delivery id. Oldest-first
  run queue still handles any create that still hits a cap; the puller never
  creates runs or keys.
- Wired the worker behind `BOARD_PULLER_ENABLED` (default false) and
  `BOARD_PULLER_INTERVAL` (default 30s, min 1s), with Helm values/configmap
  entries and docs.
- Tests: fake-board ordering/filtering/empty/allow-list/human-column, cap
  release one slot at a time, signal-failure claim release and deterministic
  replay, Postgres two-puller claim race (exactly one signal), Postgres
  stale-claim recovery and fixture cap order; full unit/Postgres/`make verify`
  passed.

## P3 — F-07 issue and alert intake

Status: complete (2026-12-24).

Done:
- Added strict `intake` workspace config (`intake.issues.labels/stage`,
  `intake.signal.stage`, optional `intake.revert.stage`); every stage must be a
  non-human squad stage, labels are bounded and unique.
- Added GitHub `issues` opened/labeled webhook intake on the unified hook:
  human-sender check, repository allow-list to one workspace, configured label
  match, bounded/redacted title+body/url, delivery dedupe with 409 on a
  differing body, and adoption of the issue as a project card in the configured
  stage.
- Added `POST /v1/intake/signal` HMAC-verified; strict bounded JSON,
  `Idempotency-Key` required, workspace/repository allow-list, deterministic
  `Intake-Key:` issue marker dedupe, replay 202 / body conflict 409, card wake
  through the card workflow (system principal, never an approval).
- Added `board.CardCreator` and GitHub `EnsureIssueCard` to create/adopt issues,
  add them to the project, move unset cards into the configured Status column,
  and confirm every write by read-back.
- Optional `intake.revert` fix card: merged revert pull requests for linked runs
  create one bounded revert-fix card through the same path alongside the lesson
  signal.
- Wired `INTAKE_SIGNAL_SECRET` (chart optional `intakeSignalSecret`) and
  intake card resolver; updated OpenAPI/docs/secrets and tests for issue hook,
  signal endpoint, reject/ignore, replay/conflict, credential redaction, card
  creator, revert fix card, and config validation.

Tests: full `go test ./...`, Postgres suite, and `make verify` passed.

## P4 — F-08 reviewer assignment/escalation/wait visibility

Status: complete (2026-12-24).

Done:
- Added optional human-stage config `reviewers` (`members` or `codeowners`),
  `reviewer_paths` (CODEOWNERS lookup paths, default `*`), `escalation`
  contacts, and `limits.human_escalation_seconds` (bounded to 30 days, must
  exceed `human_timeout_seconds`). Default remains the existing single reminder.
- Added `internal/reviewer` deterministic resolver: member lookup prefers
  sorted mapped approver logins (or all members), CODEOWNERS parses comments,
  ordering, last-match rules, glob `**`/`*`/`?`, ignores team/email owners, and
  picks the lexicographically first individual login; missed/ambiguous cases
  return a bounded reason.
- Added `ResolveReviewer` card activity and `Codeowners` reader interface; main
  wires a GitHub contents reader for standard CODEOWNERS paths using the
  workspace board App credential. Assignment is advisory only: `approvers`
  still decides every gate move (tested).
- New `patchGateRouting` gates park comments, assignment, `gate_parked`
  decisions, and optional second escalation reminder; old histories keep the
  old park comment and single reminder. Park comment names assigned reviewer
  (or why none); reminder and escalation are status comments that never
  advance/approve/start work. Escalation records `gate_escalated`.
- Factory report/metrics gain pending gate count and median pending wait plus
  escalation count (`gate_parked`/`gate_escalated` ledger entries), Postgres
  source lookback, `factoryctl stats`, OpenAPI, docs, and Grafana pending/escalation
  tiles. Resolver/activity, routing/approver preservation, escalation, old-patch
  replay, config validation, report and Postgres tests added.

Tests: full `go test ./...`, Postgres suite, and `make verify` passed.

## P5 — F-09 verification rubric, model separation, negative acceptance suite

Status: complete (2026-12-24).

Done:
- Verify runner now emits a bounded structured rubric (`rubric: v1`):
  `review`, per-issue `findings` with `file`/`line`/`evidence`/`message`,
  explicit `checked_and_fine`, `not_sure`, and `truncated` fields. The model is
  prompted for strict JSON; plain-text legacy reviews remain readable, JSON
  parse/validation failures, uncertainty, missing checked list, or truncation
  fail closed. `BoundFindings` enforces per-field/count/byte bounds and marks
  truncation.
- Platform verification evidence validates the new rubric fields, rejects
  truncated/uncertain/oversized/unsupported rubrics, preserves framed legacy
  findings compatibility, still parses but rejects unframed markers.
- Added optional workspace `verifier_model` (validated against catalog models)
  that selects a separate verifier model for verify agents; fallback is the
  verifier agent model and existing default chain. Coder agents are unaffected.
- Added repeatable `scripts/acceptance/negative.sh` / `make negative-acceptance`
  (wired into `make verify`) covering unlisted egress host, push to main,
  workflow edit, credential-shaped diff, secret-file read, and verifier rubric
  fail-closed cases with local fixtures/fakes.
- Coding wrapper now scans the diff for exact mounted secret values (token file,
  model key, claims JWT, MCP header values) and broader GitHub/sk token shapes
  in addition to existing credential regexes, refusing a harness that commits
  a mounted secret file read.
- Docs updated (`docs/coding-harness.md`, `docs/team-config.md`); unit/Postgres/
  `make verify` passed.

## P6 — F-10 configurable gate-fix loop default 0

Status: complete (2026-12-24).

Done:
- Added `checks.coding.gate_fix_attempts` (default 0, non-negative, platform
  ceiling 5) validated by the loader and pinned into Agent, snapshot,
  `runs.AgentConfig`, sandbox RunRequest, and workflow start.
- Adapter injects `AGENTARCH_GATE_FIX_ATTEMPTS` on coding runs only; the coding
  wrapper parses and bounds it (0-5, invalid refused), defaults to 0 (gate runs
  once), and runs exactly N retries when configured under the same timeout,
  same pod, scrubbed env, and bounded gate feedback. Failure after retries names
  the attempt counts; default failure keeps the gate stage error.
- Updated wrapper, adapter, factory snapshot/digest, workflow pin tests and docs
  (`docs/coding-harness.md`, `docs/team-config.md`). Full unit/Postgres/
  `make verify` passed.

## P7 — F-06 lesson effectiveness and curation warnings

Status: complete (2026-12-24).

Done:
- Report/API lesson summary now includes post-merge recurrence: ledger
  `lesson_merged` decisions recorded when a lesson publication PR on
  `agentarch/lesson-*` merges (bounded workspace/role/trigger parsed from PR
  body, deterministic ledger id), and later `rejection_recorded` decisions now
  carry workspace/role/agent/trigger (pull, revert, production paths). Report
  counts same workspace/role/trigger rejections after merge, with per-lesson
  recurrence detail in JSON/CLI only.
- Curation warnings: current lesson metadata from published factory snapshots
  (new `factoryreport.LessonSource` / `FactoryLessonSource` wired in main)
  yields `near_expiry` (within 14 days of until), `expired` (at/before until),
  and `uncited` (30+ days old with zero window citations), with detail in
  JSON/CLI and aggregate gauges only (`lessons_near_expiry`, `lessons_expired`,
  `lessons_uncited`, `lessons_recurrence_events`; no per-lesson Prometheus
  labels). OpenAPI, `factoryctl stats`, docs, Grafana tiles updated.
- Time-boundary tests for lesson selection expiry (exclusive at expires_at) and
  report warnings/recurrence; Postgres source reads lesson_merged/rejection
  decisions with workspace outcome matching; publisher test covers custom
  expiry metadata and oversized expiry rejection.
- Full unit/Postgres/`make verify` passed.

## P8 — F-13 multiplayer steering design spike

Status: design spike complete (2026-12-24); product implementation **not**
approved or scheduled.

Done:
- Wrote `docs/design/mid-run-steering.md` evaluating a new turn, a controlled
  queued follow-up, and a bounded control-file instruction observed at safe
  checkpoints. Recommendation: future opt-in control-file steering at explicit
  safe checkpoints with the existing follow-up path as fallback; never inside
  gate commands or after staging starts.
- Added unwired `internal/steering` spike transport/policy: bounded atomic
  control-file channel (schema/digest/size/run-id validation), human/member
  workspace authorization, sanitization/redaction of credentials and
  injection-shaped directives, active-run guard (canceled/queued/terminal
  refused), deterministic digest and `steering_delivered` ledger audit
  (in-memory and Postgres tests), plus a `workflow.GetVersion` gate
  (`mid-run-steering-v1`) with fresh-vs-legacy replay tests.
- Proved transport independently against a polling stub runner with bounded
  observable effect and log; `scripts/acceptance/steering-probe.sh` ran a live
  k3s busybox probe reading the control file from a node hostPath, wrote one
  bounded steer from the host, and verified `ack:bounded probe instruction`,
  the `STEERED` container log, and audit tests.
- `make steering-probe` runs the live probe; it is not part of `make verify`
  because it needs the cluster. Full unit/Postgres/`make verify` passed.


## Runtime image 0.8.2 publish and P5/P6 live verification

Published multi-arch runtime images from `main` at `d9a08a8` by the
`runtime-image.yml` `workflow_dispatch` run `51669386410`:

- coding-harness `0.8.2`: `ghcr.io/agentarchdev/agentarch/coding-harness@sha256:61ab79452c33d7f2c257f00bb7d20aff1baf25ff5ce660388abdea37141c2262`
- verify-runner `0.8.2`: `ghcr.io/agentarchdev/agentarch/verify-runner@sha256:debae2f55f3a6b57ccb20b90a221472227981d0b1b4027e5d7edcd7405bc1fde`

Both digests are pinned in `factory/catalog.yaml`, the scaffold catalogue, and
`repocompanion/agentarch-config` (commit `23d5ea7`), and documented in
`docs/coding-harness.md`, `docs/run-api.md`, `docs/team-config.md`,
`docs/board-integration.md`, and `runtimes/coding/README.md`. The images add
the configurable in-pod gate-fix loop and mounted-secret diff scanning to the
coding harness, and the bounded structured verifier rubric with
`verifier_model` support to the verify runner.

Live k3s P5/P6 reruns passed on `0.8.2`: verification produced `rubric: v1`
with a clean pass and `verifier_model=deepseek-chat` override (card #84),
negative workflow-edit and credential-pattern cards failed closed at the guard
and scan stages (cards #90/#91), configurable gate-fix retries recovered from
an intentional first gate failure with feedback in the same pod (card #88), and
default zero failed after one gate attempt with no retry and no
`OPENAI_API_KEY` in the gate env (card #92). Verify fixes in `0.8.1`/`0.8.2`:
JSON-mode request plus preamble/fenced rubric parsing; bounded check-output
excerpts no longer mark the model rubric truncated; and the verifier prompt
limits `not_sure` to concrete change uncertainty. Details are in
`docs/plans/k3s-live-test-plan.md`.
