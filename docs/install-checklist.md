# Install checklist

This is the single flow for a fresh production-style AgentArch install. All
non-secret settings are rendered from one values file at install time; the
steps below prepare the things the Helm chart cannot create: external services,
GitHub Apps, a configuration repository and board, and the pre-created
Kubernetes Secrets. After the single `helm install`, the smoke checks read no
Secret values; `helm test` does create short-lived smoke pods (see step 7).

The chart installs the platform workloads and validates their values. It
cannot create your GitHub Apps, pre-create Secrets, populate a configuration
repository, configure Cloudflare DNS or route traffic, run your identity
provider, or click through GitHub's installation and webhook screens. Use
[deploy/README.md](../deploy/README.md) for chart values and the Secret key
contract.

> **Fresh install vs upgrade.** Follow steps 1–7 for a fresh production
> install. Step 8 (dev-to-production OIDC) is an upgrade path for an existing
> local dev install only; a fresh install sets `environment: production` and
> `auth.mode: oidc` in its values file in step 4 and never uses the dev profile.

## What the chart manages and what you manage

| Area | Chart manages | You manage (this checklist) |
| --- | --- | --- |
| Platform workloads | Control-plane API and optional worker Deployments, Service, ConfigMap, ServiceAccount/RBAC, migration Job, PodDisruptionBudgets, probes | Kubernetes cluster and namespace; external PostgreSQL database and runtime role (the migration Job grants privileges but does not create the role/database) |
| Run runtime | `SandboxTemplate`, run default-deny `NetworkPolicy`, optional bundled egress proxy, agent-sandbox controller/CRDs (unless disabled) | Run image catalogue, workspace repositories, egress host allow-list and external endpoint CIDRs |
| Secrets | References only: `secretKeyRef` and mounted Secret items; never a production Secret | Pre-created control-plane Secret, per-workspace git/board Secrets, optional tunnel/TLS/pull/git-sync/lesson/builder App Secrets, and their rotation (the pre-install helper prepares them) |
| GitHub integration | Webhook routes `/v1/hooks/github` and `/v1/hooks/github/pull`, HMAC verification, card/PR/lesson workflows | Creating and installing the GitHub Apps, permissions, event subscriptions, webhook URL/secret, App private keys, and project access |
| Configuration | Git-sync or one-shot sync Job, snapshot publication, validation flags | Configuration repository (scaffold with `factoryctl init`), workspace definitions, `factoryctl board-init` for the project board, CODEOWNERS, CI workflow |
| Edge and tunnel | Optional in-cluster cloudflared Deployment reading an existing Secret key, optional Ingress object | Cloudflare tunnel, DNS route, public hostname/service binding, Cloudflare TLS/body/header behavior, and Ingress controller/TLS certificate |
| Auth | Renders `environment`, `auth.*`, OIDC env, claims key mount, optional CA bundle | OIDC issuer/client/audience, user tokens, `members.yaml` login mapping |
| External services | Renders endpoints, TLS/mTLS/API-key wiring, CA trust, optional Collector | External Postgres, Temporal, LiteLLM-compatible management API, model gateway, OTLP backend, and their credentials |
| Verification | `helm test` smoke pods, NOTES without secret values, cluster-free render matrix | Running the read-only smoke checks below, and optional scratch end-to-end validation |

## 1. Prerequisites and external services

Prepare these before writing values or Secrets:

- A Kubernetes cluster satisfying the chart's `kubeVersion` (`>=1.34.0-0`) and
  a CNI that enforces `NetworkPolicy`.
- Helm 3.22 or newer, `kubectl`, and `python3` on the operator machine (the
  pre-install helper uses `kubectl` and `python3`). Never commit private keys,
  tokens, or Secret values.
