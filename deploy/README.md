# AgentArch platform Helm chart

`deploy/` is the single runnable `agentarch` chart. It installs the control
plane, its optional separate Temporal worker, the run SandboxTemplate and
default-deny run NetworkPolicy, the optional egress proxy, optional Ingress,
the optional off-by-default Cloudflare tunnel, the migration Job, and the
optional agent-sandbox controller and CRDs. The one fresh-install flow for the manual parts the chart cannot do
(external services, GitHub Apps, configuration repository and board,
pre-install namespace and Secrets, tunnel DNS, smoke verification)
is in [docs/install-checklist.md](../docs/install-checklist.md). All
non-secret settings are rendered from one values file at install; only the
pre-created Secrets and external prerequisites are prepared before the single
`helm install`. The dev-to-production OIDC section there is an upgrade path for
an existing dev install only.

The default profile (`values.yaml`) is **production external-only**. It
requires an existing Kubernetes Secret and external PostgreSQL, Temporal, a
LiteLLM-compatible management API, an OpenAI-compatible gateway and an OTLP
endpoint (or the scrubbing Collector exporting externally). Bundled LiteLLM,
dev-only local PostgreSQL, Temporal, Gateway API/agentgateway and Tempo are
disabled and are rejected in production; they are available only through the
explicit local profile (`values-local.yaml`) or a deliberate add-on profile.

Use `deploy/` (or the published OCI chart) for every install.

## Requirements

- Kubernetes `>=1.34.0-0` (the agent-sandbox v1 runtime requirement).
- Helm 3.22 or newer for the OCI chart and CRD handling.
- A CNI that enforces `NetworkPolicy` for the run egress boundary.
- Cluster permission to create the agent-sandbox CRDs and cluster RBAC when
  `agent-sandbox.enabled=true` (the default). Set `agent-sandbox.enabled=false`
  when the cluster already provides the controller and CRDs. `--skip-crds`
  skips the CRDs while still managing the controller if desired.
- External services and images reachable from the cluster (or through the
  configured registry mirror). The production core does **not** require Gateway
  API or agentgateway CRDs.

## Production quickstart

The full fresh-install sequence is in
[docs/install-checklist.md](../docs/install-checklist.md): prepare external
services and GitHub Apps, scaffold the configuration repository and board,
write one complete values file, prepare the namespace and pre-install Secrets,
then run one `helm install`. The steps below are the chart-side summary.

1. Prepare external PostgreSQL (owner/admin and runtime roles), Temporal,
   LiteLLM management API, model gateway, OTLP endpoint or scrubbing Collector,
   and OIDC. Create and install the GitHub Apps as described in
   [docs/install-checklist.md](../docs/install-checklist.md).
2. Copy `deploy/values-production.example.yaml` to `values-production.yaml`
   and replace every example endpoint, Secret name, host, scheduling and CIDR
   setting with your environment's values. Environment, OIDC, factory sync,
   tunnel, ingress and scheduling all render from this file at install; they
   are not post-install edits. The example already pins the published
   multi-arch control-plane image
   (`ghcr.io/agentarchdev/agentarch/control-plane@sha256:42fa6c11fb668dfed304d0e3db0d8a962d632c91be4724b3b6dea99dcd7f2bb9`,
   tag `0.9.0`, built from `29c8a34`); keep that digest unless you build or
   mirror your own image. No secret values belong in chart values.
