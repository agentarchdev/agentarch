# External board integration

The platform's board integration is implemented for GitHub Projects v2 in both
directions. Outbound, a run may name a project item, and its terminal status
moves the card to the workspace's success or failure column and posts one
comment naming the run, reading each mutation back. Inbound, the unified App
webhook route `POST /v1/hooks/github` verifies one signature and dispatches
board deliveries to the workspace's squad card workflow, pull-request
deliveries to the review lesson loop, and failed `check_run` deliveries to
bounded pull-request feedback auto-fix; a dedicated pull route remains. Neither
inbound handler reads a card body to start work, and only GitHub Projects is
adapted. The user wants the fuller shape: agents
working boards a team already uses (GitHub Projects, Jira, Linear), moving
cards and landing handoffs on columns, with each team owning its runtime,
agents, skills, and MCP servers.

This note is scoping, not design. It records what the documents do and do not
contain, isolates the decision that has to be made before any design work,
lists what the delivered slice already gives, and hands a later `/rpi` research
pass the external unknowns. It does not propose a schema, a contract change, or
a chart change. Line numbers were checked against the tree on 2026-12-11.

## What the documents contain

The board vocabulary is absent from the project's documents. Before this note,
across every `*.md` outside `.factory/`, `kanban`, `jira`, `linear`,
`github projects`, `backlog`, and `issue tracker` occurred zero times, and
`board` and `ticket` occurred once each, in the same sentence of FR-4:

> "Support isolated workspaces, private projects, org charts, atomic
> single-owner task checkouts, and persistent ticket threads."
> (`product_requirements_document_prd.md:21`)

That is a requirement line. It has no schema, no state machine, no column
model, and no adapter. The named workspace and task-management inspirations,
Paperclip and Multica, are platform-hosted components, not adapters to a team's
external board (`product_requirements_document_prd.md:4`, `:47`,
`infrastructure_helm_kubernetes_specification.md:19`).

| What the idea needs | What exists today | Citation |
| --- | --- | --- |
| A board as the work queue | FR-4 names "task boards" and "persistent ticket threads" once, with no model | `product_requirements_document_prd.md:21` |
| An external board the team already uses | No mention of any tracker; Paperclip and Multica are platform-owned | `product_requirements_document_prd.md:4`, `:47`, `infrastructure_helm_kubernetes_specification.md:19` |
| Agents that move cards | A terminal run moves its card to a column and comments; a signed board webhook now wakes the workspace squad's card workflow, but no handler reads a card body | `internal/workflow/workflow.go:235-249`, `internal/handoff/handoff.go:79-157`, `internal/httpapi/hooks.go`, `internal/cardworkflow/workflow.go` |
| A handoff that lands on a column | Move and comment, each read back; a refused read-back records `board_move_unconfirmed:` | `internal/handoff/handoff.go:79-157` |
| A per-team runtime | Isolation is designed: namespace, queue, and database per team | `product_requirements_document_prd.md:41`, `infrastructure_helm_kubernetes_specification.md:30-31`, `architecture_decision_records_adrs.md:6` |
| Per-team agents, skills, and MCP servers as one unit | Skills are `SKILL.md` diffs the Meta-Agent proposes; MCP is gateway filtering keyed on JWT claims | `product_requirements_document_prd.md:37`, `architecture_decision_records_adrs.md:30`, `infrastructure_helm_kubernetes_specification.md:38-46` |

The shipped slice makes the gap sharper. `RunCreate` requires `workspace_id`,
`project_id`, `spec_id`, and `agent`; `model` is optional and, when present,
overrides the resolved agent's default
(`api/openapi/control-plane.yaml:499-548`). `workspace_id`, `project_id`, and
`spec_id` are attribution strings copied onto a run and its telemetry; `agent`
selects one definition from the workspace snapshot. None of them describes the
runtime, the skills, or the board connection. The contract has five run paths
plus the board hook (`api/openapi/control-plane.yaml:25-256`), and the pull
hook is served alongside them; neither hook is a per-team runtime or board
configuration resource. A per-team runtime, a per-team set of agents, skills,
and MCP servers, and a board connection are new control-plane concerns, not a
configuration flag on an existing resource.

## The gating decision

Before any adapter, schema, or contract work, one question has to be answered:
**is the external board the system of record for card state, or does the
platform own the board?** "System of record" here means the authoritative answer
to which column an item is in and what transition is legal next. The two
choices produce different failure handling and different products.

### Option A: the external board is the system of record

The tracker owns the item, its column, and its workflow. The platform stores an
`external_ref` to the item and owns only the run. An agent moves a card by
calling the tracker's API, and the platform reads card state from the tracker.

- **Card state.** Authoritative in GitHub, Jira, or Linear. The platform may
  cache it, but a cache is never the truth.
- **Transitions.** The tracker's model wins. Jira offers named transitions that
  depend on the current status (`developer.atlassian.com`, [V6]); the platform
  may only issue a transition the tracker offers. GitHub Projects exposes
  status as a single-select field ([V1]); Linear uses team-scoped workflow
  states ([V8]).
- **Failure handling.** A move can half-fail: the API call may succeed, time
  out, or commit without a response. The board is authoritative, so the
  platform reads the item back, compares the observed column with the intended
  one, and either confirms the move or retries it. If it cannot establish the
  outcome, the run ends `failed` while the card stays where the board says it
  is. The contract has no `unknown` status today, so the `/rpi` pass has to
  decide whether to add one or record the ambiguity in `error`.
- **Who is authoritative when the call half-fails.** The board. The platform
  never assumes a move happened. The run can be failed while the card is still,
  and the card is never moved by an inference from run state.

This choice forecloses a platform-native board, uniform workflow semantics
across teams, and operation without a reachable tracker. It also means FR-4's
"atomic single-owner task checkout" cannot be enforced in the platform database
alone; it needs a claim or lease recorded where the board can see it.

### Option B: the platform owns the board

The platform stores the item, its column, and its transitions, and pushes a
projection to the external tracker. Card state is platform state.

- **Card state.** Authoritative in the platform. The tracker is a view.
- **Transitions.** The platform's state machine wins, and the adapter maps it
  onto the tracker's statuses or transitions where a mapping exists.
- **Failure handling.** A failed push is retried; board drift is a projection
  defect that a reconciler repairs by re-pushing. A half-failed call does not
  change the platform's truth.
- **Who is authoritative when the call half-fails.** The platform. It can
  always retry the push from its own record.

