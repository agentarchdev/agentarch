# Specialist workflows — remaining plan

Baseline: platform `main` at `085f54b` (local; not pushed), `factoryctl`
validator `v0.5.1`, config PRs #3 (repocompanion) and #7 (agentarchdev) merged,
live manual start tested on k3s (fail-closed path).

Work one phase at a time and commit each phase separately. Every phase exits
only after `go test ./...`, `make verify`, Postgres-backed tests where relevant
(`TEST_DATABASE_URL`), and the phase's live/acceptance check.

## R1 — Scheduled triggers (`on: schedule`) — done

Goal: let a team run a specialist workflow periodically (for example a weekly
security/scan pass) without a card or pull request webhook.

1. Decide the trigger shape before coding: fixed interval (`every: 24h`,
   bounded e.g. `1h`–`7d`) is the small option; a cron parser is a new
   dependency and not needed for the first slice. Include optional `repository`
   / `ref` (default `main`) because a schedule has no PR payload.
2. Validation in `internal/factory/workflow.go`: `on: schedule`, required
   `every` duration within bounds, required/allow-listed repository+ref,
   no `column`/`actions`; add trigger helper (`TriggersSchedule`).
3. Generalize the cardless specialist target: verify run creation currently
   requires a target PR reference. Add a commit/ref target path (new fields on
   `specialistworkflow.Input`/`runcreate.Request`, or synthesize a bounded
   target object) so `TargetCommit` + repository/ref are enough; keep the
   existing PR target path unchanged. Output `pr_comment` is skipped when there
   is no PR.
4. Scheduler: a worker sweep (same pattern as `specialistreconcile`) reads
   published snapshots or workflow configs, computes a deterministic slot key
   (`workspace/workflow/version/repo/ref/slot`), skips already-started slots
   via Temporal workflow-id dedupe, and resolves the ref head commit through a
   bounded GitHub reader. Disabled by default until enabled in chart values?
   Follow existing worker loop precedents (`BOARD_PULLER_ENABLED` style).
5. Tests: trigger validation, slot computation/dedupe, cardless commit-target
   run analysis, skipped outputs; Postgres result persistence; docs update.

R1 implementation: `on: schedule` with `every` (`1h`–`168h`), `repository`,
optional `ref` (default `main`); `prread.CommitHead` resolves the ref head;
`internal/specialistschedule` worker sweep starts one cardless workflow per
workspace/workflow/repository/ref/truncated time slot through
`specialistworkflow.Starter.StartSchedule`; commit path allows no target PR for
specialist verify runs, result records allow repository+head with PR number 0.

## R2 — Optional specialist rework request — done (carded results)

Goal: a failed specialist result can ask the existing coding follow-up path to
fix the PR, bounded by the existing PR-feedback rules.

1. Add `outputs.request_rework` (default false). Only meaningful with
   `pr_comment`/a linked PR; rejected or ignored with no PR.
Done (carded results): `outputs.request_rework`; stored records now keep
`branch` and `original_run_id` (migration 0012); a failed carded result for a
linked `agentarch/run-*` PR/run is delivered as a synthetic `EventPRFeedback`
with source `specialist_workflow` and the bounded rendered result as text,
through the existing cap/dedupe/branch/closed-merged rails. Cardless results
with no linked card do not start a coding run.
3. Ensure the feedback text is the bounded stored finding summary, marked
   untrusted, and that a specialist failure cannot lift `max_attempts`.
4. Tests: routing to existing PR-fix path, cap/dedupe/closed/merged stops,
   cardless no-op; ledger entries and docs updated.

## R3 — Spend reporting and Grafana specialist tiles — done

1. Persist or join per-workflow spend: result steps already carry run ids; read
   `run_spend_recorded` ledger rows for those runs in `factoryreport` to add
   `spend_usd` / `spend_known` to `specialists.by_workflow` (and aggregate
   `recorded_usd`). Avoid estimating unknown spend.
2. Extend OpenAPI `FactorySpecialistWorkflowSummary` and `factoryctl stats`
   text output; keep Prometheus labels aggregate-only (no per-workflow label to
   avoid unbounded series) — add aggregate specialist spend gauge.