- **PostgreSQL:** an owner/admin role and database, plus the runtime role
  (`agentarch_runtime` by default) and a runtime-role database URL. The
  migration Job applies forward migrations and grants privileges but does not
  create the role or database; see
  [secrets.md › Database URLs and the runtime role](secrets.md#database-urls-and-the-runtime-role).
- **Temporal:** an external frontend `host:port`, namespace, and task queue.
  If Temporal uses TLS/mTLS or an API key, prepare the CA certificate,
  client certificate/key, or API key material now.
- **LiteLLM** management API URL and master key, and an **OpenAI-compatible
  model gateway** URL (including the pod-facing `RUN_GATEWAY_URL` when it
  differs).
- **OTLP:** an external OTLP endpoint, or the chart's optional scrubbing
  Collector with an external exporter endpoint. Prepare a private CA bundle if
  external endpoints use a private CA.
- **OIDC:** an issuer URL and audience you choose. The issuer/JWKS must be
  HTTPS in production.
- **GitHub:** an organization/account that owns the projects and target
  repositories, and permission to create and install GitHub Apps.
- **Cloudflare (only if using the chart-managed tunnel):** a Cloudflare account
  and zone. Create a remotely-managed tunnel in Zero Trust and its DNS route
  as described under "Cloudflare tunnel" below.
- **Edge/Ingress (if not using the tunnel):** an existing external edge or an
  Ingress controller; a TLS certificate/Secret if using `ingress.tls`.

### Cloudflare tunnel (only when `tunnel.enabled=true`)

<a id="6-configure-the-tunnel-dns-and-route"></a>

The chart manages an in-cluster non-root `cloudflared` Deployment reading the
tunnel token from an existing Secret. It does **not** create the Secret, the
Cloudflare tunnel, DNS, or the public hostname route.

1. In the Cloudflare Zero Trust dashboard or API, create a **remotely-managed**
   tunnel (configuration source Cloudflare), for example `agentarch-hooks`:

   - In **Zero Trust → Networks → Tunnels → Create a tunnel**, choose
     **Cloudflared**, name the tunnel, and copy the tunnel token from the
     connector install command. Do not run the host connector command on your
     workstation; the chart Deployment runs `cloudflared` in the cluster with
     that token.
   - In the tunnel's **Public Hostname** settings, add the webhook hostname
     (for example `hooks.example.com`) and route it to the in-cluster API
     Service over HTTP:

     ```text
     http://<release>-control-plane.<namespace>.svc:80
     ```

     The default Service port is 80 (`control-plane.service.port`). The
     dashboard creates the tunnel's DNS route for that hostname; if you manage
     DNS separately, confirm the hostname resolves to the tunnel's
     `*.cfargotunnel.com` target.
   - Store the tunnel token in `~/.secure/agentarch/tunnel/tunnelToken` (or in
     `~/.secure/agentarch/control-plane/tunnelToken` if the tunnel reuses the
     control-plane Secret) without printing it into logs or shell history. The
     pre-install helper in step 5 creates the Secret from that file.

   The chart Deployment runs `cloudflared tunnel --no-autoupdate --metrics
   0.0.0.0:<port> run` with only `TUNNEL_TOKEN` from the Secret and no
   configuration file mount or `--config` argument. A locally-managed tunnel
   created with the CLI default (`cloudflared tunnel create`) requires a host
   `config.yml` for its ingress rules and cannot be used by the chart
   Deployment; that local-config path exists only for the host-run
   [manual inbound edge](dev-environment.md#manual-inbound-edge).

   Do not rewrite paths: the GitHub App posts to `/v1/hooks/github`. Keep TLS
   at Cloudflare, preserve raw request bodies and the `X-Hub-Signature-256` and
   `X-GitHub-Delivery` headers, and enforce a 1 MiB body cap at the edge.

   The default image is `cloudflare/cloudflared:2026.11.0` pinned to the
   multi-arch digest; keep a digest in production. The Deployment runs
   non-root with a read-only root filesystem, a writable `/tmp` emptyDir, and
   probes on cloudflared's metrics port (`/ready` for readiness, TCP liveness
   so a Cloudflare outage does not restart-loop the pod). The chart never
   prints the token in renders, NOTES, or logs.

If you already run a tunnel/load balancer/Ingress outside this chart, leave
`tunnel.enabled: false` and point your edge at the control-plane Service or
enable the chart's optional `ingress` (`ingress.host`, `ingress.className`,
`ingress.tls.secretName`, and the webhook/API paths in
[deploy/README.md](../deploy/README.md#ingress-and-webhook-edge-contract)).
The same raw-body, header, 1 MiB cap, and TLS contract applies.

## 2. Create and install the GitHub Apps

AgentArch uses a GitHub App installation token for repository work and a board
App credential for Projects v2 moves/comments. The security boundary in
[coding-harness.md](coding-harness.md#the-github-app) recommends keeping the
coding App's token scoped to the repository it writes; a single App can be
granted the union of both permission sets and subscribed to the events (the
homelab capture used one), but a separate board App is the safer default.
Whichever App receives webhooks must be subscribed to all events below.

Store the App IDs, installation IDs, private keys, and webhook secrets as files
under the secure directory used by the pre-install helper (step 5), mode
`0600`, outside the repository:

```text
~/.secure/agentarch/git/<workspace>/app_id
~/.secure/agentarch/git/<workspace>/installation_id
~/.secure/agentarch/git/<workspace>/private_key
~/.secure/agentarch/board/<workspace>/app_id
~/.secure/agentarch/board/<workspace>/installation_id
~/.secure/agentarch/board/<workspace>/private_key
~/.secure/agentarch/board/<workspace>/webhook_secret
```

Write the identifier files with `printf '%s' ...` so a stray trailing newline
does not become part of the value.

### Coding App (`agentarch-coding`)

Create it under **Settings → Developer settings → GitHub Apps → New GitHub App**
for the account owning the target repository.

Repository permissions (grant no Actions, Workflows, Secrets, Administration,
or unrelated organization permissions):

| Permission | Level | Why |
| --- | --- | --- |
| Contents | Read and write | Push the `agentarch/run-*` branch |
| Pull requests | Read and write | Open/update the draft pull request and post marked PR comments |
| Issues | Read and write | Post marked PR conversation comments |
| Checks | Read | Read check results and receive `check_run` when this App feeds webhooks |
| Metadata | Read | Mandatory for every App |

Installation: choose **Only select repositories** and select the target
repository or repositories runs write to (for example
`agentarchdev/agentarch`). Do not install it on the configuration repository or
on all repositories. Record the **App ID**, generate one private key and store
the `.pem` under `git/<workspace>/private_key`, then install and record the
**installation ID** from `.../settings/installations/<id>`.

If this App also serves the unified inbound route, set its webhook URL and
events as described for the board App below; otherwise its webhook can remain
inactive. The full coding App contract, including the run token scope and
rotation, is in [coding-harness.md](coding-harness.md#the-github-app).

### Board App (`agentarch-board`)

Create a second App for Projects v2 cards and inbound webhooks.

Repository permissions:

| Permission | Level | Why |
| --- | --- | --- |
| Issues | Read and write | Card comments and `issue_comment` intake |
| Pull requests | Read | Receive `pull_request` and `pull_request_review` events |
| Checks | Read | Receive `check_run` for PR feedback auto-fix |
| Repository projects | Read and write | Read/move cards in repository projects |
| Metadata | Read | Mandatory for every App |

Organization permission:

| Permission | Level | Why |
| --- | --- | --- |
| Organization projects | Read and write | Read/move cards in organization projects |

Events (subscribe to all six):

- `issues`
- `issue_comment`
- `projects_v2_item`
- `pull_request`
- `pull_request_review`
- `check_run`

Webhook settings:

- **Webhook URL**: `https://<public-host>/v1/hooks/github`
- **Content type**: `application/json`
- **Webhook secret**: generate a high-entropy value, store it as
  `control-plane/githubWebhookSecret` and as each workspace's
  `board/<workspace>/webhook_secret` (the values must match; the helper
  rejects a mismatch). The chart never creates or prints it.
- The dedicated pull route `POST /v1/hooks/github/pull` uses
  `githubPullWebhookSecret` (optional file
  `control-plane/githubPullWebhookSecret`). An App has one webhook URL, so a
  single App delivering to the unified route only needs `githubWebhookSecret`;
  set `githubPullWebhookSecret` if you operate the dedicated route or another
  sender. The unified route handles board, pull, review, comment, and
  `check_run` events.

Install the Board App on the organization/account that owns the project and on
the target repositories. Record the App ID, installation ID, and private key.
After step 3 creates the project board, give the App access to that project and
use real issues as cards: a draft issue cannot be commented on, so a draft card
fails at handoff; see
[board-integration.md](board-integration.md#create-the-app-and-give-it-access).

The per-App key shape and the board credential contract are documented in
[deploy/README.md](../deploy/README.md#secret-contract) and
[board-integration.md](board-integration.md).

### Optional lesson publisher App (`agentarch-lessons`)

Lesson publishing uses a separate App installed only on the configuration
repository with `Contents: write`, `Pull requests: write`, and `Metadata: read`.
Its Secret is `agentarch-lessons` with `app_id`, `installation_id`, and
`private_key`; see
[secrets.md › Lesson publisher credential](secrets.md#lesson-publisher-credential).
Store its files under `~/.secure/agentarch/lessons/` and pass
`--lessons-secret agentarch-lessons` to the helper in step 5. Skip this App if
you do not need draft lesson pull requests.

### Optional runtime builder App (`agentarch-builder`)

Skip this App for the external/prebuilt workflow (`provider=none`, the
default): AgentArch then holds no registry push credential and dispatches no
build workflow. The platform-hosted `provider=github` runtime builder (disabled
by default) needs a dedicated App with two installations:

- **Platform repository** (`agentarchdev/agentarch` or your fork): `Actions:
  read and write` and `Metadata: read`, installation ID stored as
  `builder/platform_installation_id`.
- **Configuration repository**: `Contents: read and write`, `Pull requests:
  read and write`, and `Metadata: read`, installation ID stored as
  `builder/config_installation_id`.

Grant no `Workflows`, `Secrets`, `Administration`, merge, review/approve or
ruleset-bypass permission. Store `builder/app_id`, `builder/private_key`,
`builder/platform_installation_id`, and `builder/config_installation_id` under
`~/.secure/agentarch/` and pass `--builder-secret agentarch-builder` to the
helper in step 5. The resulting `agentarch-builder` Secret lives in the release
namespace and is read lazily by the control plane; it is never placed in chart
values or the build job. Skip this App until you enable the builder. See
[secrets.md › Runtime builder App credential](secrets.md#runtime-builder-app-credential).

## 3. Prepare the configuration repository and workspace board

The platform reads team definitions from a Git configuration repository (or
the repository's own `factory/` tree for local development). For each workspace
to onboard:

1. Create the configuration repository and scaffold its tree with
   `factoryctl init` (or start from the starter workspace layout) in a new or
   empty directory. The tree contains the platform `catalog.yaml`, a workspace
   folder with `factory.yaml`, `squad.yaml`, `members.yaml`, and `agents/`
   (plus optional `runtime.yaml`, `mcp.yaml`, `skills/`, `lessons/`),
   `CODEOWNERS`, and a validation workflow. Replace the listed placeholders
   (workspace id, board columns, members/approver, agents, instructions), add a
   workspace `CODEOWNERS` entry, and validate the tree with
   `factoryctl validate` before pushing. See
   [team-config.md](team-config.md) and its
   [starter workspace template](team-config.md#starter-workspace-template).
2. In the workspace `factory.yaml`, set `runtime` and model defaults allowed by
   the platform `catalog.yaml`, `board:` with `provider: github`, quoted
   `project_number`, `success_column`, and `failure_column`, and `policy:`
   timeouts/budgets (keep verify timeouts within the `1200` second cap). Put
   the GitHub login mapping in `members.yaml` and the squad stages/edges in
   `squad.yaml` (for example `Todo -> Verify -> Review`, failures to
   `Blocked`, a human Review gate).
3. Provision the GitHub Projects v2 board with `factoryctl board-init` for the
   explicit owner and project title/number, then update the workspace
   `factory.yaml` `board.project_number` and columns to the result. `board-init`
   creates or ensures the `Status` field options and board view idempotently
   without deleting or renaming existing columns. See
   [board-integration.md](board-integration.md) for the project/Status
   contract.
4. Push the validated configuration repository to GitHub. Its CI workflow uses
   `agentarchdev/agentarch/.github/workflows/factory-validate.yml` pinned to a
   commit with the validator image pinned by digest; private-repository
   fallback details are in
   [team-config.md › In the configuration repository](team-config.md#in-the-configuration-repository).
   If the repository is private, prepare the git-sync credential files under
   `~/.secure/agentarch/factory-git/` (`username` + `password`, or `sshKey`
   with optional `knownHosts`) for step 5.

## 4. Write one complete values file

All install-time configuration is rendered from one values file. Do not treat
environment, OIDC, factory sync, tunnel, ingress, or scheduling as post-install
edits; if one of them changes later, it is a new `helm upgrade` with an updated
values file.

Copy [deploy/values-production.example.yaml](../deploy/values-production.example.yaml)
to `values-production.yaml` outside version control (or in your GitOps
repository with no secret values) and replace every example endpoint, Secret
name, host, and CIDR. Keep image digests immutable; pin or mirror images
through `images.registry`/`images.prefix` and `images.pullSecrets` if needed.

Set at least:

- `environment: production`, `existingSecret` (the pre-created control-plane
  Secret name), and `auth.mode: oidc`, `auth.issuer`, `auth.audience`, optional
  `auth.jwksURL`.
- External services: `database.runtimeRole` and `database.migrate` settings;
  `temporal.hostPort`/`namespace`/`taskQueue` and TLS/mTLS/API-key references;
  `litellm.url`; `gateway.url` and `gateway.runURL` (plus `lessonURL`/
  `lessonModel` if used); `telemetry.otlpEndpoint`/`agentOtlpEndpoint` or the
  bundled Collector with `telemetry.collector.externalExporter.endpoint`;
  `caBundle` if a private CA is used.
- Run networking and egress: `networkPolicy.external.gateway` and
  `networkPolicy.external.collector` CIDRs/selectors and ports;
  `egressProxy` bundled or external settings; `sandbox.initImage` digest.
- Runtime registry and builder (optional): registry configuration always
  renders. Set `control-plane.runtimeRegistries.allowedHosts` (host or
  `host/path` prefixes, including `host:port`) to every registry a runtime
  image or pin may use, `defaultRegistry` / `defaultImagePrefix` for derived
  image paths (defaults `ghcr.io` and `agentarchdev/agentarch/runtimes`), and
  `pullSecrets` for runtime-only pull-secret names; legacy
  `control-plane.factory.allowedImageRegistries` and
  `control-plane.runtimeBuilder.registry`/`imagePrefix` are accepted but must
  match the canonical values if both are set. Runtime pull secrets are
  pre-created Kubernetes Secrets in the sandbox namespace referenced by name
  only; `images.pullSecrets` still applies to platform workloads. For the
  external/prebuilt workflow keep `control-plane.runtimeBuilder.enabled: false`
  and `provider: none` (the default): AgentArch holds no registry push
  credential, and company CI uses `factoryctl runtime-context`/`runtime-pin`
  to build and pin images. For the platform-hosted builder set
  `control-plane.runtimeBuilder.enabled: true`, `provider: github`, a live
  `control-plane.factory.runtimeHarnessBase` (or
  `control-plane.runtimeBuilder.harnessBase`) equal to the selected harness
  base reference at the published digest (a same-digest mirror only when it is
  configured as `RUNTIME_HARNESS_BASE` and accepted by the platform builder),
  `allowedPrincipals` set to the operators allowed to request builds, the
  builder registry present in the allow-list, and `appSecret:
  agentarch-builder`. Keep a workflow worker enabled (`worker.enabled` or
  `workflowWorker: true`). Enabling with `provider: none` fails render and
  startup. Migration `0005_runtime_builds.sql` is required for the
  platform-hosted builder; the published `v0.4.0` `database.migrate.image`
  predates it, so override it with a build containing `0005` (or apply
  `cmd/migrate` from this tree) before enabling the builder. For a custom
  internal registry with `provider: github`, also review the platform
  repository's `runtimes/builder/registry-login.sh` hook and
  `runtimes/builder/image-policy.yaml`; workflow-side registry credentials or
  OIDC stay in the platform repository.
- Edge and tunnel: `tunnel.enabled`, `tunnel.existingSecret`, `tunnel.tokenKey`,
  `tunnel.replicas`, image digest and scheduling; and/or `ingress.enabled`,
  `ingress.className`, `ingress.host`, `ingress.annotations` (keep the 1 MiB
  body-size annotation), `ingress.tls.enabled`/`secretName`, `ingress.paths`.
- Factory sync: `control-plane.factory.workspaces` (the allow-list; an unlisted
  workspace is not published), `allowedImageRegistries`, `mcpAllowedHosts`,
  `git.repositories`, and either `gitSync.enabled` (dedicated Deployment) or
  `syncJob.enabled` (one-shot Job), not both. Set `gitSync.repository`,
  `revision`, and `existingSecret` when private. APIs and workers keep
  `FACTORY_SOURCE_DIR` empty.
- Workload sizing and scheduling: `control-plane.replicaCount`,
  `control-plane.worker.enabled`/`replicaCount`, resources, probes, PDB,
  topology spread, `nodeSelector`/`tolerations`/`affinity`, and the same
  scheduling controls for the egress proxy/tunnel and `agent-sandbox`.

Keep Secret names consistent with step 5: `existingSecret`,
`tunnel.existingSecret` (dedicated tunnel Secret or the control-plane Secret),
`ingress.tls.secretName`, `images.pullSecrets`,
`control-plane.runtimeRegistries.pullSecrets`, and
`control-plane.factory.gitSync.existingSecret`. Pull secrets are referenced by
name only and must exist in the namespace where runtime pods are created; see
[secrets.md › Runtime registry credentials and pull secrets](secrets.md#runtime-registry-credentials-and-pull-secrets).
Never put secret values in the values file; see the values reference in
[deploy/README.md](../deploy/README.md#values-reference).

## 5. Prepare the namespace and pre-install Secrets

Create the release namespace and all pre-install Secrets before the single
Helm install. The chart never generates production credentials and never
creates these Secrets. Do not use `scripts/dev/bootstrap-secrets.sh` or the
local profile's dev values and dev Secrets for a production install.

Store each secret value in its own file under a directory outside the
repository, mode `0600` on files and `0700` on the directory (default
`~/.secure/agentarch`). Files are used verbatim, so write them with
`printf '%s'` or an editor to avoid a trailing newline. The layout matches the
helper and the chart Secret contract:

```text
control-plane/databaseUrl              required
control-plane/migrationDatabaseUrl     required by the helper (chart: when database.migrate.enabled)
control-plane/litellmMasterKey         required
control-plane/internalToken            required
control-plane/claimsPrivateKey         required (PEM P-256 key in production)
control-plane/githubWebhookSecret      required by the helper (chart: optional; unified webhook route)
control-plane/githubPullWebhookSecret  optional (dedicated pull route)
control-plane/temporalApiKey           optional (Temporal API key)
control-plane/temporalTlsCa            optional (Temporal TLS CA)
control-plane/temporalTlsCert          optional (mTLS pair)
control-plane/temporalTlsKey           optional (mTLS pair)
control-plane/caBundle                 optional (private CA when caBundle.enabled)
control-plane/tunnelToken              optional (when tunnel reuses existingSecret)

git/<workspace>/app_id                 required (agentarch-git-<workspace>)
git/<workspace>/installation_id        required
git/<workspace>/private_key            required
board/<workspace>/app_id               required (agentarch-board-<workspace>)
board/<workspace>/installation_id      required
board/<workspace>/private_key          required
board/<workspace>/webhook_secret       required (must equal githubWebhookSecret)

tunnel/tunnelToken                     when --tunnel-secret is used
tls/tls.crt, tls/tls.key               when --tls-secret is used
pull/<secret-name>/.dockerconfigjson   when --pull-secret <secret-name> is used
factory-git/username, password         when --factory-git-secret is used (HTTPS)
  or factory-git/sshKey (+ knownHosts) when using SSH instead
lessons/app_id, installation_id, private_key  when --lessons-secret is used
builder/app_id                         when --builder-secret is used
builder/private_key                    when --builder-secret is used
builder/platform_installation_id       when --builder-secret is used
builder/config_installation_id         when --builder-secret is used
```

Run the helper in plan mode first, then apply the same arguments without
`--dry-run`:

```sh
bash scripts/install/prepare-secrets.sh \
  --namespace agentarch \
  --secrets-dir ~/.secure/agentarch \
  --create-namespace \
  --workspace <workspace> \
  --tunnel-secret agentarch-tunnel \
  --tls-secret agentarch-tls \
  --pull-secret registry-credentials \
  --factory-git-secret agentarch-factory-git \
  --lessons-secret agentarch-lessons \
  --builder-secret agentarch-builder \
  --dry-run
```

Then rerun the same command without `--dry-run`. Include only the flags for
features you enabled in step 4 (`--tunnel-secret` is unnecessary when the
tunnel token is in `control-plane/tunnelToken` and `tunnel.existingSecret`
equals `existingSecret`; omit `--tls-secret` when not using Ingress TLS, etc.).
Use `--workspace` once per onboarded workspace.

The helper:

- creates the namespace idempotently when `--create-namespace` is passed (and
  refuses to write Secrets into a missing namespace otherwise);
- creates the control-plane Secret and each workspace's
  `agentarch-git-<workspace>` and `agentarch-board-<workspace>` Secrets, plus
  the optional tunnel/TLS/pull/factory-git/lessons/builder Secrets;
- validates every required input, the namespace, and the matching board
  `webhook_secret` before writing anything, naming every missing input. It
  requires `migrationDatabaseUrl` and `githubWebhookSecret` unconditionally,
  even where the chart marks the first as needed only when migrations run and
  the second as optional;
- is idempotent and non-destructive: existing Secrets and keys are kept,
  missing keys are added, and unmanaged keys are untouched. Supplied values
  overwrite existing keys only with explicit `--rotate`;
- never generates production credentials, never prints secret values, and
  never passes them in argv: values reach `kubectl` only through temporary
  files mode `0600` outside the repository, removed on exit;
- matches the chart Secret contract and values example. The board Secret
  carries `app_id`, `installation_id`, `private_key`, and `webhook_secret`;
  inbound routes verify with the platform-level `githubWebhookSecret`, so keep
  the two values aligned. If you use External Secrets instead, sync the same
  Secret names and keys and skip the helper.

Secret rotation is a manual rollout operation. Chart-rendered ConfigMap
changes roll the API, worker and factory-sync pods through the
`checksum/config` annotation, but the chart does not checksum Secret values,
hot-reload Secret keys or run a rotation job. To rotate a pre-created Secret:

1. Update the Secret (for example with `scripts/install/prepare-secrets.sh
   --rotate` and changed input files, or your secret manager/External Secrets
   controller).
2. Roll each affected Deployment:
   `kubectl -n <namespace> rollout restart deployment/<release>-control-plane`
   and, when enabled,
   `deployment/<release>-control-plane-worker` and
   `deployment/<release>-control-plane-factory-sync`.
3. Wait for each rollout:
   `kubectl -n <namespace> rollout status deployment/<name> --timeout=5m`.
4. Run the readiness and config-sync/smoke checks in
   [Configuration sync and read-only smoke verification](#7-configuration-sync-and-read-only-smoke-verification)
   and confirm config sync completed after the rollout. A changed key that
   feeds the migration Job must be in place before the next upgrade.

## 6. Single Helm install

Install once with the complete values file and pre-created Secrets. Prefer the
immutable OCI chart digest (chart version 0.2.3):

```sh
helm upgrade --install agentarch \
  oci://ghcr.io/agentarchdev/charts/agentarch@sha256:0997c90f8b238395b88809aa566bbe03d61246a37f29617b699d52aca7eedc52 \
  --namespace agentarch \
  -f values-production.yaml \
  --wait
```

For a chart checkout, replace the OCI reference with `deploy`; see
[deploy/README.md](../deploy/README.md#production-quickstart). The migration
Job runs as a Helm pre-install hook before the control-plane rollout; with
`database.migrate.hookMode: argocd`/`flux` follow the ordering notes in
[deploy/README.md](../deploy/README.md#database-and-migrations). The chart
renders environment, OIDC, factory sync, tunnel, ingress, and scheduling from
this values file, so no post-install values edits or out-of-band Gateway API
steps are needed. `NOTES.txt` lists resulting endpoints and Secret key names
for enabled features, never their values.

Do not swap `values-production.yaml` for `deploy/values-local.yaml`, do not
enable dev auth, and do not set `devSecrets` in production; production
validation rejects the dev profile and bundled dev services.

## 7. Configuration sync and read-only smoke verification

Run these checks after the install. They read no Secret values, but `helm test`
creates short-lived smoke pods in the release namespace. Use scratch resources
only in the optional end-to-end validation below.

1. **Install and chart checks**

   ```sh
   helm status agentarch -n agentarch
   helm test agentarch -n agentarch
   kubectl -n agentarch get pods,jobs,pdb
   helm get notes agentarch   # NOTES list Secret key names; no values are printed
   ```

   All Deployments roll out, the migration Job succeeds, and `helm test`
   creates and passes both secret-free smoke pods (it does not read Secrets).

2. **API and auth**

   ```sh
   kubectl -n agentarch port-forward svc/agentarch-control-plane 18080:80 &
   curl -sS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18080/healthz   # 200
   curl -sS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18080/readyz    # 200 when dependencies are healthy
   curl -sS -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:18080/v1/runs   # 401 without a token (GET is 405; the route is POST-only)
   ```

   An unauthenticated or invalid token request returns `401`; a valid OIDC
   token from your issuer is accepted. The optional end-to-end validation
   below checks that a scratch run records your identity in `requested_by`
   and never a client-supplied value.

3. **Factory sync**

   ```sh
   kubectl -n agentarch get configmap -l agentarch/factory=pointer
   kubectl -n agentarch logs deploy/agentarch-control-plane-factory-sync --tail=50
   ```

   A pointer exists for each workspace named in
   `control-plane.factory.workspaces`; its version matches the immutable
   snapshot ConfigMap, and the source repository/commit annotations match the
   synced commit. A committed workspace change appears on the next sync
   without a pod restart. With `syncJob.enabled`, check the Job status instead
   of the Deployment.

4. **Tunnel and webhook edge**

   - With `tunnel.enabled=true`: the tunnel Deployment is Ready, its log shows a
     registered connector without printing the token, and the metrics `/ready`
     endpoint returns 200 (port-forward the metrics port to check). Resolve the
     public hostname and confirm `https://<public-host>/healthz` returns 200.
   - In the Board App settings, inspect **Recent Deliveries**; a ping delivery
     is `202` and a redelivery of a signed event is accepted. A missing Secret
     returns `503` by design; an invalid signature is `401`.
   - With the optional Ingress: verify the TLS Secret exists, the API Service
     port is routed, and `/metrics` is not exposed.

### Optional end-to-end validation (writes scratch resources)

This is not part of the one-pass install check; it creates and cleans up
scratch GitHub and Kubernetes resources. Create a scratch issue in the target
repository, add it to the configured project/Status column as a real issue (not
a draft issue), and move it to the first squad column as mapped in `squad.yaml`.
Verify:

- a signed board delivery returns 202 and the card workflow starts without
  manual overrides;
- the coding run starts (or parks at a gate if the workspace policy requires
  one), opens a branch and draft pull request containing only the intended
  change, and posts the handoff comment;
- the success/failure column transition matches the workspace mapping
  (`squad.yaml`/`factory.yaml`) and fail/verify stages route as configured;
- ledger entries and run metadata carry the expected actor/workspace
  attribution, and no secret value appears in logs, NOTES, or manifests.

Clean up the scratch issue/card, PR branch, and run resources. For a disposable
replica of the full production flow, run
`bash scripts/acceptance/prod-core-install.sh` (see
[README.md](../README.md#production-profile-install-acceptance)) against
fixtures before cutting over real work.

## 8. Upgrade path: existing dev install to production OIDC

**This section is an upgrade path for an existing local dev install only.** A
fresh production install already sets `environment: production` and
`auth.mode: oidc` in step 4. The local development profile uses `auth.mode:
dev`, a dev bearer token, `control-plane.enabled=false`, and bundled services;
the production profile requires `environment: production` and `auth.mode: oidc`
and rejects the dev profile guards. Do not carry local development values or
dev credentials to a production cluster.

1. In your identity provider, create an application/client for AgentArch and
   choose the issuer URL and audience. Token signatures must validate against
   the issuer's JWKS; discovery is read from
   `<issuer>/.well-known/openid-configuration` unless `auth.jwksURL` is set.
   Use HTTPS for the issuer and JWKS in production.
2. Update the values file used by the existing dev release with all production
   settings in one pass (environment, OIDC, external endpoints, images,
   scheduling, factory sync, tunnel/ingress, networkPolicy):
   `environment: production`, `auth.mode: oidc`, `auth.issuer`,
   `auth.audience`, optional `auth.jwksURL`, and `existingSecret`. If the IdP
   uses a private CA, mount it through `caBundle` and
   `existingSecret`/`caBundle.existingSecret` or `caBundle.configMap`; the
   control plane gets `SSL_CERT_FILE`/`SSL_CERT_DIR`.
3. Ensure the pre-created Secret carries `claimsPrivateKey` (required in
   production), the database URL pair, and the webhook/Temporal/CA keys for the
   enabled features; the pre-install helper can add missing keys while keeping
   existing ones. Remove `devAuthToken` from the Secret if it was present and
   remove any `CONTROL_PLANE_DEV_AUTH_TOKEN` override: production validation
   rejects `auth.mode: dev`, `devSecrets`, and the dev profile's bundled
   services, and the chart does not render the dev token.
4. Apply the production values with a single `helm upgrade --install` (see
   step 6) and roll the API/worker Deployments. Verify authentication behavior:
   `/healthz` and `/readyz` answer 200; an unauthenticated or invalid token
   request returns `401`; a valid OIDC bearer token is recorded in
   `requested_by` and approval/ledger actor fields, and client-supplied identity
   overrides are refused.
5. Update callers and host scripts that used the dev bearer token to use OIDC
   access tokens. OIDC authenticates API callers; card human gates remain
   GitHub board moves and rely on `members.yaml` login mapping for attribution.
   The auth contract and failure modes are in [run-api.md](run-api.md) and
   [secrets.md](secrets.md#control-plane-environment).

## Related documents

- [deploy/README.md](../deploy/README.md): chart values, Secret contract,
  published artifacts, upgrade/backup/uninstall, registry/air-gap.
- [secrets.md](secrets.md): Secret shapes, database role, App credential
  contracts, rotation.
- [coding-harness.md](coding-harness.md#the-github-app): coding App permissions,
  Installation Secret, rotation, and runtime boundary.
- [board-integration.md](board-integration.md): GitHub Projects v2 mapping,
  App credentials, inbound route behavior.
- [team-config.md](team-config.md): configuration repository, workspace schema,
  starter workspace, validation and publish rollout.
- [dev-environment.md](dev-environment.md#manual-inbound-edge): manual host-run
  edge for local captures, not the production install path.