This choice forecloses teams keeping their existing board as the work surface,
and it forces every team onto the platform board or onto a one-way mirror. It is
the shape the documents imply through Paperclip, but the slice does not build
Paperclip, and a bidirectional mirror would create two writers for one fact.

### Recommendation

**Make the external board the system of record for card state, and keep the
platform as the system of record for the run.** One writer per fact: the
tracker owns the column, the platform owns execution status. The join is the run
id stored on the item.

The reasoning is structural rather than stylistic. The board already has a
workflow, and the platform already has a run lifecycle; mirroring either into
the other creates a second writer and turns every half-failed call into a
consistency bug. This option also matches the user's per-team autonomy: a team
keeps its tracker and adds its runtime, agents, skills, and MCP servers in a
platform-side workspace config. And it keeps FR-7 intact, because the tracker's
webhooks, not polling, drive changes
(`product_requirements_document_prd.md:24`).

The cost is concentrated in the adapter: identity, credentials, concurrency,
and tracker heterogeneity all have to be solved there. Option B is the better
choice only if the platform must be the sole authority or if supporting several
trackers is judged too expensive. That is a product decision the next phase
should not make by accident.

| Choice | Card state | Half-failed move | Forecloses |
| --- | --- | --- | --- |
| External board | Tracker | Board wins; read back, reconcile, fail the run if unresolved | Platform-native board, uniform workflow, offline operation, platform-only checkout |
| Platform board | Platform | Platform wins; retry the push from its own record | Teams keeping their board as the workflow, adapting Jira transitions, low-friction onboarding |

## What already exists to build on

| Asset | What it gives a board integration | Citation |
| --- | --- | --- |
| Per-run identity and four attribution dimensions | `workspace_id`, `project_id`, `spec_id`, and `agent` are required on every run; the claims JWT binds the same values | `api/openapi/control-plane.yaml:273-315`, `architecture_decision_records_adrs.md:54`, `product_requirements_document_prd.md:28` |
| A per-run key that dies with the run | The workflow revokes on every terminal path and the revoke is idempotent | `docs/run-api.md:44-46`, `:62-78` |
| One pod per run | The Sandbox and pod are named `run-<id>`, and the template never restarts | `docs/harness-support.md:60-66` |
| Terminal state from the pod, not a board | `succeeded` and `failed` come from the Sandbox/pod condition; the workflow is the only writer of `Run.status` | `docs/run-api.md:10-27` |
| FR-7's prohibition on polling loops | Event-driven wakeups are a decision, with khook deduplication | `product_requirements_document_prd.md:24`, `architecture_decision_records_adrs.md:18` |
| NFR-1's isolation model | Namespace `ws-<workspace_id>` and Kueue queues per team | `product_requirements_document_prd.md:41`, `infrastructure_helm_kubernetes_specification.md:30-31` |

Two of these assets are designed but not exercised by the slice. The run API's
default `SANDBOX_NAMESPACE` is `control-plane`, not a per-workspace namespace
(`docs/run-api.md`, Configuration), and the store is in memory with one replica
(`docs/run-api.md`, Retention, scale, and durability). The per-run key and the
attribution dimensions are real in the slice; the per-team isolation story is
still a target.

Part of the join now exists. A board delivery resolves a project to a workspace
and wakes one Temporal workflow per card; the workflow id (`card-<workspace>-
<project>-<item>`) is the claim for that card, and the card ledger and durable
run metadata record the runs it started. That claim is a Temporal execution
identity, not a lease with an expiry visible to the board or the run API:
nothing prevents a public run create from naming the same card. FR-4 asserts
atomic single-owner checkouts (`product_requirements_document_prd.md:21`) but
no lease exists in the contract, the workflow, or the store.

## Creating a board view

`factoryctl board-view` creates or updates one saved view on a GitHub Projects
v2 project, so a new workspace gets its board layout without opening the GitHub
UI. It is the only board write the command performs.

```sh
factoryctl board-view --project 1 --name "AgentArch status view" \
  --layout board --filter "label:demo"
```

| Flag | Meaning |
| --- | --- |
| `--project` | GitHub project number, required |
| `--name` | View name, required; also the idempotency key |
| `--layout` | `board`, `table`, or `roadmap`; default `board` |
| `--filter` | Optional GitHub project filter for the view |
| `--token-env` | Environment variable holding the token; default `GITHUB_TOKEN` |
| `--dry-run` | Print the GraphQL operations without calling GitHub |

The command looks up the project's views and updates the view whose name
matches, or creates one when no view has that name. Running it twice therefore
leaves one view, not two. It prints the view id and number.

It never creates fields, options, or columns. A board's columns are the
project's existing `Status` single-select options; the platform does not create
them, and neither does this command. GitHub's `CreateProjectV2ViewInput` has no
`groupBy` input, so a board view groups by `Status` by default, which is what
makes the view show the configured success and failure columns. The command
also does not touch the handoff path: moving cards and posting comments stays
with the run workflow.

The project is resolved through `viewer`, so it must belong to the token's own
user; organization-owned projects need an owner argument that this command does
not take yet. The token needs the `project` scope. A missing project, a token
without project write permission, and a GraphQL error each print the named
error and exit non-zero. `--dry-run` sends nothing and prints the lookup plus
the create and update mutations the real run would choose between.

## Research questions for the `/rpi` pass

