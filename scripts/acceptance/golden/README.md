# Golden-set evaluation harness

This directory holds the golden-set evaluation approved in
`ledger/specs/golden-set-plan.md`: a fixture Go repository, 24 card files,
frozen lesson fixtures, and the local runner that records diffs for the user's
blind grading.

Nothing here changes production cards or GitHub resources. Runs execute the
published coding-harness image locally against a local bare repository and a
local fake GitHub API; no production workspace or repository is written.

## Layout

```
cards/G-01.yaml .. G-24.yaml   cards with body, rubric, assertions and split
lessons/on/                     frozen lessons for the on arm
lessons/negative/               matched irrelevant lessons for the negative control
fixture/repo/                   nested Go module; its make verify is the gate
manifest.yaml                   matrix, model, image digest, caps, seed
eval/                           Go package: schema, runner, blinding, reporting
cmd/golden-eval/                CLI
```

The fixture repository is committed as source only. The runner builds a
deterministic single-commit git repository from `fixture/repo/` using fixed
author/committer identity and dates, so `base_commit` in the cards and manifest
is the same SHA on every machine.

## Commands

From the repository root:

```
# Validate cards, lessons, fixture, matrix and prerequisites; print the 320-run
# plan, fixture make verify gate, disk space and runtime estimate.
go run ./scripts/acceptance/golden/cmd/golden-eval dry-run

# Run the approved 6-run pilot (2 cards x 3 arms x 1 repetition) after approval.
# Requires local Docker, the pinned image, dev/.env.local and a local LiteLLM on :4000.
go run ./scripts/acceptance/golden/cmd/golden-eval run \
  --out /Users/bolacha/dev/golden-pilot --cards G-07,G-19 --repetitions 1

# Run the approved 320-run sweep.
go run ./scripts/acceptance/golden/cmd/golden-eval run --out /Users/bolacha/dev/golden-sweep

# Build blind-grading packets and the answer sheet from records.
go run ./scripts/acceptance/golden/cmd/golden-eval blinded --sweep /Users/bolacha/dev/golden-sweep

# Report after grading.
go run ./scripts/acceptance/golden/cmd/golden-eval report --sweep /Users/bolacha/dev/golden-sweep
```

The output directory passed to `--out` and `--sweep` must be visible inside the
local Docker VM. On macOS, Colima shares only the user's home directory
(`/Users/<name>`) by default; a path such as `/tmp/golden-pilot` is not shared,
and Docker silently bind-mounts an empty directory for it, so every run fails
at clone with `repository '/workspace/origin.git' does not exist` while still
recording a run record. Use a path under your home directory, as in the
examples above. Before any key is minted, `run` mounts a marker file from the
output directory into the pinned image and fails closed with an error naming
the path-visibility problem when the marker is not readable.

The `run` command's JSON summary includes `completed`, `skipped`, `failed` and
a per-outcome `outcomes` count. Runs whose wrapper record has a non-success
outcome such as `failed`, `gate_failed` or `timeout` are counted in `failed`
(and under their per-outcome key), not as completed.

The local runner sets `HOME` and `GOCACHE` under `/tmp/agentarch-home` inside
the container, matching the writable `HOME` emptyDir a production pod gets.
The fixture repository is not a chart repository, so the local Docker runtime
mounts an empty read-only directory from the run directory over
`/opt/agentarch/charts`; this stops the wrapper from copying the image's baked
chart archives into `deploy/charts` and polluting the fixture diff.

After each container exits the runner polls LiteLLM spend for up to about
twelve seconds and stops as soon as a positive amount appears, because LiteLLM
books spend asynchronously; run duration remains the container wall time only.

The `run` command reads `LITELLM_MASTER_KEY` from the environment and the local
LiteLLM admin URL from the manifest. It never prints the key or stores it in a
record. A run has an opaque host-side `run_id`; the wrapper and model see an
opaque arm-neutral `wrapper_run_id` shared across the arms of the same card and
repetition, so the task file and harness environment differ only by the lessons.
Resuming an output directory keeps prior spend rows and counts prior spend
against the `$60` sweep cap, reserving the per-run cap for in-flight lanes.

Each record includes a prompt token estimate (a chars/4 planning heuristic).
Before and after a sweep, the runner records the sanitized LiteLLM model
config digest, resolved model and deployment id; any drift aborts with an
error and is recorded in `spend.json`. On and negative lessons are selected
through the platform's `internal/lesson.Select` for the evaluation role and
stage.

Real runs are not part of `go test`; the tests use a fake runtime, fake key
manager and fake harness so they cannot spend model budget.
