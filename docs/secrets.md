# Secrets

## Development-only values

`deploy/values-local.yaml` is the only values file allowed to carry secret material. Every such value is:

- marked `# DEV ONLY` in the file,
- prefixed `local-dev`,
- rendered into a Kubernetes `Secret` by the chart's control-plane workload
  when it is enabled, and
- referenced from the Deployment with `secretKeyRef`, never inlined as an
  `env` value.

The local profile disables the control-plane workload (`control-plane.enabled=false`),
so `scripts/dev/bootstrap-secrets.sh` (called by `make telemetry-install`)
writes the same literals into the `agentarch-control-plane` Secret by hand.
Enabling the control-plane workload renders them from the top-level
`devSecrets` values instead.

CI enforces the convention: the `guard` job fails if the `local-dev` marker
appears anywhere outside `deploy/values-local.yaml`, `scripts/dev/bootstrap-secrets.sh`,
and `docs/`. The script is the local profile in shell
form: it writes the same DEV ONLY literals into the cluster's Secrets because
the local install disables the workload that would render them, and it is
never part of a shared-environment install.

These values are committed on purpose so a fresh clone can render a working local chart. They must never be used on a cluster that holds real data. Production values set `existingSecret` to a pre-created Secret and leave `devSecrets` empty.

## Secrets the local stack mounts

`make telemetry-install` runs `scripts/dev/bootstrap-secrets.sh`, which creates
the Secrets below, plus the board Secret and its ConfigMap. Keeping them in one
idempotent script is what makes the acceptance reproducible from a fresh
checkout instead of depending on Secrets someone created by hand. The script
also creates the `control-plane` namespace if it is missing:
`telemetry-prereqs` installs only cluster-scoped prerequisites, and the Helm
passes have no `--create-namespace`, so nothing else in the documented install
would.

| Secret | Keys | Source |
| --- | --- | --- |
| `agentarch-control-plane` | `litellmMasterKey`, `internalToken`, `devAuthToken`, `databaseUrl`, `migrationDatabaseUrl`, and optional `claimsPrivateKey`, `githubWebhookSecret`, `githubPullWebhookSecret`, `temporalApiKey`, `temporalTlsCa`, `temporalTlsCert`, and `temporalTlsKey` | The master key, internal token, dev bearer, and local Postgres URLs are the `local-dev` literals in `deploy/values-local.yaml`, applied on every run. The optional Temporal keys supply API-key and TLS/mTLS material for external Temporal; see Control-plane environment below. LiteLLM mounts the master key from here. `databaseUrl` is the runtime-role Postgres URL (`agentarch_runtime`); `migrationDatabaseUrl` is the owner/admin URL used only by `cmd/migrate` and the chart's pre-install/pre-upgrade hook. `claimsPrivateKey` is a PEM-encoded P-256 key for the run claims JWT; the chart references it with `optional: true`. `githubWebhookSecret` signs deliveries on the unified App route `POST /v1/hooks/github` (board, issue, and pull events); `githubPullWebhookSecret` signs deliveries on the dedicated pull route `POST /v1/hooks/github/pull`; `intakeSignalSecret` signs generic signals on `POST /v1/intake/signal`. Both are absent in local development, where acceptance supplies them directly. The routes read separate keys so the dedicated pull route can be rotated or disabled without the unified route; an App with one webhook URL can use the same secret value for both. |
| `agentarch-postgresql` | `username`, `password`, `postgres-password` | DEV ONLY: chart-rendered by the local profile's `localPostgres.platform` workload. `username`/`password` are the platform application role (`litellm`) used by the control plane and local LiteLLM; `postgres-password` is the platform Postgres superuser password for local bootstrap/acceptance. Never created in production. |
| `temporal-postgresql` | `username`, `password` | DEV ONLY: chart-rendered by the local profile's `localPostgres.temporal` workload. Separate Temporal role and database; never shared with the platform Postgres or `litellm`. Never created in production. |
| `agentarch-litellm-upstream` | `OPENAI_COMPATIBLE_KEY`, `OPENAI_COMPATIBLE_URL`, `LITELLM_SALT_KEY` | The first run reads the upstream OpenAI-compatible key and URL from the environment or `dev/.env.local`; the salt is generated. Never committed. The local LiteLLM monolith loads it through `gateway.envSecrets`. |
| `agentarch-board-ws-acceptance` | `token` | DEV ONLY: the local board stub accepts any token. A real workspace replaces it with the App fields below. |
| `agentarch-lessons` | `app_id`, `installation_id`, `private_key` | Platform-owned lesson publisher App. Absent in local development; the publisher then records a `failed` publish outcome naming the missing credential, and no draft PR is opened. Shared environments create it before lesson publishing. |

