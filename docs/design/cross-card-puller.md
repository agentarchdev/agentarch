# Cross-card priority puller (F-11, design)

Status: approved for implementation with gap-fill phase P2.

## Goal

Optionally pull waiting cards from configured backlog columns, in priority
order, so a team can leave cards in `Todo` instead of relying on a move webhook
or a manual run create. The puller never creates runs, keys, or approvals
itself; it sends the same typed column event a board move sends into the
existing card workflow. The card workflow, run creation policy, card claim
fence, and concurrency queue remain the only paths that start work.

## Enablement and configuration

- Platform flag `BOARD_PULLER_ENABLED` is off by default. The puller worker
  runs only when it is true, `WORKFLOW_WORKER` is true, and a board is
  configured. The existing `FACTORY_WORKSPACES` allow-list still decides which
  workspaces may publish routes, and the existing `GIT_REPOSITORIES`
  allow-list still decides which repositories a workspace may run on.
- A workspace opts in with `board.pull.columns` in `factory.yaml`:

  ```yaml
  board:
    provider: github
    project_number: "7"
    success_column: Review
    failure_column: Blocked
    pull:
      columns:
        - Todo
  ```

  Columns must be declared squad stages with a non-human action (`agent`,
  `leader`, or `verify`). A `human` or `none` column is rejected at load, so a
  puller can never synthesize a human approval or bypass a gate.
- The sweep interval is `BOARD_PULLER_INTERVAL` (default `30s`, minimum `1s`).

## Board query contract

`internal/board/github.Adapter` implements `board.ItemLister` with one paginated
GraphQL query over `viewer.projectV2(number).items(first: 100)`. Each node
returns the item id, integer project number, `Status` value, `Priority` value
(single-select name, number, or text), item `updatedAt`, and the issue/PR
content id, title, url, repository, `createdAt`, and first 20 labels. Pages are
bounded (20 pages); a missing project is an error. Responses over 1 MiB are
rejected by the existing adapter bound.

A card is eligible when:

1. Its Status column is one of the workspace's configured `board.pull.columns`.
2. Its content is an issue or pull request on a repository in the platform's
   `GIT_REPOSITORIES` allow-list for that workspace. Draft issues and items on
   other repositories are skipped.
3. Its column's pinned stage action is `agent`, `leader`, or `verify` (checked
   again at runtime as defence in depth).
4. The card's claim is not held by another live holder.

## Priority ordering

Priority comes from the project's `Priority` field when present, otherwise
from the first label named `priority:<value>`. Recognised values are `P0`–`P9`
(and bare integers), where a lower number is higher priority; `high`/`medium`/
`low` map to `0`/`5`/`9`. Cards without a recognised priority sort after
prioritised cards. Ties break by content creation time (oldest first), then
project item id, so the order is deterministic across replicas and restarts.

## Claim and idempotency rules

- Before signalling, the puller checks for a live claim and acquires the
  durable card claim under a per-instance holder `puller:<instanceID>` with a
  five-minute lease. Any live claim (another puller's, the card workflow's, or
  a crashed puller's) is skipped. Two pullers racing for one card serialize in
  Postgres: one acquires, the other receives `cardclaim.ErrHeld` and skips.
  The winner releases its short dispatch claim after the signal (success or
  failure), so the card workflow acquires its own `card:<claimID>` lease
  immediately; the puller remembers the delivery id for ten minutes to avoid
  repeating a signal while the board still shows the card in Todo. Restarts
  forget that local memory and rely on the deterministic delivery id below.
- The event delivery id is deterministic from the card key, column, item
  `updatedAt`, and priority (`pull:<sha256 prefix>`). A retry after a crash or
  lost response re-sends the same id, which the card workflow's seen list and
  durable delivery record drop. The workflow's per-stage run guard remains the
  second fence against a duplicate run.
- The event carries a system principal (`system:agentarch-puller`), actor type
  `Bot`, kind `backlog_pull`, and no approval fields. Human gate checks treat
  it as non-human; it can only enter a non-human stage.
- If the signal call fails, the puller releases its claim so the next sweep can
  retry immediately; if the release fails the lease expires naturally.

## Capacity and queue interaction

The puller reads live runs (`pending`, `running`, `waiting_for_approval`) and
the workspace's pinned `policy.concurrency` limits before each sweep. It pulls
at most the currently free workspace slots (after `reserved_verify_runs` for
non-verify columns) and repository slots, and never more than 20 cards per
sweep. Slots filled during one sweep by pulled cards are counted against later
cards in that sweep.

The puller does not mint keys or create runs, so a create that still hits a
cap through a concurrent API request or card move is queued by the existing
F-11 run queue and dispatched oldest-first when a slot frees. A free slot is
therefore only offered to the next backlog card on a later sweep, after the
queue dispatcher and live run state have settled.

## Crash and replay behavior

- Claimed, not signalled, process dies: the puller's dispatch claim expires
  after its five-minute lease, then the next sweep takes it over and sends the
  deterministic event id (a restart before expiry waits out the lease).
- Signalled, card workflow not yet started (including a crash before the
  claim release): Temporal's signal-with-start starts one workflow keyed by
  the card key; the workflow acquires its claim once the dispatch lease
  expires or is released, and a retry signals or starts again with the same
  delivery id, which is a no-op.
- Signalled and started, run creation outcome unknown: the card workflow's
  existing `StartRun` idempotency (`claimID + stage + attempt`) and the run
  store's create lock make a duplicate run impossible; the puller never
  records run state.
- Process restart: stateless sweep; all fences live in Postgres and Temporal.

## Testing

Unit tests cover ordering, label fallback, allow-list/repository filtering,
empty boards, disabled puller, human-column rejection, capacity/cap release,
signal-failure release, and deterministic retries. A Postgres test runs two
puller instances against one card and asserts one signal. Fixture acceptance
drives multiple Todo cards with priorities and a one-slot workspace cap,
asserting one-at-a-time pulls and claim fencing.
