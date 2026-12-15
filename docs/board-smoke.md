# Board smoke check

`cmd/board-smoke` performs the board handoff once against a live GitHub
project. It is the manual companion to the automated acceptance: that check
drives real runs against a stub that answers the adapter's GraphQL shapes, and
this one asks GitHub whether those shapes and the credential actually work.

Run it from the repository root with a scratch project and a scratch card.
It moves the card, comments on it, reads both back, and returns the card to
where it started unless told otherwise.

## What the check proves

- GitHub accepts the GraphQL the adapter sends: the item node, the project's
  `Status` single-select field and its option ids, the field-value mutation,
  and the comment mutation.
- The credential works against a real installation: an App id, installation
  id, and private key, or a static token with project write.
- Read-after-write holds for both changes: the column reads back as the target
  after the move, and the card reports a comment after the post.
- The item id and the column names name real things on one project.

## What it does not prove

- Concurrency. GitHub's update carries no precondition, so two writers on one
  item are not exercised and cannot be detected by this adapter.
- Rate limits, secondary limits, or backoff. The run makes about ten calls.
- Webhooks, signature verification, or a card that starts a run. This tool
  exercises only the outbound handoff; the platform's signed inbound board and
  pull-request webhooks are separate and described in
  `docs/board-integration.md`.
- Card creation, field creation, or a project the token cannot already see.
  The card must exist before the run.
- Any tracker other than GitHub, or more than one project per workspace.

## Before you start

You need:

- A scratch GitHub project with a single-select `Status` field. A project
  created from GitHub's default template has one, with `Todo`,
  `In Progress`, and `Done`.
- One card on that project that is an issue or a pull request. A draft issue
  will not do: the adapter's comments query only covers `Issue` and
  `PullRequest`, and a draft card fails at the comment step.
- The GitHub CLI, authenticated with the `project` scope so you can look up
  ids: `gh auth refresh -s project`.
- A GitHub App, or a personal access token as the fallback below.
- The App's private key on disk, outside this repository. The runbook uses
  `~/.config/agentarch/board-smoke.pem`.

## Create the App and give it access

1. Create a GitHub App under **Settings → Developer settings → GitHub Apps**
   with **Organization permissions → Projects: Read and write** and
   **Repository permissions → Issues: Read and write**. The comment is an issue
   comment, so the repo holding the card matters too.
2. Install the App on the account that owns the project. The installation id
   is the number in the installation's settings URL,
   `.../settings/installations/<id>`.
3. Generate a private key and save it:

   ```bash
   mkdir -p ~/.config/agentarch
   mv ~/Downloads/<app-name>.*.private-key.pem ~/.config/agentarch/board-smoke.pem
   chmod 600 ~/.config/agentarch/board-smoke.pem
   ```

4. Open the project, then **Settings → Manage access → Invite collaborators**
   and look for the App.

GitHub's project access list contains users and teams, and the GraphQL
`ProjectV2Actor` union has no `Bot` member, so the App may not appear in that
search at all. Install it anyway and run the check: step 2 is what tells you
whether the installation token can see the card. A token that sees the project
but none of its items reports the card as absent, which is the first failure
listed below.

### Personal access token fallback