The optional chart-managed Cloudflare tunnel reads its token from a
pre-created Secret referenced by `tunnel.existingSecret` (key
`tunnel.tokenKey`, default `tunnelToken`). The chart never creates that Secret
in any profile and never prints the token; for production, create it out of
band or through External Secrets and see
[deploy/README.md](../deploy/README.md#cloudflare-tunnel-optional) and
[install-checklist.md](install-checklist.md#cloudflare-tunnel-only-when-tunnelenabledtrue).

The provider Secret is created only when missing, so re-running the install keeps
the running deployment's credentials stable. The first run needs
`OPENAI_COMPATIBLE_KEY`; copy `dev/.env.example` to `dev/.env.local` and fill it in.
A cluster whose Secret still carries the older DeepSeek-named keys must rename
them to `OPENAI_COMPATIBLE_KEY` and `OPENAI_COMPATIBLE_URL` and restart LiteLLM
so its pod reads the new variable names. No script prints a secret value. Tempo needs no Secret: it stores traces on a
local volume and has no authentication in the local stack.

The optional `claimsPrivateKey` is the exception to "generated once": when it
is absent the binary generates an ephemeral P-256 key at startup, which is what
local development uses, so every restart invalidates tokens signed by the
previous one. With `AGENTARCH_ENV=production` an absent key is a startup error
instead (`cmd/control-plane/main.go`).

### Database URLs and the runtime role

Claims, card-to-issue mappings, pull-request links, and the decision ledger live
in PostgreSQL. In the local profile that is the dev-only platform Postgres
StatefulSet `agentarch-postgresql` (shared with local LiteLLM); production uses
an external PostgreSQL. The control plane reads `DATABASE_URL` (`databaseUrl`
Secret key) at startup and fails fast when it is missing or unreachable. That
URL uses the runtime role `agentarch_runtime` (configurable with
`DATABASE_RUNTIME_ROLE`), which owns only the privileges the control plane
needs: `SELECT`/`INSERT` on `decisions`, and the claim, run-link, pull-request
link and issue-mapping tables. The runtime role has no `UPDATE` or `DELETE` on
`decisions`; the ledger is append-only.

`MIGRATION_DATABASE_URL` (`migrationDatabaseUrl` Secret key) is the owner/admin
URL. It is never mounted into the control plane container except as the
migration hook's own environment: the Helm pre-install/pre-upgrade `migrate-job`
runs `/migrate --runtime-role agentarch_runtime` from the pinned
`ghcr.io/agentarchdev/agentarch/factoryctl@sha256:c2e6f374f06d2440757aa2d6e429cbf4c2d196024cdcb05e640374157fd1738f`
(v0.9.0, whose embedded migrations are `0001`–`0012` including
`0004_runs_store.sql`, `0005_runtime_builds.sql` and specialist workflow result
tables), applies the schema migrations idempotently, and grants
the runtime role its privileges. Enabling `control-plane.runtimeBuilder.enabled=true`
requires a migration image that includes `0005_runtime_builds.sql`; the pinned
`0.9.0` image includes it. On a host process such as the acceptance, run
the same command before starting the control plane:

```sh
MIGRATION_DATABASE_URL="$OWNER_URL" go run ./cmd/migrate --runtime-role agentarch_runtime
```

`scripts/dev/bootstrap-secrets.sh` writes both local URLs and creates or
updates the `agentarch_runtime` role through the in-cluster pod, without
printing either URL. The local values are committed DEV ONLY literals and must
never be used on a cluster with real data. For a shared cluster, an operator or
chart-managed provisioning step owns creating the two roles, setting their
passwords, and placing the two URLs in the pre-created `existingSecret`; rotate
the runtime password, update `databaseUrl` and rerun the migrator so the grant
matches, then roll the control-plane/worker Deployments with the manual Secret
rotation sequence in [deploy/README.md](../deploy/README.md#secret-contract).
The chart does not checksum Secret values, so updating the Secret alone does
not change the Deployment pod template. No script or log prints
either database URL; the acceptance keeps the runtime URL in a `0600` env file
for the host process, keeps the owner URL only in a shell variable for
`cmd/migrate`, and deletes the file before starting the process.

The local acceptance also reads the `agentarch-control-plane` Secret, rewrites
only the host/port of both URLs to its free local Postgres port-forward, runs
`cmd/migrate` with the owner URL, and sets only `DATABASE_URL` and
`DATABASE_RUNTIME_ROLE` for the host control plane; the owner URL is not part
of the serving environment. It deletes only the test rows whose card key starts
with `card-ws-acceptance-` on exit.

The board pair is re-applied on every run, like `agentarch-control-plane`: the
stub accepts any token, so there is nothing to preserve. A workspace's objects
are named `agentarch-board-<workspace_id>` in the platform namespace. The
Secret carries either an App identity (`app_id`, `installation_id`,
`private_key`, `webhook_secret`) or a static `token`, which wins when set; the
handoff reads it at handoff time. The board mapping itself comes from
`factory.yaml`'s `board:` block and is pinned into the run at create. The
ConfigMap of the same name is a one-release fallback for a run created before
pinning: it carries `project_number`, `success_column`, and `failure_column`
and holds no secret material. A current run does not read it.

### Lesson publisher credential

`agentarch-lessons` is deliberately separate from the coding App and every
workspace board Secret. It lives in the `control-plane` namespace and carries
`app_id`, `installation_id` and `private_key` for an App installed only on
`agentarchdev/agentarch-config`. The control plane reads the Secret lazily in
the publish and retire activities, not during startup; the lesson turn never
sees it.

Each token is minted through `githubapp.Source.ScopedToken`, scoped to the
single repository `agentarch-config` with exactly `contents: write`,
`pull_requests: write` and `metadata: read`; the source caches installation and
scoped tokens for at most 25 minutes (the platform's 30-minute policy minus its
5-minute refresh margin) and live run tokens are rotated into the run Secret
every 20 minutes. It has no `issues`, `workflows`,
`actions`, `secrets`, `administration` or organization permission, so pull
request labels are omitted and the App cannot mark a lesson PR ready, approve
it, merge it or bypass the `protect main` ruleset. The writer path only creates
a branch, puts one lesson file and opens a draft pull request; dismissal only
closes an open unmerged draft with `Review dismissed; lesson candidate
withdrawn.` There is no merge or delete path in the platform.

A missing Secret or key fails the publish with a message naming the Secret and
the missing key, never a value: `lesson candidate <lesson id> was not
published: lesson publisher credential is not configured: Secret
control-plane/agentarch-lessons has no "private_key"`. The control plane also
validates that `app_id` and `installation_id` are positive integers and that
`private_key` is an RSA PEM key before minting; a malformed value fails with a
message naming the Secret and key (for example `Secret
control-plane/agentarch-lessons has invalid "app_id": must be a positive
integer`) without printing the value or key material. Every credential failure
keeps that Secret/key detail in the create-only publish outcome and is not
retried automatically.

**Rotation.** Create the replacement private key in the lesson GitHub App and
update `private_key` in `agentarch-lessons` (and `app_id`/`installation_id` if
the App was recreated). Each publish and retire activity reads the Secret
through the Kubernetes API and mints a fresh scoped token, so the next call
uses the new key without a pod restart. Revoke the old App key in GitHub after
the rollout. The platform owner owns this procedure; the App must remain
installed only on `agentarch-config` and must not be granted administrator or
ruleset-bypass access.

### Runtime builder App credential

The platform-hosted runtime builder uses a dedicated GitHub App,
`agentarch-builder`, separate from the coding, board and lesson Apps. Its
Secret lives in the control-plane namespace (the chart's `SANDBOX_NAMESPACE`
and release namespace), is named by `control-plane.runtimeBuilder.appSecret`
(default `agentarch-builder`), and is created out of band or by
`scripts/install/prepare-secrets.sh --builder-secret agentarch-builder`. The
chart never renders it and no values file contains a key. Files for the helper
live under `~/.secure/agentarch/builder/`:

| Key | File | Meaning |
| --- | --- | --- |
| `app_id` | `builder/app_id` | GitHub App ID (positive integer) |
| `private_key` | `builder/private_key` | RSA private key in PEM form |
| `platform_installation_id` | `builder/platform_installation_id` | Installation ID on `agentarchdev/agentarch` with `Actions: read and write` and `Metadata: read` |
| `config_installation_id` | `builder/config_installation_id` | Installation ID on the configuration repository with `Contents: read and write`, `Pull requests: read and write`, and `Metadata: read` |

The App needs two installations because the two token scopes are deliberately
disjoint: the platform-repo token dispatches, reads, cancels and downloads
workflow artifacts under `actions` only, and the config-repo token reads
recipes at an exact commit and opens/updates/closes normal non-draft pin pull
requests under `contents` and `pull_requests`. The App must not be granted
`workflows`, `secrets`, `administration`, merge, review/approve, or ruleset
bypass permissions; the code has no merge, approve, push-to-default-branch or
tag-push path, and a missing permission fails with a bounded dispatch or pin
error instead of widening scope. The build workflow receives only recipe
content/digests and its ephemeral `GITHUB_TOKEN`; it never receives the
`agentarch-builder` key or that App's installation token.

Every credential failure names the Secret and missing/invalid key without
echoing its value, for example `Secret control-plane/agentarch-builder has no
"private_key"` or `invalid "app_id": must be a positive integer`. Credentials
are read from the Kubernetes API and installation tokens are minted per
operation (not cached across calls), so updating the Secret and revoking the
old key takes effect on the next call without a pod restart. Create the App
and installations yourself; this repository does not create or install it and
has no live credential for tests. Fake-provider tests cover the Secret keys,
RSA/PEM validation, exact permission maps and token scoping; a live dispatch
and pin PR require the operator's App.

### Runtime registry credentials and pull secrets

AgentArch holds **no registry push credential**. With the default
`provider=none` (external/prebuilt workflow), a company CI job builds and pushes
the runtime image using its own workflow secrets or OIDC federation; the only
output the control plane consumes is the digest-pinned pin in the reviewed
configuration repository. With `provider=github`, the platform repository's
`runtime-build` workflow authenticates the push through its checked-out
registry login hook (`REGISTRY_LOGIN_HOOK`, default
`runtimes/builder/registry-login.sh`, which only sends the job-scoped
`GITHUB_TOKEN` to `ghcr.io`). Replacing that hook for ECR/GCR/ACR/Artifactory
or a private registry is a platform-repository change and must keep credentials
inside workflow secrets or short-lived OIDC tokens, never in the recipe,
dispatch inputs, build context or logs.

Runtime pull secrets are ordinary operator-managed Kubernetes Secrets in the
runtime sandbox namespace (the chart's `sandbox` namespace / `SANDBOX_NAMESPACE`,
normally the release namespace). They are `.dockerconfigjson` Secrets created
out of band, with External Secrets, or by
`scripts/install/prepare-secrets.sh --pull-secret <name>` from
`pull/<name>/.dockerconfigjson` under `~/.secure/agentarch/`. The chart and
configuration repository reference them **by name only**:

- `images.pullSecrets` applies to platform Deployments, Jobs, the controller
  and the runtime `SandboxTemplate` (merged with the runtime-only list).
- `control-plane.runtimeRegistries.pullSecrets` adds runtime-only names and is
  rendered only on the runtime `SandboxTemplate` pod spec; platform Deployments
  never receive those names.
- Both accept a plain string or `{name: ...}`, deduplicate, and reject secret
  values or malformed names at chart validation.

A pull secret can grant access to any allowed registry it covers; scope each
secret to one registry/host and least privilege. The chart never creates the
Secret in any profile and never prints its contents. Changing a secret value
requires updating the Kubernetes Secret (and rolling pods if the kubelet has
cached the old pull credential).

MCP credentials follow the same rule. The tree names a slot, never a Secret, and
the platform reads the token from the Secret
`agentarch-mcp-<workspace>-<slot>` (key `token`). A missing Secret fails create
with `422` before a key is minted; an empty `token` fails the run when the
adapter renders `mcp.json`, rather than starting an unauthenticated server.

The run-runtime Role grants the same seven verbs on ConfigMaps as on Secrets
(`deploy/templates/rbac.yaml`): Secrets because every run's Secret carries
an ownerReference to its Sandbox and the adapter reads MCP credential Secrets,
ConfigMaps because the factory sync writes one immutable snapshot per version
plus a pointer per workspace and a pre-pinning run may read the fallback
mapping. That ConfigMap grant is namespace-wide rather than per-name because a
snapshot's name embeds a content digest the sync computes; `resourceNames`
cannot scope an object that does not exist yet. The sync's code, not RBAC,
bounds creation to `agentarch-factory-*` objects.

## Control-plane environment

| Variable | Source | Notes |
| --- | --- | --- |
| `LITELLM_MASTER_KEY` | Secret key `litellmMasterKey` | Admin credential for `/key/*`. Empty leaves the key client stubbed. |
| `LITELLM_URL` | ConfigMap `LITELLM_URL` | LiteLLM base URL. Empty keeps the stub; the compose proxy is `http://localhost:4000` from the host. |
| `METRICS_ADDR` | ConfigMap `METRICS_ADDR` | Prometheus listener, for example `:9090`. Empty turns it off. |
| `FACTORY_SOURCE_DIR` | ConfigMap `FACTORY_SOURCE_DIR` | Directory of team definitions for the in-process sync; empty disables it in favour of `factoryctl sync`. |
| `FACTORY_SYNC_INTERVAL` | ConfigMap `FACTORY_SYNC_INTERVAL` | Republish interval for the in-process sync; default `30s`. |
| `FACTORY_WORKSPACES` | ConfigMap `FACTORY_WORKSPACES` | Comma-separated publication allow-list. Empty publishes nothing. |
| `ALLOWED_IMAGE_REGISTRIES` | ConfigMap `ALLOWED_IMAGE_REGISTRIES` | Comma-separated registries a `runtime.yaml` image or runtime pin image may come from. Empty refuses every team or pinned image. Chart key `control-plane.runtimeRegistries.allowedHosts` (legacy `control-plane.factory.allowedImageRegistries` accepted). |
| `MCP_ALLOWED_HOSTS` | ConfigMap `MCP_ALLOWED_HOSTS` | Comma-separated hosts an `mcp.yaml` endpoint may name. Empty approves no host. |
| `GITHUB_BOARD_LOGINS` | ConfigMap `GITHUB_BOARD_LOGINS`, chart key `githubBoardLogins` | Comma-separated platform-owned GitHub logins (for example the token-workspace board account) excluded from the pull webhook's human-reviewer check even when GitHub types them as `User`. The local umbrella chart sets `agentarch-board`; empty excludes no login, leaving a token-board account typed `User` acceptable. |
| `POLICY_MAX_TIMEOUT_SECONDS` | ConfigMap `POLICY_MAX_TIMEOUT_SECONDS` | Platform ceiling on a workspace's timeout maximum; default `86400`. |
| `POLICY_MAX_BUDGET_USD` | ConfigMap `POLICY_MAX_BUDGET_USD` | Platform ceiling on a workspace's budget maximum; default `50`. |
| `RUN_KEY_TTL` | ConfigMap `RUN_KEY_TTL` | Default `24h` execution window when a run sets no `timeout_seconds` and the workspace policy declares no default. The key's lifetime is `RUN_STARTUP_TIMEOUT` + the execution window + `4m` (a 3m create-and-scheduling margin plus 1m for the revoke), plus the workspace's approval window when its policy requires approval, because the key is minted before the pod exists (`internal/runs/lifetime.go`). |
| `RUN_STARTUP_TIMEOUT` | ConfigMap `RUN_STARTUP_TIMEOUT` | Readiness budget for the Sandbox; default `15m`, chart key `runtime.runStartupTimeout`. |
| `DATABASE_URL` | Secret key `databaseUrl` | Runtime-role Postgres URL for the durable run/key store, claims, issue mappings, pull-request links, and the decision ledger. Required; missing or unreachable fails startup fast. The run key value is stored in `run_keys` for revoke; protect database access and backups. |
| `MIGRATION_DATABASE_URL` | Secret key `migrationDatabaseUrl` | Owner/admin Postgres URL used by `cmd/migrate` and the Helm pre-install/pre-upgrade hook, never by the serving control-plane process. |
| `DATABASE_RUNTIME_ROLE` | ConfigMap/flag, default `agentarch_runtime` | Runtime role the migrator grants privileges to; chart key `database.runtimeRole`. |
| `AUTH_MODE` | ConfigMap/values, default `dev` outside production | `dev` or `oidc`. `AGENTARCH_ENV=production` requires `oidc`, refuses `dev`, and fails startup when missing. |
| `OIDC_ISSUER` | ConfigMap/values | OIDC issuer URL, required for `AUTH_MODE=oidc`. Token `iss` and discovery `issuer` must match it exactly. Discovery is read from `<issuer>/.well-known/openid-configuration` unless `OIDC_JWKS_URL` is set. Must be `https` in production; validation errors never echo the value. |
| `OIDC_AUDIENCE` | ConfigMap/values | Expected token audience, required for `AUTH_MODE=oidc`. Validation errors never echo the value. |
| `OIDC_JWKS_URL` | ConfigMap/values, optional | Explicit JWKS endpoint; empty uses OIDC discovery from the issuer. Must be `https` in production, as must a discovered `jwks_uri`; validation errors never echo the value. |
| `TEMPO_URL` | ConfigMap/values, optional | Tempo HTTP query base (port 3200) for the read-only MCP `get_run_trace` tool. The chart derives the bundled tempo Service URL when `telemetry.tempo.enabled=true`, or uses `telemetry.tempo.queryURL`; empty disables trace reads. |
| `PROMETHEUS_URL` | ConfigMap/values, optional | Prometheus HTTP API base (port 9090) for the read-only MCP `query_metrics` tool. Chart key `control-plane.prometheusURL`; empty disables metric queries. |
| `OIDC_ROLES_CLAIMS` | ConfigMap/values, optional | Comma-separated dotted claim paths whose string or string-array values become caller roles, for example `realm_access.roles` or `resource_access.<client>.roles`. Empty uses `roles,groups,realm_access.roles`; this covers Keycloak realm roles, Okta groups, and plain role claims. Scopes are read from the standard `scope` and `scp` claims. |
| `AUTH_WRITE_SCOPES` | ConfigMap/values, optional | Comma-separated scopes that may call user-facing mutation routes (`POST /v1/runs`, specialist starts, cancel, approval, production-failure, and runtime-build create/cancel/pin). Empty keeps the legacy behavior: any authenticated caller may write. Requires `AUTH_MODE=oidc`; any one configured scope or role grants write access. |
| `AUTH_WRITE_ROLES` | ConfigMap/values, optional | Comma-separated roles that may call the same mutation routes. Configured with or instead of `AUTH_WRITE_SCOPES`; both empty means no extra write restriction. Requires `AUTH_MODE=oidc`. |
| `CONTROL_PLANE_DEV_AUTH_TOKEN` | Secret key `devAuthToken` | Dev-only bearer for user-facing routes. Refused when `AGENTARCH_ENV=production` or `AUTH_MODE=oidc`; production profiles omit this key and use OIDC. |
| `INTERNAL_SERVICE_TOKEN` | Secret key `internalToken` | Bearer for the internal revoke route. |
| `GITHUB_WEBHOOK_SECRET` | Secret key `githubWebhookSecret`, optional | HMAC-SHA256 secret for the unified App route `POST /v1/hooks/github`. The route verifies it once, then dispatches `projects_v2_item` and `issue_comment` to board intake, `pull_request` and `pull_request_review` to pull intake (a human changes-requested review also signals bounded PR feedback auto-fix), and `check_run` to bounded PR feedback ingress. Absent, the route answers 503 and accepts no delivery. |
| `INTAKE_SIGNAL_SECRET` | Secret key `intakeSignalSecret`, optional | HMAC-SHA256 secret for the signed generic intake route `POST /v1/intake/signal` (`X-Hub-Signature-256`). Absent, the route answers 503. |
| `GITHUB_PULL_WEBHOOK_SECRET` | Secret key `githubPullWebhookSecret`, optional | HMAC-SHA256 secret for the dedicated pull route `POST /v1/hooks/github/pull`. Separate from `GITHUB_WEBHOOK_SECRET` so that route stays independently rotatable or disabled; the unified route does not read it. Absent, the dedicated route answers 503 and accepts no pull delivery. The dedicated route keeps rejection/lesson behavior and does not signal PR feedback auto-fix. |
| `AGENTARCH_CLAIMS_PRIVATE_KEY` | Secret key `claimsPrivateKey`, optional | PEM-encoded P-256 signing key. Absent, the binary generates an ephemeral key, or refuses to start when `AGENTARCH_ENV=production`. `AGENTARCH_CLAIMS_PRIVATE_KEY_FILE` takes a path instead, for a mounted volume. |
| `TEMPORAL_TLS`, `TEMPORAL_TLS_SERVER_NAME` | ConfigMap/chart values | Enable Temporal TLS and set the expected server name. |
| `TEMPORAL_TLS_CA_FILE` | Secret key `temporalTlsCa`, optional, mounted under `/etc/agentarch/temporal/` | Path `/etc/agentarch/temporal/ca.crt`; PEM CA bundle to append to system roots. Unset means system roots, including the chart's `/etc/agentarch/ca/ca-bundle.crt` via `SSL_CERT_FILE`. |
| `TEMPORAL_TLS_CERT_FILE`, `TEMPORAL_TLS_KEY_FILE` | Secret keys `temporalTlsCert`, `temporalTlsKey`, optional, mounted under `/etc/agentarch/temporal/` | Paths `/etc/agentarch/temporal/tls.crt` and `tls.key`; mTLS pair, both or neither. |
| `TEMPORAL_API_KEY` | Secret key `temporalApiKey`, optional | Temporal API key. Never logged; may coexist with mTLS. `TEMPORAL_API_KEY_FILE` is an alternative file path, not used by the chart. |
| `SANDBOX_INIT_IMAGE` | ConfigMap `SANDBOX_INIT_IMAGE`, chart value `sandbox.initImage` | Override for the `agentarch-egress-settle` init container image; digest-pinned or tagged. Default `busybox:1.36`. |
| `SSL_CERT_FILE`, `SSL_CERT_DIR` | Mounted CA bundle `/etc/agentarch/ca/ca-bundle.crt` | Go standard TLS roots used by the control plane's HTTPS and gRPC clients, including Temporal and LiteLLM/gateway calls. No custom CA variable is introduced. |

Temporal TLS/mTLS files and the API key are read at process startup; rotating
them requires a pod rollout, like other env-loaded secrets. Invalid or
unreadable files fail startup and name the variable, never the secret content.

The local/dev chart does not set `AGENTARCH_ENV`, `AUTH_MODE`,
`AGENTARCH_CLAIMS_ISSUER`, or `AGENTARCH_CLAIMS_AUDIENCE`: the defaults are
`development`, `dev`, `agentarch-control-plane`, and `agentarch-agent`
(`internal/config/config.go`). A production profile sets
`AGENTARCH_ENV=production` and `AUTH_MODE=oidc` with `OIDC_ISSUER`,
`OIDC_AUDIENCE`, optionally `OIDC_JWKS_URL`, `OIDC_ROLES_CLAIMS`,
`AUTH_WRITE_SCOPES`, and `AUTH_WRITE_ROLES`, and omits
`CONTROL_PLANE_DEV_AUTH_TOKEN`; startup fails closed if OIDC settings are
missing, use plain `http`, or a dev token is present. The verifier compares the
issuer exactly, follows only same-origin redirects, and never uses an
unverified `email` claim for `login` or approval attribution. Read-only routes
and the MCP endpoint still accept any valid token; mutation routes require one
configured write scope or role when either list is set. Secret keys are
referenced with
`optional: true` in the dev profile, so a deployment without them starts and
answers 401 instead of crash-looping. The chart never inlines these values as
`env` literals.

## Run Secret

The Kubernetes adapter creates `run-<id>` before the Sandbox and attaches it
with an ownerReference. It has two keys, plus `mcp.json` when the workspace
declares MCP servers:

| Key | Use |
| --- | --- |
| `OPENAI_API_KEY` | The run-scoped LiteLLM virtual key. The pod reads it with `secretKeyRef`. |
| `AGENTARCH_CLAIMS_JWT` | The short-lived claims token the gateway would validate when the policy lands. |
| `mcp.json` | The rendered MCP document, when `mcp.yaml` declares servers. The adapter mounts only this key at `/run/secrets`; the credential is an `Authorization` header in the document, never an environment value. |

The pod template never contains the key value. `OPENAI_API_KEY` and
`AGENTARCH_CLAIMS_JWT` are `secretKeyRef`s; there is no provider key
(`OPENAI_COMPATIBLE_KEY`, `LITELLM_MASTER_KEY`, `LITELLM_SALT_KEY`) in the pod spec.
Provider credentials are mounted only by LiteLLM in the control-plane
namespace, not by the run pod.

The adapter sets `shutdownPolicy: Delete` with a `shutdownTime` equal to the
Sandbox lifetime — the startup budget + `timeout_seconds` + the 3m
create-and-scheduling margin (`internal/runs/lifetime.go`) — so the Sandbox and
its owner-referenced Secret outlive the execution window and are deleted after
the pod. The acceptance script also deletes `run-<id>` and its Secret after the
checks (unless `KEEP_RESOURCES=1`), so repeated runs do not accumulate
credentials.

## Internal revoke route

`POST /v1/internal/runs/{run_id}/revoke` is the only internal route. It
authenticates with `INTERNAL_SERVICE_TOKEN`, not the user's bearer, and answers
204 when the key is gone, including the second call. The workflow uses the same
delete through its `RevokeKey` activity. The key record is read from the
durable Postgres run store, so the route works across restarts and from an API
replica that did not create the run. A missing run key record answers 404; a
key LiteLLM already soft-deleted is still 204 because delete is idempotent.
The acceptance check does not retry a 500 into a 204: the first response must
be 204.

## Acceptance and dev tokens

`make acceptance` reads `devAuthToken`, `internalToken`,
`litellmMasterKey`, `databaseUrl`, and `migrationDatabaseUrl` from the
`agentarch-control-plane` Secret. It forwards the local platform Postgres
Service `agentarch-postgresql` (Temporal uses its own `temporal-postgresql`),
ensures the runtime role matches the runtime URL, runs `cmd/migrate` with the
owner URL, and starts a host control plane with `CONTROL_PLANE_DEV_AUTH_TOKEN`,
`INTERNAL_SERVICE_TOKEN`, `DATABASE_URL`, and `DATABASE_RUNTIME_ROLE` in its
environment. The owner URL is not passed to the serving process, and the
database URLs stay out of the process list, transcript and evidence. It calls the user routes with the dev bearer. It reads the run key only from the create response, keeps it in a
shell variable, and records only the alias and shape in
`ledger/evidence/acceptance-<timestamp>.md`. The key is used against the
in-cluster LiteLLM port-forward; that is the same proxy agentgateway uses, not
the optional compose proxy.

The dev literals are created by `scripts/dev/bootstrap-secrets.sh` through
`make telemetry-install` and match `deploy/values-local.yaml`; they are not
valid on a cluster with real data. The `LITELLM_MASTER_KEY` is also the
in-cluster LiteLLM admin key; do not reuse it outside the dev cluster.

`scripts/dev/inbound-edge.sh` starts the host control plane behind the named
Cloudflare tunnel for inbound GitHub deliveries. It reads `devAuthToken`,
`internalToken`, `litellmMasterKey`, `databaseUrl`, `migrationDatabaseUrl`,
and `githubWebhookSecret` (required) plus optional `githubPullWebhookSecret`
from the `agentarch-control-plane` Secret, never prints them or passes them
in argv, keeps the runtime value in a mode-0600 env file under
`~/.agentarch/inbound-edge/` (0700) outside the repository, and removes that
file before the process starts. Only the runtime `databaseUrl` is localized
to the forwarded Postgres port through stdin; `migrationDatabaseUrl` is
checked for a valid URL shape and discarded, never passed to the serving
process. The helper does not run `cmd/migrate` or set `FACTORY_SOURCE_DIR`; it
resolves `FACTORY_WORKSPACES` from a caller override, the non-secret
`agentarch-control-plane` ConfigMap when present, or cluster pointer ConfigMaps
and fails clearly if the selection is unpublished, conflicts on a board
project, or yields no board routes. It also passes non-secret platform settings
(`GIT_REPOSITORIES`, `LESSON_MODEL`, `LESSON_GATEWAY_URL`,
`ALLOWED_IMAGE_REGISTRIES`, `MCP_ALLOWED_HOSTS`,
`POLICY_MAX_TIMEOUT_SECONDS`, `POLICY_MAX_BUDGET_USD`) from caller overrides or
that ConfigMap, using chart defaults when the ConfigMap is absent.

## Local LiteLLM proxy

`dev/compose.yaml` runs LiteLLM with Postgres. It reads `dev/.env.local` through compose `env_file`; that file is git-ignored and must define `OPENAI_COMPATIBLE_KEY`, `OPENAI_COMPATIBLE_URL`, `LITELLM_MASTER_KEY`, and `LITELLM_SALT_KEY` (see `dev/.env.example`). `LITELLM_MASTER_KEY` must match `devSecrets.litellmMasterKey` in `deploy/values-local.yaml`.

The lifecycle check reads the same file, prints the alias and key shape, and never prints the key value:

```sh
make dev-litellm
bash scripts/dev/key-lifecycle.sh
```

## Why `secretKeyRef`

- **Rotation without changing the pod template.** Updating a Secret key can be picked up after a manual pod rollout; the chart does not checksum Secret values, hot-reload keys or run a rotation job, so follow the update → rollout restart/roll → rollout status → readiness/config-sync or smoke verification sequence in [deploy/README.md](../deploy/README.md#secret-contract). Chart-rendered ConfigMap changes roll the API/worker/factory-sync pod templates automatically through `checksum/config`.
- **No secrets in `env` literals.** Rendered manifests, `helm get values`, and CI logs do not contain the value in the pod template.
- **One interface for every environment.** Local, staging, and production all point the Deployment at a Secret. Only the Secret's source changes.
- **Optional keys.** The chart marks the keys `optional: true`, so a deployment without a LiteLLM master key still starts and reports unhealthy dependencies instead of crash-looping on a missing secret.

## Migration path

Local development uses chart-managed Secrets and shared environments use a pre-created Secret. As the platform moves toward production, adopt one of:

1. **External Secrets Operator.** Sync a Vault (or cloud secret manager) path into the Kubernetes Secret named by top-level `existingSecret`. The chart does not change; only the `ExternalSecret` resource is added alongside it.
2. **Vault Agent Injector.** Annotate the pod to render secrets into a memory volume and read them as files. This requires changing the Deployment to mount the volume, but keeps secrets out of the Kubernetes API.
3. **Sealed Secrets or SOPS.** Encrypt the Secret manifest in Git and decrypt it in-cluster. This is the smallest change and suits a small team, but rotation remains manual.

The preferred target is External Secrets Operator with Vault, because it keeps the chart's `existingSecret` contract and supports syncing rotated values into the Kubernetes Secret without doc changes. Syncing the Secret does not roll pods by itself; add your controller's restart mechanism or follow the manual rollout contract in [deploy/README.md](../deploy/README.md#secret-contract).
