# Install checklist

This is the single checklist for the manual parts of a production-style
AgentArch install. The Helm chart installs the platform workloads and validates
their values; it cannot create your GitHub Apps, pre-create or sync your
Secrets, populate a configuration repository, configure Cloudflare DNS or route
traffic, run your identity provider, or click through GitHub's installation and
webhook screens. Follow this list once per installation and use
[deploy/README.md](../deploy/README.md) for the chart values and Secret key
contract.

## What the chart manages and what you manage

| Area | Chart manages | You manage (this checklist) |
| --- | --- | --- |
| Platform workloads | Control-plane API and optional worker Deployments, Service, ConfigMap, ServiceAccount/RBAC, migration Job, PodDisruptionBudgets, probes | Kubernetes cluster and namespace; external PostgreSQL database and runtime role (the migration Job grants privileges but does not create the role/database) |
| Run runtime | `SandboxTemplate`, run default-deny `NetworkPolicy`, optional bundled egress proxy, agent-sandbox controller/CRDs (unless disabled) | Run image catalogue, workspace repositories, egress host allow-list and external endpoint CIDRs |
| Secrets | References only: `secretKeyRef` and mounted Secret items; never a production Secret | The pre-created control-plane Secret, per-workspace board/git Secrets, optional tunnel token Secret, TLS Secret, private registry pull secrets, and their rotation |
| GitHub integration | Webhook routes `/v1/hooks/github` and `/v1/hooks/github/pull`, HMAC verification, card/PR/lesson workflows | Creating and installing the GitHub Apps, permissions, event subscriptions, webhook URL/secret, App private keys, and project access |
| Configuration | Git-sync or one-shot sync Job, snapshot publication, validation flags | The configuration repository, `factory/catalog.yaml`, workspace definitions (copy the starter workspace), CODEOWNERS, and its CI workflow |
| Edge and tunnel | Optional in-cluster cloudflared Deployment reading an existing Secret key, optional Ingress object | Cloudflare tunnel, DNS route, public hostname/service binding, Cloudflare TLS/body/header behavior, and Ingress controller/TLS certificate |
| Auth | Renders `environment`, `auth.*`, OIDC env, claims key mount, optional CA bundle | OIDC issuer/client/audience, user tokens, `members.yaml` login mapping, and the cutover from dev auth |
| External services | Renders endpoints, TLS/mTLS/API-key wiring, CA trust, optional Collector | External Postgres, Temporal, LiteLLM-compatible management API, model gateway, OTLP backend, and their credentials |
| Verification | `helm test` smoke pods, NOTES without secret values, cluster-free render matrix | Running the smoke checks below, the real GitHub card/webhook check, and the end-to-end run/PR/handoff check |

## 1. Prerequisites

- A Kubernetes cluster satisfying the chart's `kubeVersion` (`>=1.34.0-0`) and
  a CNI that enforces `NetworkPolicy`.
- Helm 3.22 or newer.
- A namespace for the Release (the examples use `agentarch`; the local
  development profile uses `control-plane`).
- External PostgreSQL, Temporal, a LiteLLM-compatible management API, an
  OpenAI-compatible model gateway, and an OTLP endpoint, or the chart's optional
  scrubbing Collector exporting to yours. See
  [deploy/README.md](../deploy/README.md).
- An OIDC provider that can issue tokens for an audience you choose.
- A GitHub organization/account that owns the projects and target repositories,
  permission to create GitHub Apps and install them, and a Cloudflare account
  with a zone if you use the chart-managed tunnel.
- `kubectl`, `helm`, and `cloudflared` on the operator machine; never commit
  private keys, tokens, or Secret values.

## 2. Create and install the GitHub Apps