These are the questions a research phase must answer before a design is chosen.
Each external claim carries a marker into [Verification status](#verification-status).

1. **What is a column in each tracker?** GitHub Projects exposes status as a
   single-select field with options [V1]; whether a board column is that field
   or a view over it is part of what the pass must pin down. Jira issues have a
   status and named transitions whose availability depends on the current status
   [V6]; whether a Jira board column is that status or a separate board-level
   mapping is part of the same question. Linear issues
   carry a team-scoped workflow state (`stateId`) with categories such as
   Backlog and Triage [V8]. The pass must produce a canonical mapping and decide
   whether a team may define arbitrary columns.
2. **Can a transition be conditional on a version or etag?** This is the
   concurrency question. GitHub's `updateProjectV2ItemFieldValue` shows no
   precondition [U1]. Jira's transition endpoint documents 409 but not as a
   version precondition [U2]. Linear's `issueUpdate` shows no version field
   [U3]. If no tracker offers compare-and-set, the platform needs a claim
   protocol that does not depend on the tracker (see the sketch).
3. **What identity does an agent present?** The options are a GitHub App
   installation or a personal access token with the `project` scope [V1], a Jira
   OAuth 2.0 app or token with Jira scopes [V6], and a Linear personal API key or
   OAuth2 app [V8]. The pass must determine which identity appears in the
   tracker's audit trail, whether it can be scoped to one board or team, and
   whether it is a bot account or a borrowed user token [U8].
4. **How are per-team credentials held?** FR-10 forbids secrets in agent pods,
   and the control plane already reads its own credentials from a Kubernetes
   Secret (`product_requirements_document_prd.md:29`,
   `architecture_decision_records_adrs.md:12`, `docs/secrets.md:40-46`). A board
   adapter needs a per-workspace Secret or an external secret store, never a
   value injected into a run pod. Which tracker supports credentials scoped to
   one team, and what is the rotation path? [U8]
5. **What do the rate limits do to a fleet?** GitHub GraphQL allows 5,000 points
   per hour per user and 5,000 per installation (up to 12,500), with secondary
   limits of 2,000 points per minute and 100 concurrent requests [V3]. Linear
   allows 2,500 requests per hour per API-key user, or 5,000 per OAuth-app user,
   plus a complexity budget [V5]. Jira's app and user limits are open [U4]. The
   pass must model N concurrent runs against those numbers, including burst and
   backoff, and decide whether a fleet shares one identity or one per run.
6. **What is the webhook security and replay model?** GitHub uses
   `X-Hub-Signature-256`, HMAC-SHA256 over the payload [V2]. Linear uses
   `Linear-Signature`, HMAC-SHA256 over the raw body, with `Linear-Timestamp`
   and a recommended 60-second replay window [V4]. Jira uses `X-Hub-Signature`
   as WebSub `method=signature`, with `X-Atlassian-Webhook-Identifier` stable
   across retries and `X-Atlassian-Webhook-Retry` for the retry count [V7].
   Linear and Jira document retries; GitHub's redelivery policy and all three
   ordering guarantees are open [U9]. The pass must choose a dedupe key, a
   replay window, and an ordering assumption.
7. **Can an item carry the run id as a queryable field?** GitHub Projects has a
   text field type usable through `updateProjectV2ItemFieldValue` [V1], but
   server-side filtering by a field value is open [U5]. Jira custom fields and
   JQL are open [U6]. Linear custom fields or labels are open [U7]. If the run
   id is not queryable, the platform stores the item-to-run mapping and queries
   by item id.
8. **What is a handoff on a board?** A move to a column, an assignment, a
   comment, a subtask, or a linked issue? Can the tracker make the move and the
   comment atomic, and does it accept an idempotency key? [U10] The answer
   decides whether the adapter needs an outbox.
9. **What is a team, and what is a board?** One board per team, one board with
   team views, or one board per project? Is the unit a GitHub org/project, a
   Jira project/board, or a Linear team? The per-workspace config object needs a
   key, and the documents currently use workspace, project, and team
   interchangeably (`product_requirements_document_prd.md:41`,
   `infrastructure_helm_kubernetes_specification.md:30`).
10. **What happens when the move returns 5xx or times out?** Does the tracker
    support read-after-write, an idempotency key, or a delivery identifier that
    lets the platform distinguish "not applied" from "applied but unacknowledged"?
    [U10] This is the failure path that decides whether Option A is operable.

## A sketch of the shape, not a design

These four bullets are the smallest shape the research should test. They are
not a contract, a schema, or a backlog.

- **`external_ref` on the run.** `{board, item, column, version}` on the run
  record. The card is referenced, not copied; `version` is whatever precondition
  the tracker can supply, or empty when it supplies none.
- **A `Board` adapter interface.** Read an item, move it with an optional
  precondition, comment, claim, and watch. One implementation per tracker, and
  the adapter owns auth, retries, and signature verification.
- **A claim or lease with an expiry.** Recorded both on the board (assignee,
  label, or run-id field) and in the control plane. It is how FR-4's atomic
  single-owner checkout survives a tracker with no compare-and-set, and how a
  dead run's card becomes claimable again.
- **A per-workspace config object.** Agents, skills, MCP servers, quotas, and
  the board connection, as a control-plane resource. `workspace_id` becomes a
  key to that object rather than an attribution string.

## Why this is a new phase, not a continuation

The delivered slice is single-tenant in practice. It has one in-memory store,
one control-plane replica, one `SandboxTemplate`, one harness, and three-day
Temporal retention (`docs/run-api.md`, Retention, scale, and durability). A
board integration adds a second state machine, an external credential per team,
a reconciliation loop, and a configuration resource that does not exist. It
changes the control plane's concerns from "start and watch a run" to "own a
team's workstream," and it changes the promise from a run API to a multi-tenant
workspace service. That is a new phase, not a flag on the current one.

## Verification status

Markers follow the sibling note `docs/harness-support.md`: `[Vn]` is verified
with a source and a check date, `[Un]` is unverified with what would settle it.
All checks were made on 2026-12-11. The repository references in this note are
checked against the tree on the same date and are not repeated in these tables.

### Verified

| Id | Claim | Source | Checked |
| --- | --- | --- | --- |
| V1 | GitHub Projects v2 is managed through the GraphQL API. `updateProjectV2ItemFieldValue` sets an item's field value, including a single-select option and a text value; a project exposes a single-select Status field with options. Mutation tokens need the `project` scope (`read:project` for reads) and can be a personal access token or a GitHub App installation token. A `projects_v2_item` webhook event exists. | https://docs.github.com/en/issues/planning-and-tracking-with-projects/automating-your-project/using-the-api-to-manage-projects | 2026-12-11 |
| V2 | GitHub webhook deliveries carry `X-Hub-Signature-256`, an HMAC-SHA256 hex digest of the payload prefixed with `sha256=`, computed with the webhook secret. | https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries | 2026-12-11 |
| V3 | The GitHub GraphQL primary rate limit is 5,000 points per hour per user and 5,000 points per hour per GitHub App installation, rising with repositories and users to a cap of 12,500. Secondary limits include 2,000 points per minute for GraphQL and 100 concurrent requests. | https://docs.github.com/en/graphql/overview/rate-limits-and-node-limits-for-the-graphql-api | 2026-12-11 |
| V4 | Linear sends `Linear-Signature`, a hex HMAC-SHA256 of the raw body signed with the webhook secret; `Linear-Timestamp` is in milliseconds and Linear recommends rejecting deliveries more than 60 seconds off. `Linear-Delivery` is a UUID per delivery. Failed deliveries retry up to three times after 1 minute, 1 hour, and 6 hours. | https://linear.app/developers/webhooks | 2026-12-11 |
| V5 | Linear API keys are limited to 2,500 requests per hour per user; OAuth apps to 5,000 per hour per user. API-key requests get 3,000,000 complexity points per hour, and one query may not exceed 10,000 points. Over-limit GraphQL responses are HTTP 429 with `RATELIMITED` and `Retry-After`. | https://linear.app/developers/rate-limiting | 2026-12-11 |
| V6 | Jira Cloud REST v3 exposes `GET` and `POST /rest/api/3/issue/{issueIdOrKey}/transitions`. The POST takes a transition id and optional fields/update, returns 204, and documents 409 Conflict among its responses. The transitions available depend on the issue's current status. | https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issues/ | 2026-12-11 |
| V7 | Jira Cloud webhooks can be signed with a secret and carry `X-Hub-Signature` as WebSub `method=signature` (HMAC). `X-Atlassian-Webhook-Identifier` is unique per tenant and stable across retries; `X-Atlassian-Webhook-Retry` counts retries. Delivery retries up to five times with 5-15 minute randomized backoff, and REST-registered webhooks expire after 30 days unless refreshed. | https://developer.atlassian.com/cloud/jira/platform/webhooks/ | 2026-12-11 |
| V8 | Linear's API is GraphQL at `https://api.linear.app/graphql`, authenticated with a personal API key or OAuth2. `issueUpdate` sets `stateId`; states are team-scoped workflow states, and an issue created without one lands in the team's first Backlog state, or Triage when that feature is on. | https://linear.app/developers/graphql | 2026-12-11 |
| V9 | A real `projects_v2_item` delivery describes a column move as: `action: "edited"`; the item as `projects_v2_item.node_id` (`PVTI_…`); the issue behind it as `projects_v2_item.content_node_id` (a sibling scalar, `I_…`, never a substitute for the item); the project as `projects_v2_item.project_node_id`; the project **number** only inside `changes.field_value.project_number`, as a JSON number, with no top-level `project_number`; the changed field as `changes.field_value.field_name` (`"Status"`); and each option as `{id, name, color, description}`. The actor is `sender.login`. Organization webhooks receive the event; creating one needs organization-owner rights and the `admin:org_hook` scope, and GitHub sends a `ping` delivery when the hook is created. | Recorded delivery `652fd584-f681-11f1-9320-1f9d5b1b83c6` on organization `agentarchdev`, project 1; fixture `internal/webhook/testdata/projects_v2_item.edited.json` | 2026-12-12 |
| V10 | GitHub does not automatically redeliver a failed delivery: a delivery answered `400` stayed failed, one attempt, with no retry. Manual redelivery from the delivery log resends the same `X-GitHub-Delivery` guid as a new delivery record. | Same recorded delivery, answered `400` before the decoder was corrected and `202` after; the delivery log holds one record per manual attempt | 2026-12-12 |

### Unverified

| Id | Claim still open | What would settle it |
| --- | --- | --- |
| U1 | Whether GitHub Projects v2 exposes a version, etag, or other precondition on `updateProjectV2ItemFieldValue`, and whether two concurrent field updates can both succeed. | The Projects v2 API reference or schema for a precondition input, or two concurrent mutations against one item with the observed result. |
| U2 | Whether Jira's 409 on `POST /rest/api/3/issue/{issueIdOrKey}/transitions` is a version precondition or a generic conflict, and whether two concurrent transitions can both apply. | The workflow and transition API docs, or two concurrent transitions with different transition ids against one issue. |
| U3 | Whether Linear's `issueUpdate` accepts a version or etag precondition. | The Linear GraphQL schema for a version input field, or a concurrent-update test. |
| U4 | Jira Cloud rate limits for OAuth 2.0, Connect, and Forge apps, including per-user burst behavior. | Atlassian's rate-limit documentation for the relevant app type, or a measured burst against a test tenant. |
| U5 | Whether GitHub Projects v2 can filter items by a custom field value server-side, rather than fetching items and filtering client-side. | The Projects filtering docs, or a GraphQL query that filters `items` by a field value. |
| U6 | Whether a Jira custom field can hold the run id and be used in JQL and webhook filters. | Jira custom-field and JQL docs, or a test issue with the field and a matching JQL/webhook filter. |
| U7 | Whether Linear has custom fields, or only labels, for a run id, and whether either is filterable in GraphQL. | The Linear GraphQL schema and filtering docs. |
| U8 | Whether GitHub App installation tokens, Jira OAuth 2.0 app tokens, and Linear OAuth app tokens can be scoped to one team or board and produce an audit trail that names the agent. | Each provider's authentication, authorization, and audit-log docs, or a test action observed in the audit log. |
| U9 | Webhook ordering guarantees for all three trackers. For GitHub, whether an *automatic* redelivery ever happens (a failed delivery was not retried, see V10) and for how long a delivery stays available to redeliver by hand. | Provider webhook delivery docs, a longer observation of a failed GitHub delivery, or an observed out-of-order delivery. |
| U10 | Whether each tracker can make a move plus a comment atomic, and whether any accepts an idempotency key or a delivery identifier that distinguishes "not applied" from "applied but unacknowledged". | The mutation and webhook docs, or a retry test after an induced timeout. |

## Status on 2026-12-15

The outbound half is implemented on GitHub Projects v2 and committed in this
repository. A run carries an optional `external_ref` naming a project item.
When the run reaches a terminal status, its workflow moves the card to the
workspace's success or failure column, posts one comment naming the run id, the
status, the workspace, and the budget, and reads each mutation back. The
handoff runs after the run key is revoked, so a stalled board cannot keep a
credential alive.

The inbound half is also implemented for GitHub Projects v2 and committed in
this repository:

- **Unified App hook.** `POST /v1/hooks/github` verifies `X-Hub-Signature-256`
  (HMAC-SHA256 over the raw body) against `GITHUB_WEBHOOK_SECRET` (Secret key
  `githubWebhookSecret`), caps the body at 1 MiB, answers `503` when the secret
  is unset and `401` when the signature does not match. After verification it
  dispatches by `X-GitHub-Event`: `pull_request` and `pull_request_review`
  follow the pull-request intake path, `check_run` follows the bounded PR
  feedback ingress, and `projects_v2_item` and `issue_comment` follow the
  board path; any other verified event is acknowledged with `202` without side
  effects. The handler returns `400` for an unreadable or oversized body and
  for a handled event without `X-GitHub-Delivery`. A live check on 2026-12-15 delivered real
  `projects_v2_item` and `issue_comment` payloads to a host control plane
  through a temporary organization webhook, proving those payload shapes and
  the issue-node-to-card mapping. Later on 2026-12-15 the `agentarch-coding`
  App webhook URL was pointed at the stable edge
  `https://hooks.agentarch.dev/v1/hooks/github` (JSON content type, secret
  matching cluster `githubWebhookSecret` and `githubPullWebhookSecret`) with
  events `issues`, `issue_comment`, `projects_v2_item`, `pull_request`, and
  `pull_request_review` and permissions including `issues: write`,
  `repository_projects: write`, and `organization_projects: write`. A live
  App-path capture through that edge delivered a signed `projects_v2_item`
  move (HTTP 202; leader question comment authored by
  `agentarch-coding[bot]`), a signed `issue_comment` `/answer q-1 other ...`
  (HTTP 202; App-bot confirmation, answer recorded for `member-bolacha`, one
  `answer_recorded`, card still in `Todo` — the trigger move placed it there
  and the answer moved nothing), and a second `/answer q-1
  fast` (HTTP 202; App-bot refusal with state, ledger, and board unchanged).
  Scratch cleanup was verified. That capture subscribed the App to `issues`,
  `issue_comment`, `projects_v2_item`, `pull_request`, and
  `pull_request_review`; the bounded PR-feedback path additionally requires the
  App to subscribe to `check_run` with `Checks: read` (and `Issues: write` for
  its marked pull-request comments). No live PR-feedback delivery or follow-up
  run has been captured.
- **Board path.** For `projects_v2_item` and `issue_comment` deliveries, the
  handler deduplicates by `X-GitHub-Delivery` in a durable delivery record,
  decodes a `projects_v2_item` column change or an `issue_comment` `/answer`
  command, and resolves the project number to the workspace whose published
  squad owns that board. Unrouted boards are acknowledged with `202`. The
  handler signals the card's Temporal workflow (workflow id
  `card-<workspace>-<project>-<item>`, the claim) and returns `202` without
  reading the card, calling GitHub, calling a model, or creating a pod. The
  card workflow maps columns through `squad.yaml`: `leader` runs one leader
  turn, `agent` starts one run for the stage's role, `human` parks the card
  until a named approver (or any `User` when the approvers list is empty)
  moves it out, and `none` does nothing. It also enforces rework and attempt
  caps and can opt into child cards and runs. See [squad.md](squad.md).
