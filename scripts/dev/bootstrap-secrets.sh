#!/usr/bin/env bash
#
# Create the Kubernetes Secrets the local telemetry stack and the acceptance
# depend on. `make telemetry-install` calls this, so a fresh checkout plus the
# documented install is enough to reproduce `make acceptance`.
#
#   agentarch-control-plane     dev bearer tokens and the LiteLLM master key
#   agentarch-litellm-upstream  upstream DeepSeek key/base and the LiteLLM salt
#   langfuse-init            headless Langfuse org, project, API keys, user
#   langfuse-otel-auth       base64(public:secret) for the Collector exporter
#   agentarch-board-<workspace> the local workspace's board Secret and ConfigMap
#
# This script writes to the cluster: it creates the namespace when missing and
# the Secrets above in it. Re-running is safe for a running deployment because
# the writes differ per Secret: agentarch-control-plane is re-applied from the
# fixed dev literals every run, agentarch-litellm-upstream and langfuse-init are
# created only when missing (rotating the Langfuse keys under a running
# deployment would cut the Collector off), and langfuse-otel-auth is always
# derived from langfuse-init. The first run needs DEEPSEEK_API_KEY (and
# optionally DEEPSEEK_API_BASE) in the environment or in dev/.env.local.
#
# Usage:
#   bash scripts/dev/bootstrap-secrets.sh
#   NAMESPACE=agentarch-probe bash scripts/dev/bootstrap-secrets.sh
#
# NAMESPACE selects where the objects go. Whatever the script creates there is
# real: delete a probe namespace when you are done with it.

set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
NAMESPACE="${NAMESPACE:-control-plane}"

for cmd in kubectl openssl base64; do
  command -v "$cmd" >/dev/null 2>&1 || {
    echo "FAIL: $cmd is not on PATH" >&2
    exit 1
  }
done

if ! kubectl get namespace "$NAMESPACE" >/dev/null 2>&1; then
  # The documented install has no other place that creates the release
  # namespace: telemetry-prereqs installs cluster-scoped prerequisites, and
  # the Helm passes have no --create-namespace. Create it idempotently here,
  # before anything reads or writes a Secret in it.
  kubectl create namespace "$NAMESPACE" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  echo "namespace $NAMESPACE created"
fi

# exists reports whether a Secret is already in the namespace.
secret_exists() {
  kubectl -n "$NAMESPACE" get secret "$1" >/dev/null 2>&1
}

# secret_value reads one key from an existing Secret without printing it.
secret_value() {
  kubectl -n "$NAMESPACE" get secret "$1" -o jsonpath="{.data.$2}" | base64 -d
}

random_hex() {
  openssl rand -hex "$1"
}

# --- Langfuse database guard --------------------------------------------------
# A Langfuse database that already exists keeps the project keys it was seeded
# with; a fresh langfuse-init cannot replace them. New keys would leave every
# pod healthy and the Collector exporting with 401. Refuse here, before the
# first write, so a refusal changes nothing.
#
# The PVC query fails closed: an error from kubectl must never read as "no
# database". Match the captured output with case instead of piping into
# `grep -q`, whose early exit can SIGPIPE the producer under `pipefail` and
# turn a present PVC into a "no match".
langfuse_pvcs=$(kubectl -n "$NAMESPACE" get pvc -o name 2>&1) || {
  echo "FAIL: cannot list PVCs in namespace $NAMESPACE to check for an existing Langfuse database:" >&2
  echo "      $langfuse_pvcs" >&2
  echo "      Refusing to write Secrets until that query succeeds." >&2
  exit 1
}
langfuse_pvc=0
case "$langfuse_pvcs" in
  *langfuse-postgresql*) langfuse_pvc=1 ;;
esac
if [ "$langfuse_pvc" = 1 ] && ! secret_exists langfuse-init; then
  if [ "${ALLOW_LANGFUSE_REINIT:-0}" != "1" ]; then
    echo "FAIL: langfuse-init is missing but the Langfuse Postgres volume still exists." >&2
    echo "      That database keeps the API keys it was seeded with; new init keys" >&2
    echo "      cannot replace them, and trace export would fail with 401 while" >&2
    echo "      every pod stays healthy. Restore the original langfuse-init Secret," >&2
    echo "      delete the Langfuse data (or the whole namespace), or set" >&2
    echo "      ALLOW_LANGFUSE_REINIT=1 to continue and fix the exporter afterwards." >&2
    exit 1
  fi
  echo "WARNING: langfuse-init recreated over an existing Langfuse database (ALLOW_LANGFUSE_REINIT=1)" >&2
fi

# --- agentarch-control-plane -----------------------------------------------------
# The control-plane subchart owns this Secret when it is enabled, but the local
# install disables the subchart and LiteLLM still mounts the master key from
# it. The literals match deploy/values-local.yaml's control-plane.devSecrets.
kubectl -n "$NAMESPACE" create secret generic agentarch-control-plane \
  --from-literal=litellmMasterKey=local-dev-litellm-master-key \
  --from-literal=internalToken=local-dev-internal-token \
  --from-literal=devAuthToken=local-dev-control-plane-token \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
# Helm adoption labels: a later install that enables the subchart would
# otherwise fail with "exists and cannot be imported".
kubectl -n "$NAMESPACE" label secret agentarch-control-plane \
  app.kubernetes.io/managed-by=Helm --overwrite >/dev/null
kubectl -n "$NAMESPACE" annotate secret agentarch-control-plane \
  meta.helm.sh/release-name=agentarch "meta.helm.sh/release-namespace=$NAMESPACE" --overwrite >/dev/null
