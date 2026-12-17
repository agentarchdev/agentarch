# Validator image

`factoryctl` is published as a container image so a configuration repository
can run the platform's own loader over its tree without cloning the platform,
installing Go, or holding a token. CI in the configuration repository and a
developer on a laptop run the same binary at the same version.

The image is a static binary on distroless, running as a non-root user
(UID/GID 65532), with no shell and no credentials. Its entrypoint is
`factoryctl`, so its arguments are `factoryctl` arguments. The same image also
carries `/migrate` for the control-plane chart's pre-install/pre-upgrade
migration Job, which overrides the command.

## Image reference

```text
ghcr.io/agentarchdev/agentarch/factoryctl
```

- `:0.1.0`, `:0.1.1`, `:0.2.0`, `:0.3.0`, `:0.3.1`, `:0.4.0`, ...: one tag per `v*` release tag.
- `0.4.0` includes `/factoryctl` with `init` and `board-init`, and `/migrate` with migrations `0001` through `0004` (`0004_runs_store.sql` adds the durable run/key store tables; migrations are unchanged since `df13140`).
- `0.3.1` remains valid for `validate` and `/migrate` but predates `init` and `board-init`.
- `:latest`: the newest release.
- `linux/amd64` and `linux/arm64`.

Each release records the manifest digest in its GitHub release notes. Resolve
it yourself with:

```sh
docker buildx imagetools inspect ghcr.io/agentarchdev/agentarch/factoryctl:0.4.0
```

