#!/usr/bin/env bash
#
# Create the Kubernetes Secrets the local telemetry stack and the acceptance
# depend on. `make telemetry-install` calls this, so a fresh checkout plus the
# documented install is enough to reproduce `make acceptance`.
#
#   agentarch-control-plane     dev bearer tokens and the LiteLLM master key
#   agentarch-litellm-upstream  upstream DeepSeek key/base and the LiteLLM salt
#   agentarch-board-<workspace> the local workspace's board Secret and ConfigMap
#
# This script writes to the cluster: it creates the namespace when missing and
# the Secrets above in it. Re-running is safe for a running deployment because
# the writes differ per Secret: agentarch-control-plane is re-applied from the
# fixed dev literals every run, and agentarch-litellm-upstream is created only
# when missing. The first run needs DEEPSEEK_API_KEY (and optionally
# DEEPSEEK_API_BASE) in the environment or in dev/.env.local.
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