- **Pull-request hook and lesson loop.** Pull events may arrive on the unified
  App route above, signed with `GITHUB_WEBHOOK_SECRET`, or on the dedicated
  `POST /v1/hooks/github/pull` route, which keeps its own
  `GITHUB_PULL_WEBHOOK_SECRET` (`githubPullWebhookSecret`) check and answers
  `503` when that secret is unset. Both routes use the same pull handler,
  which caps the body at 1 MiB and returns `202` without a GitHub call, model
  call, or pod. It joins a human `CHANGES_REQUESTED` review, a review
  dismissal, or an unmerged closed pull request to its coding run by
  branch/body markers and durable run metadata; stale-head reviews and
  unresolved roles start no lesson, and configured platform board logins
  (`GITHUB_BOARD_LOGINS`, chart `githubBoardLogins`) are excluded from the
  human-reviewer check. An eligible delivery writes one create-only rejection
  signal and starts `lesson-<rejection id>` or, on dismissal,
  `lesson-retire-<rejection id>` by deterministic workflow id. The lesson turn
  makes one tool-free model call through a capped ephemeral key and writes one
  create-only outcome; a valid candidate opens at most one **draft** lesson PR
  in the configuration repository through the separate `agentarch-lessons`
  App, which has no ready, approve, merge, or label path. Dismissal retires an
  open draft by closing it with a withdrawal comment. The checked-in
  pull-delivery fixtures are synthetic/redacted GitHub-shaped payloads; on
  2026-12-14 a live check against a temporary host control plane verified
  GitHub-signed deliveries with the real cluster secret — a `ping`, an
  `installation`, and an unlinked closed draft `pull_request` — which were
  HMAC-verified and accepted. On 2026-12-15 the live App-path capture at the
  stable edge delivered a signed `pull_request.opened` for a draft PR (HTTP
  202, accepted and ignored) and a signed `pull_request_review.submitted` for
  an unlinked `COMMENTED` review (submitted after marking the PR ready because
  GitHub refuses `REQUEST_CHANGES` on one's own PR; HTTP 202, accepted and
  ignored as `review_state`, with no rejection, lesson, runmeta, or decisions
  row). That live review was `COMMENTED` and unlinked rather than
  `pr_not_linked` or a linked-run rejection. No live linked-run rejection
  delivery or lesson publication turn has been captured; check 16 uses signed
  synthetic deliveries on both the unified and dedicated routes. See
  [run-api.md](run-api.md#durable-run-metadata-and-pull-request-ingress).
- **Pull-request feedback auto-fix.** A verified completed failing `check_run`
  (conclusion `failure`, `timed_out`, `cancelled`, `action_required`, or
  `startup_failure`; not a platform or configured board App; PR head and base
  repositories match the payload repository on every available `full_name`,
  numeric `id`, and trailing-slash-normalized `url` signal, with at least one
  signal compared and no conflict; PR head matches the check head; head
  branch `agentarch/run-<run id>`; run metadata repo and card match) and a human
  `CHANGES_REQUESTED` review on the unified route signal the linked card
  workflow with a non-column `pr_feedback` event. A `check_run` sender may be a
  GitHub App bot (GitHub Actions on an App-pushed PR): the sender is recorded,
  not treated as a human gate, while the check and suite App slugs/names are
  matched exactly against the platform Apps and configured board logins. When
  both `pull_requests` arrays are empty, the handler routes pull request number
  `0` with the managed branch and head commit; the card workflow activity does
  one bounded read-only lookup for the single open same-repository PR at that
  branch and head commit, ignoring a missing, closed, fork, mismatched or
  lookup-error candidate without touching card state. A fork PR is ignored at
  ingress and again by the card activity. The dedicated
  `POST /v1/hooks/github/pull` route keeps its rejection/lesson behavior and
  does not signal auto-fix. The webhook request makes no GitHub, model, or pod
  call; the card activity reads the pull request's open state, head/base
  repositories, and current head with the read-only `prread` token. Positive
  proof is required: an existing card-owned `claim_pull_requests` link whose
  branch and original run match the feedback branch and run. Unlinked, fork,
  foreign-card, and mismatched links are ignored without a comment. The card preserves its stage, gate, approvals,
  and human rework attempt, starts at most one follow-up per update and three
  per card (independent of `max_attempts`) on the same linked branch and open
  pull request, and settles each started follow-up to `succeeded` or `stopped`
  when its run ends. Closed or merged pull requests, stale heads, unavailable
  state, the cap, a busy coding slot, a refused start, a wrapper no-change
  result, and every failed, canceled, timed-out, budget-exhausted, or
  workflow-error follow-up record a skip or stop and post one marked card
  comment and one marked PR comment. Every started, skipped, or stopped card
  and PR comment names the feedback source (failed check name and conclusion,
  or changes-requested review and reviewer), the full trigger head commit, and
  the disposition (`started`, `skipped <reason>`, or `stopped <reason>`);
  transient skip, terminal skip and run stop
  markers are delivery- or run-scoped, so each required comment posts while a
  retry of the same delivery or stop stays deduped. Nothing is queued or polled. A started
  follow-up and terminal skips (`closed`, `merged`, `stale_head`, `cap`)
  durably consume the `(repository, pull request, head SHA)` key; transient
  skips (`coding_busy`, unavailable state, refused start) leave it retryable so
  a later delivery for the same head can try again. Trigger, start, and skip
  ledger ids are delivery-token scoped; the stop ledger id is deterministic per
  linked pull request and head (`pr-fix:<key>:stopped`), while the stop comment
  marker is scoped to the follow-up run (`pr-fix-stop:<key>:run:<run-token>`).
  Platform comments are never human senders and cannot retrigger. The
  coding wrapper receives only the linked `AGENTARCH_BRANCH` and bounded
  untrusted `AGENTARCH_FEEDBACK`, keeps its guards and token, commits on top,
  fast-forward pushes, and reuses the open PR; its marker block is framed with
  a fresh nonce so harness output cannot forge a result, pull-request, or stop
  marker. The pinned `0.6.0` coding-harness image is the multi-arch digest
  built from commit `091c582` by `runtime-image.yml` workflow_dispatch run
  `49941715888`; it contains this wrapper, the marker frame, the writable
  per-run Go module cache, and AgentArch-only baked chart injection cleaned up
  before staging.
- **Run output on the card.** The handoff comment also carries the run's own
  output, so a reader sees what the agent produced without opening the
  platform: a collapsed `<details>` block with the final answer from the run
  pod's log, capped at 4,000 characters, plus a Grafana trace link when
  `GRAFANA_URL` is set. The reads are bounded: up to 64 KiB from the head for
  the trace line, and up to 1 MiB from the tail for the answer. A longer answer
  is cut with a truncation note; a log older than the 1 MiB tail is reported as
  exceeding the read bound, not as missing output. A missing, empty, or
  unreadable log still posts the existing comment facts and records why the
  output is absent; the handoff never fails because of the artifact.

| Half | State |
| --- | --- |
| Outbound move and comment | Implemented on GitHub Projects v2; exercised against a stub |
| Run output on the card | Implemented from the pod log, unit-tested; the live demo posts it to a real card |
| Inbound board hook and card workflow | Implemented: signed delivery on `POST /v1/hooks/github` wakes a squad card workflow; exercised against `cmd/board-stub` in checks 12-15; durable claim contention and stale-token fencing in check 20; real `projects_v2_item` payload shape captured 2026-12-15 through a temporary organization webhook, and an App-signed `projects_v2_item` move through the stable `https://hooks.agentarch.dev/v1/hooks/github` edge returned 202 with the leader question comment authored by `agentarch-coding[bot]`; board Secret `agentarch-board-agentarch-live` uses App fields (`app_id`, `installation_id`, `private_key`, `webhook_secret`, no `token`) |
| Signed comment intake and question answers | Implemented: `/answer <question-id> <option> [reason]` records the answer, posts one confirmation, starts no pod, refuses a second distinct answer, and keeps gate moves separate; exercised against `cmd/board-stub` in check 23; real `issue_comment` payload shape and `/answer` flow captured 2026-12-15 through a temporary organization webhook, and an App-signed `/answer` through the stable edge recorded the answer for `member-bolacha` (one `answer_recorded`, board `Todo`, App-bot confirmation) while a second distinct answer returned 202 and App-bot refusal with state, ledger, and board unchanged; scratch cleanup verified |
| Ledger and attribution | Implemented: card/run/pull ledger reads with cursor paging and `factoryctl ledger`; stable member or workspace/service actors from `members.yaml`; checks 21-22 |
| Independent verification stage | Implemented: catalogue `verify` bundle pinned to the published runner digest; check 25 runs live pass/fail verify pods, proves read-only checkout, checks, model review, `verification_recorded`, and `on_success`/`on_failure` board landing |
| Inbound pull hook and lesson loop | Implemented: unified App route dispatches `pull_request` and `pull_request_review` to the pull handler, and the dedicated `/v1/hooks/github/pull` route keeps its own secret; check 16 also posts a signed pull delivery to the unified route; rejection signal, lesson turn, draft lesson PR and dismissal retirement exercised in checks 16-19 against stub GitHub and a local lesson gateway stub; live signed ping/installation/unlinked closed-PR deliveries verified 2026-12-14; live App-signed `pull_request.opened` and unlinked `COMMENTED` `pull_request_review.submitted` accepted and ignored as `review_state` on 2026-12-15; no live linked-run rejection or lesson publication turn captured |
| Pull-request feedback auto-fix | Implemented: unified route dispatches `check_run` (bot sender accepted, exact self-App/board-login exclusion, same-repo identity by available `full_name`/`id`/`url`; empty PR arrays routed for card-activity bounded PR-by-head lookup) and human changes-requested review feedback to a non-column card event; card requires a card-owned pull-request link whose branch and original run match (migration 0003 backfills pre-existing links), preserves stage/gate/approvals/attempt, caps at three follow-ups per card, leaves transient skips retryable while terminal skips/started consume the head, settles follow-up outcomes, and stops closed/merged/stale/unavailable/capped/busy/refused/no-change/failed/canceled/timed-out/budget-exhausted/workflow-error with delivery- or run-scoped marked card and PR comments naming source, full head commit, and disposition; follow-up run uses the same branch/PR with `AGENTARCH_BRANCH` and bounded untrusted `AGENTARCH_FEEDBACK`; check 26 drives it against `cmd/board-stub` with signed deliveries, including empty-array fallback and repeated/terminal marker paths; no live PR-feedback delivery or follow-up run captured; coding-harness image pinned to the `0.6.0` digest built from `091c582` via run `49941715888` |
| Live GitHub semantics | Outbound proven with a static token on 2026-12-11 and with App fields in `agentarch-board-agentarch-live` in the 2026-12-15 credential pilot and live App-path capture. Real `projects_v2_item` and `issue_comment` payload shapes were captured on 2026-12-15 through a temporary organization webhook; the `agentarch-coding` App then delivered signed `projects_v2_item`, `issue_comment`, `pull_request`, and unlinked `COMMENTED` `pull_request_review` events through the stable `https://hooks.agentarch.dev/v1/hooks/github` edge, with App-authored board comments and verified scratch cleanup. The helper edge is manual-start and stopped when not running; GitHub does not retry while it is stopped |
| Claim or lease on a card | Implemented in Postgres: a card claim has a holder, expiry, and fencing token; a second create for a live card returns `409 card_claimed`, and a stale holder cannot move or comment |
| Card-body startup | Not built; board and pull-request webhooks never read a card body to start work. The comment route reads only the delivery's comment payload and does not mutate GitHub |
| Labels and properties | Not built |
| Jira or Linear | Not built |
| Several projects per workspace | Not supported |

This applies Option A narrowly: the tracker owns the card's column and the
platform owns the run. The platform never infers a move from run state. If the
read-back does not show the intended column, the run's `error` records
`board_move_unconfirmed:` and the card stays where the board says it is. The
workspace's mapping comes from `factory.yaml`'s `board:` block and is pinned
into the run at create; the credential comes from the Secret
`agentarch-board-<workspace_id>`, read at handoff time. The ConfigMap of the
same name is a one-release fallback for a run created before the mapping was
pinned; it holds the project number and the two columns, and a current run does
not read it.

### What the stub proves

The automated proof is check 7 of `scripts/acceptance/run-slice.sh`. It starts
`cmd/board-stub`, a host process built from this tree that answers the same
GraphQL shapes the adapter sends, and drives real runs through the host control
plane, the real workflow, the real adapter, and the real Kubernetes reads. The
check records seven handoff scenarios: a successful run whose card lands in
`Review` with one comment naming the run, the status, and the budget; a canceled
run in `Blocked` with its own comment; a failed run, made deterministic by a
model the local proxy has no deployment for, in `Blocked` with its own comment
and no `board_move_unconfirmed:`; an injected 504 on the move, which leaves
`board_move_unconfirmed:` in the run's `error` and the card where it was; a
workspace with no Secret, whose error names
`Secret control-plane/agentarch-board-ws-nosecret`; a workspace missing
`private_key`, whose error names the key; and a workspace naming a success
column the board does not define (`"Deployed"`), whose error names the column.
Each error scenario leaves the card where it was. A workspace with no `board:`
mapping is refused at create, with the 422 that names the missing block, in the
same check; the handoff is never reached.

Check 7 does not drive `budget_exhausted`. The workflow classifies only a
failed pod as budget exhaustion, and the shell runner makes one model call;
the proxy allows that first call at zero spend, so the pod succeeds and the run
ends `succeeded`. The status is unit-tested, and the ordering is checked
(`ClassifyBudget` runs before the terminal write and the handoff after it, so
the handoff sees the final status), but no cluster run ends that way. The user
accepted this gap on 2026-12-11T19:31Z.

That covers the platform's path in those scenarios: workspace resolution,
column choice, the move, the comment, and the read-backs that confirm or
refuse them. The 422 contract cases are covered by check 1 and the handler
tests, not by check 7. The transcript of a pass is written to
`ledger/evidence/acceptance-<timestamp>.md`.

Check 26 uses the same stub's deterministic GitHub REST surface (including
pull-request issue comments) to drive signed `check_run` and changes-requested
review deliveries through the card workflow: it asserts one linked branch and
PR across three follow-ups, preserved card column/gate/approvals/attempt,
marked card and PR comments, durable dedupe, bot/self-App/closed/merged/stale/
busy/cap stops, no forbidden GitHub call, and ledger facts.

