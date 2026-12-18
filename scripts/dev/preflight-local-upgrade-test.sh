#!/usr/bin/env bash
# Cluster-free tests for scripts/dev/preflight-local-upgrade.sh.
#
# A fake kubectl stores StatefulSet/PVC/Secret fixtures under a temporary state
# directory, logs every invocation and refuses any non-get command. The tests
# cover the incompatible Bitnami StatefulSet selector, legacy PVC/Secret
# leftovers, a fresh cluster and an already-current localPostgres StatefulSet.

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
  statefulset:agentarch-postgresql)
    file="$dir/statefulset-agentarch-postgresql.json"
    if [ -f "$file" ]; then
      cat "$file"
    else
      echo 'Error from server (NotFound): statefulsets.apps "agentarch-postgresql" not found' >&2
      exit 1
    fi
    ;;
  pvc:data-agentarch-postgresql-0)
    file="$dir/pvc-data-agentarch-postgresql-0"
    if [ -f "$file" ]; then
      cat "$file"
    else
      echo 'Error from server (NotFound): persistentvolumeclaims "data-agentarch-postgresql-0" not found' >&2
      exit 1
    fi
    ;;
  secret:litellm-dbcredentials)
    file="$dir/secret-litellm-dbcredentials"
    if [ -f "$file" ]; then
      cat "$file"
    else
      echo 'Error from server (NotFound): secrets "litellm-dbcredentials" not found' >&2
      exit 1
    fi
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
  local out="$TEST_ROOT/out" err="$TEST_ROOT/err"
  set +e
  PATH="$FAKE_BIN:$PATH" \
    FAKE_KUBECTL_STATE="$STATE" \
    FAKE_KUBECTL_LOG="$LOG" \
    bash "$SCRIPT" >"$out" 2>"$err"
  status=$?
  set -e
}

assert_read_only() {
  if grep -q 'MUTATION:' "$LOG" 2>/dev/null; then
    fail "preflight attempted a mutating kubectl command"
  fi
  if grep -v '^-n control-plane get ' "$LOG" >/dev/null 2>&1; then
    fail "preflight issued unexpected kubectl arguments"
  fi
}

write_old_statefulset() {
  mkdir -p "$STATE/control-plane"
  cat > "$STATE/control-plane/statefulset-agentarch-postgresql.json" <<'JSON'
{
  "apiVersion": "apps/v1",
  "kind": "StatefulSet",
  "metadata": {"name": "agentarch-postgresql"},
  "spec": {
    "serviceName": "agentarch-postgresql-hl",
    "selector": {
      "matchLabels": {
        "app.kubernetes.io/instance": "agentarch",
        "app.kubernetes.io/name": "postgresql",
        "app.kubernetes.io/component": "primary"
      }
    }
  }
}
JSON
}

write_new_statefulset() {
  mkdir -p "$STATE/control-plane"
  cat > "$STATE/control-plane/statefulset-agentarch-postgresql.json" <<'JSON'
{
  "apiVersion": "apps/v1",
  "kind": "StatefulSet",
  "metadata": {"name": "agentarch-postgresql"},
  "spec": {
    "serviceName": "agentarch-postgresql",
    "selector": {
      "matchLabels": {
        "app.kubernetes.io/name": "agentarch-postgresql",
        "app.kubernetes.io/instance": "agentarch"
      }
    }
  }
}
JSON
}

# Fresh cluster: the namespace and all resources are missing.
reset_state
run_preflight
[ "$status" -eq 0 ] || fail "fresh cluster failed with status $status: $(cat "$TEST_ROOT/err")"
grep -q 'preflight-local-upgrade: ok' "$TEST_ROOT/out" || fail "fresh cluster did not report ok"
assert_read_only
pass "fresh cluster passes read-only preflight"

# Already-current localPostgres StatefulSet with no legacy leftovers.
reset_state
write_new_statefulset
run_preflight
[ "$status" -eq 0 ] || fail "current StatefulSet failed with status $status: $(cat "$TEST_ROOT/err")"
grep -q 'preflight-local-upgrade: ok' "$TEST_ROOT/out" || fail "current StatefulSet did not report ok"
assert_read_only
pass "already-current localPostgres StatefulSet passes"

# Retired Bitnami StatefulSet selector must fail with reset commands and no deletion.
reset_state
write_old_statefulset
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
mkdir -p "$STATE/control-plane"
printf 'pvc\n' > "$STATE/control-plane/pvc-data-agentarch-postgresql-0"
printf 'secret\n' > "$STATE/control-plane/secret-litellm-dbcredentials"
run_preflight
[ "$status" -ne 0 ] || fail "legacy PVC/Secret unexpectedly passed"
grep -q 'legacy Bitnami PVC pvc/data-agentarch-postgresql-0 is still present' "$TEST_ROOT/err" || fail "legacy PVC failure reason is missing"
grep -q 'legacy LiteLLM/Postgres Secret secret/litellm-dbcredentials is still present' "$TEST_ROOT/err" || fail "legacy Secret failure reason is missing"
grep -q 'kubectl -n control-plane delete pvc data-agentarch-postgresql-0' "$TEST_ROOT/err" || fail "legacy PVC reset command is missing"
grep -q 'kubectl -n control-plane delete secret litellm-dbcredentials' "$TEST_ROOT/err" || fail "legacy Secret reset command is missing"
assert_read_only
pass "legacy PVC and Secret fail without mutating the cluster"

echo "preflight-local-upgrade-test: $PASS_COUNT checks passed"