3. Prepare the namespace and pre-install Secrets with the helper. Put each
   secret value in a file mode `0600` under a directory outside the repository
   (default `~/.secure/agentarch`) using the layout in
   [docs/install-checklist.md › Pre-install Secrets](../docs/install-checklist.md#5-prepare-the-namespace-and-pre-install-secrets),
   then run the helper in plan mode and apply:

```sh
bash scripts/install/prepare-secrets.sh \
  --namespace agentarch --create-namespace \
  --secrets-dir ~/.secure/agentarch \
  --workspace <workspace> \
  --tunnel-secret agentarch-tunnel \
  --tls-secret agentarch-tls \
  --pull-secret registry-credentials \
  --factory-git-secret agentarch-factory-git \
  --dry-run
# rerun the same arguments without --dry-run
```

Add `--builder-secret agentarch-builder` only when enabling the runtime builder
and its `builder/` credential files are in place (see
[Secret contract](#secret-contract)); the helper requires those four files when
the flag is passed.

The helper creates/updates the control-plane Secret (`databaseUrl`,
`migrationDatabaseUrl`, `litellmMasterKey`, `internalToken`, `claimsPrivateKey`,
`githubWebhookSecret`, and optional feature keys from
[Secret contract](#secret-contract)), per-workspace
`agentarch-git-<workspace>` and `agentarch-board-<workspace>` App credentials,
and optional tunnel/TLS/pull/factory-git/lesson/runtime-builder Secrets. It is idempotent and
non-destructive by default (existing Secrets and keys are kept; `--rotate`
overwrites supplied keys only), validates all inputs before writing, never
prints or passes secret values in argv, and uses temporary files mode `0600`
outside the repository. Note that the helper requires `migrationDatabaseUrl`
and `githubWebhookSecret` input files unconditionally, even though the chart
marks `migrationDatabaseUrl` required only when `database.migrate.enabled` and
`githubWebhookSecret` optional when the unified webhook route is unused. To use
External Secrets instead, sync the same names and keys and skip the helper.

4. Install or upgrade in one pass. Prefer the immutable OCI chart digest:

```sh
helm upgrade --install agentarch \
  oci://ghcr.io/agentarchdev/charts/agentarch@sha256:266bdadf466d8c7be697fde5b188d0010cd29081bcd0650b885f09714a9d0e44 \
  --namespace agentarch --create-namespace \
  -f values-production.yaml
```

The same chart version `0.3.0` can be selected by tag, though a digest does
not change if a tag is ever overwritten:

```sh
helm upgrade --install agentarch \
  oci://ghcr.io/agentarchdev/charts/agentarch \
  --version 0.3.0 \
  --namespace agentarch --create-namespace \
  -f values-production.yaml
```

For a chart checkout, replace the OCI reference with `deploy`:

```sh
helm upgrade --install agentarch deploy \
  --namespace agentarch --create-namespace \
  -f deploy/values-production.example.yaml
```

The same command works for a local chart after editing the example. No
Makefile targets, host-run processes, tunnel or out-of-band Gateway API steps
are needed for a production install. `NOTES.txt` prints the resulting endpoints
and the Secret key names needed for enabled features, never their values.
After the rollout, verify config sync and run the smoke checks in
[docs/install-checklist.md](../docs/install-checklist.md#7-configuration-sync-and-read-only-smoke-verification).
Those checks do not read Secrets, but `helm test` creates short-lived smoke
pods (and the optional end-to-end validation writes scratch resources).

### Published artifacts

| Artifact | Published reference | Source |
| --- | --- | --- |
| Chart OCI `agentarch` 0.3.0 | `oci://ghcr.io/agentarchdev/charts/agentarch@sha256:266bdadf466d8c7be697fde5b188d0010cd29081bcd0650b885f09714a9d0e44` (tag `0.3.0`) | `publish-chart.yml` run [52435455056](https://github.com/agentarchdev/agentarch/actions/runs/52435455056) on `363ef20`; includes the 0.9.0 image defaults and optional cloudflared tunnel Deployment and install checklist |
| Control-plane image 0.9.0 | `ghcr.io/agentarchdev/agentarch/control-plane@sha256:42fa6c11fb668dfed304d0e3db0d8a962d632c91be4724b3b6dea99dcd7f2bb9` (tag `0.9.0`) | `control-plane-image.yml` run [52426716164](https://github.com/agentarchdev/agentarch/actions/runs/52426716164) on `29c8a34`; verified `linux/amd64` + `linux/arm64`, user `nonroot:nonroot`, entrypoint `/control-plane` |

The published control-plane image is public and pulls anonymously from GHCR;
`helm pull oci://ghcr.io/agentarchdev/charts/agentarch --version 0.3.0` also
succeeds anonymously. The chart is installed by digest above; the image digest
is pinned in `values-production.example.yaml`. The chart `0.3.0` package was
published from the merged `main` commit `363ef20`; the control-plane image was
built from the merged `main` commit `29c8a34`. The chart package's bundled
example snapshot is from publication time; use the pinned example from the
repository at the release commit (or set `control-plane.image.digest`
explicitly in your own values file).

These pins are recorded in `deploy/release-manifest.json`, the checked-in
release manifest. `python3 scripts/release-manifest.py check` (also part of
`make verify`) is cluster-free and network-free: it checks the manifest shape,
digests and source runs, `deploy/Chart.yaml`, the production and default
values pins, the harness-base pin and recipes, and the documented pins. Each
publish workflow (`publish-chart.yml`, `control-plane-image.yml`,
`publish-factoryctl.yml`, `egress-proxy-image.yml`, `harness-base-image.yml`)
runs the generator after pushing its artifact and uploads the updated
`release-manifest-<component>-<version>` artifact. In `publish-chart.yml`, the
chart version staged in `deploy/release-manifest.json` before packaging is
temporary in that workflow checkout only: the publish run does not commit to or
otherwise update the repository. The manual release follow-up is required:
copy the uploaded `release-manifest-chart-<version>` artifact's
`release-manifest.json` over `deploy/release-manifest.json`, update the values
and documented pins it reports as drifted (including the chart digest/version
in this README and `docs/upgrade.md`), confirm `make release-manifest-check`
passes on `main`, and commit. Component versions and digests are independent;
updating one entry leaves the others unchanged. `make release-manifest-test`
covers stale manifests, bad digests, missing doc pins and independent version
bumps. The manifest records currently published artifacts; a release does not
publish anything from this check.

## Secret contract

`existingSecret` (production: required) names a Secret in the release
namespace, created by the team with `scripts/install/prepare-secrets.sh` or an
External Secrets controller. The chart never generates credentials in
production. `devSecrets` exists only for the local profile and is rejected when
`environment=production`.

| Key | Required | Used by |
| --- | --- | --- |
| `databaseUrl` | yes | control plane runtime database URL (`DATABASE_URL`) |
| `migrationDatabaseUrl` | yes when `database.migrate.enabled` (the pre-install helper requires it unconditionally) | migration Job (`MIGRATION_DATABASE_URL`) |
| `internalToken` | yes | `INTERNAL_SERVICE_TOKEN` internal API calls |
| `litellmMasterKey` | yes | `LITELLM_MASTER_KEY` LiteLLM management calls |
| `claimsPrivateKey` | yes | mounted at `/etc/agentarch/claims/claims-private-key.pem`; production sets `AGENTARCH_CLAIMS_PRIVATE_KEY_FILE` and never the inline env |
| `githubWebhookSecret` | optional (the pre-install helper requires it unconditionally) | unified GitHub webhook route (`GITHUB_WEBHOOK_SECRET`) |
| `githubPullWebhookSecret` | optional | dedicated pull webhook route (`GITHUB_PULL_WEBHOOK_SECRET`) |
| `intakeSignalSecret` | optional | signed generic signal intake route (`INTAKE_SIGNAL_SECRET`) |
| `tunnelToken` | optional, when `tunnel.enabled=true` | cloudflared tunnel token read by the chart-managed tunnel Deployment (`tunnel.existingSecret`/`tunnel.tokenKey`); never rendered, logged, or passed in argv |
| `temporalApiKey` | optional | `TEMPORAL_API_KEY` via `secretKeyRef`; never logged |
| `temporalTlsCa` | when Temporal TLS uses a private CA | mounted as `/etc/agentarch/temporal/ca.crt` |
| `temporalTlsCert`, `temporalTlsKey` | when `temporal.tls.mtls=true` | mounted as `/etc/agentarch/temporal/tls.crt` and `tls.key` |
| `caBundle` | when `caBundle.enabled` and using `existingSecret` | mounted as `/etc/agentarch/ca/ca-bundle.crt` with `SSL_CERT_FILE`/`SSL_CERT_DIR` |
| `devAuthToken` | dev profile only | `CONTROL_PLANE_DEV_AUTH_TOKEN`; never rendered in production |

The optional runtime builder GitHub App credential is a separate Secret in the
release namespace, named by `control-plane.runtimeBuilder.appSecret` (default
`agentarch-builder`), with keys `app_id`, `private_key`,
`platform_installation_id`, and `config_installation_id`. The chart never
creates or renders it; `scripts/install/prepare-secrets.sh --builder-secret
agentarch-builder` prepares it from `builder/` files. The platform-repo
installation needs `Actions: read/write` + `Metadata: read`; the config-repo
installation needs `Contents: read/write`, `Pull requests: read/write` +
`Metadata: read`. Full contract, rotation and least-privilege boundary are in
[docs/secrets.md › Runtime builder App credential](../docs/secrets.md#runtime-builder-app-credential).

Temporal TLS can use a dedicated Secret via `temporal.tls.existingSecret`
(and API key via `temporal.apiKey.existingSecret`), with configurable key
names (`caKey`, `certKey`, `keyKey`, `apiKey.key`). CA bundle can use a
dedicated Secret or ConfigMap through `caBundle.existingSecret` /
`caBundle.configMap` and `caBundle.key`. Private factory Git credentials use
`control-plane.factory.gitSync.existingSecret` with configurable username,
password, SSH key and known-hosts keys; only configured keys are mounted. The
factory-sync Deployment and Job both set pod `fsGroup: 65532` and mount those
Secret items with mode `0440` so the UID 65532 git-sync container can read them
without world-readable files. SSH repositories (a `git@`/`ssh://` URL or a
configured `sshKey`) also get a writable `/etc/passwd` copy with a UID 65532
entry from an init container plus `--add-user`, because OpenSSH needs a
passwd entry and cannot append to the read-only root filesystem.

Chart-rendered ConfigMap changes (values that feed the control-plane ConfigMap)
roll the API, worker and factory-sync pod templates automatically through the
`checksum/config` pod annotation, which is merged with
`control-plane.podAnnotations`.

Pre-created external Secret rotation is a manual rollout operation. The chart
does not compute checksums from Secret values, does not hot-reload Secret
keys, and runs no rotation job:

1. Update the Secret in place with your secret manager, External Secrets
   controller, or `scripts/install/prepare-secrets.sh --rotate` and changed
   input files.
2. Roll the Deployments that read the changed keys:
   `kubectl -n <namespace> rollout restart deployment/<release>-control-plane`
   and, when enabled,
   `deployment/<release>-control-plane-worker` and
   `deployment/<release>-control-plane-factory-sync` (check the exact
   Deployment names with `kubectl -n <namespace> get deploy`).
3. Wait for each rollout:
   `kubectl -n <namespace> rollout status deployment/<name> --timeout=5m`.
4. Verify readiness and config sync (or run the read-only smoke checks in
   [docs/install-checklist.md](../docs/install-checklist.md#7-configuration-sync-and-read-only-smoke-verification)),
   confirming config-sync has completed after the rollout. Changing keys that
   feed the pre-install migration Job requires the new value before the next
   upgrade.

## Environment contract rendered by the chart

The control-plane ConfigMap renders non-secret settings; Secret values are
referenced with `secretKeyRef` or mounted files. The fixed names are:

- General: `AGENTARCH_ENV`, `PORT`, `RUNTIME_MODE`, `RUN_KEY_TTL`,
  `RUN_STARTUP_TIMEOUT`, `METRICS_ADDR`, `DATABASE_URL`,
  `DATABASE_RUNTIME_ROLE`, `GATEWAY_URL`, `RUN_GATEWAY_URL`,
  `LESSON_GATEWAY_URL`, `LESSON_MODEL`,
  `AGENT_OTEL_EXPORTER_OTLP_ENDPOINT`, `AGENTARCH_CLAIMS_PRIVATE_KEY_FILE`,
  `LITELLM_URL`, `LITELLM_MASTER_KEY`, `WORKFLOW_WORKER`.
- Auth: `AUTH_MODE`, `OIDC_ISSUER`, `OIDC_AUDIENCE`, `OIDC_JWKS_URL`,
  `OIDC_ROLES_CLAIMS`, `AUTH_WRITE_SCOPES`, `AUTH_WRITE_ROLES`.
  Production requires `AUTH_MODE=oidc` and rejects `CONTROL_PLANE_DEV_AUTH_TOKEN`.
- Temporal: `TEMPORAL_HOSTPORT`, `TEMPORAL_NAMESPACE`,
  `TEMPORAL_TASK_QUEUE`, `TEMPORAL_TLS`, `TEMPORAL_TLS_SERVER_NAME`,
  `TEMPORAL_TLS_CA_FILE`, `TEMPORAL_TLS_CERT_FILE`,
  `TEMPORAL_TLS_KEY_FILE`, `TEMPORAL_API_KEY`.
- Sandbox/run: `SANDBOX_NAMESPACE`, `SANDBOX_TEMPLATE`,
  `SANDBOX_INIT_IMAGE`, `EGRESS_PROXY_URL`, `EGRESS_NO_PROXY`,
  `OTEL_EXPORTER_OTLP_ENDPOINT`, `TELEMETRY_ALLOW_UNSCRUBBED`.
- Factory/board: `BOARD_PROVIDER`, `BOARD_API_URL`, `GITHUB_BOARD_LOGINS`,
  `GRAFANA_URL`, `FACTORY_SOURCE_DIR`, `FACTORY_SYNC_INTERVAL`,
  `FACTORY_WORKSPACES`, `ALLOWED_IMAGE_REGISTRIES`, `RUNTIME_HARNESS_BASE`,
  `MCP_ALLOWED_HOSTS`, `POLICY_MAX_TIMEOUT_SECONDS`, `POLICY_MAX_BUDGET_USD`,
  `GIT_REPOSITORIES`.
- Runtime registry and builder: `ALLOWED_IMAGE_REGISTRIES`,
  `RUNTIME_IMAGE_REGISTRY`, `RUNTIME_IMAGE_PREFIX` (canonical, rendered from
  `control-plane.runtimeRegistries`), `RUNTIME_BUILDER_ENABLED`,
  `RUNTIME_BUILD_PROVIDER`, `RUNTIME_BUILD_PLATFORM_REPOSITORY`,
  `RUNTIME_BUILD_WORKFLOW_REF`, `RUNTIME_BUILD_WORKFLOW_FILE`,
  `RUNTIME_BUILD_REGISTRY`, `RUNTIME_BUILD_IMAGE_PREFIX` (legacy aliases still
  read/rendered for compatibility; canonical and legacy values must match),
  `RUNTIME_BUILD_CONFIG_REPOSITORY`, `RUNTIME_BUILD_CONFIG_REPOSITORIES`,
  `RUNTIME_BUILD_CONCURRENCY`, `RUNTIME_BUILD_TIMEOUT`,
  `RUNTIME_BUILD_POLL_INTERVAL`, `RUNTIME_BUILD_ALLOWED_PRINCIPALS`,
  `RUNTIME_BUILD_APP_SECRET`. These are non-secret ConfigMap values; the App
  credential stays in the Kubernetes Secret named by
  `RUNTIME_BUILD_APP_SECRET`. `RUNTIME_HARNESS_BASE` is shared with factory
  validation and comes from `control-plane.factory.runtimeHarnessBase` or the
  `control-plane.runtimeBuilder.harnessBase` alias (they must match if both
  are set). Runtime pull-secret names are rendered into the runtime
  `SandboxTemplate` only; the Secret values stay operator-managed.
- Migration Job: `MIGRATION_DATABASE_URL`.
- CA trust when `caBundle.enabled`: `SSL_CERT_FILE=/etc/agentarch/ca/ca-bundle.crt`
  and `SSL_CERT_DIR=/etc/agentarch/ca` on the control-plane, worker, migration
  Job, factory sync Job and git-sync sidecar; the SandboxTemplate sets the same
  env and mount for run pods. `git-sync` also receives `GIT_SSL_CAINFO`.
- Temporal TLS mounts `/etc/agentarch/temporal/{ca.crt,tls.crt,tls.key}` and
  points the env file variables at those paths. `tls.systemRoots=true` uses
  the OS trust store instead of mounting a private CA; mTLS still mounts the
  client certificate and key.

`extraEnv`, `extraVolumes` and `extraVolumeMounts` are applied to the API and
worker Deployments (the worker shares the control-plane spec contract), so
environment-specific additions do not require patching the Deployment. They
are accepted at the top level and under `control-plane.*`; both lists are
merged. `extraEnv` is appended after the chart-managed env entries.

## Values reference

Every input in `values.yaml` is documented here. Defaults are production
defaults unless marked otherwise; `values-local.yaml` is the explicit dev
profile.

### Top level and images

| Key | Default | Meaning |
| --- | --- | --- |
| `environment` | `production` | Rendered to `AGENTARCH_ENV`. `production` fails closed; `development`/`local`/`dev` enable the dev profile rules. |
| `existingSecret` | `""` | Pre-created Secret name. Required in production. |
| `devSecrets` | `{}` | Dev-only Secret data rendered into `agentarch-control-plane`. Rejected in production and mutually exclusive with `existingSecret`. |
| `images.registry` | `""` | Bare registry host replacing the leading registry of every platform image (or prepending one when absent). |
| `images.prefix` | `""` | Optional path prefix inserted after the registry, e.g. `mirror/agentarch`. |
| `images.pullSecrets` | `[]` | Secret names or `{name: ...}` entries applied to every platform pod, Job, controller and the runtime SandboxTemplate. Additive with `agent-sandbox.imagePullSecrets`; merged with `control-plane.runtimeRegistries.pullSecrets` only on the runtime SandboxTemplate. Names only, never secret values. |

Image references use a digest when present, otherwise a tag. Platform-owned
images are digest-pinned in the default/examples. See
[Registry and air-gap](#registry-and-air-gap).

### Authentication

| Key | Default | Meaning |
| --- | --- | --- |
| `auth.mode` | `oidc` | `oidc` or `dev`. Production requires `oidc`; dev profile uses `dev`. |
| `auth.issuer` | `""` | OIDC issuer URL; required for OIDC/production. |
| `auth.audience` | `""` | OIDC audience; required for OIDC/production. |
| `auth.jwksURL` | `""` | Optional explicit JWKS URL; empty uses `<issuer>/.well-known/openid-configuration`. |
| `auth.rolesClaims` | `[]` | Optional dotted claim paths whose string or array values become roles; empty uses `roles,groups,realm_access.roles`. Use `realm_access.roles` for Keycloak realm roles, `resource_access.<client>.roles` for Keycloak client roles, or `groups` for Okta groups. |
| `auth.writeScopes` | `[]` | Scopes that may call user-facing mutation routes; any one grants access. Empty with `writeRoles` empty keeps any authenticated caller allowed. Requires `auth.mode=oidc`. |
| `auth.writeRoles` | `[]` | Roles that may call user-facing mutation routes; any one grants access. Requires `auth.mode=oidc`. |

### Database and migrations

| Key | Default | Meaning |
| --- | --- | --- |
| `database.runtimeRole` | `agentarch_runtime` | Runtime Postgres role passed to `/migrate --runtime-role` and rendered as `DATABASE_RUNTIME_ROLE`. |
| `database.migrate.enabled` | `true` | Render the migration Job. |
| `database.migrate.hookMode` | `helm` | `helm` (pre-install/pre-upgrade hook), `argocd` (Sync hook annotations) or `flux` (plain Job for Flux/HelmRelease ordering). |
| `database.migrate.hookWeight` | `-5` | Helm hook weight or Argo CD sync wave. |
| `database.migrate.hookDeletePolicy` | `before-hook-creation` | Helm hook delete policy. |
| `database.migrate.backoffLimit` | `4` | Job retry budget for transient database failures. |
| `database.migrate.activeDeadlineSeconds` | `600` | Job deadline. |
| `database.migrate.ttlSecondsAfterFinished` | `3600` | Job retention. |
| `database.migrate.image` | digest-pinned `factoryctl` | Image containing `/migrate`; supports `repository`, `tag`, `digest`, `pullPolicy`. |
| `database.migrate.command` | `[/migrate]` | Migration command; the chart appends `--runtime-role <role>`. |
| `database.migrate.resources` | requests/limits | Migration Job resource requests/limits. |

The migration Job runs with `MIGRATION_DATABASE_URL` from the existing Secret
and applies the runtime-role grants (including the durable run/key store
schema) via `/migrate`. It runs as the namespace `default` ServiceAccount with
`automountServiceAccountToken: false`: a Helm pre-install hook runs before the
chart creates the control-plane ServiceAccount, and the migration needs no
Kubernetes API access.
It never creates the role or database itself. With `flux`, ensure the Job runs
before rolling the control-plane Deployment (for example via HelmRelease
`dependsOn` or a sync wave); the Job is idempotent and has bounded backoff.

Because `helm` and `argocd` migration hooks run before regular chart resources
exist, and the chart-managed development Secret carries only `devSecrets` keys
(no `databaseUrl`/`migrationDatabaseUrl`), validation rejects
`database.migrate.enabled=true` with `control-plane.enabled=true` whenever
`existingSecret` is empty. Point `existingSecret` at a pre-created Secret with
`migrationDatabaseUrl`, or set `database.migrate.enabled=false` and run the
migration out of band. The local host-run profile keeps
`control-plane.enabled=false`; a local in-cluster render must use the Secret
created by `scripts/dev/bootstrap-secrets.sh` as `existingSecret` and empty
`devSecrets`.

### Temporal

| Key | Default | Meaning |
| --- | --- | --- |
| `temporal.mode` | `external` | `external` in production; `bundled` in the local profile. |
| `temporal.enabled` | `false` | Bundled Temporal subchart condition; rejected in production. |
| `temporal.hostPort` | `""` | External frontend `host:port`; required in production. |
| `temporal.namespace` | `default` | Temporal namespace. |
| `temporal.taskQueue` | `agentarch-runs` | Worker task queue. |
| `temporal.tls.enabled` | `false` | Enable TLS (`TEMPORAL_TLS=true`). |
| `temporal.tls.serverName` | `""` | TLS server name; defaults to the host part of `hostPort`. |
| `temporal.tls.mtls` | `false` | Require client certificate and key (`temporalTlsCert`/`temporalTlsKey`). |
| `temporal.tls.systemRoots` | `false` | Use the OS trust store instead of a mounted CA file. |
| `temporal.tls.existingSecret` | `""` | Override the Secret for Temporal TLS; defaults to `existingSecret`. |
| `temporal.tls.caKey` | `temporalTlsCa` | Secret key mounted as `/etc/agentarch/temporal/ca.crt`. |
| `temporal.tls.certKey` | `temporalTlsCert` | Secret key mounted as `/etc/agentarch/temporal/tls.crt`. |
| `temporal.tls.keyKey` | `temporalTlsKey` | Secret key mounted as `/etc/agentarch/temporal/tls.key`. |
| `temporal.apiKey.existingSecret` | `""` | Override the Secret for the Temporal API key; defaults to `existingSecret`. |
| `temporal.apiKey.key` | `temporalApiKey` | Secret key referenced as `TEMPORAL_API_KEY`. |

TLS requires a CA file unless `systemRoots=true`; cert and key must be provided
together for mTLS; API key and mTLS may coexist. The API key and certificate
files are never printed by the chart or `NOTES.txt`.

### LiteLLM and model gateway

| Key | Default | Meaning |
| --- | --- | --- |
| `litellm.mode` | `external` | `external` in production; `bundled` in local profile. |
| `litellm.enabled` | `false` | Bundled upstream `litellm` chart 1.114.1 (monolith) condition; local/add-on only and rejected in production. |
| `localPostgres.enabled` | `false` | Dev-only local PostgreSQL workloads (`platform` for the control plane/LiteLLM and `temporal` for Temporal) with their own Secrets; local/add-on only and rejected in production. |
| `litellm.url` | `""` | External LiteLLM-compatible management API base URL; required in production. |
| `gateway.url` | `""` | Model gateway base URL (`GATEWAY_URL`); required in production. |
| `gateway.runURL` | `""` | Pod-facing gateway URL (`RUN_GATEWAY_URL`); defaults to `gateway.url`. |
| `gateway.lessonURL` | `""` | Lesson turn endpoint; empty lets the process fall back to `gateway.url`. |
| `gateway.lessonModel` | `deepseek-flash` | Lesson model name; required in production. |
| `gateway.namespace` | `""` | Gateway namespace for the bundled add-on; in-cluster NetworkPolicy gateway namespace when set in local profile. |
| `gateway.name` | `agentgateway` | Gateway resource name (bundled add-on). |
| `gateway.className` | `agentgateway` | GatewayClass name (bundled add-on). |
| `gateway.backend.service` | `""` | Gateway backend Service; defaults to the bundled LiteLLM Service. |
| `gateway.backend.port` | `4000` | Gateway backend port. |
| `gateway.tracing.enabled` | `true` | Bundled agentgateway tracing policy; requires the bundled Collector. |
| `gateway.resources` | requests/limits | Bundled agentgateway resources. |

### Telemetry

| Key | Default | Meaning |
| --- | --- | --- |
| `telemetry.allowUnscrubbed` | `false` | When true the Collector/control plane may export unscrubbed spans; rejected in production. |
| `telemetry.otlpEndpoint` | `""` | Control-plane OTLP endpoint (`OTEL_EXPORTER_OTLP_ENDPOINT`); required in production when Collector disabled. When Collector enabled and empty, derives the Collector gRPC Service URL. |
| `telemetry.agentOtlpEndpoint` | `""` | Run-pod OTLP/HTTP base (`AGENT_OTEL_EXPORTER_OTLP_ENDPOINT`). When empty with Collector disabled falls back to `otlpEndpoint`; with Collector enabled derives the Collector HTTP Service URL. |
| `telemetry.debugExporter` | `false` | Allow the Collector `debug` trace exporter when no external/Tempo exporter is set. |
| `telemetry.collector.serviceName` | `""` | Override the derived Collector Service/ConfigMap name; normally derived from the subchart fullname. |
| `telemetry.collector.port` | `4317` | Collector OTLP/gRPC port. |
| `telemetry.collector.httpPort` | `4318` | Collector OTLP/HTTP port. |
| `telemetry.collector.externalExporter.endpoint` | `""` | External OTLP endpoint when the scrubbing Collector is enabled; required in production when Collector enabled. |
| `telemetry.collector.externalExporter.protocol` | `http` | `http` (`otlphttp/external`) or `grpc` (`otlp/external`). |
| `telemetry.collector.externalExporter.headers` | `{}` | Optional headers (for example authorization) for the external exporter. |
| `telemetry.tempo.enabled` | `false` | Dev-only Tempo trace exporter; rejected in production. |
| `telemetry.tempo.otlpEndpoint` | `""` | Optional Tempo OTLP endpoint override; defaults to the derived Tempo Service URL. |
| `telemetry.tempo.queryURL` | `""` | Optional Tempo HTTP query base for the MCP `get_run_trace` tool (`TEMPO_URL`); empty derives `http://<tempo-service>.<namespace>.svc:3200` when the bundled Tempo is enabled. |
| `control-plane.prometheusURL` | `""` | Optional Prometheus HTTP API base for the MCP `query_metrics` tool (`PROMETHEUS_URL`). |

The bundled Collector keeps the scrubbing pipeline (`transform/scrub` and
`redaction/keys`) and exports externally with `otlphttp/external` or
`otlp/external`. A Collector enabled in production must have an external
exporter; the chart refuses an unexported production trace pipeline. Use
`telemetry.otlpEndpoint`/`agentOtlpEndpoint` directly for an external OTLP
endpoint without the bundled Collector.

### Runtime, CA bundle and probes

| Key | Default | Meaning |
| --- | --- | --- |
| `runtime.mode` | `sandbox` | Runtime mode; `kagent` is not implemented and fails validation. |
| `runtime.runKeyTTL` | `24h` | Run key TTL rendered as `RUN_KEY_TTL`. |
| `runtime.runStartupTimeout` | `15m` | Run startup timeout rendered as `RUN_STARTUP_TIMEOUT`. |
| `caBundle.enabled` | `false` | Mount a CA bundle at `/etc/agentarch/ca/ca-bundle.crt` and set `SSL_CERT_FILE`/`SSL_CERT_DIR`. |
| `caBundle.existingSecret` | `""` | Secret source; defaults to `existingSecret` when no ConfigMap is named. |
| `caBundle.configMap` | `""` | ConfigMap source; mutually exclusive with `existingSecret`. |
| `caBundle.key` | `caBundle` | Source data key. |
| `control-plane.probes.readiness` | `/readyz` | Dependency-aware readiness probe; the path is fixed to `/readyz`. Supports `initialDelaySeconds`, `periodSeconds`, `timeoutSeconds`, `failureThreshold`. |
| `control-plane.probes.liveness` | `/healthz` | Local process liveness probe; path fixed to `/healthz`. Same timing fields. |

### Egress proxy and NetworkPolicy

| Key | Default | Meaning |
| --- | --- | --- |
| `egressProxy.enabled` | `true` | Render the bundled CONNECT proxy, its Service, PDB, ConfigMap and proxy NetworkPolicy. Mutually exclusive with `egressProxy.external.enabled`. |
| `egressProxy.url` | `""` | Run-pod proxy URL; when empty with bundled proxy derives `http://<release>-egress-proxy.<namespace>.svc:8080`. |
| `egressProxy.noProxy` | `.svc` included | `NO_PROXY` for run pods; validation requires `.svc`. Add external gateway/collector hostnames. |
| `egressProxy.image` | digest-pinned egress proxy | `repository`, digest, `pullPolicy`. Digest required when bundled proxy enabled. |
| `egressProxy.replicas` | `2` | Bundled proxy replicas; at least 1. |
| `egressProxy.service.port` | `8080` | Proxy Service/container port. |
| `egressProxy.hosts` | GitHub/Go hosts | Closed exact-host allow-list (bare hostnames only, at most 32, non-empty). |
| `egressProxy.resources` | requests/limits | Proxy resources. |
| `egressProxy.podDisruptionBudget` | `enabled: true`, `minAvailable: 1` | Rendered when replicas > 1. |
| `egressProxy.topologySpread` | `enabled: false` | Optional topology spread (`maxSkew`, `topologyKey`, `whenUnsatisfiable`). |
| `egressProxy.nodeSelector` / `tolerations` / `affinity` | empty | Scheduling controls for the proxy. |
| `egressProxy.external.enabled` | `false` | Use an operator-run CONNECT proxy instead; bundled proxy objects are not rendered. |
| `egressProxy.external.url` | `""` | External proxy URL; required when external proxy enabled. |
| `egressProxy.external.cidrs` | `[]` | NetworkPolicy peer CIDRs for the external proxy. |
| `egressProxy.external.namespaceSelector` / `podSelector` | `{}` | Alternative/combined NetworkPolicy peer selectors. |
| `egressProxy.external.ports` | `[3128]` | Ports allowed to the external proxy. |
| `networkPolicy.enabled` | `true` | Render the run default-deny ingress/egress policy. |
| `networkPolicy.dnsNamespace` | `kube-system` | Namespace allowed for DNS TCP/UDP 53. |
| `networkPolicy.gatewayNamespace` | `""` | In-cluster gateway namespace egress rule; mutually exclusive with `networkPolicy.external.gateway`. |
| `networkPolicy.gatewayPort` | `80` | Gateway port for the in-cluster rule. |
| `networkPolicy.collectorPorts` | `[4317, 4318]` | Collector ports allowed when the bundled Collector is enabled. |
| `networkPolicy.proxyPort` | `8080` | Bundled proxy port allowed from run pods. |
| `networkPolicy.proxyPublicPorts` | `[80, 443]` | Public TCP ports the bundled proxy may reach. |
| `networkPolicy.ipBlockExcept` | private/link-local CIDRs | Address ranges the proxy's internet egress policy must exclude (metadata, private, loopback, CGNAT). |
| `networkPolicy.external.gateway` | empty | External gateway peer: `cidrs`, `namespaceSelector`, `podSelector`, `ports`. Required in production when no in-cluster gateway namespace is configured. |
| `networkPolicy.external.collector` | empty | External collector peer; required in production when the bundled Collector is disabled. |

NetworkPolicy cannot match DNS hostnames. For external gateways and collectors,
resolve the actual address ranges or target namespaces and set them under
`networkPolicy.external.gateway` / `networkPolicy.external.collector`; when
`ports` is empty the component default is used (`gatewayPort`, `collectorPorts`).
The external egress proxy peer is configured in one place, `egressProxy.external`
(`cidrs`, `namespaceSelector`, `podSelector`, `ports`, default port `3128`), and
is rendered into the run policy when `egressProxy.external.enabled=true`.
`networkPolicy.external.proxy` is accepted only as a legacy alias when
`egressProxy.external` has no peer fields. The bundled proxy's own
policy reaches only public 80/443, with private, link-local, loopback and CGNAT
ranges excluded. `SandboxTemplate` uses `networkPolicyManagement: Unmanaged` so
the controller cannot add a permissive policy beside the chart's.

### Ingress and webhook edge contract

| Key | Default | Meaning |
| --- | --- | --- |
| `ingress.enabled` | `false` | Render an optional standard `networking.k8s.io/v1` Ingress for the API. |
| `ingress.className` | `""` | Optional `ingressClassName`. |
| `ingress.host` | `""` | Hostname; required when enabled. |
| `ingress.annotations` | `{}` | Controller annotations, for example `nginx.ingress.kubernetes.io/proxy-body-size: "1m"`. |
| `ingress.tls.enabled` | `false` | Enable TLS block. |
| `ingress.tls.secretName` | `""` | TLS Secret; required when TLS enabled (bring your own certificate/Secret; cert-manager is not a dependency). |
| `ingress.servicePort` | `http` | Must be the API Service port (`http` or numeric `control-plane.service.port`); the metrics port is rejected. |
| `ingress.paths` | `/v1/hooks/github`, `/v1/hooks/github/pull`, `/v1` | Path/pathType entries routed to the API Service. |

The chart's Ingress exposes only the API Service and never the metrics port.
The webhook edge contract is controller-agnostic: preserve raw request bodies
(no body rewriting), preserve `X-Hub-Signature-256` and `X-GitHub-Delivery`
(and the other GitHub headers), enforce a **1 MiB** request body limit at the
ingress or edge, and terminate TLS at the edge/Ingress. The production example
sets the nginx body-size annotation; configure the equivalent for other
controllers. Direct installs without the optional Ingress must provide the same
raw-body, header and body-limit contract at their own edge.

### Cloudflare tunnel (optional)

The chart can manage an in-cluster `cloudflared` Deployment for inbound GitHub
webhook deliveries. It is **off by default**; no tunnel Deployment is rendered
unless `tunnel.enabled=true`. The chart never creates the tunnel Secret in any
profile; the Deployment reads the token through `secretKeyRef` from a
pre-created Secret and the token is never rendered, logged, or passed in argv.
Enabling the tunnel without an existing Secret or token key fails template
validation before any resource renders.

| Key | Default | Meaning |
| --- | --- | --- |
| `tunnel.enabled` | `false` | Render the non-root cloudflared Deployment. Off renders nothing. |
| `tunnel.existingSecret` | `""` | Pre-created Secret holding the tunnel token. Required when enabled; may be the same Secret as `existingSecret` or a dedicated one. |
| `tunnel.tokenKey` | `tunnelToken` | Secret key holding the cloudflared tunnel token (`TUNNEL_TOKEN`). Required non-empty when enabled. |
| `tunnel.image` | digest-pinned official `cloudflare/cloudflared` `2026.11.0` | `repository`, `tag`, `digest`, `pullPolicy`. Digest required in production and takes precedence over the tag; follows global `images.registry`/`images.prefix` and pull secrets. |
| `tunnel.replicas` | `2` | cloudflared replicas; at least 1. |
| `tunnel.metricsPort` | `2000` | Metrics listener port; readiness uses HTTP `/ready`, liveness uses a TCP check on this port so a Cloudflare outage does not restart-loop. |
| `tunnel.resources` | requests/limits | Tunnel resources. |
| `tunnel.topologySpread` | `enabled: false` | Optional topology spread (`maxSkew`, `topologyKey`, `whenUnsatisfiable`). |
| `tunnel.nodeSelector` / `tolerations` / `affinity` | empty | Scheduling controls for the tunnel Deployment. |

The tunnel runs with `runAsNonRoot: true`, UID/GID `65532`, `seccompProfile:
RuntimeDefault`, `allowPrivilegeEscalation: false`, all capabilities dropped,
`readOnlyRootFilesystem: true`, and a writable `/tmp` emptyDir. The Deployment
is token-only (`TUNNEL_TOKEN`) and mounts no configuration file, so it requires
a remotely-managed Cloudflare tunnel (dashboard/API) whose public hostname
routes to the control-plane Service; a locally-managed tunnel with a host
`config.yml` is supported only by the host-run manual edge. The chart only
creates the Deployment; Cloudflare tunnel/DNS, the public hostname/service
route, the tunnel token Secret, and the GitHub App webhook URL/secret are
manual steps covered in
[docs/install-checklist.md](../docs/install-checklist.md#cloudflare-tunnel-only-when-tunnelenabledtrue).
The optional Ingress remains the alternative when an external edge terminates
traffic; see [Ingress and webhook edge contract](#ingress-and-webhook-edge-contract).

### Run SandboxTemplate, tests and control-plane workload

| Key | Default | Meaning |
| --- | --- | --- |
| `sandbox.enabled` | `true` | Render the namespaced `SandboxTemplate`. |
| `sandbox.templateName` | `agent-run` | Template name. |
| `sandbox.networkPolicyManagement` | `Unmanaged` | Must remain `Unmanaged`; `Managed` is rejected. |
| `sandbox.image` | digest-pinned busybox | Stub runner image (`repository`, `tag`, `digest`, `pullPolicy`); digest required in production. |
| `sandbox.initImage` | digest-pinned busybox | `SANDBOX_INIT_IMAGE` for the egress-settle init container; production requires an `@sha256:` digest. |
| `sandbox.runSeconds` | `20` | Stub runner sleep after the sample completion/span. |
| `tests.image` | digest-pinned busybox | `helm test` image; digest required in production. |
| `tests.resources` | requests/limits | `helm test` pod resources. |
| `control-plane.enabled` | `true` | Render the control-plane API/deployment objects. Dev host-run profile sets false. |
| `control-plane.image` | control-plane repo; digest required in production | `repository`, `tag`, `digest`, `pullPolicy`. Digest takes precedence. |
| `control-plane.replicaCount` | `1` | API Deployment replicas (production example uses 2). |
| `control-plane.workflowWorker` | `true` | `WORKFLOW_WORKER` on API pods unless `control-plane.worker.enabled=true`, which forces API worker off. |
| `control-plane.worker.enabled` | `false` | Render a separate worker Deployment with `WORKFLOW_WORKER=true`. Worker pods are not selected by the API Service. |
| `control-plane.worker.replicaCount` | `1` | Worker replicas. |
| `control-plane.worker.resources` | requests/limits | Worker resources; empty inherits `control-plane.resources`. |
| `control-plane.service.type` / `port` | `ClusterIP` / `80` | API Service type and port; only the `http` and optional `metrics` ports exist. |
| `control-plane.containerPort` | `8080` | API/worker HTTP port (`PORT`). |
| `control-plane.metricsAddr` | `:9090` | `METRICS_ADDR`; empty disables the metrics port/Service entry. |
| `control-plane.metricsPort` | `9090` | Metrics container/Service port. |
| `control-plane.serviceAccount.create` / `name` / `annotations` | `true` / `""` / `{}` | Control-plane ServiceAccount (used by API, worker and factory sync; the pre-install migration Job uses the namespace `default` account without a token so it can run before this account exists). |
| `control-plane.resources` | requests/limits | API resource requests/limits. |
| `control-plane.probes` | see above | Readiness `/readyz`, liveness `/healthz`. |
| `control-plane.podDisruptionBudget.enabled` / `minAvailable` | `true` / `1` | API PDB when API replicas > 1; worker PDB when worker replicas > 1. |
| `control-plane.topologySpread` | `enabled: false` | Derived topology spread for API and worker. |
| `control-plane.topologySpreadConstraints` | `[]` | Explicit list; takes precedence over `topologySpread.enabled` for both API and worker. |
| `control-plane.nodeSelector` / `tolerations` / `affinity` | empty | Scheduling controls for both API and worker. |
| `control-plane.podAnnotations` | `{}` | Pod annotations for API and worker. |
| `extraEnv` / `control-plane.extraEnv` | `[]` | Additional env entries for API and worker (both lists merged). |
| `extraVolumes` / `extraVolumeMounts` (also under `control-plane.*`) | `[]` | Additional volumes/mounts for API and worker (both lists merged). |
| `control-plane.factory.sourceDir` | `""` | Legacy in-process watcher directory. Leave empty when using `gitSync` or `syncJob`; if set, validation requires a single API replica and no separate worker because every control-plane process would publish. |
| `control-plane.factory.syncInterval` | `30s` | `FACTORY_SYNC_INTERVAL`. |
| `control-plane.factory.workspaces` | `[]` | Allowed factory workspace list (`FACTORY_WORKSPACES`); fail-closed publish allow-list. |
| `control-plane.factory.allowedImageRegistries` | `[]` | `ALLOWED_IMAGE_REGISTRIES` allow-list; fail-closed. |
| `control-plane.factory.runtimeHarnessBase` | `""` | `RUNTIME_HARNESS_BASE`: current platform harness base reference `<repository>@sha256:<64 hex>`. Recipes in `runtimes/` must build from exactly this digest; empty refuses a tree with recipes. Never set the all-zero/all-`f` placeholder; set the digest pinned in `runtimes/harness-base.yaml` (or leave empty when the tree has no recipes). When set, the syncJob passes `--harness-base`; the pinned factoryctl image supports that flag. |
| `control-plane.factory.mcpAllowedHosts` | `[]` | `MCP_ALLOWED_HOSTS` allow-list; fail-closed. |
| `control-plane.factory.policyMaxTimeoutSeconds` | `86400` | `POLICY_MAX_TIMEOUT_SECONDS`. |
| `control-plane.factory.policyMaxBudgetUSD` | `50` | `POLICY_MAX_BUDGET_USD`. |
| `control-plane.factory.git.repositories` | `{}` | Map of workspace = `owner/repo` or a list of `owner/repo`, rendered sorted as `GIT_REPOSITORIES` (repeated workspace entries allow multiple repositories per workspace). |
| `control-plane.factory.gitSync.enabled` | `false` | Render one dedicated `factory-sync` Deployment (`replicas: 1`, `strategy: Recreate`) running the control-plane watcher and git-sync sidecar. The sidecar gets a writable `/tmp` emptyDir for its temporary gitconfig and publishes `/factory/source` via `--link=source`; the watcher mounts `factory` read-only at `/factory` so the symlink resolves. API/worker pods keep `FACTORY_SOURCE_DIR` empty and do not receive git credentials, so only one process publishes snapshots. |
| `control-plane.factory.gitSync.image` | digest-pinned git-sync | `repository`, `tag`, `digest`, `pullPolicy`. |
| `control-plane.factory.gitSync.repository` | `""` | Repository URL; required when gitSync or syncJob enabled. |
| `control-plane.factory.gitSync.revision` | `""` | Revision/ref; required when gitSync or syncJob enabled. |
| `control-plane.factory.gitSync.period` | `30s` | Git sync period. |
| `control-plane.factory.gitSync.existingSecret` | `""` | Private Git credentials Secret; keys configurable below. |
| `control-plane.factory.gitSync.usernameKey` / `passwordKey` | `username` / `password` | HTTPS credentials keys (both required when Secret is set without SSH key). |
| `control-plane.factory.gitSync.sshKey` | `""` | SSH private key Secret key; switches git-sync to SSH. |
| `control-plane.factory.gitSync.knownHostsKey` / `sshKnownHosts` | `""` / `true` | Optional known_hosts key and mount toggle. |
| `control-plane.factory.syncJob.enabled` | `false` | Render a one-shot `factoryctl sync` Job with a git-sync init container (alternative to `gitSync`, mutually exclusive, for GitOps). |
| `control-plane.factory.syncJob.backoffLimit` / `activeDeadlineSeconds` | `2` / `600` | Sync Job retry/deadline. |
| `control-plane.factory.syncJob.image` | digest-pinned factoryctl | Factoryctl image with digest required in production. |
| `control-plane.runtimeRegistries.allowedHosts` | `[]` | Runtime image allow-list (`ALLOWED_IMAGE_REGISTRIES`): registry hosts or `host/path` prefixes, including `host:port`. Empty refuses every team or pinned runtime image, but always renders. Legacy alias `control-plane.factory.allowedImageRegistries` must match when both are set. |
| `control-plane.runtimeRegistries.defaultRegistry` / `defaultImagePrefix` | `ghcr.io` / `agentarchdev/agentarch/runtimes` | Derived runtime image repository `<defaultRegistry>/<defaultImagePrefix>/<runtime>`, rendered as `RUNTIME_IMAGE_REGISTRY` / `RUNTIME_IMAGE_PREFIX`. Legacy aliases `control-plane.runtimeBuilder.registry` / `imagePrefix` must match when both are set. |
| `control-plane.runtimeRegistries.pullSecrets` | `[]` | Operator-managed Kubernetes Secret names (or `{name: ...}`) merged with `images.pullSecrets` and deduplicated **only** on the runtime `SandboxTemplate` pod spec. Platform Deployments receive only `images.pullSecrets`. Names only; never secret values. |
| `control-plane.runtimeBuilder.enabled` | `false` | Enable the platform-hosted runtime builder API and worker (`RUNTIME_BUILDER_ENABLED`). With `provider=github`, requires a live harness base, builder registry in the allow-list, a workflow worker (`worker.enabled` or `workflowWorker: true`), and the builder App Secret. `enabled=true` with `provider=none` fails render/startup. |
| `control-plane.runtimeBuilder.provider` | `""` (normalizes to `github` when enabled, `none` otherwise) | `none` (prebuilt/external workflow; no worker or push credential) or `github` (platform-hosted workflow dispatch). Shipped disabled with effective provider `none`; `RUNTIME_BUILD_PROVIDER`. |
| `control-plane.runtimeBuilder.platformRepository` | `agentarchdev/agentarch` | `owner/repo` hosting the build workflow. |
| `control-plane.runtimeBuilder.workflowRef` / `workflowFile` | `main` / `runtime-build.yml` | Workflow ref and file dispatched by the control plane. |
| `control-plane.runtimeBuilder.registry` / `imagePrefix` | `""` (fallback defaults `ghcr.io` / `agentarchdev/agentarch/runtimes`) | Legacy aliases for `control-plane.runtimeRegistries.defaultRegistry` / `defaultImagePrefix`; rendered as `RUNTIME_BUILD_REGISTRY` / `RUNTIME_BUILD_IMAGE_PREFIX` compatibility env and read when canonical vars are empty. Registry must be in the runtime allow-list. |
| `control-plane.runtimeBuilder.harnessBase` | `""` | Alias for `factory.runtimeHarnessBase`; feeds the single shared `RUNTIME_HARNESS_BASE`. Set one of them to the digest in `runtimes/harness-base.yaml`. |
| `control-plane.runtimeBuilder.configRepository` | `agentarchdev/agentarch-config` | Default configured config repository (`owner/repo`) the builder reads recipes from and opens pin PRs against. |
| `control-plane.runtimeBuilder.configRepositories` | `[]` | Additional configured config repositories (`owner/repo`). |
| `control-plane.runtimeBuilder.concurrency` | `1` | Maximum active builds dispatched by the worker (at least 1). |
| `control-plane.runtimeBuilder.buildTimeout` | `45m` | Build timeout passed to validation/dispatch; the server caps it at `60m`. |
| `control-plane.runtimeBuilder.pollInterval` | `10s` | Worker polling cadence for queued builds, active workflows and base sweeps. |
| `control-plane.runtimeBuilder.allowedPrincipals` | `[]` | Comma-joined `RUNTIME_BUILD_ALLOWED_PRINCIPALS` allow-list for the user build routes. Empty denies real principals; `*` is an explicit allow-all opt-in. |
| `control-plane.runtimeBuilder.appSecret` | `agentarch-builder` | Kubernetes Secret name (in the release namespace) holding the builder App keys; never a values/ConfigMap credential. |
| `control-plane.board.provider` / `apiURL` | `""` / `https://api.github.com` | Board provider settings (`BOARD_PROVIDER`, `BOARD_API_URL`). |
| `control-plane.board.outboxEnabled` / `outboxRatePerSecond` | `true` / `2` | Durable board write outbox (`BOARD_OUTBOX_ENABLED`, `BOARD_OUTBOX_RATE_PER_SECOND`); false keeps writes inline. |
| `control-plane.board.pullerEnabled` / `pullerInterval` | `false` / `30s` | Optional cross-card backlog puller (`BOARD_PULLER_ENABLED`, `BOARD_PULLER_INTERVAL`); off by default and workspaces must also declare `board.pull.columns`. |
| `control-plane.githubBoardLogins` | `""` | Comma-separated bot logins excluded from human review (`GITHUB_BOARD_LOGINS`). |
| `control-plane.grafanaURL` | `""` | Optional dashboard link (`GRAFANA_URL`). |

The shipped `control-plane.factory.gitSync` path is exercised live by
`make factory-sync-live` (`scripts/acceptance/factory-sync-live.sh`) and by CI.
It installs the chart with git-sync enabled against an in-cluster disposable
git repository and asserts that a new commit publishes a new snapshot pointer
and version without a host-mounted factory directory or a Deployment patch.

The worker Deployment shares the API pod template contract (probes, resources,
CA/Temporal/claims mounts, extra env/volumes, git-sync, PDB/topology spread)
but uses a separate selector (`component=worker`), sets `WORKFLOW_WORKER=true`,
and is never selected by the API Service. When `worker.enabled=true`, API pods
always get `WORKFLOW_WORKER=false`.

### agent-sandbox and bundled add-ons

| Key | Default | Meaning |
| --- | --- | --- |
| `agent-sandbox.enabled` | `true` | Install the vendored agent-sandbox controller and their CRD-only dependency (`deploy/charts/agent-sandbox/crds/`). Disable when the cluster already provides the controller and CRDs (neither is rendered/installed when disabled). |
| `agent-sandbox.namespace.create` / `name` | `true` / `agent-sandbox-system` | Runtime controller namespace. |
| `agent-sandbox.image` | digest-pinned controller v1.0.14 | `repository`, `tag`, `digest`, `pullPolicy`; digest required in production. Follows global registry/prefix and pull secrets. |
| `agent-sandbox.imagePullSecrets` | `[]` | Additional controller-specific pull secrets (additive with `images.pullSecrets`). |
| `agent-sandbox.replicaCount` | `1` | Controller replicas. |
| `agent-sandbox.controller` | `leaderElect: true`, `extensions: true`, `extraArgs: []` | Controller flags; see the vendored values comments for optional flags. |
| `agent-sandbox.podSecurityContext` / `containerSecurityContext` | unset | Optional controller security contexts. |
| `agent-sandbox.resources` | `{}` | Controller resources. |
| `agent-sandbox.pdb.enabled` / `minAvailable` | `false` / `1` | Optional controller PDB. |
| `agent-sandbox.service.name` | `agent-sandbox-controller` | Controller metrics Service. |
| `agent-sandbox.metrics.serviceMonitor` / `prometheusRule` | disabled | Optional Prometheus Operator objects. |
| `agentgateway-crds.enabled` | `false` | Dev/add-on Gateway API/agentgateway CRD chart; rejected in production. |
| `agentgateway.enabled` | `false` | Dev/add-on agentgateway chart; rejected in production. |
| `agentgateway.fullnameOverride` / `resources` | `""` / requests/limits | Add-on naming and resources. |
| `tempo.enabled` | `false` | Dev/add-on Tempo chart; rejected in production. |
| `tempo.fullnameOverride` | `""` | Add-on naming. |
| `opentelemetry-collector.enabled` | `false` | Bundled scrubbing Collector. Allowed in production only with `telemetry.collector.externalExporter.endpoint`. |
| `opentelemetry-collector.fullnameOverride` / `nameOverride` | `""` | Collector naming (must match `telemetry.collector.serviceName` if overridden). |
| `opentelemetry-collector.mode` / `replicaCount` | `deployment` / `1` | Collector workload topology. |
| `opentelemetry-collector.image` | upstream contrib image | Collector image override. |
| `opentelemetry-collector.configMap` | existing ConfigMap from the chart | Collector config contract; the chart supplies the `relay` key. |
| `opentelemetry-collector.serviceAccount.automountServiceAccountToken` | `false` | Collector ServiceAccount setting. |
| `opentelemetry-collector.ports` | OTLP gRPC/HTTP + metrics | Collector service/container ports. |
| `opentelemetry-collector.resources` | requests/limits | Collector resources. |

Bundled add-on configuration for LiteLLM, Temporal, the dev-only local
PostgreSQL workloads, agentgateway, Tempo and the Collector lives in
`values-local.yaml` for the dev profile. The production validation rejects
bundled Temporal, LiteLLM, local PostgreSQL, agentgateway/Gateway API, Tempo,
and dev credentials/Secret generation.

## Dependency and validation policy

- **Production is external-only.** Production values require an existing
  Secret and external PostgreSQL, Temporal, LiteLLM-compatible management API,
  gateway and OTLP endpoint (or the scrubbing Collector with an external
  exporter). Chart-managed LiteLLM, local PostgreSQL, Temporal, agentgateway
  and Tempo are rejected when `environment=production`.
- **Local/add-on profiles are local-only.** The local profile and any
  deliberate add-on profile have no upgrade, backup, high-availability or
  data-durability guarantees. Do not use them for real data or shared
  environments. Observability storage for production is a separate chart.
- **Dependencies are pinned and checked per release.** Chart dependencies are
  version-pinned in `deploy/Chart.yaml` and locked in `deploy/Chart.lock`; the
  local LiteLLM dependency is upstream
  `oci://ghcr.io/berriai/litellm/chart` aliased as `litellm` (retired
  `litellm-helm` values are replaced by migration in
  `deploy/values-local.yaml`, not kept as a second chart). Upstream support
  status is checked when refreshing a dependency.
- **Validation contract.** `deploy/values.schema.json` validates structure;
  cross-field rules in `_validate.tpl` exist only for real misconfigurations
  and production guards. The render matrix and egress checks cover the
  rendered contract; Go startup checks are not duplicated in chart templates.
- **Deferred non-goals.** HPA/autoscaling, automatic Secret rotation jobs or
  hot reload, automatic backup/restore jobs, bundled datastore
  upgrade/backup/operator add-ons, and provider-neutral VCS/board support are
  not provided.

## Local development profile

`deploy/values-local.yaml` preserves the local/acceptance path used by
`make telemetry-install` and the acceptance script: release `agentarch` in
namespace `control-plane`, in-cluster control-plane disabled by default
(host-run), dev bearer auth, two dev-only local PostgreSQL StatefulSets
(`agentarch-postgresql` for the control plane and local LiteLLM;
`temporal-postgresql` with its own role and Secret for Temporal), upstream
LiteLLM 1.114.1 in monolith mode (`Deployment`/`Service` `litellm` on port
4000) with ordered `wait-for-postgres` and `run-migrations` proxy init
containers instead of a separate migrations Job, Temporal, Tempo, Collector,
agentgateway, and two strict egress NetworkPolicies. `Makefile` targets
`make egress-policy` and `scripts/check_egress_policy.py` assert the run
policy/proxy shape from that profile. Do not use the local profile for real
data or shared environments; its credentials are committed development values.
Local Postgres, the migrated LiteLLM monolith with ordered migration init
containers and the two-pass Temporal install are render/lint verified in this
repository; they are not installed by the cluster-free suite.

## Validation

Cluster-free checks (no `helm install`/`upgrade`; safe in a shared cluster
checkout):

```sh
make helm-lint              # lint production example + local profile
make helm-template          # render both profiles and assert the env/secret/probe contract
make chart-render-matrix    # full render/feature/fail-fast matrix (requires PyYAML)
make egress-policy          # strict local run/proxy NetworkPolicy + allow-list check
make release-manifest-check # release manifest, values, harness pin and doc pin drift check
make release-manifest-test  # manifest generator/checker fixture tests
make verify                 # gofmt/vet/test, OpenAPI, factory validation and chart checks
make prebuilt-runtime-harness # local Docker/Helm proof of the external/prebuilt + disabled-builder path
```

Bare `helm template agentarch deploy` intentionally fails fast with
`existingSecret is required when environment=production`; it is not a valid
production install input. The render matrix covers production external mode,
custom release/namespace, CA bundle, Temporal mTLS, Collector external exporter
scrubbing, registry/pull secrets, external proxy, migration hook modes, worker
split, ConfigMap checksum rollout for API/worker/factory-sync with
`control-plane.podAnnotations` merge, local PostgreSQL decoupling, ordered local
LiteLLM migration init containers and local LiteLLM monolith, Ingress/TLS, helm test templates, the optional tunnel off/on (digest,
secretRef, security context, probes, no chart-created Secret, no secret in
NOTES, fail-fast missing Secret/key/digest), the runtime builder disabled
default and enabled ConfigMap/Secret separation with fail-fast harness-base,
registry, allow-list and worker cases, runtime pull-secret merging/dedupe on
the SandboxTemplate only, internal-registry harness bases, provider
`none`/`github`, legacy/canonical alias conflicts, the local profile and
fail-fast missing/mutually-exclusive values. `make prebuilt-runtime-harness`
additionally exercises the external/prebuilt workflow with local Docker,
factoryctl and Helm without live credentials.

`helm test <release> -n <namespace>` runs two secret-free smoke pods: API
`/readyz` through the in-cluster Service (when the control-plane workload is
enabled) and the bundled egress proxy `/healthz`. Tests read no Secret and print
no Secret material. They verify reachability, not external service health
beyond what `/readyz` reports.

For a cluster-level check of the production profile, run the isolated
production-core install acceptance (it creates its own external fixtures,
disposable database/role, Temporal namespace and pre-created Secret, then
removes them):

```sh
bash scripts/acceptance/prod-core-install.sh   # or make acceptance-production
```

It proves single-pass `helm upgrade --install` with the migration hook,
`helm test` and NOTES without secret values, OIDC rejection/attribution and
approval identity, the run lifecycle and key revocation, control-plane rollout
persistence (reads, cancel, approval, revoke, idempotent replay and 409),
two API replicas with a separate worker, external NetworkPolicy connectivity
with default-deny, CA trust and cleanup. Set
`PROD_ACCEPT_CHART='oci://ghcr.io/...@sha256:...'` to test a published chart
artifact instead of the `deploy` checkout. The transcript is written to
`ledger/evidence/production-core-install-<timestamp>.md` and contains no
secret values.

Prerequisites and limits: run it on the local Colima k3s cluster after the
shared stack is installed (it uses the `control-plane` Postgres pod, existing
agent-sandbox CRDs/controller, and Temporal, and requires a Docker daemon plus
a `docker://` k3s node runtime to build and load its fixture image). The OIDC
issuer, LiteLLM-compatible management API, OpenAI-compatible gateway and
OTLP/HTTP receiver are in-memory fixtures; the receiver counts requests and
bytes and does not parse spans. No real IdP, LiteLLM, gateway or OTLP backend
is exercised, Temporal TLS/mTLS/API-key is not exercised, and the rollout
check is a Kubernetes `rollout restart`, not node failure. The accepted PR #103
lease-pause residual race remains documented in `docs/run-api.md` and
`docs/upgrade.md`.

## Registry and air-gap

Platform-owned images are digest-pinned in `values.yaml` /
`values-production.example.yaml`:

| Image | Reference / source |
| --- | --- |
| control-plane | `ghcr.io/agentarchdev/agentarch/control-plane@sha256:42fa6c11fb668dfed304d0e3db0d8a962d632c91be4724b3b6dea99dcd7f2bb9` (v0.9.0, built by `control-plane-image.yml` from `29c8a34`, run `52426716164`) |
| chart (OCI) | `oci://ghcr.io/agentarchdev/charts/agentarch@sha256:266bdadf466d8c7be697fde5b188d0010cd29081bcd0650b885f09714a9d0e44` (0.3.0, built by `publish-chart.yml` from `363ef20`, run `52435455056`) |
| factoryctl/migrate | `ghcr.io/agentarchdev/agentarch/factoryctl@sha256:c2e6f374f06d2440757aa2d6e429cbf4c2d196024cdcb05e640374157fd1738f` (v0.9.0, built by `publish-factoryctl.yml` from `29c8a34`, run `52426538319`; `/migrate` embeds migrations 0001–0012; `/factoryctl` includes `init`, `board-init` and `specialist-results`) |
| egress proxy | `ghcr.io/agentarchdev/agentarch/egress-proxy@sha256:240b69fe1e864f9f80f3412f89faf02616e49c1c669ad12b55232387471ff46d` (v0.9.0, built by `egress-proxy-image.yml` from `29c8a34`, run `52426633237`) |
| git-sync | `registry.k8s.io/git-sync/git-sync@sha256:0330739a707a2969d617e859f096659ab6d149212658ac0ad7e550b59482ebf0` |
| agent-sandbox controller | `registry.k8s.io/agent-sandbox/agent-sandbox-controller@sha256:31d7b52e203f7ee833e7d0050e2ba3a97be88c980387f7128c831798eb0a38d3` |
| cloudflared (tunnel, optional) | `cloudflare/cloudflared@sha256:b94b96edf2c9c4360f8879c8580cfaa99077f19c849ec595ca2f711b27d4f344` (2026.11.0 multi-arch; mirror it if you enable the tunnel in an air-gapped install) |
| sandbox runner/init and helm tests | `busybox@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662` |
| harness base (runtime recipes) | `ghcr.io/agentarchdev/agentarch/harness-base@sha256:2cfa70d0f8f0fc4ce767355fbd33d8e4bda251a9d2c1bc2c08b370a93035046b` (v0.9.0, built by `harness-base-image.yml` from `29c8a34`, run `52426650194`; `runtimes/harness-base.yaml` is the runtime pin) |
| coding-harness | `ghcr.io/agentarchdev/agentarch/coding-harness@sha256:e72e1228d1e2932ff2118fdd57bfccb724f85e74935d6a772b3b92e6c1d17705` (v0.9.0, built by `runtime-image.yml` from `29c8a34`, run `52426669659`) |
| verify-runner | `ghcr.io/agentarchdev/agentarch/verify-runner@sha256:305395afacdf931c757dbd473b026689e666c5edc62fb9b459b5e235f8044c6e` (v0.9.0, built by `runtime-image.yml` from `29c8a34`, run `52426669659`) |

`images.registry` and `images.prefix` rewrite the leading registry path of every
platform image, including the vendored agent-sandbox controller, migration Job,
egress proxy, git-sync, SandboxTemplate runner and init image; they do not
rewrite user-supplied references inside bundled third-party subcharts (which
are dev/add-on only). `images.pullSecrets` is applied to every platform pod,
Job, controller and the SandboxTemplate pod spec. `sandbox.initImage` is the
`SANDBOX_INIT_IMAGE` passed to the adapter's egress-settle init container; it
must be digest-pinned in production.

### Runtime registry, pull-secret and provider overlay example

A Helm values file or Argo CD/Flux values overlay can configure the
external/prebuilt runtime path without enabling the builder:

```yaml
control-plane:
  factory:
    runtimeHarnessBase: registry.internal.example.com:5000/team/harness-base@sha256:<64 hex>
  runtimeRegistries:
    allowedHosts:
      - registry.internal.example.com:5000/team
    defaultRegistry: registry.internal.example.com:5000
    defaultImagePrefix: team/runtimes
    pullSecrets:
      - runtime-pull
  runtimeBuilder:
    enabled: false
    provider: none
images:
  pullSecrets:
    - shared-pull
```

- Secret contract: `shared-pull` and `runtime-pull` are pre-created Kubernetes
  Secrets in the runtime sandbox namespace (normally the release namespace),
  referenced by name only. `runtime-pull` is rendered only on the runtime
  `SandboxTemplate`; platform Deployments receive only `images.pullSecrets`.
  Never put `.dockerconfigjson` or any credential in values; create secrets
  with `prepare-secrets.sh --pull-secret <name>`, External Secrets, or your
  GitOps secret flow.
- The loader, recipe, and pin checks require exact equality with the
  configured `RUNTIME_HARNESS_BASE` / chart
  `control-plane.factory.runtimeHarnessBase` (repository and digest); the
  loader does not read the manifest `mirrors` list. The platform builder
  workflow (`runtime-build-context`/`build.sh`) accepts the manifest
  `repository` or a repository listed under `mirrors` at the exact manifest
  digest when dispatching a build. A mirror becomes the configured base only
  when the operator sets `RUNTIME_HARNESS_BASE` to it and updates recipe and
  pin `base` values to that same reference; a tag, placeholder or other digest
  is rejected.
- Compatibility aliases: `control-plane.factory.allowedImageRegistries` equals
  `runtimeRegistries.allowedHosts`, and `runtimeBuilder.registry`/`imagePrefix`
  equal `runtimeRegistries.defaultRegistry`/`defaultImagePrefix`. Set one form
  of each; conflicting canonical and legacy values fail chart render. Legacy
  `RUNTIME_BUILD_REGISTRY` / `RUNTIME_BUILD_IMAGE_PREFIX` env keys are still
  rendered alongside the canonical `RUNTIME_IMAGE_REGISTRY` /
  `RUNTIME_IMAGE_PREFIX` and read when canonical values are empty.
- Provider checks: `enabled=false`/`provider=none` is the shipped default and
  requires no builder App Secret or workflow worker; the disabled serving path
  does not query the runtime build tables. `enabled=true` with `provider=none`
  fails render/startup. `enabled=true` with `provider=github` requires a live
  harness base, the registry in the runtime allow-list, a workflow worker, and
  the `agentarch-builder` App Secret; chart validation rejects each missing
  combination. Migration `0005_runtime_builds.sql` is required before enabling
  the platform-hosted builder.
- For `provider=github` with an internal registry, change
  `runtimes/builder/image-policy.yaml` and the platform workflow registry login
  hook (`REGISTRY_LOGIN_HOOK`, default `runtimes/builder/registry-login.sh`)
  together with this overlay, keeping workflow credentials/OIDC in the platform
  repository. AgentArch holds no registry push credential.

Air-gap/mirror checklist:

1. Mirror the images above (plus any runtime images in your `factory` catalogue,
   the published harness base and any external/prebuilt runtime images, and
   the bundled add-on images if you deliberately enable an add-on) into your
   registry. A mirrored harness base repository must serve the exact manifest
   digest. To make it the configured base, set `RUNTIME_HARNESS_BASE` /
   `control-plane.factory.runtimeHarnessBase` to the mirror reference, set the
   platform manifest `repository` or list the mirror under `mirrors` for the
   platform builder, and update recipe and pin `base` values to the same
   reference in reviewed pull requests.
2. Set `images.registry`, optional `images.prefix`, `images.pullSecrets`,
   `sandbox.initImage`, and `control-plane.runtimeRegistries` (`allowedHosts`,
   `defaultRegistry`, `defaultImagePrefix`, `pullSecrets`) to the mirrored
   references; keep digests for immutable production installs. Runtime pull
   secrets are pre-created Kubernetes Secrets in the sandbox namespace,
   referenced by name only. Update `agent-sandbox.image` if the controller
   mirror path cannot be represented by registry/prefix substitution.
3. Configure containerd/k3s mirror and TLS settings (`/etc/containerd/certs.d`
   or `/etc/rancher/k3s/registries.yaml`). For a strict air gap, disable the
   default registry endpoint and pre-load the `deploy/charts/agent-sandbox/crds/` YAML when CRDs
   cannot be installed by Helm in your pipeline.
4. Publish the chart itself to an internal OCI registry or install the packaged
   `agentarch-<version>.tgz` offline; the packaged chart includes the CRD-only dependency.
5. For runtime builds with `provider=none`, build externally using company CI
   and `factoryctl runtime-context`/`runtime-pin`; AgentArch needs no push
   credential. If using `provider=github` against an internal registry, review
   and customize the platform repository's `runtimes/builder/registry-login.sh`
   hook (or `REGISTRY_LOGIN_HOOK`) and `runtimes/builder/image-policy.yaml`
   together with the chart's registry values, and supply workflow-side
   credentials/OIDC.

Image references use a digest when present, otherwise a tag. Tags are mutable;
prefer digests for production.

## Upgrade, backup and uninstall

- **Upgrades:** `helm upgrade --install` runs the migration Job before the new
  control-plane rollout in the default `helm` hook mode (or according to your
  Argo CD/Flux hook mode). Back up external PostgreSQL first; migrations are
  forward-only and the runtime role grants are applied by the Job. The chart
  does not provide automatic database backup/restore. Verify compatibility and
  roll the worker/API Deployments after the migration succeeds.
- **Temporal settings:** Temporal namespace, task queue, TLS/mTLS/API key and
  server configuration are external responsibilities. Changing Temporal
  namespace or task queue is not a zero-downtime migration; drain old workers
  or run the documented Temporal operations before switching values.
- **Backups:** back up external Postgres (including the durable run/key store),
  external Temporal persistence, any external OTLP storage, the existing
  control-plane Secret (via your secret manager), factory Git repository and
  any enabled add-on PVCs. The chart does not back up Secrets or PVCs.
- **Pod rollout labels:** platform Deployments, Jobs and the SandboxTemplate do
  not carry `helm.sh/chart` in pod templates, so a chart-only version bump does
  not roll pods. Changing a control-plane ConfigMap value changes the
  `checksum/config` pod annotation and rolls the API, worker and factory-sync
  Deployments. Changing a Deployment's chart-managed env, image or template
  also rolls the affected workload. Secret value changes do not change a pod
  template and require the manual update → rollout → verification sequence in
  [Secret contract](#secret-contract).
- **Uninstall:** `helm uninstall <release> -n <namespace>` removes the release's
  namespaced resources (Deployments, Services, ConfigMap, NetworkPolicies,
  Ingress, PDBs, Role/RoleBinding, SandboxTemplate, ServiceAccount, egress
  proxy, and the migration/sync Jobs subject to hook/delete policy). It does
  **not** delete the namespace, the pre-created Secret, external PostgreSQL/
  Temporal/OTLP state, or CRDs installed from the agent-sandbox dependency (Helm never
  deletes or upgrades CRDs). Bundled dev/add-on stateful workloads may retain
  PVCs after uninstall; confirm their data is no longer needed before deleting
  those PVCs manually. Delete `SandboxTemplate`/`Sandbox` objects and run pod
  Secrets from your namespace cleanup before removing CRDs if you want a full
  wipe. Do not delete the release namespace or external databases during an
  ordinary upgrade.

## Known limits and boundaries

- **Runtime builder rollout prerequisite:** migration
  `0005_runtime_builds.sql` creates `runtime_builds` and
  `runtime_base_state`. The published `factoryctl` v0.9.0 migration image
  embeds migrations `0001`–`0012`; ensure the build workflow exists in the
  platform repository at the configured ref before enabling
  `control-plane.runtimeBuilder.enabled=true`. Live
  GitHub App credentials, a live workflow dispatch, a live registry push and a
  real Docker multi-arch build are operator-provided and not exercised by the
  cluster-free test suite.
- The control-plane image (`0.9.0`, multi-arch `linux/amd64`/`linux/arm64`,
  `nonroot`, entrypoint `/control-plane`) is published by
  `.github/workflows/control-plane-image.yml` and pinned by digest in
  `values-production.example.yaml`; the `agentarch` chart `0.3.0` is published
  as an OCI artifact by `.github/workflows/publish-chart.yml` and can be
  installed by digest. What remains instance-specific: the pre-created Secret
  contents, external PostgreSQL/Temporal/LiteLLM/gateway/OTLP endpoints and
  credentials, OIDC issuer/audience, run egress CIDRs/hostnames, private-registry
  mirror and pull secrets, TLS certificate/Secret, factory Git repository and
  workspace allow-lists, and the board/VCS credentials. No secret values belong
  in chart values.
- Bundled LiteLLM, the dev-only local PostgreSQL workloads, Temporal,
  agentgateway/Gateway API, Tempo and the observability stack are dev/add-on
  profiles, not production SLO stores. Only the scrubbing Collector with an
  external exporter is allowed in the production profile. Gateway
  API/agentgateway CRDs are not production prerequisites; install the separate
  observability chart if you need Prometheus/Grafana/Loki/Tempo in production.
- Temporal TLS is exercised at config/client-option level; interoperability
  with a specific managed Temporal service is not guaranteed beyond the
  documented CA/mTLS/API-key contract.
- The agent-sandbox controller image is vendored with a v1.0.14 digest and its
  CRDs live in the CRD-only dependency `deploy/charts/agent-sandbox/crds/`; Helm manages CRD installation but not CRD
  schema upgrades or deletion. The agent-sandbox CRDs/RBAC are cluster-scoped,
  so multiple releases cannot each own them; disable the bundled controller
  when the cluster already has it.
- NetworkPolicy cannot match DNS names; external endpoint CIDRs/ports are
  operator-supplied and must be maintained as service addresses change.
- Ingress controller behavior (raw body, header preservation, 1 MiB limit,
  timeouts, WebSocket/streaming) is owned by the controller/edge; the chart
  routes the default webhook and API paths and keeps metrics off the Ingress.
- The optional chart-managed tunnel creates only the cloudflared Deployment.
  Creating the Cloudflare tunnel, DNS route, public hostname/service mapping,
  tunnel token Secret (the pre-install helper can create it from
  `tunnel/tunnelToken`), and the GitHub App webhook configuration remains
  manual; the chart never creates or prints the token, and the tunnel token
  Secret is pre-created even in the local profile.
- No automatic Secret hot reload or rotation job, HPA/autoscaling, automatic
  backup/restore jobs, bundled datastore upgrade/backup/operator add-ons or
  provider-neutral VCS/board support exists in this chart.
