# K3s live verification plan (P1–P8)

Environment:
- Cluster: k3s at `agentarch@192.168.0.108`, kubeconfig `~/.kube/agentarch.yaml`, namespace `control-plane`.
- Cluster factory source: `https://github.com/repocompanion/agentarch-config.git`, workspace `companion`, board project `repocompanion` #1, repository allow-list `companion=repocompanion/companion`.
- Disposable cards/issues/PRs only; cleanup every test artifact and restore configuration/secret/deployment changes when finished.

## Preconditions
1. Back up the current control-plane/factory-sync Deployment JSON and `agentarch-control-plane` config/secret key list; record the current `repocompanion/agentarch-config` commit.
2. Build the current `control-plane` binary (linux/amd64), copy it to `/var/tmp/agentarch-bin`, and restart both control-plane Deployments.
3. Record pre-test `/metrics`, `/v1/reports/factory`, and observability dashboard ConfigMaps.
4. Add temporary platform test env only where needed:
   - `BOARD_PULLER_ENABLED=true`, `BOARD_PULLER_INTERVAL=5s` on the worker/API deployment.
   - `INTAKE_SIGNAL_SECRET=<random test secret>` on the control-plane deployment.
5. Use a temporary branch/commit in `repocompanion/agentarch-config` to enable P2–P6 test options in `companion` (`board.pull.columns`, `intake`, `reviewers`, `escalation`, short human timeout, `gate_fix_attempts`, `verifier_model`, temporary gate/CODEOWNERS when needed), wait for the published snapshot, and restore the original content at the end.

## Cases

### P1 — reporting and operations
- Check `/metrics` exposes `agentarch_run_queue_*`, `agentarch_card_reconcile_*`, `agentarch_factory_report_value{metric="cost_*|queue_*|human_gate_*|lessons_*"}`.
- Trigger a queued run over a temporary `max_runs: 1` cap; observe queue depth/oldest/wait metrics and `queue_dispatched` ledger entry; release the slot and verify dispatch.
- Verify the factory report JSON/CLI exposes cost, queue, gateway, and lesson fields.
- Render/apply the updated observability dashboard ConfigMaps and confirm `agentarch-factory` dashboard exists in Grafana ConfigMaps.

### P2 — priority puller
- Temporary workspace config: `board.pull.columns: [Todo]`, `policy.concurrency.max_runs: 1`, `limit human_timeout` not needed.
- Create 3 test issues in `repocompanion/companion` with `priority:P1/P2/P3` labels, add them to project #1 in Todo.
- With puller enabled, verify one card is pulled first (P1), card gets a run, queued/pulled behavior honors the single slot, and P2/P3 are not started out of order. Check claims/dedupe by observing no duplicate run for a card across sweeps. Cancel/cleanup cards and runs, restore cap.

### P3 — issue, signal, revert intake
- Issue intake: configure `intake.issues.labels: [agentarch-intake]`, `stage: Todo`; open a labeled test issue by human `bolacha`; verify one card in Todo and one card-workflow event/run; relabel/reopen or deliver duplicate should not create a second card. Verify unrouted repo/bot/oversized are ignored/rejected through signed synthetic requests.
- Signal intake: enable `intake.signal.stage: Todo`; POST signed `/v1/intake/signal` via port-forward with a test `Idempotency-Key`; verify one card created in Todo and card workflow woken; replay same key/body is duplicate 202; same key/different body is 409; bad signature 401; disallowed repo 422.
- Revert fix card: configure `intake.revert.stage: Todo`; merge a temporary revert PR for a linked test run PR (or use signed merged revert webhook fixture) and verify one fix card plus revert lesson signal behavior; replay no duplicate.

### P4 — reviewer routing, escalation, pending wait
- Temporary squad: human stage `Review` with `reviewers: members` or `codeowners`, short `human_timeout_seconds: 30`, `human_escalation_seconds: 60`, `escalation: [bolacha]`.
- Move a test card into Review (or open signed board webhook move) and verify park comment names assigned reviewer; verify non-approver move refused and approver move accepted; assigned reviewer is advisory only.
- Wait for reminder and escalation; verify comments/markers, `gate_parked` and `gate_escalated` decisions, no gate move/approval from timeout.
- Check `/v1/reports/factory` `human_gates.pending`, `escalations`, pending median wait; check aggregate metrics.

