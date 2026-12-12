#!/usr/bin/env bash
#
# Create the Grafana admin Secret the observability chart references. The
# password is generated here and never printed or committed, so the chart can
# name a Secret without any literal credential passing through a values file.
#
#   agentarch-grafana-admin  admin-user and admin-password for the Grafana login
#
# Re-running keeps an existing Secret, so rotating the password is a delete
# followed by this script. `make observability` calls it before the Helm
# install; the script also creates the namespace, because Grafana cannot start
# without the Secret and the install would otherwise fail on a fresh cluster.
#
# Usage:
#   bash scripts/observability/bootstrap-grafana-secret.sh [namespace]

set -Eeuo pipefail

NAMESPACE="${1:-${NAMESPACE:-observability}}"

for cmd in kubectl openssl base64; do
  command -v "$cmd" >/dev/null 2>&1 || {
    echo "FAIL: $cmd is not on PATH" >&2
    exit 1
  }
done

if ! kubectl get namespace "$NAMESPACE" >/dev/null 2>&1; then
  kubectl create namespace "$NAMESPACE" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  echo "namespace $NAMESPACE created"
fi

if kubectl -n "$NAMESPACE" get secret agentarch-grafana-admin >/dev/null 2>&1; then
  echo "secret agentarch-grafana-admin exists; keeping it"
else
  kubectl -n "$NAMESPACE" create secret generic agentarch-grafana-admin \
    --from-literal=admin-user=admin \
    --from-literal=admin-password="$(openssl rand -hex 24)" >/dev/null
  echo "secret agentarch-grafana-admin created"
fi

echo "read the password with:"
echo "  kubectl -n $NAMESPACE get secret agentarch-grafana-admin -o jsonpath='{.data.admin-password}' | base64 -d"
