# The factory as a service

This note captures the product the user described beyond the delivered slice: a
factory that a team defines in a folder of YAML, driven from the board the team
already uses, attributed to the people who move the cards, and reachable in
Slack. It records what exists, groups what the vision adds, names the problems
that will decide whether the thing works, proposes a phase sequence with an
acceptance for each phase, and ranks the decisions the user has to make. It is
scoping: no code, no contract change, and no chart change follow from it.

Claims are marked. A `file:line` citation was checked against the working tree
on 2026-12-12, whose `HEAD` is `9e97c27`. `docs/run-api.md` and
`docs/board-integration.md` are being edited while this note is written, so
citations into them name the section instead of a line. An external claim
carries a source number from [Sources](#sources) and the date it was checked.
Anything else is marked **(unverified)** with the test that would settle it.
Where this note disagrees with those two files, they win; they describe what
runs.

## What exists today

| Capability the vision names | What exists | Citation |
| --- | --- | --- |
| A run the platform owns end to end | Seven statuses, a Temporal workflow, one pod per run, a revoked key at the end | `internal/runs/runs.go:27-33`, `RunWorkflow`, `internal/workflow/workflow.go:138-371` |
| A contract for starting and watching a run | Five routes: create, read, cancel, approval, internal revoke | `internal/httpapi/router.go` |
| A card a run belongs to | `ExternalRef {provider, board, item}`, accepted only at create; a replay with a different reference is a 409 | `internal/runs/runs.go:51-55`, `api/openapi/control-plane.yaml:237-259`, `docs/run-api.md`, Board handoff |
| An outcome landed on the board | Move to a column, then a comment, each read back; after key revoke; failure becomes `board_move_unconfirmed:` in `error` | `internal/workflow/workflow.go:235-249`, `internal/handoff/handoff.go:79-157` |
| A board connection per workspace | Secret `agentarch-board-<workspace_id>` (App identity or static token) and a ConfigMap (project, success and failure columns) | `internal/boardconfig/config.go:27-98`, `internal/boardconfig/k8s.go:29-102` |
| A decision about a column | One rule, in Go: `succeeded` lands in the success column, every other terminal status in the failure column | `internal/boardconfig/config.go:59-64` |
| A principal that acts | One static dev bearer token, constant-time compared; it refuses to start in production; no user, no roles | `internal/auth/auth.go:45-76` |
| Attribution on a run | Claims carry run, workspace, project, spec, and agent; five telemetry attributes name the same fields plus the key alias | `internal/claims/jwt.go:42-46`, `internal/sandbox/k8s/adapter.go:353-373` |
| A key that belongs to someone | One key per run, alias `run-<id>`; `GenerateRequest.UserID` exists and the caller leaves it empty | `internal/httpapi/runs.go:255`, `internal/httpapi/runs.go:298-303`, `internal/litellm/litellm.go:32-33` |
| A state for "someone must answer" | `waiting_for_approval` is written while a workspace's approval gate waits before the Sandbox exists; no in-pod harness prompt maps to it | `internal/workflow/approval.go`, `api/openapi/control-plane.yaml`, `docs/run-api.md` |
| Proof the handoff works | Nineteen acceptance checks; the seventh runs the handoff against `cmd/board-stub` | `scripts/acceptance/run-slice.sh`, `docs/run-api.md`, End-to-end acceptance |

The shape of the gap is narrow and specific. Everything the slice does is
outbound: a run that already exists stamps a card. Nothing reads a card, so a
team cannot start work from its board, and the only way to start a run is to
call `POST /v1/runs` with `workspace_id`, `project_id`, `spec_id`, and `agent`
(`model` is optional and only overrides the agent's default)
(`api/openapi/control-plane.yaml:273-315`). The first three are labels on a run
and its telemetry; `agent` names a definition in the workspace snapshot. None
of them describes the runtime, the skills, or the board connection. The
credential for inbound already exists and is unused — `webhook_secret` is
required in the Secret shape, and `docs/run-api.md` (Board handoff) says it is
reserved for the inbound phase — and the config code says the same about
writing the run id onto the card (`internal/boardconfig/config.go:35-38`). The
slice has proved the write path once against live GitHub, on the static-token
credential: the 2026-12-11T21:09Z handoff moved a card, read it back, commented,
read the comment back, and restored the column. The App installation path has
not run against a private project, so that question stays open
(`docs/run-api.md`, Board handoff → Limits; `docs/board-integration.md`, The
App credential question).

## What the vision adds

**A factory in a folder.** Agents, runtimes, skills, orchestrators, and MCP
servers defined as YAML that the control plane reads. A team stands up its own
factory by writing and reviewing configuration, not by writing Go. Today the
control plane has no such input: configuration is environment variables and
per-workspace Kubernetes objects (`internal/config/config.go:161-170`,
`internal/boardconfig/config.go:15-98`), and nothing describes an agent.

**The board as the control surface.** The team plugs in the board it already
uses (GitHub Projects first) and says what happens **in each column**: an agent
with skills runs, an orchestrator runs, or nothing happens. A card entering a
column is the event that starts work, not a person calling an API.

**An orchestrator that acts on the card.** It moves the card, adds labels, sets
properties, comments, attaches artifacts, and asks a person when it needs an
answer. Today the platform's whole vocabulary for a card is read, move, and
comment (`internal/board/board.go:39-45`); labels, properties, and questions
do not exist.

**A run attributed to a person.** A key is generated for the person who moved
the card, so spend and audit name a human rather than a workspace. Today the
run's key belongs to no one (`internal/httpapi/runs.go:298-303`), and the claims
cannot carry an identity (`internal/claims/jwt.go:42-46`).

**Questions and approvals in Slack.** A direct message when one person's input
is needed, a channel message when the team is needed, and buttons that open the
card in the platform or approve sending the task to the next phase. Today the
platform has no outbound notification and no inbound surface other than the
four run routes.

**One inbound surface.** Board webhooks and Slack interactions arrive at the
same control plane, which decides what a card event and an approval click mean.
The alternative — a separate ingress per integration — moves the hard part
(identity, replay, who may approve) into every integration.

What this does not change: the board stays the system of record for card state
and the platform stays the system of record for the run
(`docs/board-integration.md`, The gating decision). That answer was
recommended there and nothing in the vision argues with it; the vision adds
that the board is also the place work *enters* the platform, not only where it
is stamped on the way out.

## The hard problems

Five problems decide whether the vision works. Each is cheap to get right early
and expensive to change later.

### H1. From a board actor to a key

**Why it is hard.** Four actor namespaces exist and none of them is a platform
principal: a GitHub login, a Slack user id, a Jira account id, and the platform's
own bot. Today there is no principal at all — one static bearer authenticates
every caller (`internal/auth/auth.go:45-76`) — and the run's claims carry no
user (`internal/claims/jwt.go:42-46`), while the key type has a `UserID` field
that is never set (`internal/litellm/litellm.go:32-33`,
`internal/httpapi/runs.go:298-303`). A key is minted per run and revoked when
the run ends (`internal/workflow/workflow.go:214-228`), which means there is no
object that outlives a run and could belong to a person, and nothing in the
platform creates, lists, or revokes such an object. The board makes this
worse: when the platform moves a card, GitHub records the edit as no audit
entry at all (`docs/run-api.md`, Board handoff → Limits), so the board's
history cannot be the attribution record.

**What a wrong choice forecloses.** A workspace-level key with the person's
name only in a label forecloses per-person spend and per-person revocation,
because the spend record is bound to the key, not to the label
(`internal/litellm/litellm.go:29-42`). A key minted per card action forecloses a
stable audit trail unless the run stores the actor alongside it, and it spreads
credentials across every delivery. Treating an unknown or absent board account
as "the workspace" is the safe default but has to be an explicit rule, or the
first bot account that moves a card will be billed to someone.

**What would settle it.** One provider is already explicit: Linear's data-change
payload carries an `actor` that may be a `User`, an OAuth client, or an
`Integration`, and may be null when the actor was deleted ([S8], checked
2026-12-11), so "who moved the card" can arrive as a non-person. What is
**(unverified)** is the same for GitHub and Jira, and whether an installation
token's activity attributes to the App rather than to a person: the access
documentation describes people and teams, not Apps ([S6], checked 2026-12-11).
The settling test is a live one: register a webhook on a scratch project, move
one card by hand and one with the App's token, and read the delivery's actor
field for each. `docs/board-integration.md` (The App credential question)
leaves the credential itself open.

### H2. One inbound surface for boards and Slack

**Why it is hard.** Four verification schemes, one public endpoint, and timing
budgets that forbid doing the work in the request.

| Surface | Proof it is genuine | Ack budget | Redelivery | Source |
| --- | --- | --- | --- | --- |
| GitHub webhooks | `X-Hub-Signature-256`, HMAC-SHA256 over the raw body | 10 s, then the delivery fails | None automatic; manual or scripted redelivery | [S5], [S7] |
| Slack interactivity | `X-Slack-Signature` = `v0=` + HMAC-SHA256 of `v0:<timestamp>:<body>`; reject timestamps older than 5 min | 200 within 3 s | Retries on non-200 | [S1], [S2] |
| Jira webhooks | Shared secret signature and a stable webhook identifier | Not documented in [S9] | 5 retries at 5–15 min; dynamic registration expires after 30 days | [S9] |
| Linear webhooks | `Linear-Signature` over the raw body, timestamp within 60 s | 200 within 5 s | 3 retries at 1 min, 1 h, 6 h | [S8] |

The consequence is a shape, not a preference: the handler verifies, dedupes on
the provider's delivery id, enqueues, and returns 200 — all before any run
starts. Slack's interactive payload arrives as a form body with a JSON
`payload` field, a click is a `block_actions` payload, the `trigger_id` in it
expires in 3 s and is single-use, and `response_url` works up to 5 times within
30 minutes ([S1], checked 2026-12-11). So an approval click cannot do the work
and cannot be answered later by replaying the request; it needs a signed,
single-use token minted when the message was sent.

Approval authority is the second half. A Slack click arrives as a Slack user id
and a board move arrives as a GitHub login; if both are not resolved to the
same platform principal, "who approved this" is a string in a log. And because
Slack's button `value` is controlled by whoever renders the message, an unsigned
value lets a crafted payload name any run and any decision.

**What a wrong choice forecloses.** Doing the work inside the handler fails
Slack's 3-second budget and GitHub's 10-second budget, and every retry becomes a
second run. Trusting an unverified body — a shared secret in a URL, a header
compared without the raw body — makes a public endpoint that starts runs for
anyone. Storing approvals only in Slack forecloses the platform's ability to say
what happened when Slack's retention or a workspace's plan changes. Routing each
integration through its own ingress forecloses one place to answer "may this
person approve this card".

**What would settle it.** The approval-authority question is internal (decide
D5). The external part is settled: no provider redelivers reliably enough to be
the only trigger, so the dedupe and the reconciliation story are ours.

### H3. Per-column policy as a schema

**Why it is hard.** A column is not a portable object. On GitHub it is the value
of a view's column field, conventionally a single-select `Status` whose options
a team names freely; the adapter hardcodes that field name
(`internal/board/github/adapter.go:406`). On Jira a column is a board-local
grouping of statuses and a move is a workflow transition; on Linear it is a
team-scoped workflow state with a fixed category order (research findings, [S8],
[S9]). So a policy cannot say "column 3"; it has to name a provider-specific
column and be validated against the board before a card depends on it.

Three rules are missing and each one is a decision, not an implementation
detail. **Precedence:** a card can match a column and a label condition at the
same time, and two files can define the same column. **The unconfigured column:**
does the factory do nothing, refuse, or fall back to a default? Doing nothing
silently is how a team concludes the product is broken. **Versioning:** a run
that started under configuration v3 must finish under v3, or a card can be
moved by a policy that no longer exists.

Today the entire policy is one Go method: status maps to a column, success or
failure, and nothing else (`internal/boardconfig/config.go:59-64`). There is one
project per workspace (`docs/run-api.md`, Board handoff → Limits), so even the
board identity is not yet a variable.

**What a wrong choice forecloses.** Putting prompts and instructions inline in
the policy turns the config file into a second codebase with no tests and no
version control of its own. Keying policy on a column's display name means a
rename silently disables a factory. Shipping policy without a version pin means
every config change is a change to work in flight. Making the unconfigured
column an error on the card means a team's half-built board floods its own
issues.

**What would settle it.** Nothing external; this is a schema decision (D3), but
it is gated on the provider question: a schema designed only for GitHub's
single-select field will not fit Jira's transitions, and the phase sequence
should not pretend otherwise.

### H4. Artifacts

**Why it is hard.** "Attach artifacts" is the first place the platform has to
store a run's output, and there is no artifact concept anywhere today. A run
holds status, error, budget, and its external reference; the sandbox is a
busybox runner that sleeps for a configured number of seconds
(`deploy/templates/sandboxtemplate.yaml:58-99`); the only channel from run to
board is one comment whose body names the run, the status, the workspace, and
the budget (`internal/handoff/handoff.go:184-193`). So the question is not how
to attach a file to a card. It is who stores a run's output, who may read it,
and how a link in a Slack message or on a card resolves for a person who is not
logged into the platform.

Three homes are plausible and they have different permission models. On the
board, an artifact inherits the repository's access: cheap, familiar, and
useless to a Slack user without a GitHub session. In the platform, it inherits
the platform's auth, which does not exist yet beyond one bearer. In an external
object store, it inherits whatever signed-URL scheme is built, plus retention.

**What a wrong choice forecloses.** Board-native storage forecloses serving an
artifact to a Slack user without leaking a repository credential. Platform
storage without an access check forecloses any claim that artifacts are private.
Attaching on every run forecloses the cheap version of the feature, where an
artifact is a link the orchestrator chooses to write rather than a file the
platform must keep forever.

**What would settle it.** GitHub's attachment semantics and whether a Projects
item can carry an attachment at all. No source was checked for this session, so
both are **(unverified)**. The settling test is to read GitHub's documentation
on attaching files to issues and comments, upload one, and open the returned URL
in a browser with no GitHub session; then check `ProjectV2Item`'s content types
for anything attachment-shaped.

### H5. Who owns a card while a run works it

**Why it is hard.** No tracker offers a conditional write. GitHub's item-field
mutation takes no version or etag, Jira's transition endpoint documents no
precondition conflict, and Linear's `issueUpdate` takes no version ([S8], [S9]).
That is a reading of documented inputs, not a documented guarantee, and
`docs/run-api.md` (Board handoff → Limits) records the same limit for this
platform: GitHub's update carries no precondition. Nothing in the platform
prevents two runs from naming one card, and both will move it
(`docs/run-api.md`, Board handoff → Limits). The claim therefore has to live
in the platform with a fencing token, and the obvious home — the in-memory
store — dies with the process (`internal/runs/runs.go:165-167`).

A claim also has to answer a question the board cannot: is the claim per card or
per column? Per column forbids two cards in the same column from running
concurrently, which a team will not accept. Per card means one card, one run,
and a second card event while the first run is live is either ignored or queued.

**What a wrong choice forecloses.** A claim held only in workflow state makes
Temporal's workflow-id rules the concurrency control, which works but is hard to
read from an HTTP handler that wants to answer "is this card busy" without a
query. A claim held only in memory is lost on restart, after which two runs
again own one card. A claim written onto the board is advisory by construction,
because no tracker can refuse the second writer.

**What would settle it.** Whether a run must survive a control-plane restart is
already answered no by the store and yes by the vision, so the store has to
change before inbound; and whether a single project may run two cards at once,
which is almost certainly yes and makes the claim per card.

## The phase sequence

Five phases, each with a user-visible outcome and its own acceptance. Every
phase is gated on a decision from the next section; the sequence says what
order the work makes sense in, not what the user has decided.

| Phase | User-visible outcome | Gated on |
| --- | --- | --- |
| 1. A card starts a run | Move a card into a column; exactly one run appears, and the existing handoff stamps the card when it ends | D1 (decided), plus one live outbound handoff |
| 2. The factory is a folder | Edit YAML, and the next run uses the new agent, skills, and MCP servers, with no Go change and no control-plane redeploy | D4 (D7, D8 decided) |
| 3. Policy per column | Each column says what happens — an agent, an orchestrator, or nothing — and the factory honors it | D3 (decided) |
| 4. A run belongs to a person | Spend and audit name the person who moved the card, and a person who leaves can be cut off | D2 (decided) |
| 5. Slack is where people answer | A DM for one person, a channel message for the team, and open/approve buttons that resume exactly one run | D5 (decided) |

### Which of the three comes first, honestly

Of inbound webhooks, config-as-code, and per-column policy, the smallest phase
that makes "the board controls the factory" true is **inbound webhooks**.

The reason is that the other two do not change the causal direction. Config as
code makes the factory definable, but a run still starts from
`POST /v1/runs`; the board remains a place outcomes are written. Per-column
policy has nothing to observe columns with until something reads a card, so it
cannot come before inbound at all. Only inbound turns a card into work.

The honest caveat is that inbound alone is a trigger, not a factory. A card
event with nothing to route to produces a run with no definition behind it. So
Phase 1 carries one deliberately minimal rule — one column, one agent, one
file — instead of the full policy schema. That is the smallest thing that is
both real and true: a team edits a file, drops a card in a column, and work
happens without calling the API.

The counter-argument deserves stating, because it is the strongest one against
this order: inbound inherits every unknown the outbound slice has not settled.
The handoff has run once against a live GitHub project, but only on a static
token. The App credential has not shown that it can see a private project's
items, and the installation flow has never run
(`docs/run-api.md`, Board handoff → Limits; `docs/board-integration.md`, The App
credential question). Building a card-triggered run on a credential that might
not be able to read the card would be building on sand.
That is why Phase 1 is gated on one live outbound handoff rather than starting
with it. If that handoff fails, the credential decision (D1's third option)
comes first and the phase order shifts by one.

### Phase 1 — A card starts a run

**Outcome.** A person who has never seen the platform moves a card into the
configured column on a GitHub Projects board. A run appears, attributed to the
workspace, and the existing handoff lands the card in the success or failure
column with one comment naming the run. No API call, no CLI.

**Needs.** A public HTTPS route for one provider; the workspace's existing
`webhook_secret` (`internal/boardconfig/config.go:31`, `:96`); verification over
the raw body with `X-Hub-Signature-256`; dedupe on `X-GitHub-Delivery`; a
resolution from `(provider, board)` to a workspace, because a webhook does not
arrive carrying a workspace id; a claim keyed on the card, per H5; a durable
place for the dedupe record and the claim, because the current store is
in-memory and single-replica (`internal/runs/runs.go:165-167`); and one file that
names the column and the agent. `ExternalRef` already carries the three fields
the run needs (`internal/runs/runs.go:51-55`), and a run created this way should
carry the reference from birth rather than being re-pointed later.

**Acceptance.** Moving a card into the column produces exactly one run.
Redelivering the same delivery id produces no new run. Moving the card again
while a run is live produces no second run and one comment naming the run
already working the card. A missing or wrong signature returns 401 or 403 and
creates nothing. A run created this way finishes through the existing handoff
and the card lands in the configured column with one comment. Killing the
control plane mid-run and restarting it leaves the claim intact and the card not
double-claimed.

**Deliberate omissions.** No labels, properties, or attachments. No questions to
a person. No Slack. No user attribution — the run belongs to the workspace. No
column policy beyond the one column. Jira and Linear untouched. No reconciler,
so a webhook GitHub never sends is a card that never runs; that limit is
documented, not hidden.

**What it proves, and does not.** It proves the board can start work. It does
not prove no card is ever missed: GitHub never redelivers automatically ([S5],
checked 2026-12-11), and no tracker offers a conditional write, so the platform
can neither demand a delivery nor atomically claim a card.

### Phase 2 — The factory is a folder

**Outcome.** A team changes one file in its repository and the next card run
uses the new agent, skills, and MCP servers. Nothing is rebuilt and the control
plane is not redeployed. A bad file is rejected with the field named, before any
pod is created.

**Needs.** A schema for an agent definition that names its runtime bundle —
image, extra tools, secret references, and default model together, with a run
naming the agent and never the image (D7) — plus the orchestrators and MCP
servers a definition references; a loader (D4 decides Git, CRD, or ConfigMap);
validation that rejects unknown fields, in the codebase's existing habit
(`internal/httpapi/runs.go:47-85`); a resolved snapshot recorded on the run so the
run can be explained later; a base image that supplies the pod contract, with
agent layers adding tools on top; and runtime skills shipped inside that image,
versioned with the API and backed by a CLI (D8), so loading a definition can
check that the image carries the skill names it uses. Two things a definition
names are not yet definitions: operator skills are today `SKILL.md` diffs the
Meta-Agent proposes (`product_requirements_document_prd.md:37`,
`architecture_decision_records_adrs.md:30`), and MCP is gateway filtering keyed
on claims (`infrastructure_helm_kubernetes_specification.md:38-46`).

**Acceptance.** A file with an unknown key or a missing required field is
rejected with the field named and no run starts. A valid change takes effect on
the next run with no control-plane restart. A run started under version v3
completes under v3 after v4 is applied and the run records which version it
used. A definition naming a skill or MCP server that does not resolve fails
before a pod is created, and the failure names the definition.

**Deliberate omissions.** No per-column routing yet — one definition for the
board. No authoring UI. No validation of a definition against a live board; that
arrives with policy.

### Phase 3 — Policy per column

**Outcome.** A team writes what happens in each column. A card in *Design*
starts a planner with two skills; a card in *Review* starts an orchestrator; a
card in *Done* does nothing. An orchestrator acts on the card: it moves it,
labels it, sets a property, comments, and can ask a person — which surfaces on
the card, not yet in Slack.

**Needs.** The policy schema from H3 with provider-specific column identity; a
documented precedence rule; a defined unconfigured-column behavior; a version pin
so a run finishes under the configuration it started with; the action set on the
board, which today is read, move, and comment only
(`internal/board/board.go:39-45`); and a wait state for "a person must answer".
`waiting_for_approval` now has a writer for the platform approval gate before
`CreateRun` ([Run API › Policy and approval](run-api.md#policy-and-approval)),
so the remaining gap in this phase is the resume path from a card: a signal
named by the run rather than a caller polling the API.

**Acceptance.** Two policies matching one column resolve by the documented rule,
not by file order, and the resolution is visible on the run. A card in an
unconfigured column starts nothing and says so on the card at most once. A run
waiting on a person has a reported state, resumes on an answer, and expires with
a reason if nobody answers. A card that leaves the column while a run waits is
handled by a documented rule (continue or abandon), not by a race. An
orchestrator that sets a label or property reads the card back and records
failure when it cannot confirm the change, as the move path already does
(`internal/board/github/adapter.go:73-158`).

**Deliberate omissions.** No Slack, so a "person" is whoever reads the card. No
artifact attachment: the action is named in the schema but not implemented until
D6 is answered. No approval recorded by the board beyond the column it lands in.
No Jira or Linear column model.

### Phase 4 — A run belongs to a person

**Outcome.** A run started by Alice's card move carries Alice as its actor: the
key that pays for the run is hers, the spend record names her, and the platform
can answer "what did Alice's cards cost this month". A person removed from the
workspace cannot start a run, and their existing keys stop working within a
stated window. A card moved by a bot or an account the platform has never seen
produces a run attributed to the workspace, and the record says why.

**Needs.** The identity model from H1; a principal object with a lifecycle
(create on first sight, revoke on removal); a key per person per workspace with
a short TTL, minted where `GenerateRequest.UserID` is now empty
(`internal/httpapi/runs.go:298-303`); an immutable actor recorded on the run
independently of the key, so attribution survives a key bug; and a decision on
what an unknown board account means. The claims will need a field they do not
have (`internal/claims/jwt.go:42-46`), and telemetry a name it does not carry
(`internal/sandbox/k8s/adapter.go:353-373`).

**Acceptance.** A card moved by a known person produces a run whose key and
telemetry name that person. A card moved by an unknown account produces a run
attributed to the workspace, with the resolution recorded, and does not create a
principal. Revocation stops a new run and expires the person's existing key
within the stated window. The board's audit trail is not relied on for
attribution, because GitHub records none for item edits
(`docs/run-api.md`, Board handoff → Limits).

**Deliberate omissions.** No Slack identity linking yet; the person is known by
their board account only. No self-service key management. No SSO.

### Phase 5 — Slack is where people answer

**Outcome.** When the factory needs one person, that person gets a direct
message with the card and two buttons: open the card, and approve sending the
task to the next phase. When it needs the team, a channel gets the message.
Clicking approve advances the card and resumes the run, once. Clicking it twice,
or clicking a stale message, does nothing and says why.

**Needs.** A Slack app installed per workspace with `chat:write` and
`users:read.email` ([S3], [S4], checked 2026-12-11); the install flow and the
exact scope set **(unverified)** — settling test is an install against a scratch
workspace and reading the granted scopes; a second verifier on the same inbound
route (`X-Slack-Signature`, 5-minute timestamp window, [S2]); a 200 within 3 s
and the work done asynchronously ([S1]); a signed single-use token in the
button, since `trigger_id` expires in 3 s and `response_url` is usable 5 times
in 30 minutes ([S1]); the approval authority from D5; and the mapping from a
Slack user to the platform principal from Phase 4.

**Acceptance.** A signed `block_actions` POST resumes exactly one run. A request
with a bad signature, or a timestamp older than 5 minutes, is rejected and
changes nothing. Two clicks on one button advance one phase, and the second gets
a message saying the decision was already taken. A user without approval
authority gets a reply but no state change. A DM goes only to the person the
policy names. A run whose approval is never answered expires with a reason and
the card shows it.

**Deliberate omissions.** No Slack-driven card creation. No thread-based
conversation with an agent. No approvals from the board itself, though the board
remains the record of the column the card landed in.

## Open decisions

Ranked by what has to be answered first. Each answer unblocks the phase beside
it; none of them is a detail that can be deferred past the phase that assumes
it. D7 and D8 were decided after the others and are appended rather than
renumbered, so the numbers other notes cite stay stable.

### D1. Does the board start work, and is inbound the next phase?

**Options.** (a) Build inbound now, gated on one live outbound handoff. (b)
Build config-as-code first and keep starting runs from the API. (c) Neither:
settle the GitHub credential against a real project first, then choose.

**Recommendation.** (a), with the gate. Config-as-code alone leaves the causal
direction unchanged, and inbound is the only one of the three that makes the
board the control surface. But the credential question is open and the outbound
slice has never touched live GitHub, so a single by-hand handoff has to pass
before inbound is built on the same path. If the App cannot see a private
project, choose (c): a static token path, and then inbound.

**Decided 2026-12-11T19:38Z: (a).** Inbound webhooks are the next phase, gated on
one live outbound handoff. If that handoff shows an App cannot see a private
project, the static-token path is settled before inbound is built on it.

**Unblocks.** Phase 1, and the shape of the inbound route.

### D2. How does a board account become a platform principal?

**Options.** (a) A principal per person per workspace, created on first
action, with a short-TTL key and the actor recorded immutably on every run. (b)
One key per workspace, with the person recorded only as an attribute on the run.
(c) No user principal; keep the per-run key and attribute to the workspace.

**Recommendation.** (a), but with the run carrying the actor even when the key
is the workspace's — so (a) degrades into (b) cleanly when the board cannot name
a person. That fallback matters because whether the board payload names the
human is **(unverified)** (H1). (c) is the honest description of today and the
one that forecloses per-person spend permanently.

**Decided 2026-12-11T19:38Z: (a), with the actor carried on every run.** The run
records who acted even when the key it used belongs to the workspace, so the
fallback needs no contract change later.

**Unblocks.** Phase 4, approval authority in Phase 5, revocation, and any future
chargeback.

### D3. What shape does a per-column policy have, and what wins a tie?

**Options.** (a) One ordered list, first match wins, unconfigured means nothing.
(b) A map keyed by provider column identity, plus optional label or condition
blocks, with explicit priorities and a validation error on a tie. (c) A single
default policy plus per-column overrides.

**Recommendation.** (b), kept small: a column keyed by provider identity rather
than display name, an optional condition block, an explicit priority, a
validation error when two enabled policies can match one card at the same
priority, and "unconfigured means nothing, said once on the card". First-match
on a file's order is easy to read and impossible to reason about once two teams
edit one repository.

**Decided 2026-12-11T19:38Z: (b).** Policies are keyed by the provider's column
identity, carry an explicit priority, and an ambiguous match is a validation
error rather than a silent order.

**Unblocks.** Phase 3, and the schema Phase 2 must leave room for.

### D4. Where does the factory definition live?

**Options.** (a) A Git repository the control plane fetches and pins by commit.
(b) A Kubernetes custom resource the team applies. (c) The existing
ConfigMap-per-workspace, extended.

**Recommendation.** (a) for the factory definition, (c) only for credentials and
secrets. Git gives review, diff, blame, and portability across providers without
teaching a team `kubectl`; the commit becomes the version the run records, which
is the cheapest versioning story that satisfies H3. A CRD later if teams want
`kubectl apply` semantics, without moving the source of truth.

**Decided 2026-12-12T13:24Z: (a), as an in-repo source directory.** Teams own
`factory/<workspace>/`: a `factory.yaml` for the workspace settings plus one
YAML file per agent under `agents/`, so review and blame happen in the
repository that already holds the code. The control plane publishes the folder
as digest-versioned snapshot ConfigMaps and pins the version the run records; a
mounted source directory or the git-sync sidecar supplies it in-cluster. The
catalogue of runtimes, images, and skills at `factory/catalog.yaml` stays
platform-owned, so a team selects a bundle rather than defining one.

**Unblocks.** Phase 2, and the version pin Phase 3 needs.

### D5. Who may approve a card's next phase?

**Options.** (a) The person or group the policy names, falling back to anyone
with write access to the board. (b) Anyone with write access to the board. (c)
Anyone in the workspace, including a Slack channel click.

**Recommendation.** (a). It keeps authority next to the board's own permission
model, which is where the team already administers access, and it gives the
policy a field for "this column needs the design lead". (b) is the right default
when a column names nobody. (c) makes approval a popularity contest.

**Decided 2026-12-11T19:38Z: (a).** The policy names the person or group; board
write access is the fallback when it names nobody.

**Unblocks.** Phase 5, and the approval half of H2.

### D6. Where do artifacts live, and who can read them?

**Options.** (a) Board-native: a link or an attachment on the card. (b) Platform
storage with signed URLs. (c) Both: the platform stores, the card and the Slack
message link to it.

**Recommendation.** (c), and defer it. Both is the only answer that serves a
Slack user without a repository session *and* keeps the card self-contained, but
it needs an object store, an access check, and a retention policy that do not
exist. Decide before Phase 3 ships the orchestrator's action set, since
"attach artifacts" is one of the actions the policy will name.

**Unblocks.** Phase 3's action set and the content of a Phase 5 message.

### D7. What is a runtime: the agent's bundle, or a request parameter?

**Options.** (a) Each agent definition names its runtime bundle — image, extra
tools, secret references, and default model — and a run names only the agent.
(b) `RunCreate` gains an optional `image`, so a caller picks the image per run.
(c) One platform-wide image, chosen at install time.

**Recommendation.** (a). The tempting shortcut is still visible: the sandbox
request carries an `Image` override (`internal/sandbox/agentrun.go:53-54`) and
the adapter applies it to the pod template (`internal/sandbox/k8s/adapter.go:183`).
The workflow now fills it from the resolved agent's catalogue bundle
(`internal/workflow/activities.go:104`), so a team chooses an image only through
the platform-owned `factory/catalog.yaml`. Wiring the override to `RunCreate`
remains unbuilt and would be wrong. The pod receives the run's virtual key
and the signed claims token through `secretKeyRef`
(`internal/sandbox/k8s/adapter.go:341-351`), so a request-level image is an "execute
arbitrary code with my credentials" parameter: a caller who can name an image can
run anything that reads the key and acts on the card.

**Decided 2026-12-11T20:39Z: (a).** With two constraints that belong to the
decision. A base image supplies the pod contract — entrypoint, span emission,
artifact submission, and reading only the virtual key — and agent layers add
tools on top, so every image inherits conformance instead of retesting it.
Credentials are short-lived tokens minted per run from the agent's identity,
never long-lived keys mounted into the pod, so revocation is immediate and the
audit trail names the run. Today the template supplies the entrypoint and the
span (`deploy/templates/sandboxtemplate.yaml:58-99`), and the pod
authenticates with the key the adapter mounted (`:72`); the claims token is
signed per run with an expiry
(`internal/workflow/activities.go:69-80`, `internal/claims/jwt.go:37-46`); and
the workflow revokes the key at the terminal state
(`internal/workflow/workflow.go:214-228`). Artifact submission is the half that
does not exist yet (H4), so the contract names it before the base image can
implement it.

**Open question: what "the agent's identity" is.** The claims carry an agent
name (`internal/claims/jwt.go:46`), which is a label, not an identity a token can
be minted from. Whether it becomes a service account per agent, per agent per
workspace, or something else, and who rotates it, is not decided here.

**What a wrong choice forecloses.** A request-level image forecloses any claim
that a run executes reviewed code, and it makes the supply chain unauditable. A
platform-wide image forecloses per-team tools and forces every team's tooling
into one build. Bundling tools without the base contract forecloses conformance:
each image rediscovers the entrypoint, the span, and key handling on its own.

**Unblocks.** Phase 2's schema, and the definition a column policy points at.

### D8. Who owns a skill: the runtime or the operator?

**Options.** (a) Two kinds with two owners: runtime skills ship in the base image
and teach an agent to use AgentArch; operator skills live in the repository and
teach a person to use AgentArch. (b) One kind of skill, written by whoever needs it
and shipped with either. (c) All skills in the repository, so they version with
the factory definition.

**Recommendation.** (a). The two kinds have different readers and different
failure modes: a runtime skill is read by an agent mid-run and is wrong when the
API moves; an operator skill is read by a person before a run and is wrong when
the product's workflow changes. Versioning them together forces one to be
replaced for the other's reasons.

**Decided 2026-12-11T20:39Z: (a).** Runtime skills — report progress, submit an
artifact, ask a person — ship in the base image, versioned with the API and
backed by a small CLI, so the prose calls the CLI instead of quoting a request
shape. The OpenAPI checker should assert that the endpoints a skill names still
exist: it already holds the contract to nine invariant groups
(`scripts/check_openapi.py`), and the routes a skill would name
are the three user-facing ones (`api/openapi/control-plane.yaml:24`, `:74`,
`:95`) with the internal revoke route beside them (`:123`). Operator skills — write an
agent definition, read a failed run, choose a column policy — are the kind of
artifact a coding agent loads from its own environment rather than from this
repository: the project skills used while building this slice are installed
locally and are not shipped here, so the pattern is the precedent and the
content is new.

The failure mode being designed out is drift. A skill that quotes an endpoint or
a payload by hand is wrong the day the contract changes, and an agent reading it
fails in a way that looks like a model error. Today nothing connects a skill to
the contract: skills are `SKILL.md` diffs the Meta-Agent proposes
(`product_requirements_document_prd.md:37`,
`architecture_decision_records_adrs.md:30`), and the one checker in `scripts/`
reads the OpenAPI file, not a skill.

**Open question: the CLI is not a run client.** `cmd/` holds `control-plane`,
`board-stub`, `board-smoke`, `meta-agent`, and `factoryctl`, which validates and
publishes team definitions but does not create or watch runs. Whether the
runtime CLI is a new command or a subcommand of an existing binary is not
decided here.

**What a wrong choice forecloses.** Runtime skills in the repository forecloses a
coherent image: the image and its prose version separately, and an old image with
a new skill is wrong in a way nobody notices. Operator skills in the image
forecloses fixing documentation without a rebuild, and turns a docs fix into a
platform release.

**Unblocks.** Phase 2's definition schema, and the meaning of "a skill" when a
column policy names one.

## Suggestions

Three capabilities not in the user's description. They are suggestions, not
requirements, and the first two are cheap.

**S1. A reconciliation pass, not more webhooks.** A low-frequency check that
asks the board about cards the platform believes it is working, to catch a
delivery GitHub never sent ([S5]) or a control-plane restart. The reason is that
inbound cannot be reliable on the provider's side: GitHub never redelivers
automatically, and no tracker offers a conditional write. The rule that makes
this legal already exists — no agent process waits, and a controller reading
external state is infrastructure, not the live-pod polling those documents
forbid (`product_requirements_document_prd.md:24`,
`agent_implementation_guide.md:8`). It turns "a missed webhook is a lost
card" into "a card is late".

**S2. A dry-run column.** A column whose policy runs an agent in propose-only
mode: the run comments what it would do and moves nothing. The reason is trust.
No team hands a factory write access to a live board on the first day, and this
is the cheapest first step — one field in the policy from D3, no new schema.
It also gives a safe place to exercise the identity work from Phase 4 before
anything moves.

**S3. A preflight check for a factory definition.** One command that validates a
definition against the live board and the workspace's Secret: the columns exist,
the field id resolves, the credential can see the project, the required keys are
present. The reason is that the two most expensive failures in this design are
silent ones — an App that cannot see a private project (the open question in
`docs/board-integration.md`, The App credential question) and a column name
that no longer exists.
Both are detectable in seconds before a card is touched, and both are otherwise
discovered by a run that fails after a pod has been created.

## What would change this plan

- **A live handoff fails the App credential test.** Then the single-pattern
  Secret becomes a person's token, identity (D2) gets harder rather than easier,
  and the gate before Phase 1 becomes the whole phase.
- **A tracker other than GitHub becomes the first board.** The column
  abstraction has to generalize before policy ships, because a Jira move is a
  transition and not a field write.
- **The user rejects inbound-first.** Phases 2 and 3 can still ship in that
  order; only the "board controls the factory" claim waits.

## Sources

Checked 2026-12-11.

- **S1.** Slack, handling user interaction: <https://api.slack.com/interactivity/handling>
  (resolves to <https://docs.slack.dev/interactivity/handling-user-interaction>).
- **S2.** Slack, verifying requests from Slack: <https://api.slack.com/authentication/verifying-requests-from-slack>.
- **S3.** Slack, `chat.postMessage`: <https://docs.slack.dev/reference/methods/chat.postMessage>.
- **S4.** Slack, `users.lookupByEmail`: <https://docs.slack.dev/reference/methods/users.lookupByEmail>.
- **S5.** GitHub, handling failed webhook deliveries: <https://docs.github.com/en/webhooks/using-webhooks/handling-failed-webhook-deliveries>.
- **S6.** GitHub, managing access to projects: <https://docs.github.com/en/issues/planning-and-tracking-with-projects/managing-your-project/managing-access-to-your-projects>.
- **S7.** GitHub, validating webhook deliveries and GraphQL rate limits:
  <https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries>,
  <https://docs.github.com/en/graphql/overview/rate-limits-and-node-limits-for-the-graphql-api>.
- **S8.** Linear, webhooks and rate limits: <https://linear.app/developers/webhooks>,
  <https://linear.app/developers/rate-limiting>.
- **S9.** Atlassian, webhooks and the issue transitions endpoint:
  <https://developer.atlassian.com/cloud/jira/platform/webhooks/>,
  <https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issues/>.
