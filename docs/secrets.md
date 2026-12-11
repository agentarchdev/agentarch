# Secrets

## Development-only values

`deploy/values-local.yaml` is the only values file allowed to carry secret material. Every such value is:

- marked `# DEV ONLY` in the file,
- prefixed `local-dev`,
- rendered into a Kubernetes `Secret` by the control-plane subchart, and
- referenced from the Deployment with `secretKeyRef`, never inlined as an `env` value.

CI enforces the convention: the `guard` job fails if the `local-dev` marker appears anywhere outside `deploy/values-local.yaml` and `docs/`.

These values are committed on purpose so a fresh clone can render a working local chart. They must never be used on a cluster that holds real data. Production values set `existingSecret` to a pre-created Secret and leave `devSecrets` empty.

## Why `secretKeyRef`

- **Rotation without a rollout of the pod spec.** Updating a Secret key and restarting pods picks up the new value; the Deployment manifest does not change.
- **No secrets in `env` literals.** Rendered manifests, `helm get values`, and CI logs do not contain the value in the pod template.
- **One interface for every environment.** Local, staging, and production all point the Deployment at a Secret. Only the Secret's source changes.
- **Optional keys.** The chart marks the keys `optional: true`, so a deployment without a LiteLLM master key still starts and reports unhealthy dependencies instead of crash-looping on a missing secret.

## Migration path

Phase 1 keeps chart-managed Secrets for local development and a pre-created Secret for shared environments. As the platform moves toward production, adopt one of:

1. **External Secrets Operator.** Sync a Vault (or cloud secret manager) path into a Kubernetes Secret named by `control-plane.existingSecret`. The chart does not change; only the `ExternalSecret` resource is added alongside it.
2. **Vault Agent Injector.** Annotate the pod to render secrets into a memory volume and read them as files. This requires changing the Deployment to mount the volume, but keeps secrets out of the Kubernetes API.
3. **Sealed Secrets or SOPS.** Encrypt the Secret manifest in Git and decrypt it in-cluster. This is the smallest change and suits a small team, but rotation remains manual.

The preferred target is External Secrets Operator with Vault, because it keeps the chart's `existingSecret` contract, supports automatic rotation, and does not require pod template changes.
