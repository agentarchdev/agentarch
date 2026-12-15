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
# Validate cards, lessons, fixture, matrix and prerequisites; print the 320-run plan.
go run ./scripts/acceptance/golden/cmd/golden-eval dry-run

# Run the 6-run pilot (one card, three arms, two repetitions) after approval.
# Requires local Docker, the pinned image, and a local LiteLLM on :4000.
go run ./scripts/acceptance/golden/cmd/golden-eval run \
  --out /tmp/golden-pilot --cards G-07 --repetitions 2

# Run the approved 320-run sweep.
go run ./scripts/acceptance/golden/cmd/golden-eval run --out /tmp/golden-sweep

# Build blind-grading packets and the answer sheet from records.
go run ./scripts/acceptance/golden/cmd/golden-eval blinded --sweep /tmp/golden-sweep

# Report after grading.
go run ./scripts/acceptance/golden/cmd/golden-eval report --sweep /tmp/golden-sweep
```

The `run` command reads `LITELLM_MASTER_KEY` from the environment and the local
LiteLLM admin URL from the manifest. It never prints the key or stores it in a
record. Real runs are not part of `go test`; the tests use a fake runtime, fake
key manager and fake harness so they cannot spend model budget.