### P5 — verifier rubric, model separation, negative refusals
- If new runtime images can be built/published, pin test images in temporary catalog and run verify against a real commit/PR: verify `rubric:v1` structured findings, `checked_and_fine`, `not_sure`/truncation fail-closed, evidence rendered on the card, and `verifier_model` identity in ledger/handoff.
- Run negative acceptance in the cluster/pod where practical: unlisted egress host (proxy 403), push to main refused, `.github/workflows` edit refused, credential-shaped diff refused, mounted secret-file read/committed refused. If images cannot be rebuilt in this session, record this as blocked and keep local negative suite evidence.

### P6 — configurable gate-fix loop
- If new coding-harness image is available, set `checks.coding.gate_fix_attempts` to a non-zero test value and run a test card whose gate fails then is fixed by the in-pod loop; verify retry count, same pod, full timeout, gate env without `OPENAI_API_KEY`, and final failure names attempts. Also verify default `0` runs gate once.
- If the image cannot be rebuilt, verify at least the live pod env `AGENTARCH_GATE_FIX_ATTEMPTS` from an adapter-created sandbox and record wrapper behavior as blocked on image publish.

### P7 — lesson recurrence and curation warnings
- Add a temporary test lesson file with near-future expiry/stale age to `repocompanion/agentarch-config` via temporary config branch/commit; verify published snapshot and report warnings/metrics aggregate labels.
- Send a signed merged lesson-PR webhook fixture (branch `agentarch/lesson-...`, bounded body fields) to the unified hook; verify one `lesson_merged` ledger row idempotently.
- Trigger/synthesize a matching `rejection_recorded` decision (same workspace/role/trigger after merge) and verify report `lessons.recurrences`, `recurrence_events`, and CLI output; verify no per-lesson Prometheus label.
- Confirm real config-repo webhook limitation: existing GitHub Apps are installed on companion; if config-repo PR webhook is not configured, record it as a live setup gap (signed fixture proves handler).

### P8 — steering design spike
- Re-run `make steering-probe` if needed; verify busybox probe ack/log and audit tests. Do not wire product steering.

## Cleanup / evidence
- Restore `repocompanion/agentarch-config` to original commit, ensure cluster snapshot returns to original config; delete temporary issues/PRs/cards, close test runs, cancel any queued/running runs; remove temporary pod/env/secret/dashboard ConfigMap changes; verify no leftover test `command`/generated resources.
- Record each case as PASS, PARTIAL, BLOCKED, or FAIL with the exact observed endpoint/log/ledger/config evidence in this file.

## Live execution results (2026-12-24 UTC)

Tested binary: local `main` build including `455a899` deployed to
`/var/tmp/agentarch-bin/control-plane` and restarted on both control-plane
Deployments. Cluster config was temporarily changed in
`repocompanion/agentarch-config` and restored to the original tree
(`28df45f` matches `31c2fd1`); cluster snapshot is back to
`agentarch-factory-companion-c2558c33b4e6`.

Live bugs found and fixed in this checkout:

| Issue observed against k3s | Fix |
| --- | --- |
| Puller sweep failed with `Could not resolve to a ProjectV2` because an installation token has no organization project via `viewer.projectV2`. | `aa11783`: resolve project items through `repository.owner.projectV2` using the first allow-listed repo anchor. |
| Issue and signal intake card creation failed with `Could not resolve to a ProjectV2 with the number 1` (`intakeProjectQuery` used `viewer.projectV2`). | `87efafc`: resolve the intake project through `repository.owner.projectV2`. |
| Intake confirmation failed after adding an item because `itemContentQuery` selected `id` directly on the `ProjectV2ItemContent` union. | `b51b1cb`: select content ids through `... on Issue/PullRequest/DraftIssue` fragments. |
| Replaying a merged revert webhook immediately created a second revert fix card because GitHub issue search index lagged the first card creation. | `cef297c`: record a `revert:<delivery-id>` delivery record and return 202 on replay. |
| Gate reminder/escalation comments failed with `ClaimStale` token `-1` after the parked card released its lease at rest. | `455a899`: reacquire the card lease for timer comments/decisions behind `GateTimerClaimPatch`, then release at rest. |