What the stub cannot prove is GitHub's semantics: the live GraphQL schema and
field ids, an App installation token against a real installation, the
visibility of a comment immediately after it is posted, two concurrent writers
on one item, and rate-limit responses. One handoff ran against a live
GitHub project on 2026-12-11T21:09Z with a static token: it moved a card,
read the column back, commented, read the comment back, and restored the
column, so the schema, the field and option ids, and both read-backs are
observed. On 2026-12-15 an App credential pilot and the live App-path capture
verified the `agentarch-coding` App against project 1 (scratch issue create,
add, Status read/move, App-authored comment, cleanup), and the board Secret
`agentarch-board-agentarch-live` was migrated to App fields. Concurrent
writers and rate limits remain unobserved. The live records are under
`ledger/evidence/`.

### Draft issues cannot be commented on

A GitHub Projects *draft issue* is a card that exists only on the project. It
was typed into the project itself, so it has a title and a body but no issue in
any repository. GitHub's `addComment` takes the id of an issue or a pull
request, and a draft issue is neither, so the platform cannot post on it.

A run whose `external_ref` names a draft issue is accepted at create and does
its work, but it cannot land: the handoff has no comment to post. The handoff
detects the card's type on the read it already makes and refuses before the
move, so the card stays where the board has it. The run's `error` records
`board_move_unconfirmed:` followed by the sentence that names the cause and the
workaround. The prefix is the handoff's existing label for any handoff that did
not complete; the sentence after it is the part that says what to fix.