AgentArch uses a GitHub App installation token for repository work and a board
App credential for Projects v2 moves/comments. The security boundary in
[coding-harness.md](coding-harness.md#the-github-app) recommends keeping
the coding App's token scoped to the repository it writes; a single App can be
granted the union of both permission sets and subscribed to the events (the
homelab capture used one), but a separate board App is the safer default.
Whichever App receives webhooks must be subscribed to all events below.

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
the `.pem` outside the repository, then install and record the **installation
ID** from `.../settings/installations/<id>`.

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
- **Webhook secret**: generate a high-entropy value and store the same value
  as `githubWebhookSecret` in the control-plane Secret. The chart never creates
  or prints it.
- The dedicated pull route `POST /v1/hooks/github/pull` uses
  `githubPullWebhookSecret`. An App has one webhook URL, so a single App
  delivering to the unified route only needs `githubWebhookSecret`; set
  `githubPullWebhookSecret` if you operate the dedicated route or another
  sender. The unified route handles board, pull, review, comment, and
  `check_run` events.

Install the Board App on the organization/account that owns the project and on
the target repositories. Record the App ID, installation ID, and private key.
Give the App access to the project and use real issues as cards: a draft issue
cannot be commented on, so a draft card fails at handoff; see
[board-smoke.md](board-smoke.md#create-the-app-and-give-it-access).

The per-App key shape and the board credential contract are documented in
[deploy/README.md](../deploy/README.md#secret-contract) and
[board-integration.md](board-integration.md).

### Optional lesson publisher App (`agentarch-lessons`)

Lesson publishing uses a separate App installed only on the configuration
repository with `Contents: write`, `Pull requests: write`, and `Metadata: read`.
Its Secret is `agentarch-lessons` with `app_id`, `installation_id`, and
`private_key`; see
[secrets.md › Lesson publisher credential](secrets.md#lesson-publisher-credential).
Skip this App if you do not need draft lesson pull requests.

## 3. Create the cluster Secrets

The chart never generates credentials in production. Create the namespace and
the pre-created Secret named by `existingSecret` (or sync it with External
Secrets). Keep temporary files mode `0600` outside the repository and delete
them after upload; prefer `--from-file` or a secret manager over shell values so
nothing lands in shell history or logs.

```sh
kubectl create namespace agentarch

kubectl -n agentarch create secret generic agentarch-control-plane \
  --from-file=databaseUrl=/secure/databaseUrl \
  --from-file=migrationDatabaseUrl=/secure/migrationDatabaseUrl \
  --from-file=litellmMasterKey=/secure/litellmMasterKey \
  --from-file=internalToken=/secure/internalToken \
  --from-file=claimsPrivateKey=/secure/claimsPrivateKey.pem \
  --from-file=githubWebhookSecret=/secure/githubWebhookSecret \
  --from-file=githubPullWebhookSecret=/secure/githubPullWebhookSecret
```

The control-plane Secret key contract
([deploy/README.md](../deploy/README.md#secret-contract)):

| Key | Required | Use |
| --- | --- | --- |
| `databaseUrl` | yes | Runtime-role Postgres URL (`agentarch_runtime` role) |
| `migrationDatabaseUrl` | yes when `database.migrate.enabled` | Owner/admin URL used only by the migration Job |
| `litellmMasterKey` | yes | LiteLLM management API key |
| `internalToken` | yes | Internal revoke route bearer |
| `claimsPrivateKey` | yes in production | PEM-encoded P-256 key mounted at `/etc/agentarch/claims/claims-private-key.pem` |
| `githubWebhookSecret` | when the unified webhook route is used | HMAC secret matching the GitHub App webhook secret |
| `githubPullWebhookSecret` | when the dedicated pull route is used | Separate HMAC secret for `/v1/hooks/github/pull` |
| `temporalApiKey` | optional | Temporal API key via `secretKeyRef` |
| `temporalTlsCa`, `temporalTlsCert`, `temporalTlsKey` | optional | Temporal TLS CA and mTLS client pair |
| `caBundle` | when `caBundle.enabled` and using `existingSecret` | Private CA bundle |
| `tunnelToken` | when `tunnel.enabled` and using `existingSecret` | cloudflared tunnel token for the chart-managed tunnel |

Per-workspace credentials are separate Secrets in the Release namespace:

```sh
# Coding App credential for a workspace; used for runs and PR operations
kubectl -n agentarch create secret generic agentarch-git-<workspace> \
  --from-literal=app_id=<coding-app-id> \
  --from-literal=installation_id=<coding-installation-id> \
  --from-file=private_key=/secure/coding-app.private-key.pem

# Board App credential for the workspace's project; see docs/board-integration.md
kubectl -n agentarch create secret generic agentarch-board-<workspace> \
  --from-literal=app_id=<board-app-id> \
  --from-literal=installation_id=<board-installation-id> \
  --from-file=private_key=/secure/board-app.private-key.pem \
  --from-literal=webhook_secret=<same-value-as-githubWebhookSecret>
```

`webhook_secret` is part of the board Secret shape but the inbound routes verify
with the platform-level `GITHUB_WEBHOOK_SECRET` (`githubWebhookSecret`); keep
the values aligned. Do not create chart-managed board or tunnel Secrets in
Git or values; if the chart-managed tunnel uses a dedicated Secret, create it
the same way:

```sh
kubectl -n agentarch create secret generic agentarch-tunnel \
  --from-file=tunnelToken=/secure/cloudflared-token
```

Also pre-create an Ingress TLS Secret if `ingress.tls.enabled` is set (the chart
does not create certificates; cert-manager is optional and external), and any
private-registry pull Secrets configured in `images.pullSecrets`.

## 4. Prepare external services and values

1. Ensure PostgreSQL has the runtime role and database; the migration Job
   applies migrations and grants but does not create the role or database. See
   [secrets.md › Database URLs and the runtime role](secrets.md#database-urls-and-the-runtime-role).
2. Create the Temporal namespace and reachability you plan to use, a LiteLLM
   management endpoint with the master key, an OpenAI-compatible model gateway,
   and an OTLP endpoint (or configure the bundled scrubbing Collector with an
   external exporter).
3. For a private CA on external endpoints, set `caBundle.enabled`, provide
   `caBundle` in the Secret or a ConfigMap, and keep `caBundle.key` aligned.
4. Copy [deploy/values-production.example.yaml](../deploy/values-production.example.yaml)
   to `values-production.yaml` outside version control (or in your GitOps
   repository without secret values) and replace every example endpoint,
   Secret name, host, and CIDR. Keep image digests immutable; pin or mirror
   images through `images.registry`/`images.prefix` and `images.pullSecrets` if
   needed.
5. Set `environment: production`, `existingSecret`, external endpoints,
   `control-plane.image.digest`, `sandbox.initImage`, and the NetworkPolicy
   external destinations. See the values reference in
   [deploy/README.md](../deploy/README.md#values-reference).

## 5. Onboard the configuration repository and workspace

1. Create the configuration repository named by
   `control-plane.factory.gitSync.repository`. Its root is the factory source
   tree: copy the platform-owned `factory/catalog.yaml` from the Release commit
   to `catalog.yaml` and copy `examples/workspace/` to `<workspace>/`, then
   replace the placeholders (workspace id, board columns, members/approver,
   agents, and instructions) following
   [workspace-template.md](workspace-template.md) and
   [team-config.md](team-config.md). The copied workspace has `factory.yaml`,
   `squad.yaml`, `members.yaml`, and `agents/`, plus the optional `runtime.yaml`,
   `mcp.yaml`, `skills/`, and `lessons/` files. If you add a workspace to this
   platform repository's own `factory/` tree instead, the same copy goes under
   `factory/<workspace>/`.
2. Add the repository CI workflow that calls
   `agentarchdev/agentarch/.github/workflows/factory-validate.yml` pinned to a
   commit, with the validator image pinned by digest; the exact workflow and
   private-repository fallback are in
   [team-config.md › In the configuration repository](team-config.md#in-the-configuration-repository).
   Add `CODEOWNERS` per workspace folder if teams own their definitions.
3. In the workspace `factory.yaml`, set:
   - `runtime` and `model` defaults allowed by `factory/catalog.yaml`;
   - `board:` with `provider: github`, quoted `project_number`,
     `success_column`, and `failure_column` matching the project's Status
     options exactly;
   - `policy:` timeouts, budgets, and whether approval is required. Keep
     timeouts within the verify cap (`max_seconds` <= 1200 for a workspace that
     uses verify); use the starter workspace defaults as the baseline.
4. Put the GitHub login mapping in `members.yaml` so card deliveries, runs,
   `runmeta`, and ledger actors attribute to stable member ids, and configure
   the squad stages/edges in `squad.yaml` (for example `Todo -> Verify ->
   Review`, failures to `Blocked`, a human Review gate). Validate the tree
   locally with `go run ./cmd/factoryctl validate --source <tree>` or
   `make factory-validate` before merging.
5. Install or upgrade the chart with the factory sync values:

   ```yaml
   control-plane:
     factory:
       workspaces:
         - <workspace>
       allowedImageRegistries:
         - ghcr.io
       mcpAllowedHosts: []
       git:
         repositories:
           <workspace>: <owner>/<repo>
       gitSync:
         enabled: true
         repository: https://github.com/<owner>/<config-repo>.git
         revision: <commit-sha-or-main>
         existingSecret: agentarch-factory-git   # if private
         usernameKey: username
         passwordKey: password
   ```

   APIs and workers keep `FACTORY_SOURCE_DIR` empty; the chart renders one
   dedicated `factory-sync` Deployment (or use `control-plane.factory.syncJob`
   for a one-shot GitOps Job, not both). For a private repository, pre-create
   the git credential Secret (`username`/`password`, or SSH key and
   `known_hosts`); see [deploy/README.md](../deploy/README.md).
6. After the rollout, confirm the watcher published a pointer for each enabled
   workspace:

   ```sh
   kubectl -n <namespace> get configmap -l agentarch/factory=pointer
   kubectl -n <namespace> get configmap agentarch-factory-<workspace> -o yaml
   ```

   A merged workspace folder publishes only after it is named in
   `control-plane.factory.workspaces`; a change to an already-enabled workspace
   rolls out on the next sync pass without a restart. The two-step rollout and
   commit provenance are in
   [team-config.md › Publish and roll out](team-config.md#publish-and-roll-out).

## 6. Configure the tunnel, DNS, and route

### Option A: chart-managed cloudflared (off by default)

The chart manages an in-cluster non-root `cloudflared` Deployment reading the
tunnel token from an existing Secret. It does **not** create the secret, the
Cloudflare tunnel, DNS, or the public hostname route.

1. Use the Cloudflare Zero Trust dashboard or API to create a
   **remotely-managed** tunnel (configuration source Cloudflare), for example
   `agentarch-hooks`:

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
   - Store the tunnel token in the cluster Secret key (`tunnelToken` by
     default) without printing it into logs or shell history; use `--from-file`
     or your secret manager.

   The chart Deployment runs `cloudflared tunnel --no-autoupdate --metrics
   0.0.0.0:<port> run` with only `TUNNEL_TOKEN` from the Secret and no
   configuration file mount or `--config` argument. A locally-managed tunnel
   created with the CLI default (`cloudflared tunnel create`) requires a host
   `config.yml` for its ingress rules and cannot be used by the chart
   Deployment; that local-config path exists only for the host-run
   [manual inbound edge](dev-environment.md#manual-inbound-edge). Use the
   dashboard/API remotely-managed tunnel for the chart-managed Deployment.

   Do not rewrite paths: the GitHub App posts to `/v1/hooks/github`. Keep TLS
   at Cloudflare, preserve raw request bodies and the `X-Hub-Signature-256` and
   `X-GitHub-Delivery` headers, and enforce a 1 MiB body cap at the edge.
2. Enable the tunnel in values:

   ```yaml
   tunnel:
     enabled: true
     existingSecret: agentarch-tunnel   # or agentarch-control-plane if it holds the key
     tokenKey: tunnelToken
     replicas: 2
   ```

   The default image is `cloudflare/cloudflared:2026.11.0` pinned to the
   multi-arch digest; keep a digest in production. The Deployment runs
   non-root with a read-only root filesystem, a writable `/tmp` emptyDir, and
   probes on cloudflared's metrics port (`/ready` for readiness, TCP liveness
   so a Cloudflare outage does not restart-loop the pod).
3. Apply the chart and verify the tunnel pod is Ready and its `/ready` endpoint
   answers 200 after it connects. The chart never prints the token in renders,
   NOTES, or logs.

### Option B: existing external edge or Ingress

If you already run a tunnel/load balancer/Ingress outside this chart, leave
`tunnel.enabled: false` and point your edge at the control-plane Service or
enable the chart's optional `ingress` (`ingress.host`, `ingress.className`,
`ingress.tls.secretName`, and the webhook/API paths in
[deploy/README.md](../deploy/README.md#ingress-and-webhook-edge-contract)).
The same raw-body, header, 1 MiB cap, and TLS contract applies.

### Point the GitHub App at the edge

Set the Board App's webhook URL to `https://<public-host>/v1/hooks/github`, keep
the webhook active, and ensure its webhook secret equals
`githubWebhookSecret` in the control-plane Secret. If you use the dedicated
pull route, configure a sender for `/v1/hooks/github/pull` with
`githubPullWebhookSecret`. A signed ping from GitHub's **Recent Deliveries**
should return `202` (and a delivery log entry in the App settings).

## 7. Switch from dev auth to production OIDC

The local development profile uses `auth.mode: dev` with a dev bearer token and
`control-plane.enabled=false`; the chart's production defaults require
`environment: production` and `auth.mode: oidc` and reject the dev profile
guards. Do not carry local development values or dev credentials to a
production cluster.

1. In your identity provider, create an application/client for AgentArch and
   choose the issuer URL and audience. Token signatures must validate against
   the issuer's JWKS; discovery is read from
   `<issuer>/.well-known/openid-configuration` unless `auth.jwksURL` is set.
   Use HTTPS for the issuer and JWKS.
2. Set values:

   ```yaml
   environment: production
   auth:
     mode: oidc
     issuer: https://idp.example.com/realms/acme
     audience: agentarch
     jwksURL: ""   # optional explicit HTTPS JWKS URL
   ```

   If the IdP uses a private CA, mount it through `caBundle` and
   `existingSecret`/`caBundle.existingSecret` or `caBundle.configMap`; the
   control plane gets `SSL_CERT_FILE`/`SSL_CERT_DIR`.
3. Ensure the pre-created Secret carries `claimsPrivateKey` (required in
   production) and a database URL pair; `database.migrate` runs the forward
   migrations and grants through the migration hook. Remove `devAuthToken`
   from the Secret if it was present and remove any `CONTROL_PLANE_DEV_AUTH_TOKEN`
   override: production validation rejects `auth.mode: dev`, `devSecrets`, and
   the dev profile's bundled services, and the chart does not render the dev
   token.
4. Apply the values with `helm upgrade --install` and roll the API/worker
   Deployments. Verify authentication behavior:
   - `GET /healthz` and `GET /readyz` answer 200 on the local/cluster path;
   - an unauthenticated or invalid token request to the API returns 401;
   - a valid OIDC bearer token from your IdP creates a run and is recorded in
     `requested_by` (and approval/ledger actor fields); client-supplied identity
     overrides are refused.
5. Update callers and any host scripts that used the dev bearer token to use
   OIDC access tokens. OIDC authenticates API callers; card human gates remain
   GitHub board moves and still rely on `members.yaml` login mapping for
   attribution. The auth contract and failure modes are in
   [run-api.md](run-api.md) and [secrets.md](secrets.md#control-plane-environment).

## 8. Smoke verification

Run these after every fresh install or auth/edge cutover; use a scratch card or
workspace and clean up resources you create.

1. **Install and chart checks**

   ```sh
   helm upgrade --install agentarch \
     oci://ghcr.io/agentarchdev/charts/agentarch@sha256:<published-chart-digest> \
     --namespace agentarch --create-namespace \
     -f values-production.yaml --wait
   helm test agentarch -n agentarch
   kubectl -n agentarch get pods,jobs,pdb
   helm get notes agentarch    # NOTES list Secret key names; no values are printed
   ```

   All Deployments roll out, the migration Job succeeds, and `helm test`
   passes both secret-free smoke pods (`helm test` does not read Secrets).

2. **API and auth**

   ```sh
   kubectl -n agentarch port-forward svc/agentarch-control-plane 18080:80 &
   curl -sS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18080/healthz   # 200
   curl -sS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18080/readyz    # 200 when dependencies are healthy
   curl -sS -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:18080/v1/runs   # 401 without a token (GET is 405; the route is POST-only)
   ```

   Call an authenticated endpoint with a valid OIDC token and verify success;
   check `requested_by` on a scratch run or the ledger response shows your
   identity, not a client-supplied value.

3. **Factory sync**

   ```sh
   kubectl -n agentarch get configmap -l agentarch/factory=pointer
   kubectl -n agentarch logs deploy/agentarch-control-plane-factory-sync --tail=50
   ```

   The pointer exists for each configured workspace, its version matches the
   immutable snapshot ConfigMap, and the source repository/commit annotations
   match the synced commit. A committed workspace change appears on the next
   sync without a pod restart.

4. **Tunnel and webhook edge**

   - If `tunnel.enabled=true`: the tunnel Deployment is Ready, its log shows a
     registered connector without printing the token, and the metrics `/ready`
     endpoint returns 200 (port-forward the metrics port to check). Resolve the
     public hostname and confirm `https://<public-host>/healthz` returns 200.
   - In the Board App settings, inspect **Recent Deliveries**; a ping delivery
     is `202` and a redelivery of a signed event is accepted. A missing Secret
     returns `503` by design; an invalid signature is `401`.
   - If you use the optional Ingress, verify the TLS Secret exists, the API
     Service port is routed, and `/metrics` is not exposed.

5. **Card-to-PR-to-Review smoke**

   Create a scratch issue in the target repository, add it to the configured
   project/Status column, and move it to the first squad column as mapped in
   `squad.yaml` (not a draft issue; draft issues cannot be commented on). Verify:

   - a signed board delivery returns 202 and the card workflow starts without
     manual overrides;
   - the coding run starts (or parks at a gate if the workspace policy requires
     one), opens a branch and draft pull request containing only the intended
     change, and posts the handoff comment;
   - the success/failure column transition matches the workspace mapping
     (`squad.yaml`/`factory.yaml`) and fail/verify stages route as configured;
   - ledger entries and run metadata carry the expected actor/workspace
     attribution, and no secret value appears in logs, NOTES, or manifests.

   Clean up the scratch issue/card, PR branch, and run resources; for a
   disposable replica of the full production flow, run
   `bash scripts/acceptance/prod-core-install.sh` (see
   [README.md](../README.md#production-profile-install-acceptance)) against
   fixtures before cutting over real work.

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