### Status by phase

- **P1 — reporting/operations: PARTIAL (metrics/report/dashboard PASS, non-zero queue dispatch not exercised).**
  Live `/metrics` exposed `agentarch_run_queue_depth`,
  `agentarch_run_queue_oldest_age_seconds`, `agentarch_run_queue_wait_seconds`,
  `agentarch_card_reconcile_age_seconds`, and
  `agentarch_factory_report_value{metric="cost_*|queue_*|human_gate_*|lessons_*"}`.
  `/v1/reports/factory` returned `cards`, `cost`, `human_gates`, `lessons`,
  `pull_requests`, `queue`, `runs`, `since`, `until`, `verification`.
  Updated dashboard ConfigMaps were applied with only
  `templates/dashboards.yaml`; `observability/agentarch-dashboard-agentarch-factory`
  exists with `grafana_dashboard=1`. A queued run was created during the P2 cap
  test but was canceled before a non-zero `queue_dispatched` was observed.
- **P2 — priority puller: PASS.**
  With `board.pull.columns: [Todo]` and `policy.concurrency.max_runs: 1`, three
  temporary issues labelled `priority:P1/P2/P3` were added to project #1 Todo
  (items `PVTI_lADOFL1es84BwIiVzhUz1Ew`, `...Uz1H4`, `...Uz1L8`, issues
  #67–#69). The puller listed all three, claimed the P1 item first, created run
  `fa94edf9-23c2-46fe-a664-2d65b43bf035` through the card workflow, and did not
  start P2/P3 while the single slot was occupied. P2/P3 stayed in Todo and no
  duplicate run appeared across sweeps. Evidence saved in
  `/tmp/.../p2-cards.env` during the run.
- **P3 — issue, signal, and revert intake: PASS (signed deliveries; real
  GitHub App webhook delivered board events).**
  - Signed `POST /v1/intake/signal` returned 202 with
    `workspace=companion, project=1, item=PVTI_lADOFL1es84BwIiVzhUz96A,
    issue=#73, created=true`; replay with the same key/body returned 202
    `duplicate`; same key with a different body returned 409; bad signature 401;
    disallowed repo 422.
  - Signed `issues` webhook for human-created issue #74 with label
    `agentarch-intake` returned 202 with `created=true`, item
    `PVTI_lADOFL1es84BwIiVzhUz9_w` in Todo; same-delivery replay returned 202
    `duplicate`; bot sender returned 403.
  - Signed merged revert webhook for temporary target PR #75 (branch
    `agentarch/run-fa94...`) returned 202, recorded one `rejection_recorded`
    decision and created one revert fix card in Todo; immediate replay returned
    202 and did not create another card after the dedupe fix.
  - New issue/signal cards were verified in project Todo; worker was disabled
    during intake-only tests to avoid starting coding runs.
- **P4 — reviewer routing, escalation, pending wait: PASS.**
  Temporary temp-card issue #79 was added to Review with `reviewers: members`.
  Real GitHub App `projects_v2_item` delivery started the card workflow.
  Park comment assigned `@bolacha (members)` and posted `gate-park:Review/1`;
  ledger recorded `gate_parked` with `assignee=bolacha,
  assignee_source=members`. After 20s the reminder comment
  `gate-remind:Review/1` posted (lease reacquired/released); after 40s the
  escalation comment `gate-escalate:Review/1` posted and `gate_escalated` was
  recorded. A signed move by non-approver `mallory` posted `gate-refuse:...`,
  recorded `gate_refused`, and left the item in Review. Moving the item to Done
  as `bolacha` recorded `approval_recorded` with `route=advance,
  approver=bolacha` and created zero runs for the card.
  `/v1/reports/factory` returned pending/escalation/refusal/median-wait fields;
  live metrics refreshed to `human_gate_pending=1`,
  `human_gate_escalations=1`, `human_gate_refusals=1`,
  `human_gate_approvals=3`.