If you only need the one-off check, a classic PAT with the `project` and
`repo` scopes (or a fine-grained PAT with Projects read and write plus Issues
read and write on the card's repository) works with `SMOKE_TOKEN`. It is a
fallback, not the deployment shape: the actions appear in GitHub's audit trail
as the person who minted it, and it outlives the check.

## Find the project number and the item id

The project number is the last segment of the project URL:

```text
https://github.com/orgs/<owner>/projects/<number>
https://github.com/users/<owner>/projects/<number>
```

List the project's items and take the `PVTI_` id of the scratch card:

```bash
gh project item-list <number> --owner <owner> --limit 100 --format json \
  | jq -r '.items[] | [.id, .content.number, .content.title] | @tsv'
```

Or ask GraphQL directly. For an organization project:

```bash
gh api graphql -f query='
  query($owner: String!, $number: Int!) {
    organization(login: $owner) {
      projectV2(number: $number) {
        items(first: 50) {
          nodes {
            id
            content { ... on Issue { number title } }
          }
        }
      }
    }
  }' -f owner=<owner> -F number=<number>
```

For a user project, replace `organization` with `user`. The item id is the
`PVTI_...` value. It is not the issue number and not the issue node id.

Confirm the column names against the project's `Status` options in the project
UI, or read them from `gh`:

```bash
gh project field-list <number> --owner <owner> --format json \
  | jq -r '.fields[] | select(.name == "Status") | .options[].name'
```

Names are exact and case-sensitive. `In Progress` is not `in progress`.

## Run the check

With the App:

```bash
export SMOKE_PROJECT=<number>
export SMOKE_ITEM=PVTI_<item-id>
export SMOKE_COLUMN="In Progress"
export SMOKE_APP_ID=<app-id>
export SMOKE_INSTALLATION_ID=<installation-id>
export SMOKE_PRIVATE_KEY_FILE="$HOME/.config/agentarch/board-smoke.pem"

go run ./cmd/board-smoke
```

With a token:

```bash
unset SMOKE_APP_ID SMOKE_INSTALLATION_ID SMOKE_PRIVATE_KEY_FILE
export SMOKE_TOKEN=<token>

go run ./cmd/board-smoke
```

Both runs use the same `SMOKE_PROJECT`, `SMOKE_ITEM`, and `SMOKE_COLUMN`.
If a token and the App fields are both set, the token wins and the tool says
so on stderr.

Optional settings:

| Variable | Default | Meaning |
| --- | --- | --- |
| `SMOKE_MARKER` | `board-smoke-<UTC timestamp>` | String the comment must contain. A fixed marker from an earlier run makes the adapter skip its post. |
| `SMOKE_RESTORE_COLUMN` | the column read at the start | Column to return the card to. `none` leaves it in `SMOKE_COLUMN`. |
| `BOARD_API_URL` | `https://api.github.com` | API base. The tool appends `/graphql` and also uses the base for the installation token, so both paths must exist under it. |

`BOARD_API_URL` is the REST base; the tool appends `/graphql` for the adapter
and uses the base itself for an installation token.

## What it does

The run reports seven steps on stderr as it goes:

1. Resolve a credential. The private key is read from the file and never
   printed; with a token, nothing is minted.
2. Read the card. The output is its current column and whether it already has
   a comment.
3. Move the card to `SMOKE_COLUMN`.
4. Read the card again and fail unless the observed column is the target.
5. Comment with a short body naming the marker, the card, the project, and the
   column.
6. Read the card again and fail unless it reports a comment.
7. Restore the original column unless `SMOKE_RESTORE_COLUMN` is `none`, then
   read once more for the final column.

There are no retries beyond the adapter's own reads. Each HTTP call has a
30-second timeout; a timeout on a mutation is ambiguous, so the adapter
reports it as unconfirmed rather than retrying.

## What it prints

stdout is one JSON object, with the values the tool observed:

```json
{"api":"https://api.github.com","project":"12","item":"PVTI_...","column_before":"Todo","moved_to":"In Progress","column_after":"In Progress","has_comment_before":false,"has_comment_after":true,"restored_to":"Todo","column_final":"Todo","marker":"board-smoke-20261211T101500Z"}
```

| Field | Meaning |
| --- | --- |
| `api` | API base the tool used. |
| `project`, `item` | The project number and item id from the environment. |
| `column_before` | Column observed at step 2. Empty if step 2 did not run. |
| `moved_to` | Column requested at step 3. |
| `column_after` | Column observed at step 4. |
| `has_comment_before` | Whether the card had any comment at step 2. |
| `has_comment_after` | Whether the card had any comment at step 6. |
| `restored_to` | Column requested for the restore; `none` when the card was left in place; empty when it had no column to return to. |
| `column_final` | Column observed by the last read. |
| `marker` | String the comment carries. |

A failure still prints the object, with the fields the run reached; everything
after the failed step stays empty. The reason goes to stderr and names the
step, for example `step 3/7 move to "In Progress": board: column not found on
the board: "In Progress"`.

## What to paste back

Paste the JSON line from stdout, the project URL, and, if the run failed, the
stderr line that names the step. The tool never prints the token, the private
key, or any part of either, so a straight copy is safe. Do not paste the PEM or
the token itself.

For a passing run, `column_after` should equal `moved_to`, `has_comment_after`
should be `true`, and `column_final` should equal `restored_to` unless the
restore was skipped.

## Failure meanings

| Message | Meaning | What to do |
| --- | --- | --- |
| `step 1/7 credentials: github app: exchange installation token: 401` | The App id and private key do not match. | Regenerate the key and re-download it. A 404 here usually means the installation id is wrong or the App is not installed. |
| `step 1/7 credentials: read SMOKE_PRIVATE_KEY_FILE` | The PEM path is wrong or unreadable. | Fix the path; the file needs no passphrase. |
| `step 2/7 read: board: item not found` | The item id belongs to another project, the item was deleted, or the credential cannot see it. An App that cannot see project items looks exactly like this. | Re-check the id with `gh` and a token. If the token sees the item and the App does not, this is GitHub's project access limitation for Apps; use `SMOKE_TOKEN`. |
| `step 2/7 read: github: HTTP 403` | The token lacks project read, or the installation lost access to the project. | Grant Projects read and write to the App, or reinstall it. |
| `step 3/7 move to "...": board: column not found on the board` | No `Status` option has that exact name, the name is duplicated, or the project has no single-select `Status` field. | Compare with `gh project field-list`. The card is unchanged, so this failure is safe to repeat. |
| `step 3/7 move ...: github: HTTP 403` | The credential can read but not write projects. | Install with Projects read and write, or add the project write role. |
| `step 4/7 read after move: column is "..."` | GitHub accepted the mutation but the read did not show it. | Record it as the finding; do not assume the card moved. |
| `step 5/7 comment: board: item not found` or `has no commentable content` | The card is a draft issue, or the token cannot see the issue or pull request behind it. | Use an issue or pull request card, and let the App cover that repository with Issues read and write. |
| `step 6/7 read after comment: card reports no comment` | The comment was confirmed once by the adapter and is not visible on the next read. | Record it; it is a read-after-write finding about the project's visibility. |
| `step 7/7 restore to "...": board: column not found` | The restore column name is wrong. | The card stays in `SMOKE_COLUMN`; move it back by hand or re-run with `SMOKE_RESTORE_COLUMN=<original>`. |

After a failure between steps 3 and 7, check where the card is. A failure
leaves it wherever the board says it is; the tool does not revert it. An
earlier partial run can also have left the smoke comment on the card, which is
harmless: the marker stops a re-run from posting the same comment twice when
the comment is among the card's first 100.

## Relation to the automated acceptance

Check 7 of `scripts/acceptance/run-slice.sh` drives real runs through the host
control plane, the workflow, and the adapter against `cmd/board-stub`. It
proves the platform's path: workspace resolution, column choice, the move, the
comment, and the read-backs. This check replaces the stub with GitHub and
nothing else, so a difference between the two is GitHub's semantics, not the
workflow's. `docs/board-integration.md` records what each half covers, and
`docs/run-api.md` describes the handoff the control plane performs.
