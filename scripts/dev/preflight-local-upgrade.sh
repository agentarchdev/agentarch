#!/usr/bin/env bash
#
# Read-only preflight for the local development cluster before
# `make telemetry-install` upgrades the chart in place.
#
# The pre-hardening local chart ran the Bitnami Postgres subchart as a
# StatefulSet named agentarch-postgresql with a different immutable selector
# and PGDATA layout. The current chart's dev-only localPostgres StatefulSet
# reuses that name with an incompatible selector: Helm cannot replace the old
# StatefulSet in place, and the embedded-upgrade path would fail after some
# resources were already applied. Old PVC and Secret objects can also survive
# a failed upgrade or partial cleanup.
#
# This script only reads the cluster. It never deletes or changes anything:
# on incompatible state it exits non-zero and prints a copy-pasteable reset
# sequence for the local development cluster.
#
# Usage:
#   bash scripts/dev/preflight-local-upgrade.sh
#   NAMESPACE=control-plane bash scripts/dev/preflight-local-upgrade.sh

set -Eeuo pipefail

NAMESPACE="${NAMESPACE:-control-plane}"
LEGACY_STATEFULSET="agentarch-postgresql"
EXPECTED_LABEL="agentarch-postgresql"
LEGACY_PVC="data-agentarch-postgresql-0"
LEGACY_SECRET="litellm-dbcredentials"

for cmd in kubectl python3; do
  command -v "$cmd" >/dev/null 2>&1 || {
    echo "preflight-local-upgrade: FAIL: $cmd is not on PATH" >&2
    exit 1
  }
done

tmp_err="$(mktemp "${TMPDIR:-/tmp}/agentarch-preflight.XXXXXX")"
trap 'rm -f "$tmp_err"' EXIT

reasons=()
incompatible=0

not_found() {
  grep -Eqi 'NotFound|not found' "$1"
}

query_failed() {
  local object="$1"
  echo "preflight-local-upgrade: FAIL: could not query $object in namespace $NAMESPACE:" >&2
  cat "$tmp_err" >&2
  exit 1
}

# 1. Inspect an existing StatefulSet/agentarch-postgresql without mutating it.
sts_json=""
if ! sts_json="$(kubectl -n "$NAMESPACE" get statefulset "$LEGACY_STATEFULSET" -o json 2>"$tmp_err")"; then
  if not_found "$tmp_err"; then
    sts_json=""
  else
    query_failed "statefulset/$LEGACY_STATEFULSET"
  fi
fi

if [ -n "$sts_json" ]; then
  if ! sts_info="$(printf '%s' "$sts_json" | python3 -c '
import json
import sys

doc = json.load(sys.stdin)
selector = ((doc.get("spec") or {}).get("selector") or {}).get("matchLabels") or {}
name = selector.get("app.kubernetes.io/name") or ""
service_name = (doc.get("spec") or {}).get("serviceName") or ""
print(f"{name}\t{service_name}")
')"; then
    echo "preflight-local-upgrade: FAIL: could not parse StatefulSet/$LEGACY_STATEFULSET from kubectl" >&2
    exit 1
  fi
  IFS=$'\t' read -r selector_name service_name <<<"$sts_info"
  if [ "$selector_name" != "$EXPECTED_LABEL" ] || [ "$service_name" != "$LEGACY_STATEFULSET" ]; then
    incompatible=1
    reasons+=("existing StatefulSet/$LEGACY_STATEFULSET uses the retired Bitnami Postgres selector/layout (selector app.kubernetes.io/name=${selector_name:-<missing>}, serviceName=${service_name:-<missing>}); the current localPostgres StatefulSet has a different immutable selector and PGDATA layout")
  fi
fi

# 2. Legacy data and credential objects can survive a failed upgrade or a
# partial manual cleanup even when the StatefulSet itself is gone.
if ! kubectl -n "$NAMESPACE" get pvc "$LEGACY_PVC" >/dev/null 2>"$tmp_err"; then
  if ! not_found "$tmp_err"; then
    query_failed "pvc/$LEGACY_PVC"
  fi
else
  incompatible=1
  reasons+=("legacy Bitnami PVC pvc/$LEGACY_PVC is still present")
fi

if ! kubectl -n "$NAMESPACE" get secret "$LEGACY_SECRET" >/dev/null 2>"$tmp_err"; then
  if ! not_found "$tmp_err"; then
    query_failed "secret/$LEGACY_SECRET"
  fi
else
  incompatible=1
  reasons+=("legacy LiteLLM/Postgres Secret secret/$LEGACY_SECRET is still present")
fi

if [ "$incompatible" -eq 0 ]; then
  echo "preflight-local-upgrade: ok: no incompatible local Postgres state in namespace $NAMESPACE"
  exit 0
fi

{
  echo "preflight-local-upgrade: FAIL: this cluster has state from the previous local chart that cannot be upgraded in place:"
  for reason in "${reasons[@]}"; do
    echo "  - $reason"
  done
  cat <<EOF

Reset the local development cluster only. This deletes the local dev Postgres
data and credentials; production installs use an external PostgreSQL and are
not affected. Run these commands, then rerun make telemetry-install:

  helm uninstall agentarch -n ${NAMESPACE} 2>/dev/null || true
  kubectl -n ${NAMESPACE} delete statefulset ${LEGACY_STATEFULSET} --ignore-not-found
  kubectl -n ${NAMESPACE} delete service agentarch-postgresql agentarch-postgresql-hl --ignore-not-found
  kubectl -n ${NAMESPACE} delete pvc ${LEGACY_PVC} --ignore-not-found
  kubectl -n ${NAMESPACE} delete secret ${LEGACY_SECRET} --ignore-not-found
  make telemetry-install
EOF
} >&2
exit 1