3. Add dedicated `agentarch-factory` dashboard tiles: specialist results/pass
   rate, specialist spend, per-workflow table via report API/CLI where needed;
   update `docs/observability.md` and dashboard checks.
4. Tests: report compute + Postgres source join, OpenAPI invariants, dashboard
   render check.

R3 implementation: `SpecialistSample` carries spend/known from a Postgres join
of `workflow_results` steps to `run_spend_recorded` decisions; report has
`recorded_usd`, `unknown_spend`, per-workflow `spend_usd`/`spend_known`;
OpenAPI, `factoryctl stats`, aggregate Prometheus metrics
(`specialists_recorded_usd`, `specialists_unknown_spend`) and an
`agentarch-factory` specialist tile updated.

## R4 — Push platform and publish validator v0.5.x with live fixes

1. Push the local platform commits (`88bcc58`..`085f54b` and later) to
   `agentarchdev/agentarch` through the normal branch/PR flow; ensure CI green.
2. Tag the next `v0.5.x` from the commit containing the cardless verify target
   fix (`e9888c8`) and cardless ledger key fix (`085f54b`), run
   `publish-factoryctl.yml`, take the release manifest artifact.
3. Commit the new release manifest + digest pins in platform docs/values and
   bump both config repos' `validator-image` pins to the new digest (removing
   the older v0.5.1 note if needed).
4. Optional config additions: add a `pull_request` trigger to the
   repocompanion `security-review` workflow (after confirming spend tolerance)
   and add a squad/workflow example to the agentarchdev workspace if wanted.

## R5 — Acceptance and live all-pass verification — done

Done: `scripts/acceptance/specialist-workflows.sh` and `make specialist-acceptance`
cover the hermetic flow (definitions/stores, card triggers/blocking/gate
evidence, manual/PR/schedule starts, reconciler, result route, report, OpenAPI)
and optional Postgres stores. Live k3s checks passed for all-pass, advisory
column, real PR webhook, schedule trigger, blocking workflow stage and carded
rework request; evidence is in
`ledger/evidence/specialist-workflows-live-20261229.md`. Live testing also
drove two fixes: per-card specialist result ids and accepting the specialist
source in bounded PR follow-up validation.


1. Add `make acceptance` check 27 (or a dedicated script under
   `scripts/acceptance/`) covering: advisory trigger start, blocking stage
   join/move with a stub board, manual start, cardless result store/PR comment,
   result reconciler, `/v1/specialist-results`, and factory report
   `specialists`.
2. Live k3s test the remaining paths:
   - an **all-pass** specialist run (use a commit where `go test ./...`,
     `go vet ./...`, `go build ./...` pass; current smoke PR failed because
     companion's `go test` failed, not because of the workflow),
   - advisory column trigger on a card entering `Review`,
   - PR-event trigger (if enabled in config) and manual trigger,
   - blocking `action: workflow` stage (needs a temporary board Status option
     or acceptance stub).
3. Clean up disposable issues/PRs/branches/pods and record evidence under
   `ledger/evidence/`.

## R6 — Small follow-ups

- Done: read route supports cardless results by repository/pull_request/head
  in addition to `?card=`.
- Done: `factoryctl specialist-results` text/JSON read command for carded and
  cardless results.
- Done: `docs/squad.md` and `docs/specialist-workflows.md` show blocking
  workflow, manual/PR trigger and scheduled examples.
- Done: audited result route query bounds (`card`, repository/pull_request/head,
  `limit` 1–200; head lookups now honor `limit`), report query includes
  cardless results, and the dashboard specialist card exposes the 7d total
  (carded and cardless) alongside pass rate and recorded spend.

## Order and dependencies

R4's push/image publish is independent of R1–R3 and can happen as soon as the
remaining code commits are ready; do it before final live all-pass testing so
config repos pin a validator that includes the runtime fixes. R1/R2 depend on
the existing cardless PR/manual target path; R3 depends on stored run ids from
R1/R2 results. R5 is the final exit gate for the feature.
