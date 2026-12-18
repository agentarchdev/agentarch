#!/usr/bin/env bash
# Cluster-free tests for scripts/dev/preflight-local-upgrade.sh.
#
# A fake kubectl stores StatefulSet/PVC/Secret fixtures and injected errors
# under a temporary per-namespace state directory, logs every invocation and
# refuses any non-get command. Tests cover the retired Bitnami StatefulSet
# selector, legacy PVC/Secret leftovers, a fresh cluster, an already-current
# StatefulSet with its own PVC, legacy PVC ownership/labels, non-NotFound
# kubectl errors, unparseable/empty JSON and NAMESPACE isolation.

set -Eeuo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
SCRIPT="$REPO_ROOT/scripts/dev/preflight-local-upgrade.sh"

TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/agentarch-preflight-test.XXXXXX")"
trap 'rm -rf "$TEST_ROOT"' EXIT

FAKE_BIN="$TEST_ROOT/bin"
STATE="$TEST_ROOT/state"
LOG="$TEST_ROOT/kubectl.log"
mkdir -p "$FAKE_BIN" "$STATE"

cat > "$FAKE_BIN/kubectl" <<'FAKE'
#!/usr/bin/env bash
set -Eeuo pipefail
state="${FAKE_KUBECTL_STATE:?}"
log="${FAKE_KUBECTL_LOG:?}"
printf '%s\n' "$*" >> "$log"

args=("$@")
ns="default"
if [ "${#args[@]}" -ge 2 ] && { [ "${args[0]}" = "-n" ] || [ "${args[0]}" = "--namespace" ]; }; then
  ns="${args[1]}"
  args=("${args[@]:2}")
fi
if [ "${args[0]:-}" != "get" ]; then
  echo "MUTATION: fake kubectl received: $*" >&2
  exit 99
fi

kind="${args[1]:-}"
name="${args[2]:-}"
dir="$state/$ns"
case "$kind:$name" in
  statefulset:agentarch-postgresql|pvc:data-agentarch-postgresql-0|secret:litellm-dbcredentials)
    if [ -f "$dir/$kind-$name.err" ]; then
      cat "$dir/$kind-$name.err" >&2
      exit 1
    fi
    if [ -f "$dir/$kind-$name.json" ]; then
      cat "$dir/$kind-$name.json"
      exit 0
    fi
    echo "Error from server (NotFound): $kind \"$name\" not found" >&2
    exit 1
    ;;
  *)
    echo "unsupported fake kubectl request: $*" >&2
    exit 1
    ;;
esac
FAKE
chmod +x "$FAKE_BIN/kubectl"

PASS_COUNT=0
fail() {
  echo "FAIL: $*" >&2
  if [ -f "$LOG" ]; then
    echo "kubectl log:" >&2
    sed 's/^/  /' "$LOG" >&2
  fi
  exit 1
}
pass() {
  PASS_COUNT=$((PASS_COUNT + 1))
  echo "preflight-local-upgrade-test: ok: $*"
}

reset_state() {
  rm -rf "$STATE"
  mkdir -p "$STATE"
  : > "$LOG"
}

run_preflight() {
  local ns="${1:-control-plane}" out="$TEST_ROOT/out" err="$TEST_ROOT/err"
  set +e
  PATH="$FAKE_BIN:$PATH" \
    FAKE_KUBECTL_STATE="$STATE" \
    FAKE_KUBECTL_LOG="$LOG" \
    NAMESPACE="$ns" \
    bash "$SCRIPT" >"$out" 2>"$err"
  status=$?
  set -e
}

assert_read_only() {
  local ns="${1:-control-plane}"
  if grep -q 'MUTATION:' "$LOG" 2>/dev/null; then
    fail "preflight attempted a mutating kubectl command"
  fi
  if [ -s "$LOG" ] && grep -v "^-n ${ns} get " "$LOG" >/dev/null 2>&1; then
    fail "preflight issued unexpected kubectl arguments for namespace $ns"
  fi
}

