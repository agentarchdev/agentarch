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
# The current localPostgres StatefulSet also creates a PVC named
# data-agentarch-postgresql-0, so PVC name alone is not evidence of the old
# Bitnami workload. A PVC is legacy when no current StatefulSet exists, when
# the StatefulSet has the retired selector/layout, or when the PVC still has
# Bitnami labels or an ownerReference that does not match the current
# StatefulSet UID.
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

parse_failed() {
  local object="$1"
  echo "preflight-local-upgrade: FAIL: could not parse $object from kubectl in namespace $NAMESPACE" >&2
  exit 1
}

# 1. Inspect an existing StatefulSet/agentarch-postgresql without mutating it.
sts_state="absent"
sts_uid=""
if ! sts_json="$(kubectl -n "$NAMESPACE" get statefulset "$LEGACY_STATEFULSET" -o json 2>"$tmp_err")"; then
  if ! not_found "$tmp_err"; then
    query_failed "statefulset/$LEGACY_STATEFULSET"
  fi
else
  if ! sts_info="$(printf '%s' "$sts_json" | python3 -c '
import json
import sys

raw = sys.stdin.read()
if not raw.strip():
    raise SystemExit(1)
try:
    doc = json.loads(raw)
except Exception:
    raise SystemExit(1)
if not isinstance(doc, dict):
    raise SystemExit(1)
spec = doc.get("spec")
if not isinstance(spec, dict):
    raise SystemExit(1)
selector = spec.get("selector")
if not isinstance(selector, dict):
    selector = {}
labels = selector.get("matchLabels")
if not isinstance(labels, dict):
    labels = {}
metadata = doc.get("metadata")
if not isinstance(metadata, dict):
    metadata = {}
name = labels.get("app.kubernetes.io/name") or ""
service_name = spec.get("serviceName") or ""
uid = metadata.get("uid") or ""
print(f"{name}\t{service_name}\t{uid}")
')"; then
    parse_failed "StatefulSet/$LEGACY_STATEFULSET"
  fi
  IFS=$'\t' read -r selector_name service_name sts_uid <<<"$sts_info"
  if [ "$selector_name" = "$EXPECTED_LABEL" ] && [ "$service_name" = "$LEGACY_STATEFULSET" ]; then
    sts_state="current"
  else
    sts_state="old"
    incompatible=1
    reasons+=("existing StatefulSet/$LEGACY_STATEFULSET uses the retired Bitnami Postgres selector/layout (selector app.kubernetes.io/name=${selector_name:-<missing>}, serviceName=${service_name:-<missing>}); the current localPostgres StatefulSet has a different immutable selector and PGDATA layout")
  fi
fi

# 2. The current localPostgres StatefulSet creates the same PVC name as the
# retired Bitnami workload. Inspect ownership so a current cluster with its
# own PVC passes, while orphaned or Bitnami-owned data volumes still fail.
if ! pvc_json="$(kubectl -n "$NAMESPACE" get pvc "$LEGACY_PVC" -o json 2>"$tmp_err")"; then
  if ! not_found "$tmp_err"; then
    query_failed "pvc/$LEGACY_PVC"
  fi
else
  if [ "$sts_state" != "current" ]; then
    incompatible=1
    reasons+=("legacy Bitnami PVC pvc/$LEGACY_PVC is still present (no current localPostgres StatefulSet owns it)")
  else
    if ! pvc_owner="$(printf '%s' "$pvc_json" | python3 -c '
import json
import sys

raw = sys.stdin.read()
if not raw.strip():
    raise SystemExit(1)
try:
    doc = json.loads(raw)
except Exception:
    raise SystemExit(1)
if not isinstance(doc, dict):
    raise SystemExit(1)
metadata = doc.get("metadata")
if metadata is None:
    metadata = {}
if not isinstance(metadata, dict):
    raise SystemExit(1)
labels = metadata.get("labels")
if labels is None:
    labels = {}
if not isinstance(labels, dict):
    raise SystemExit(1)
if (
    labels.get("app.kubernetes.io/name") == "postgresql"
    or labels.get("app.kubernetes.io/component") == "primary"
    or str(labels.get("helm.sh/chart", "")).startswith("postgresql-")
):
    print("legacy")
    raise SystemExit(0)
uid = sys.argv[1] if len(sys.argv) > 1 else ""
owners = metadata.get("ownerReferences")
if owners is None:
    owners = []
if not isinstance(owners, list):
    raise SystemExit(1)
legacy = False
matched = False
for owner in owners:
    if not isinstance(owner, dict):
        raise SystemExit(1)
    kind = owner.get("kind") or ""
    name = owner.get("name") or ""
    owner_uid = owner.get("uid") or ""
    if kind == "StatefulSet" and name == "agentarch-postgresql":
        if uid and owner_uid and owner_uid != uid:
            legacy = True
        else:
            matched = True
    else:
        legacy = True
if legacy and not matched:
    print("legacy")
    raise SystemExit(0)
print("current")
' "$sts_uid")"; then
      parse_failed "pvc/$LEGACY_PVC"
    fi
    if [ "$pvc_owner" = "legacy" ]; then
      incompatible=1
      reasons+=("legacy Bitnami PVC pvc/$LEGACY_PVC is still present (labels/ownerReferences do not belong to the current StatefulSet)")
    fi
  fi
fi

# 3. The legacy credential Secret is not created by the current local chart.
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