The digest line it prints is what a configuration repository should pin; see
[Pin the image by digest](#pin-the-image-by-digest).

## Validate a configuration tree

From the root of the configuration repository (the directory holding
`catalog.yaml`):

```sh
docker run --rm --network none \
  -v "$PWD:/config:ro" \
  ghcr.io/agentarchdev/agentarch/factoryctl:0.4.0 \
  validate --source /config
```

A valid tree prints its counts and exits 0:

```text
factory: 1 workspace and 1 agent valid
```

An invalid tree names the file and the field and exits 1; nothing is written.

The mount is read-only and the container runs as a non-root user. Make sure
the checkout is world-readable (a normal Git checkout is). On a host with
SELinux, add `:z` to the mount (`-v "$PWD:/config:ro,z"`).

## Apply the platform's limits

`validate` accepts the platform limits the loader applies. Pass them when the
configuration repository is reviewed against the same limits the control plane
uses, so review and publish agree.

| Flag | Meaning | When omitted |
| --- | --- | --- |
| `--source` | Path to the tree inside the container. | `factory`, relative to `/`; always pass it. |
| `--policy-max-timeout-seconds` | Ceiling on a workspace's `policy.timeout.max_seconds`. An integer. | `POLICY_MAX_TIMEOUT_SECONDS` in the image (unset), then the loader default, 86400. |
| `--policy-max-budget-usd` | Ceiling on a workspace's `policy.budget_usd.max`. A number. | `POLICY_MAX_BUDGET_USD` in the image (unset), then the loader default, 50. |
| `--allowed-registries` | Comma-separated registries a `runtime.yaml` image may come from. `docker.io` is the registry for a reference with no host. | `ALLOWED_IMAGE_REGISTRIES` in the image (unset), which is an empty list: no team image is allowed. |
| `--mcp-hosts` | Comma-separated MCP endpoint hosts an `mcp.yaml` may name. | `MCP_ALLOWED_HOSTS` in the image (unset), which is an empty list: no host is allowed. |

The two allow-lists fail closed: an empty list refuses the definition rather
than approving everything. A tree that declares no team image or MCP server
loads either way. List entries may not contain whitespace, and an empty entry
is an error rather than being dropped.

For example, a tree whose workspace caps a run at 7200 seconds and $10, and
whose runtime images come from `ghcr.io` and `docker.io`:

```sh
docker run --rm --network none \
  -v "$PWD:/config:ro" \
  ghcr.io/agentarchdev/agentarch/factoryctl:0.4.0 \
  validate --source /config \
    --policy-max-timeout-seconds 7200 \
    --policy-max-budget-usd 10 \
    --allowed-registries ghcr.io,docker.io \
    --mcp-hosts mcp.example.com
```

When an input is empty, the reusable workflow below omits the flag, which
keeps the loader default. The image reads no configuration file. A flag sets
the limit for that run; the process environment can supply the same defaults
without a flag (`POLICY_MAX_TIMEOUT_SECONDS`, `POLICY_MAX_BUDGET_USD`,
`ALLOWED_IMAGE_REGISTRIES`, `MCP_ALLOWED_HOSTS`), and a flag overrides the
environment.

## Preview a publish without a cluster

`sync --dry-run` prints the ConfigMaps the platform would write, without a
Kubernetes client. It is useful to see a tree's snapshot versions in review:

```sh
docker run --rm --network none \
  -v "$PWD:/config:ro" \
  ghcr.io/agentarchdev/agentarch/factoryctl:0.4.0 \
  sync --dry-run --source /config --workspaces agentarch
```

`--workspaces` is the platform's publication allow-list. With no list the
command publishes nothing; name the workspaces the platform should publish. A
tree mounted without `.git` reports that snapshots record no commit; mount a
full clone and the dry run records its origin and commit.

## Pin the image by digest

A tag can move; a digest cannot. Pin the digest in CI so a review validates
against exactly the loader that will publish the tree:

```sh
docker run --rm --network none \
  -v "$PWD:/config:ro" \
  ghcr.io/agentarchdev/agentarch/factoryctl@sha256:d8b02585544627ae97da4ecc94de275fce574e1e398b0d00eaf87a31128f4564 \
  validate --source /config
```

Use the digest from the release you validated against. Updating the digest is
a reviewable change to the configuration repository, in the same way the
platform pins a release.

## Use the reusable workflow

`.github/workflows/factory-validate.yml` in this repository is a `workflow_call`
workflow. It checks out the caller's tree, pulls the validator image, and runs
it. A public caller needs no secrets:

```yaml
jobs:
  factory:
    name: factory tree
    uses: agentarchdev/agentarch/.github/workflows/factory-validate.yml@<commit>
    with:
      source-path: .
      # Pin the release the platform publishes with.
      validator-image: ghcr.io/agentarchdev/agentarch/factoryctl@sha256:d8b02585544627ae97da4ecc94de275fce574e1e398b0d00eaf87a31128f4564
```

Inputs map to the flags above: `policy-max-timeout-seconds`,
`policy-max-budget-usd`, `allowed-registries`, and `mcp-hosts`. Leave one
unset to use the loader default.

To run an unreleased commit of the platform instead of a published image, set
`validator-image: source`; the workflow checks out `validator-repository` at
`validator-ref` and runs `go run ./cmd/factoryctl`. That path needs Go and the
module proxy. `validator-token` is optional and is only for a private mirror.

## If GHCR visibility changes

The image is published from a public repository and is intended to be pulled
anonymously. Package visibility is a setting on the package, not a property of
the source repository, so check it if a pull asks for credentials:

```sh
docker pull ghcr.io/agentarchdev/agentarch/factoryctl:0.4.0
```

On a machine without a prior `docker login`, that command succeeds only when
the package is public. If it fails with `unauthorized` or `denied`:

1. **The package is private.** An organization owner can change it in the
   package settings: `https://github.com/orgs/agentarchdev/packages/container/agentarch%2Ffactoryctl/settings`
   → Danger Zone → Change visibility → Public. Publishing does not set
   visibility.
2. **Pull with a credential instead.** Create a token with `read:packages`,
   then log in before running the image:

   ```sh
   echo "$TOKEN" | docker login ghcr.io -u <github-user> --password-stdin
   docker pull ghcr.io/agentarchdev/agentarch/factoryctl:0.4.0
   ```

   In GitHub Actions, `docker/login-action` with that token does the same; the
   token is then a secret the configuration repository must hold. Prefer the
   source fallback or a mirror if a long-lived credential is unwanted.
3. **Mirror the image.** Copy it to a registry the caller can reach and pass
   that reference as `validator-image` (or use it directly in `docker run`):

   ```sh
   docker buildx imagetools create \
     --tag registry.example.com/agentarch/factoryctl:0.4.0 \
     ghcr.io/agentarchdev/agentarch/factoryctl:0.4.0
   ```

4. **Build it from the platform checkout.** The image is two stages and needs
   no private input:

   ```sh
   git clone https://github.com/agentarchdev/agentarch.git
   cd agentarch
   make factoryctl-image-check
   ```

## Build and check locally

`make factoryctl-image` builds the image for the local platform.
`make factoryctl-image-check` also runs it against this repository's `factory/`
tree, which is the same smoke test the publish workflow runs. Override the tag
with `FACTORYCTL_IMAGE`:

```sh
make factoryctl-image-check FACTORYCTL_IMAGE=factoryctl:local
```

The publish workflow is `.github/workflows/publish-factoryctl.yml`: a `v*` tag
builds both architectures, pushes the version and `latest` tags, pulls the
image back by digest, validates this repository's `factory/` tree with it, and
records the digest in the job summary and the release notes.