write_statefulset() {
  local ns="$1" uid="$2" selector_name="$3" service_name="$4"
  mkdir -p "$STATE/$ns"
  cat > "$STATE/$ns/statefulset-agentarch-postgresql.json" <<JSON
{
  "apiVersion": "apps/v1",
  "kind": "StatefulSet",
  "metadata": {
    "name": "agentarch-postgresql",
    "uid": "${uid}"
  },
  "spec": {
    "serviceName": "${service_name}",
    "selector": {
      "matchLabels": {
        "app.kubernetes.io/name": "${selector_name}",
        "app.kubernetes.io/instance": "agentarch"
      }
    }
  }
}
JSON
}

write_old_statefulset() {
  local ns="${1:-control-plane}"
  write_statefulset "$ns" "old-sts-uid" "postgresql" "agentarch-postgresql-hl"
}

write_new_statefulset() {
  local ns="${1:-control-plane}" uid="${2:-current-sts-uid}"
  write_statefulset "$ns" "$uid" "agentarch-postgresql" "agentarch-postgresql"
}

write_current_pvc() {
  local ns="${1:-control-plane}" uid="${2:-current-sts-uid}"
  mkdir -p "$STATE/$ns"
  cat > "$STATE/$ns/pvc-data-agentarch-postgresql-0.json" <<JSON
{
  "apiVersion": "v1",
  "kind": "PersistentVolumeClaim",
  "metadata": {
    "name": "data-agentarch-postgresql-0",
    "ownerReferences": [
      {
        "apiVersion": "apps/v1",
        "kind": "StatefulSet",
        "name": "agentarch-postgresql",
        "uid": "${uid}"
      }
    ]
  }
}
JSON
}

write_legacy_pvc() {
  local ns="${1:-control-plane}" owner_uid="${2:-old-sts-uid}"
  mkdir -p "$STATE/$ns"
  cat > "$STATE/$ns/pvc-data-agentarch-postgresql-0.json" <<JSON
{
  "apiVersion": "v1",
  "kind": "PersistentVolumeClaim",
  "metadata": {
    "name": "data-agentarch-postgresql-0",
    "labels": {
      "app.kubernetes.io/name": "postgresql",
      "app.kubernetes.io/component": "primary",
      "helm.sh/chart": "postgresql-14.3.1"
    },
    "ownerReferences": [
      {
        "apiVersion": "apps/v1",
        "kind": "StatefulSet",
        "name": "agentarch-postgresql",
        "uid": "${owner_uid}"
      }
    ]
  }
}
JSON
}

write_legacy_secret() {
  local ns="${1:-control-plane}"
  mkdir -p "$STATE/$ns"
  cat > "$STATE/$ns/secret-litellm-dbcredentials.json" <<'JSON'
{
  "apiVersion": "v1",
  "kind": "Secret",
  "metadata": {"name": "litellm-dbcredentials"}
}
JSON
}

write_error() {
  local ns="$1" kind="$2" name="$3" message="$4"
  mkdir -p "$STATE/$ns"
  printf '%s\n' "$message" > "$STATE/$ns/$kind-$name.err"
}

# Fresh cluster: the namespace and all resources are missing.
reset_state
run_preflight
[ "$status" -eq 0 ] || fail "fresh cluster failed with status $status: $(cat "$TEST_ROOT/err")"
grep -q 'preflight-local-upgrade: ok' "$TEST_ROOT/out" || fail "fresh cluster did not report ok"
assert_read_only
pass "fresh cluster passes read-only preflight"

# Already-current localPostgres StatefulSet with the PVC it creates.
reset_state
write_new_statefulset
write_current_pvc
run_preflight
[ "$status" -eq 0 ] || fail "current StatefulSet with its PVC failed with status $status: $(cat "$TEST_ROOT/err")"
grep -q 'preflight-local-upgrade: ok' "$TEST_ROOT/out" || fail "current StatefulSet with its PVC did not report ok"
assert_read_only
pass "already-current localPostgres StatefulSet with its own PVC passes"