The workaround is a real issue. Create the issue in the repository, add it to
the project, and name that item in `external_ref`; a real issue can be moved
and commented on. The workspace's mapping, columns, and credential are
unchanged.

The refusal happens at handoff, not at create, so the run still spends its
budget first. Refusing at create would need a board read and a credential on
the create path, which the handler does not take today. That cost stays open
until a create-time board check exists.

### Limits

- **GitHub records no audit entry for a project item edit.** The platform's own
  run `error` and evidence records are the audit for who moved a card; there is
  no GitHub audit entry for the edit to consult.
- **GitHub's filter escaping is unobserved.** This adapter reads by item id and
  does not filter, so the limit does not bite here; a future lookup that
  filters on a field value has to settle it first.
- **A board is routed only when its workspace publishes a squad.** The inbound
  route table maps (provider, project number) to the workspace whose squad owns
  the board. A workspace whose factory carries a `board:` block but no
  `squad.yaml` contributes no route at all, so its deliveries are verified,
  recorded, and then ignored as unrouted — the answer is a 202 and the log line
  is `webhook ignored an unrouted board`, because a board this deployment does
  not manage is a normal answer. The index is loaded at start and rebuilt on
  the factory sync cadence; a failed reload keeps the routes that already
  worked. An earlier build built the table once at boot, so a workspace
  republished after boot was not routed until a restart (observed on 2026-12-14
  while standing up a live card against a real project: the delivery was
  accepted and ignored with those words, and the snapshot the pointer named
  carried the board mapping with no squad). The reload loop is the fix for the
  republish case, not for the missing-squad case. The pull hook does not
  require a squad route: it joins by run metadata and the workspace snapshot,
  and a workspace with no metadata role and no unique squad role records
  `role_unresolved` and starts no lesson.
