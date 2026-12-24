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
- [ ] **P0** Verification environment ready (in progress — local + live run done; image publication/config sync blocker)
- [ ] **P1** Reporting/operations gaps (F-01/F-03/F-04/F-06)
- [ ] **P2** Original F-11 cross-card priority puller (design first)
- [ ] **P3** F-07 issue and alert intake
- [ ] **P4** F-08 reviewer assignment/escalation/wait visibility
- [ ] **P5** F-09 verification rubric/model separation/negative acceptance suite
- [ ] **P6** F-10 configurable gate-fix loop default 0
- [ ] **P7** F-06 lesson effectiveness and curation warnings
- [ ] **P8** F-13 multiplayer steering design spike

## P0 — Verification environment ready

Goal: unblock durable and live proof before feature work.

Status: in progress (2026-12-24).

Done:
- Disposable Postgres running locally at `127.0.0.1:55432` (`postgres:16` container
  `agentarch-pg-test`, user `postgres`, db `agentarch_test`); full
  `TEST_DATABASE_URL=postgres://postgres:test@127.0.0.1:55432/agentarch_test?sslmode=disable go test ./... -count=1`
  now passes. Fixed the Postgres cost fixture's workspace attribution in
  `f9077dc` (the test was skipped before this phase).
- k3s access uses local kubeconfig `~/.kube/agentarch.yaml` (context `agentarch`,
  namespace `control-plane`). The control-plane Deployment executes
  `/var/tmp/agentarch-bin/control-plane` from a hostPath volume; current `main`
  binaries (`control-plane`, `migrate`) were built for linux/amd64 and deployed
  there. Startup logs now show the queue dispatcher, card reconciler, and PR
  conflict detector.
- Current coding-harness and verify-runner images were built locally for
  linux/amd64 and imported into k3s containerd:
  - coding-harness index digest: `sha256:33747abcc69dd40c364eb52269b26ec1e4120d1781b83131170742759d394289`
  - verify-runner index digest: `sha256:d8d36866000fc8722a1c32323c4ee8862acc9f334c4fd67ee9138df8ef2ac81b`
- Manual test factory snapshot published as `agentarch-factory-companion-55def642c05e`
  from a local copy of `repocompanion/agentarch-config` with:
  - catalog image digests updated to the two local image digests,
  - workspace `checks.coding.gate` and `checks.verify` added (required by the
    current loader).
  The factory-sync Deployment is scaled to `0/0` so it does not overwrite this
  snapshot with the old config.
- Live end-to-end coding + verify succeeded with the new images and framed F-09
  markers: card/issue repocompanion/companion#63 → coding run
  `5587ed1e-644d-4ed3-a6bd-bd7788e4fe2c` opened PR #64 → verify run
  `b6370c2e-849a-4948-b2ae-0ab621fba945` passed with findings and moved the
  card to `Review`. The test issue/PR were closed and the card moved to Done.
- Observation: old card workflows recorded by the pre-upgrade binary can fail
  replay (`Timer command expected at history event position 127`) under current
  code; a fresh card worked. Card #52's old workflow was terminated during P0.

Remaining P0 blocker:
- Publishing the new multi-arch images to `ghcr.io/agentarchdev/agentarch`
  failed with `permission_denied` (the local GitHub token has no
  `write:packages` scope). Update `repocompanion/agentarch-config/catalog.yaml`
  plus the workspace gate/verify checks in the public repo, restore factory-sync
  (with current binary or rebuilt image), and re-run live smoke after images are
  published. Until then the test cluster uses the manually imported local images
  and the paused factory-sync Deployment.
- The running control-plane logs a warning that `AGENTARCH_CLAIMS_PRIVATE_KEY`
  is unset (ephemeral signing key); decide whether that Secret key should be
  provisioned for stable claims verification in the test cluster.

## P1 — Reporting and operations gaps

Scope:
- Report/metric for policy and cap stops: `policy_rejected`, workspace/repository concurrency refusals/queues, card concurrency refusals.
- Queue depth and wait metrics for queued runs: current depth, oldest queued age, dispatch wait duration.
- Stuck-card SLA reporting: count/age over `cardreconciler.StaleAfter`, metric or report field instead of only a warning log.
- Lesson citations already report; add expiry/curation warnings here or in P7.
- Add Grafana tiles for F-12 cost metrics and new queue/report metrics.

Tests:
- `internal/factoryreport` unit tests for each new summary field and deterministic ordering.
- Metrics tests for fixed metric names/labels and empty-window zero values.
- Reconciler tests for stale-card reporting while preserving human-approval exclusions.
- Postgres source tests for new queries and workspace filters.
- Live: create over-cap runs and observe queue depth/wait; free a slot and observe wait; confirm stale-card reporting clears after reconciliation/completion.

## P2 — Original F-11 cross-card priority puller (design first)

Scope:
- Write/approve a short design proposal before code: board/Todo query contract, priority ordering, claim/idempotency rules, queue interaction, feature flag default off, crash behavior.
- Implement an optional puller that selects backlog/Todo cards in priority order, acquires card claims, and starts runs within workspace/repository limits. Never synthesize human approvals.