echo "secret agentarch-control-plane ready"

# --- agentarch-litellm-upstream --------------------------------------------------
if secret_exists agentarch-litellm-upstream; then
  echo "secret agentarch-litellm-upstream exists; keeping it"
else
  if [ -f "$ROOT/dev/.env.local" ]; then
    set -a
    # shellcheck disable=SC1091
    . "$ROOT/dev/.env.local"
    set +a
  fi
  if [ -z "${DEEPSEEK_API_KEY:-}" ]; then
    echo "FAIL: agentarch-litellm-upstream does not exist and DEEPSEEK_API_KEY is empty." >&2
    echo "      Copy dev/.env.example to dev/.env.local and fill in DEEPSEEK_API_KEY" >&2
    echo "      (and DEEPSEEK_API_BASE), then rerun." >&2
    exit 1
  fi
  kubectl -n "$NAMESPACE" create secret generic agentarch-litellm-upstream \
    --from-literal=DEEPSEEK_API_KEY="$DEEPSEEK_API_KEY" \
    --from-literal=DEEPSEEK_API_BASE="${DEEPSEEK_API_BASE:-https://api.deepseek.com/v1}" \
    --from-literal=LITELLM_SALT_KEY="${LITELLM_SALT_KEY:-$(random_hex 32)}" >/dev/null
  echo "secret agentarch-litellm-upstream created (provider key from .env.local or the environment)"
fi

# --- langfuse-init ------------------------------------------------------------
# Same shape Langfuse generates for a project: pk-lf-<hex> / sk-lf-<hex>. The
# web and worker pods read this through langfuse.additionalEnvFrom, and the
# acceptance reads the public/secret pair to query the v2 observations API.
# The guard above has already refused a missing langfuse-init over an existing
# database unless ALLOW_LANGFUSE_REINIT=1.
if secret_exists langfuse-init; then
  echo "secret langfuse-init exists; keeping it"
else
  kubectl -n "$NAMESPACE" create secret generic langfuse-init \
    --from-literal=LANGFUSE_INIT_ORG_ID=agentarch-local \
    --from-literal=LANGFUSE_INIT_ORG_NAME=agentarch-local \
    --from-literal=LANGFUSE_INIT_PROJECT_ID=agentarch-local \
    --from-literal=LANGFUSE_INIT_PROJECT_NAME=agentarch-local \
    --from-literal=LANGFUSE_INIT_PROJECT_PUBLIC_KEY="pk-lf-$(random_hex 16)" \
    --from-literal=LANGFUSE_INIT_PROJECT_SECRET_KEY="sk-lf-$(random_hex 16)" \
    --from-literal=LANGFUSE_INIT_USER_EMAIL=dev@agentarch.local \
    --from-literal=LANGFUSE_INIT_USER_NAME=dev \
    --from-literal=LANGFUSE_INIT_USER_PASSWORD="$(random_hex 16)" >/dev/null
  echo "secret langfuse-init created"
fi

# --- langfuse-otel-auth -------------------------------------------------------
# LANGFUSE_OTLP_AUTH is the Basic header the Collector sends to Langfuse. It is
# always derived from langfuse-init, so deleting only this Secret repairs the
# exporter instead of leaving it with a stale key pair.
if secret_exists langfuse-otel-auth &&
  [ "$(secret_value langfuse-otel-auth LANGFUSE_OTLP_AUTH)" = \
    "$(printf '%s:%s' \
      "$(secret_value langfuse-init LANGFUSE_INIT_PROJECT_PUBLIC_KEY)" \
      "$(secret_value langfuse-init LANGFUSE_INIT_PROJECT_SECRET_KEY)" | base64 | tr -d '\n')" ]; then
  echo "secret langfuse-otel-auth exists and matches langfuse-init; keeping it"
else
  auth="$(printf '%s:%s' \
    "$(secret_value langfuse-init LANGFUSE_INIT_PROJECT_PUBLIC_KEY)" \
    "$(secret_value langfuse-init LANGFUSE_INIT_PROJECT_SECRET_KEY)" | base64 | tr -d '\n')"
  kubectl -n "$NAMESPACE" create secret generic langfuse-otel-auth \
    --from-literal=LANGFUSE_OTLP_AUTH="$auth" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  echo "secret langfuse-otel-auth written from langfuse-init"
fi

# --- agentarch-board-<workspace> -------------------------------------------------
# The local workspace the acceptance creates runs for. Two objects with the
# same name: the Secret holds the credential, the ConfigMap the mapping the
# handoff needs. The Secret carries a static token because the local board stub
# accepts any token; a real installation replaces it with the App fields
# (app_id, installation_id, private_key, webhook_secret) that the platform
# mints from. Nothing here is a real credential.
BOARD_WORKSPACE_ID="${BOARD_WORKSPACE_ID:-ws-acceptance}"
BOARD_PROJECT_NUMBER="${BOARD_PROJECT_NUMBER:-7}"
board_name="agentarch-board-$BOARD_WORKSPACE_ID"
# DEV ONLY
kubectl -n "$NAMESPACE" create secret generic "$board_name" \
  --from-literal=token=local-dev-board-token \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
# The columns are the stub's options. A real project names its own, and a
# column name the board does not define fails the handoff instead of guessing.
kubectl -n "$NAMESPACE" create configmap "$board_name" \
  --from-literal=project_number="$BOARD_PROJECT_NUMBER" \
  --from-literal=success_column=Review \
  --from-literal=failure_column=Blocked \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
echo "board Secret and ConfigMap $board_name ready (project $BOARD_PROJECT_NUMBER)"

echo "secrets ready in namespace $NAMESPACE"
