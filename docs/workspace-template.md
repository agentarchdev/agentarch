# Starter workspace template

`examples/workspace/` in this repository is a copyable, safe starter for a new
workspace. It ships the defaults, policy, squad routing, member directory, and
two agents a new team needs, with placeholders to replace for your board,
logins, approver, and instructions. The platform's own CI validates it with
the same loader that publishes a configuration repository, so the example
cannot drift out of the accepted shapes.

## What the starter contains

| File | Purpose |
| --- | --- |
| `factory.yaml` | Defaults (`coding`, `deepseek-flash`), a placeholder `board:` mapping, and a `policy:` with a 900/1200 second timeout window, a $5/$20 budget window, and `approval.required: false` |
| `squad.yaml` | `Todo` runs the implementation agent and succeeds to `Verify`; `Verify` runs the verifier and succeeds to `Review`; failures land in `Blocked` (explicitly from `Todo`, and through the workspace `failure_column` from `Verify`); a successful `Blocked` retry returns to `Verify`; `Review` is a human gate; `limits.max_attempts: 3` |
| `members.yaml` | Placeholder stable member ids and GitHub logins, including the `Review` approver |
| `agents/implementation.yaml` | A `coding` bundle agent with placeholder instructions |
| `agents/verifier.yaml` | A `verify` bundle agent with placeholder instructions |

The starter deliberately leaves `approval.required: false`. A new workspace
that requires approval before anyone has configured the approvers would
deadlock its first run. Turn it on with a `timeout_seconds` (at most 3600) once
the people answering approvals are ready.

The starter's `squad.yaml` has no static success/failure cycle: the loader
rejects any cycle across `on_success` and `on_failure` edges outright.
`Todo` fails explicitly to `Blocked`, while `Verify` omits `on_failure` so a
failed verification still lands in `Blocked` through the workspace
`failure_column` without forming a static `Verify -> Blocked -> Verify` cycle.
`Blocked` retry success routes back through `Verify`, and
`limits.max_attempts: 3` bounds how many times a card can rework.

## Copy it into your configuration repository

A configuration repository's root **is** the factory source tree: it holds a
platform-owned `catalog.yaml` and one folder per workspace. Copy the starter
directory, rename it to your workspace id (lowercase letters, digits, dot,
underscore, or dash, at most 63 characters), and keep the files inside it:

```sh
# from your configuration repository root
cp -R path/to/agentarch/examples/workspace my-workspace
```

If you are adding the workspace to this platform repository's own source tree
instead, the same copy goes under `factory/<workspace>/` beside
`factory/ws-acceptance/`.

Then replace every placeholder:

1. **Workspace id.** The folder name is the workspace id. It is the name
   `POST /v1/runs` and the board route resolve, and the suffix of the
   platform-owned Secret `agentarch-board-<workspace-id>`. Rename the folder
   before you merge.
2. **Board.** In `factory.yaml`, set `board.project_number` (a quoted string)
   and the `success_column` and `failure_column` names to columns that exist
   in your GitHub Projects v2 project. `squad.yaml` column names (`Todo`,
   `Verify`, `Review`, `Blocked`) must match the project's Status options too.
   The credential itself stays in the platform-owned Secret; never put a token
   in the tree.
3. **Members and reviewer.** In `members.yaml`, replace the ids, display names
   and GitHub logins with real people. In `squad.yaml`, replace
   `replace-with-reviewer` with the GitHub login of the person or team allowed
   to answer the `Review` gate; that login must also appear in `members.yaml`
   for attribution. Keep `limits.max_attempts: 3` unless your team has a reason
   to lower or raise it within the platform ceiling of 8.
4. **Agents.** Replace the instructions in `agents/implementation.yaml` and
   `agents/verifier.yaml` with your repository's implementation and
   verification expectations. Keep the implementation agent on the `coding`
   bundle and the verifier on the `verify` bundle; the loader refuses swapped
   agents. `factory.yaml`'s `policy.timeout.max_seconds` is 1200 because the
   verify runner's execution cap is 1200 seconds. Raise the workspace maximum
   only if your platform catalogue's verify bundle allows it.
5. **Ownership and CI.** Add a `CODEOWNERS` rule for `/<workspace-id>/`, and
   call the platform's reusable `.github/workflows/factory-validate.yml` from
   your configuration repository with a digest-pinned validator image (see
   [Team-owned agent configuration](team-config.md#validate-before-review)).

## Validate

From your configuration repository root, run the same loader the platform
runs at publish:

```sh
docker run --rm --network none \
  -v "$PWD:/config:ro" \
  ghcr.io/agentarchdev/agentarch/factoryctl@sha256:46cea1e1dce3573c05e5207db856759fa11975210f0d43ad8891645f5bf8d4c7 \
  validate --source /config
```

or, from a checkout of this platform repository, pointed at your configuration
repository:

```sh
go run ./cmd/factoryctl validate --source /path/to/config-repo
```

In this platform repository, `make factory-validate` validates both the
shipped `factory/` tree and the starter under `examples/` against
`factory/catalog.yaml`:

```sh
go run ./cmd/factoryctl validate --source examples --catalog factory/catalog.yaml
```

A valid starter prints `factory: 1 workspace and 2 agents valid`.

## Before a workspace can run

Merging the folder is the definition, not publication. The platform's
`control-plane.factory.workspaces` allow-list must name the workspace before a
snapshot exists and a run can use it. Until then the folder is skipped, not
fatal. See [Publish and roll out](team-config.md#publish-and-roll-out).