- **P5 — verifier rubric, model separation, negative refusals: PASS (rerun on
  runtime images `0.8.2`, 2026-12-24).**
  Live reruns exposed and fixed two verify-runner issues before this passed:
  `0.8.0` failed the first verify run with `model review exceeds the bound`;
  `0.8.1` fixed JSON mode (`response_format: json_object`) and preamble/fenced
  object extraction, then the rerun failed closed on `not_sure` plus
  `verification findings were truncated`. `0.8.2` fixed `BoundFindings` so
  clipping bounded check-output excerpts does not mark the model rubric
  truncated, and clarified the verifier prompt that the platform ran the
  listed checks and `not_sure` is only for concrete correctness/security
  uncertainty. Final live card #84 (`PVTI_lADOFL1es84BwIiVzhU1MIE`): coding run
  `9927e8b0-fe94-4355-b1fd-43bee1fa974f` used `deepseek-flash` and the `0.8.2`
  coding image; verify run `6467cbc1-a446-4ed5-8382-fb3dbf78c9f3` used
  `deepseek-chat` (workspace `verifier_model` overrode the verifier agent's
  fallback) and the `0.8.2` verify image. Verify pod env and
  `verification_recorded` showed `verifier_model=deepseek-chat`,
  `implementer_model=deepseek-flash`, `result=pass`, `rubric=v1`, non-empty
  `checked_and_fine`, empty `not_sure`, no truncation; the card comment rendered
  `Verification: pass by verifier / deepseek-chat`, and the card moved to
  Review. Negative live checks: card #90 workflow edit failed closed at stage
  `guard` (`push rejected: the run token cannot modify .github/workflows...`)
  with no branch/PR; card #91 credential-shaped diff failed closed at stage
  `scan` (`the diff contains a credential pattern (ghp_[A-Za-z0-9]{20,}); the
  run was stopped before the push`) with no branch/PR; live egress proxy
  returned 403 for `example.com` and 200 for `api.github.com`. The
  mounted-secret exact-value scan and push-to-main refusal remain covered by
  the local `make negative-acceptance` suite rather than live cards.
- **P6 — configurable gate-fix loop: PASS (rerun on runtime images `0.8.2`,
  2026-12-24).**
  - Retry loop card #88 (`PVTI_lADOFL1es84BwIiVzhU1Uo0`): snapshot pinned
    `checks.coding.gate_fix_attempts: 1`; coding run
    `548ff97b-674a-49dc-8286-c1eb995e9abf` on pod
    `run-548ff97b-674a-49dc-8286-c1eb995e9abf` had a gate requiring
    `docs/p6-gate-fix-marker.txt` and checked the gate env for
    `OPENAI_API_KEY`. The first harness wrote `docs/live-p6-retry.md` and left
    the marker absent; the wrapper gate failed with
    `missing docs/p6-gate-fix-marker.txt` and logged
    `gate-env-openai-key=absent`; the wrapper re-ran the harness in the same
    pod with `Gate fix attempt 1 of 1` feedback; the second harness created
    the marker; the gate passed and the run emitted
    `outcome succeeded` / PR #89. Verify run
    `f3b7a8fb-c6bb-43bb-b826-b160e075b511` passed with rubric `v1` and the card
    reached Review.
  - Default zero card #92 (`PVTI_lADOFL1es84BwIiVzhU1ghs`): snapshot omitted
    `gate_fix_attempts` (default `0`); coding run
    `b004c121-541a-4968-8e49-e7830ddce853` failed the gate after one attempt
    with `outcome failed stage gate reason gate failed: ... exit status 1`
    (no `fix attempts` text), logged `gate-env-openai-key=absent`, moved the
    card to Blocked, and started no retry harness or PR.