# Current StatefulSet plus a PVC still owned by the retired StatefulSet UID.
reset_state
write_new_statefulset
write_current_pvc control-plane old-sts-uid
run_preflight
[ "$status" -ne 0 ] || fail "current StatefulSet with old-owner PVC unexpectedly passed"
grep -q 'legacy Bitnami PVC pvc/data-agentarch-postgresql-0 is still present' "$TEST_ROOT/err" || fail "old-owner PVC failure reason is missing"
grep -q 'kubectl -n control-plane delete pvc data-agentarch-postgresql-0' "$TEST_ROOT/err" || fail "old-owner PVC reset command is missing"
assert_read_only
pass "current StatefulSet with legacy-owner PVC fails"

# Current StatefulSet plus a PVC carrying Bitnami labels.
reset_state
write_new_statefulset
write_legacy_pvc control-plane current-sts-uid
run_preflight
[ "$status" -ne 0 ] || fail "current StatefulSet with Bitnami-labelled PVC unexpectedly passed"
grep -q 'legacy Bitnami PVC pvc/data-agentarch-postgresql-0 is still present' "$TEST_ROOT/err" || fail "Bitnami-labelled PVC failure reason is missing"
assert_read_only
pass "current StatefulSet with Bitnami-labelled PVC fails"

# Retired Bitnami StatefulSet selector must fail with reset commands and no deletion.
reset_state
write_old_statefulset
write_legacy_pvc
run_preflight
[ "$status" -ne 0 ] || fail "old StatefulSet selector unexpectedly passed"
grep -q 'retired Bitnami Postgres selector/layout' "$TEST_ROOT/err" || fail "old selector failure reason is missing"
grep -q 'app.kubernetes.io/name=postgresql' "$TEST_ROOT/err" || fail "old selector details are missing"
grep -q 'serviceName=agentarch-postgresql-hl' "$TEST_ROOT/err" || fail "old serviceName details are missing"
grep -q 'helm uninstall agentarch -n control-plane' "$TEST_ROOT/err" || fail "reset sequence lacks helm uninstall"
grep -q 'kubectl -n control-plane delete statefulset agentarch-postgresql' "$TEST_ROOT/err" || fail "reset sequence lacks StatefulSet delete"
grep -q 'kubectl -n control-plane delete pvc data-agentarch-postgresql-0' "$TEST_ROOT/err" || fail "reset sequence lacks PVC delete"
grep -q 'kubectl -n control-plane delete secret litellm-dbcredentials' "$TEST_ROOT/err" || fail "reset sequence lacks legacy Secret delete"
grep -q 'make telemetry-install' "$TEST_ROOT/err" || fail "reset sequence lacks rerun command"
assert_read_only
pass "retired StatefulSet fails with copy-pasteable reset commands"

# Legacy PVC and Secret can remain even without the old StatefulSet.
reset_state
write_legacy_pvc
write_legacy_secret
run_preflight
[ "$status" -ne 0 ] || fail "legacy PVC/Secret unexpectedly passed"
grep -q 'legacy Bitnami PVC pvc/data-agentarch-postgresql-0 is still present' "$TEST_ROOT/err" || fail "legacy PVC failure reason is missing"
grep -q 'legacy LiteLLM/Postgres Secret secret/litellm-dbcredentials is still present' "$TEST_ROOT/err" || fail "legacy Secret failure reason is missing"
grep -q 'kubectl -n control-plane delete pvc data-agentarch-postgresql-0' "$TEST_ROOT/err" || fail "legacy PVC reset command is missing"
grep -q 'kubectl -n control-plane delete secret litellm-dbcredentials' "$TEST_ROOT/err" || fail "legacy Secret reset command is missing"
assert_read_only
pass "legacy PVC and Secret fail without mutating the cluster"