Tests:
- Design/ADR review before implementation.
- Fake-board unit tests: ordering, filtering, empty queue, allow-list.
- Postgres claim race with two dispatchers: one card starts once; loser does not duplicate.
- Crash/restart and replay tests for claimed-but-not-started and started-but-unrecorded states.
- Live/fixture acceptance: multiple Todo cards with priorities; cap frees one slot at a time; verify order and claim fencing.

## P3 — F-07 issue and alert intake

Scope:
- Issues webhook intake: opened/labeled issue mapped to a card in a configured workspace/stage, repository allow-list, bounded fields.
- Signed generic signal endpoint for Alertmanager/Sentry/support tools creating a card through the same intake path.
- Optional revert fix-card behavior if configured.
- Reuse delivery dedupe, idempotency, redaction, and board safety checks.

Tests:
- Signature/auth tests for GitHub issues and the generic endpoint.
- Reject tests: unknown workspace/repo, disallowed sender, missing label/stage, oversized body, unknown fields.
- Replay tests: same delivery creates one card; conflicting body is 409.
- Fake-board tests for bounded card content and untrusted text handling.
- Live: open/label issue and send signed alert; verify one card, no redelivery duplicate, no run for unrouted workspaces.
- Regression: production-failure and merged-revert intake unchanged.

## P4 — F-08 reviewer assignment, escalation, wait visibility

Scope:
- Optional reviewer routing from `members.yaml` or CODEOWNERS with deterministic assignment and comment; preserve the gate rule that any approved mover is judged by approvers.
- Configurable bounded reminder/escalation, defaulting to current single reminder.
- Report/metric for pending gate wait, not only approved gates.

Tests:
- Pure resolver tests for member lookup, CODEOWNERS parsing/ordering, missed/ambiguous reviewers.
- Card workflow replay tests gated with a new patch: old histories get no new comment/reminder; new cards do.
- Reminder/assignment idempotency tests across duplicate deliveries.
- Report tests for pending wait and escalation counts.
- Live: gate card assigned as expected, one reminder, escalation does not move the gate or count as approval.

## P5 — F-09 verification rubric, model separation, negative acceptance suite

Scope:
- Extend verify findings JSON to bounded structured rubric: per-issue file/line/evidence, explicit checked-and-fine list, explicit not-sure/uncertain list; fail closed on truncation/uncertainty.
- Configure a separate verifier model default where available, with documented fallback.
- Add repeatable negative acceptance suite: unlisted egress host, push to main, workflow edit, credential-shaped diff, secret-file read.

Tests:
- Verify runner unit tests for markers, bounded fields, truncation/empty/uncertain failures, structured findings round-trip.
- Platform evidence tests: legacy unframed markers still parsed but rejected; new fields validated/bounded.
- Model-selection tests for verifier vs coder model resolution.
- Negative acceptance suite in CI/live with fixtures and fake gateway/model proving each refusal path.
- Live verify run against a real commit; evidence renders on card.

## P6 — F-10 configurable gate-fix loop default 0

Scope:
- Make retry count configurable with default `0`; validate and bound in config/snapshot/policy.
- Pass resolved value to coding harness; preserve same-pod operation, timeout, credential scrubbing, bounded feedback.
- Surface whether retries happened / final attempt in run outcome or report if useful.

Tests:
- Config loader validation for negative/oversized values and default.
- Wrapper tests: default 0 runs gate once; N retries exactly N; bounds; timeout preserved; `OPENAI_API_KEY` absent during gate.
- Start-request/workflow tests pinning the pod env value.
- Live: gate failure then in-pod fix within N; verify pass; final failure names attempts.
- Regression: default behavior and F-09 markers unchanged.

## P7 — F-06 lesson effectiveness and curation warnings

Scope:
- Report/API post-merge recurrence: same rejection trigger per role/agent after a lesson merges.
- Expiry/curation warnings for lessons nearing expiry or stale without citations; keep per-lesson detail out of Prometheus labels.

Tests:
- Report tests for merged lesson + later matching rejection recurrence counts.
- Time-boundary tests for near-expiry/expired lesson selection and warnings.
- Publisher/loader tests for expiry metadata.
- Live/fixture: publish lesson, merge, trigger matching rejection, verify report recurrence and warning.

## P8 — F-13 multiplayer steering design spike

Scope:
- Design spike/ADR only until approved: bounded mid-run steering path (Temporal signal → input channel/control file → wrapper/sandbox turn or controlled follow-up), authorization/audit, cancellation/timeout, optional chat/Slack intake later.
- Evaluate new turn vs queued follow-up vs bounded injected instruction.

Tests for the spike:
- Prove transport independently against a stub runner with bounded observable effect; version-gate for replay safety.
- Authorization tests: allowed principal/workspace only; ledger audit entry.
- Negative/timeout tests: canceled run rejects steering; oversized/injection-shaped content bounded/redacted.
- Live k3s probe: steer a running stub/probe container; verify result, logs, audit trail before product implementation is scheduled.