- **PR feedback has no queue, automatic redelivery, or approval path.** A busy
  workspace coding slot stops the update with a `coding_busy` skip; nothing
  queues it or retries when the slot frees, but the skip does not consume the
  head, so a later delivery for the same head can try again. Unavailable PR
  state and a refused start behave the same way. A workspace whose edge is
  stopped receives no GitHub automatic redelivery, and a manual redelivery
  with the same delivery id is acknowledged without side effects. Follow-ups
  never mark a PR ready, approve, merge, or dismiss a review, and the App must
  subscribe to `check_run` and hold `Issues: write` for the marked PR comments.
  The wrapper changes, marker nonce frame, and catalogue pin are in the
  published `0.6.0` coding-harness image (built from `091c582` via run
  `49941715888`).
- **A reused connection to GitHub can fail once.** The adapter uses Go's
  default transport, which keeps an idle connection for 90 seconds while
  GitHub's edge closes its own earlier, so a mutation can find the socket
  already closed and come back as a transport error rather than a response. It
  is retryable, and both `Move` and `Comment` re-read before acting, so a retry
  cannot move a card twice or post its comment twice; if the retries run out,
  the run records `board_move_unconfirmed:` and the card is left as observed.
  The window is narrow but unmeasured. A transport with an idle timeout shorter
  than GitHub's, or with keep-alives off, would remove it.

