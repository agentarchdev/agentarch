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
