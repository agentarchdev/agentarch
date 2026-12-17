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

## Scaffold a configuration repository with `factoryctl init`

For a new company configuration repository, scaffold the whole tree instead of
assembling it by hand:

```sh
factoryctl init --dir ./company-agentarch-config-repo --workspace my-workspace
```

The command uses the starter workspace and platform catalogue embedded in the
`factoryctl` binary, so the published CLI or container image works without a
checkout of this repository. By default `catalog.yaml` is the catalogue shipped
with the CLI version. Pass `--catalog <path>` to copy a supplied platform
catalogue verbatim, for example the `factory/catalog.yaml` from the platform
release you are installing, so the tree matches that release.

The generated tree is:

```text
<dir>/
├── catalog.yaml                     platform-owned catalogue copied verbatim
├── <workspace-id>/                  seeded from examples/workspace/
│   ├── factory.yaml                 defaults, placeholder board mapping, policy
│   ├── squad.yaml                   routing and placeholder approver
│   ├── members.yaml                 placeholder member ids and logins
│   └── agents/
│       ├── implementation.yaml      placeholder coding instructions
│       └── verifier.yaml            placeholder verify instructions
└── .github/
    ├── CODEOWNERS                   catalogue/platform and workspace/team rules
    └── workflows/factory.yml        calls the reusable factory-validate workflow
```

The generated workflow calls
`agentarchdev/agentarch/.github/workflows/factory-validate.yml` and pins the
validator image by digest. Replacements and next steps printed by the command
cover every placeholder:

- workspace id: the folder name is the workspace id (pass `--workspace`; the
  default is `workspace`);
- board: `factory.yaml` `board.project_number` (initially `"1"`),
  `success_column` and `failure_column`, and the matching `squad.yaml` stage
  column names;
- members and approver: the `members.yaml` logins and display names and the
  `Review` approver in `squad.yaml` (initially `replace-with-maintainer` and
  `replace-with-reviewer`);
- instructions: the placeholder text in both agent files;
- CODEOWNERS: the `@replace-with-team` and `@platform-team` handles;
- validation workflow: pin `--validator-ref` to a platform release commit and
  keep `--validator-image` on the digest that release publishes.

`factoryctl init` refuses an existing non-empty directory or any existing
generated file unless `--force` is passed; unrelated files are preserved.
`--dry-run` lists the files it would write without touching the directory. The
command validates the generated tree with the same loader and platform limits
`factoryctl validate` applies before reporting success, and it never writes
secrets. The starter validates as generated (defaults and placeholder logins
are valid configuration values), and you can re-run validation any time:

```sh
factoryctl validate --source ./company-agentarch-config-repo
```

Use the `factoryctl` binary or image from a platform release that includes
`init` and `board-init` (the currently published `v0.3.1` image digest predates
them; use `go run ./cmd/factoryctl` from a platform checkout until the next
release pins the updated image). The container image entrypoint is
`factoryctl`; mount the parent directory and pass the container path:

```sh
docker run --rm -v "$PWD:/work" \
  ghcr.io/agentarchdev/agentarch/factoryctl:<release-tag-or-digest> \
  init --dir /work/company-agentarch-config-repo --workspace my-workspace
```

## Copy it into your configuration repository

A configuration repository's root **is** the factory source tree: it holds a
platform-owned `catalog.yaml` and one folder per workspace. To add a workspace
to an existing repository by hand, copy the starter directory, rename it to
your workspace id (lowercase letters, digits, dot, underscore, or dash, at most
63 characters), and keep the files inside it:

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
   `factoryctl init` writes both files for you.

## Provision the board and finish onboarding

After the placeholders are replaced, provision the GitHub Projects v2 board that
`factory.yaml` and `squad.yaml` expect:

```sh
factoryctl board-init \
  --owner <github-user-or-org> --owner-type user|org \
  --title "<project title>" \
  --source ./company-agentarch-config-repo --workspace my-workspace
```

Before running it, put a project-scoped token in `GITHUB_TOKEN` (or name
another environment variable with `--token-env`); the token is never printed.
The command finds an existing project by `--title` (or `--project <number>`)
and creates one when none matches, creates a single-select `Status` field when
the project has none, appends any missing options, and creates or ensures a
board view named `Board` (override with `--view` / `--view-layout`). The Status
option order is deterministic: the `squad.yaml` stage columns in declaration
order, then the workspace `success_column` and `failure_column`, with
duplicates removed. Existing options, cards and extra columns are preserved;
columns are never deleted or renamed, so rerunning is safe and changes nothing
when the board already matches. `--dry-run` prints the GraphQL plan without
calling GitHub.

The command reports the project number and the remaining steps:

1. Set `board.project_number` in `<workspace>/factory.yaml` to the reported
   number (quoted string) and align the workspace columns with the Status
   options.
2. Create the platform-owned `agentarch-board-<workspace>` (and git) Secrets as
   described in [Install checklist](install-checklist.md). Never put a token or
   key in the repository.
3. Add the workspace to the platform's `control-plane.factory.workspaces`
   allow-list, point factory sync at the repository, and sync. See
   [Install checklist](install-checklist.md) for the one Helm install and smoke
   check, and [Publish and roll out](team-config.md#publish-and-roll-out) for
   the workspace switch.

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

## Onboarding flow at a glance

1. **Scaffold:** `factoryctl init --dir <config-repo> --workspace <id>` creates
   the valid tree (`catalog.yaml`, workspace folder, CODEOWNERS, validation
   workflow) and lists the placeholders to replace.
2. **Edit:** replace the board project/columns, members, approver, instructions,
   CODEOWNERS handles, and pin the workflow ref and image digest.
3. **Board:** `factoryctl board-init ...` creates or ensures the project,
   `Status` options and board view, then reports the project number.
4. **Secrets and install:** create the platform Secrets using the
   [Install checklist](install-checklist.md), then perform one Helm install.
5. **Sync and verify:** enable the workspace in the platform allow-list, let
   factory sync publish the snapshot, and run the checklist smoke checks.

## Before a workspace can run

Merging the folder is the definition, not publication. The platform's
`control-plane.factory.workspaces` allow-list must name the workspace before a
snapshot exists and a run can use it. Until then the folder is skipped, not
fatal. See [Publish and roll out](team-config.md#publish-and-roll-out).