### The App credential question

The per-workspace Secret accepts either an App installation or a static token. The 2026-12-11
manual run used a static token. On 2026-12-15 the App question was settled on this installation:
with `issues: write`, `repository_projects: write`, and `organization_projects: write`, the
`agentarch-coding` App installation could read and write project 1 in the credential pilot and
live App-path capture, and `agentarch-board-agentarch-live` was migrated from a static token to
App fields (`app_id`, `installation_id`, `private_key`, `webhook_secret`, no `token`). The static
token remains a supported fallback. The unified
App route uses one platform-level secret (`GITHUB_WEBHOOK_SECRET`) for both board and pull events;
the dedicated pull route keeps a separate `GITHUB_PULL_WEBHOOK_SECRET`, and both exclude
token-board logins from human-reviewer checks through `GITHUB_BOARD_LOGINS`. The outbound adapter
is unaffected either way: the credential is a Secret field, not a second code path.

### What stays unbuilt

The inbound board and pull-request surfaces ship for GitHub Projects v2, but
the following remain unbuilt:

- **No labels or properties, Jira or Linear, or card-body startup.** Board
  and pull-request deliveries never read a card body to start work: a board
  delivery starts work only by moving a card among the columns of a workspace
  squad's configured stages, pull deliveries record rejection signals and
  (on the unified route) bounded feedback follow-ups, and signed comment
  deliveries only record command answers. Labels, properties, Jira and Linear
  are not adapted.
- **Persistent compute is not built.** Card claims and fencing are durable in
  Postgres, but `compute.mode: persistent` is refused; the repository
  catalogue carries a digest-pinned verify bundle and check 25 exercises the
  live verify pod.
- **No card creation or id field from the outbound half.** The outbound half
  creates child cards when a squad opts into children, but does not create the
  parent card and does not write the run id onto a card as a field; the
  comment and run metadata are the link in this direction.
- **No live linked-run rejection or lesson publication turn.** The pull
  fixtures are synthetic/redacted; a live GitHub-signed `ping`, `installation`,
  and unlinked closed draft `pull_request` were accepted through a temporary
  tunnel on 2026-12-14. On 2026-12-15 the live App-path capture through the
  stable `https://hooks.agentarch.dev/v1/hooks/github` edge proved App-signed
  `projects_v2_item` move and `/answer` confirmation/refusal (App-authored
  board comments, one `answer_recorded`, second answer refused with state,
  ledger, and board unchanged), App-signed `pull_request.opened` acceptance,
  and an unlinked `COMMENTED` `pull_request_review.submitted` accepted and
  ignored as `review_state`; no rejection, lesson, runmeta, or decisions row
  was created and scratch cleanup was verified. The live review was
  `COMMENTED` on an unlinked PR, so a linked-run rejection and a lesson
  publication turn remain uncaptured live. The helper is manual-start only and
  the edge is stopped when not running; GitHub does not retry while it is
  stopped, and App delivery history remains in GitHub. See
  `ledger/evidence/live-app-path-capture.md`.

The per-workspace board Secret's `webhook_secret` field is still part of the
App key shape but is not read by the shipped inbound routes; the unified App
route authenticates with the platform-level `GITHUB_WEBHOOK_SECRET`
(`githubWebhookSecret`), and the dedicated pull route with
`GITHUB_PULL_WEBHOOK_SECRET` (`githubPullWebhookSecret`).

Q1 is settled for this adapter: the column is the `Status` single-select field.
Q2 and Q10 are answered for GitHub (no precondition and no idempotency key, so
a read-back is the only confirmation). Q3 and Q4 are partially answered by a
per-workspace App installation or static token, with no rotation path. Q6 is
answered for GitHub's inbound hooks (HMAC-SHA256 over the raw body, delivery-id
deduplication for board deliveries, no automatic redelivery) while ordering
and redelivery history remain open; the unified App route verifies one
`GITHUB_WEBHOOK_SECRET` and dispatches board and pull events, and the dedicated
pull route verifies `GITHUB_PULL_WEBHOOK_SECRET` and accepted live GitHub-signed
ping, installation, and unlinked closed-PR deliveries on 2026-12-14. On
2026-12-15 the unified App route accepted live App-signed `projects_v2_item`,
`issue_comment`, `pull_request.opened`, and an unlinked `COMMENTED`
`pull_request_review.submitted` ignored as `review_state`; linked-run rejection
and lesson publication remain covered only by signed synthetic acceptance
deliveries. Q5, Q7, and Q9 remain open, and the Jira and Linear paths are
untouched.