# Non-NotFound errors must fail closed instead of looking like a fresh cluster.
for kind_name in "statefulset agentarch-postgresql" "pvc data-agentarch-postgresql-0" "secret litellm-dbcredentials"; do
  set -- $kind_name
  kind="$1"
  name="$2"
  reset_state
  write_new_statefulset
  write_current_pvc
  write_error control-plane "$kind" "$name" "Error from server (Forbidden): $kind $name is forbidden"
  run_preflight
  [ "$status" -ne 0 ] || fail "$kind query error unexpectedly passed"
  grep -q "could not query $kind/$name in namespace control-plane" "$TEST_ROOT/err" || fail "$kind query error diagnostic is missing"
  grep -q 'Forbidden' "$TEST_ROOT/err" || fail "$kind query error detail is missing"
  if grep -q 'helm uninstall' "$TEST_ROOT/err"; then
    fail "$kind query error printed reset commands as if state were known incompatible"
  fi
  assert_read_only
  pass "non-NotFound kubectl error for $kind fails closed"
done

# Empty or unparseable StatefulSet JSON must fail closed and never suggest reset.
for label in empty unparseable; do
  reset_state
  mkdir -p "$STATE/control-plane"
  if [ "$label" = "empty" ]; then
    : > "$STATE/control-plane/statefulset-agentarch-postgresql.json"
  else
    printf '{not-json\n' > "$STATE/control-plane/statefulset-agentarch-postgresql.json"
  fi
  run_preflight
  [ "$status" -ne 0 ] || fail "$label StatefulSet JSON unexpectedly passed"
  grep -q 'could not parse StatefulSet/agentarch-postgresql from kubectl in namespace control-plane' "$TEST_ROOT/err" || fail "$label StatefulSet JSON diagnostic is missing"
  if grep -q 'helm uninstall' "$TEST_ROOT/err"; then
    fail "$label StatefulSet JSON printed reset commands as if state were known incompatible"
  fi
  assert_read_only
  pass "$label StatefulSet JSON fails closed"
done

# Unparseable PVC JSON with a current StatefulSet must also fail closed.
reset_state
write_new_statefulset
write_current_pvc
printf '{not-json\n' > "$STATE/control-plane/pvc-data-agentarch-postgresql-0.json"
run_preflight
[ "$status" -ne 0 ] || fail "unparseable PVC JSON unexpectedly passed"
grep -q 'could not parse pvc/data-agentarch-postgresql-0 from kubectl in namespace control-plane' "$TEST_ROOT/err" || fail "unparseable PVC JSON diagnostic is missing"
if grep -q 'helm uninstall' "$TEST_ROOT/err"; then
  fail "unparseable PVC JSON printed reset commands as if ownership were known"
fi
assert_read_only
pass "unparseable PVC JSON fails closed"

# NAMESPACE override and isolation: old resources in control-plane do not
# affect a fresh probe namespace, and reset commands use the selected namespace.
reset_state
write_old_statefulset control-plane
write_legacy_pvc control-plane
write_legacy_secret control-plane
run_preflight agentarch-probe
[ "$status" -eq 0 ] || fail "fresh probe namespace was affected by control-plane state: $(cat "$TEST_ROOT/err")"
grep -q 'preflight-local-upgrade: ok: no incompatible local Postgres state in namespace agentarch-probe' "$TEST_ROOT/out" || fail "probe namespace ok message is missing"
assert_read_only agentarch-probe
pass "NAMESPACE override isolates a fresh namespace from control-plane state"

reset_state
write_old_statefulset agentarch-probe
write_legacy_secret agentarch-probe
run_preflight agentarch-probe
[ "$status" -ne 0 ] || fail "old probe namespace state unexpectedly passed"
grep -q 'helm uninstall agentarch -n agentarch-probe' "$TEST_ROOT/err" || fail "reset sequence does not use the NAMESPACE override"
grep -q 'kubectl -n agentarch-probe delete statefulset agentarch-postgresql' "$TEST_ROOT/err" || fail "StatefulSet reset command does not use NAMESPACE override"
assert_read_only agentarch-probe
pass "NAMESPACE override uses the selected namespace in reset commands"

echo "preflight-local-upgrade-test: $PASS_COUNT checks passed"