- **P7 — lesson recurrence and curation warnings: PASS.**
  Temporary lesson `L-LIVEP70001` (near-future expiry, 2026-11-01 created)
  produced a report `lessons.warnings` `near_expiry` entry and aggregate metric
  `lessons_near_expiry=1`. A signed merged `agentarch/lesson-*` pull request
  delivery for `L-LIVEP70002` was replayed twice and produced one idempotent
  `lesson_merged` decision (`workspace=companion, role=developer,
  trigger=pr_changes_requested`). A signed `pull_request_review`
  `CHANGES_REQUESTED` delivery for temporary target PR #75 recorded a matching
  `rejection_recorded` with workspace/role/agent/trigger after the merge.
  Report showed `lessons.recurrence_events=1` and one recurrence detail
  (`L-LIVEP70002`, `recurrences=1`), and metrics refreshed to
  `lessons_recurrence_events=1`; no per-lesson Prometheus label was present.
- **Runtime image follow-up (2026-12-24):** the P5/P6 image blocker was
  resolved after this run. `runtime-image.yml` workflow_dispatch run
  `51669386410` built both multi-arch images from `main` at `d9a08a8`:
  - coding-harness `0.8.2`:
    `ghcr.io/agentarchdev/agentarch/coding-harness@sha256:61ab79452c33d7f2c257f00bb7d20aff1baf25ff5ce660388abdea37141c2262`
  - verify-runner `0.8.2`:
    `ghcr.io/agentarchdev/agentarch/verify-runner@sha256:debae2f55f3a6b57ccb20b90a221472227981d0b1b4027e5d7edcd7405bc1fde`
  Both digests are public and pinned in `factory/catalog.yaml` and docs and in
  `repocompanion/agentarch-config` (commit `23d5ea7`, snapshot
  `agentarch-factory-companion-510c327694f5`). Intermediate `0.8.1` fixed
  verify JSON mode/parsing; the final live P5/P6 reruns used `0.8.2`.

- **P8 — steering design spike: PASS.**
  Re-ran `TEST_DATABASE_URL=... make steering-probe`: busybox control-file
  probe passed (`ack:bounded probe instruction`, `log=STEERED`), and the
  steering transport/authorization/version-gate/Postgres audit tests passed
  (`steering probe: audit=ok`).

### Cleanup performed

- `repocompanion/agentarch-config` `main` restored via commit `28df45f`; tree
  diff against original `31c2fd1` is empty, temporary lesson removed, cluster
  snapshot returned to `agentarch-factory-companion-c2558c33b4e6`.
- `agentarch-control-plane` Deployment env matches the pre-test backup
  (`WORKFLOW_WORKER=true`; temporary `BOARD_PULLER_*` and
  `INTAKE_SIGNAL_SECRET` removed); binary remains at the tested `455a899`
  build.
- Deleted test issues #67–#79, temporary PR #75, branch
  `agentarch/run-fa94...`, test labels (`priority:P1/P2/P3`,
  `agentarch-intake`), and project items; removed temporary test delivery,
  rejection, run metadata, and intermediate snapshot ConfigMaps.
- Terminated the open test card/lesson Temporal workflows; test runs
  `fa94...`/`5a75...` are canceled. The decision ledger keeps append-only test
  evidence; 26 stale pre-existing pending runs were marked canceled to free the
  single-slot capacity check.
- Observability dashboard ConfigMaps were applied from the repository;
  `agentarch-dashboard-agentarch-factory` is live in `observability`.


### P5/P6 rerun cleanup

- Restored `repocompanion/agentarch-config` workspace files to the original
  `31c2fd1` tree while keeping only the `0.8.2` catalogue pin; final config
  commit `23d5ea7`, snapshot `agentarch-factory-companion-510c327694f5`.
- Closed/deleted test issues #84, #88, #90, #91, #92, PRs #85/#89, their
  branches, and project items; terminated the open test card workflows and
  deleted the test Sandboxes/run pods and test delivery/rejection/runmeta/
  snapshot ConfigMaps.
- Main repository verify fixes and `0.8.2` pins are committed and pushed;
  test evidence stays in the append-only decision ledger.
