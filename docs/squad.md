# Squad configuration

A workspace's `squad.yaml` says who acts on a card and what a leader's plan may
turn into. It is one file per workspace folder, next to `factory.yaml`:

```text
factory/<workspace>/
  factory.yaml        # runtime, model, board, run policy
  squad.yaml          # roster, stages, limits, children
  agents/<agent>.yaml
```

A workspace without `squad.yaml` has no squad, and no column starts work.

## The file

```yaml
leader: agent-lead
members:
  - role: writer
    agent: agent-dev
stages:
  - column: Todo
    action: leader
    priority: 5
  - column: In Progress
    action: agent
    role: writer
    priority: 20
  - column: Review
    action: none
limits:
  max_concurrency: 2
  max_children: 4
  budget_usd: 1.00
children:
  enabled: true
```

`leader` and every `members[].agent` must name an agent defined in the same
workspace's `agents/` folder. The loader refuses a squad that names an agent it
cannot find, a stage whose role no member plays, or a duplicate role or column.

## Stages

Each column names exactly one actor:

| `action` | What the card does |
|---|---|
| `leader` | runs one leader turn, which may produce a plan |
| `agent` | starts one run for the stage's `role` |
| `human` | parks the card until a person moves it |
| `none` | does nothing with the column |

`priority` orders the stages a card could move to; `on_failure` names the column
a failed stage sends the card back to. Every edge must point at a configured
column and the edges must not cycle.

## Limits

`limits` bounds one card: `max_concurrency` and `max_children` bound live work,
`budget_usd` bounds the whole card (leader turns plus every child), and
`max_depth` bounds nesting. A zero limit means the workspace declares none.

## Children

`children.enabled` decides whether the tasks in a leader plan become child
cards and runs. **It defaults to false.** With children off, the plan stays in
the card's workflow state and in the card comment: no issue is created, no
project item is added, and no run starts. That is the shipped default, so
publishing a squad never creates cards on a board nobody expected.

With children on, each task gets a child issue under the parent's project, a
`Child-Key` marker, and one run for its role, bounded by the card's budget:

- A task starts only when the tasks it depends on have succeeded, a child slot
  is free, and the card's remaining budget covers it. A task that can never
  start — a failed dependency, a role no member plays, a budget the card cannot
  meet — is recorded as blocked with a sentence that says which.
- A child ends when its run ends. Its reservation is charged to the card then,
  once: the charge is the reservation, not a re-measurement of what the run
  spent, so it can never exceed the card's cap.
- A child that ends without a run — blocked by a failed dependency, dropped from
  the plan, or started without one — releases its reservation. Whatever ends a
  child charges or releases, so no reservation outlives the work it reserved.
- A child whose run has not ended keeps its reservation. The card's child record
  names the run and the call that settles it:
  `POST /v1/runs/<id>/cancel`. Cancelling terminates the run, the next poll
  charges the child, and the card moves on. A card holding a child therefore
  shows which run it waits on instead of hiding a reservation. A run the
  platform cannot read is held the same way, never released on an unknown.
- A record that names a run is settled by reading that run, whatever status the
  record carries: the run is the only thing that says whether its money was
  spent. A record read as live is marked running, so no second run starts for
  the same task; one read as gone is released only then.
- A start the platform refuses, or one that fails with the key still empty,
  returns the reservation and is retried on the card's poll timer up to a small
  attempt cap. Nothing is charged for a run that was never written.
- A start that did not answer is settled by its idempotency key: a run under the
  key is adopted, a key that is empty is the case above, and a key that cannot be
  read is not an absence. An adopted run, and a start that kept hitting an
  unreadable key, keep their reservation for a person and say so in the record,
  with the run and the key named. The record then promises no call: whether a
  workflow owns the run is exactly what nobody knows.
- A kept run is released only when the start was rejected before the cluster
  could accept it, which is the one case that proves no workflow exists. A start
  that timed out or lost its response keeps the reservation, because the cluster
  may have accepted it: the record holds, names the run and the key, and says a
  person must reconcile it. When the release applies it says so: nothing can
  spend the money and the run's key was not revoked, so the record remains.

The card's `card` query returns the children ledger — each child's status, run
id and note — so a held child can be found without reading logs. The run API's
cancel endpoint is in [run-api.md](run-api.md).
