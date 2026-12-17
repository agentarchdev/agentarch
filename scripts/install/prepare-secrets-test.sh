#!/usr/bin/env bash
# Cluster-free tests for scripts/install/prepare-secrets.sh.
#
# A fake kubectl on PATH stores Secrets as JSON under a temporary state
# directory and logs every invocation's argv. The tests cover dry-run,
# creation, idempotent rerun, existing-key preservation, explicit rotation,
# missing inputs, namespace handling, temp-file cleanup and no secret leakage
# into stdout, stderr, argv or logs.

set -Eeuo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
HELPER="$REPO_ROOT/scripts/install/prepare-secrets.sh"

TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/agentarch-install-test.XXXXXX")"
trap 'rm -rf "$TEST_ROOT"' EXIT
chmod 700 "$TEST_ROOT"

FAKE_BIN="$TEST_ROOT/bin"
STATE="$TEST_ROOT/state"
LOG="$TEST_ROOT/kubectl.log"
RUN_TMP="$TEST_ROOT/run-tmp"
SECRETS="$TEST_ROOT/secrets"
mkdir -p "$FAKE_BIN" "$STATE/secrets" "$STATE/namespaces" "$RUN_TMP" "$SECRETS"
chmod 700 "$SECRETS"

cat > "$FAKE_BIN/kubectl" <<'FAKE'
#!/usr/bin/env bash
set -Eeuo pipefail
state="${FAKE_KUBECTL_STATE:?}"
log="${FAKE_KUBECTL_LOG:?}"
printf '%s\n' "$*" >> "$log"
exec python3 - "$state" "$@" <<'PY'
import json
import os
import sys

state = sys.argv[1]
args = sys.argv[2:]
ns = "default"

def die(message):
    print(message, file=sys.stderr)
    sys.exit(1)

if len(args) >= 2 and args[0] in ("-n", "--namespace"):
    ns = args[1]
    args = args[2:]

if not args:
    die("fake kubectl: empty command")

def secret_path(name):
    return os.path.join(state, "secrets", ns, name + ".json")

def ns_path(name):
    return os.path.join(state, "namespaces", name)

if args[:2] == ["get", "namespace"]:
    if len(args) < 3:
        die("fake kubectl: missing namespace")
    sys.exit(0 if os.path.exists(ns_path(args[2])) else 1)

if args[:2] == ["create", "namespace"]:
    if len(args) < 3:
        die("fake kubectl: missing namespace")
    if os.path.exists(ns_path(args[2])):
        die('Error from server (AlreadyExists): namespaces "%s" already exists' % args[2])
    open(ns_path(args[2]), "w").close()
    sys.exit(0)

if args[0] == "get" and len(args) >= 3 and args[1] == "secret":
    name = args[2]
    path = secret_path(name)
    if not os.path.exists(path):
        die('Error from server (NotFound): secrets "%s" not found' % name)
    with open(path, "r", encoding="utf-8") as handle:
        doc = json.load(handle)
    if "-o" in args:
        index = args.index("-o")
        template = args[index + 1] if index + 1 < len(args) else ""
        if "go-template" in template:
            for key in sorted(doc.get("data", {})):
                print(key)
        else:
            print(json.dumps(doc))
    sys.exit(0)

if args[0] == "create" and len(args) >= 3 and args[1] == "-f":
    with open(args[2], "r", encoding="utf-8") as handle:
        doc = json.load(handle)
    if doc.get("kind") != "Secret":
        die("fake kubectl: expected a Secret manifest")
    name = doc["metadata"]["name"]
    path = secret_path(name)
    if os.path.exists(path):
        die('Error from server (AlreadyExists): secrets "%s" already exists' % name)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as handle:
        json.dump(doc, handle)
    sys.exit(0)

if args[0] == "patch" and len(args) >= 3 and args[1] == "secret":
    name = args[2]
    path = secret_path(name)
    if not os.path.exists(path):
        die('Error from server (NotFound): secrets "%s" not found' % name)
    if "--patch-file" not in args:
        die("fake kubectl: patch needs --patch-file")
    index = args.index("--patch-file")
    with open(args[index + 1], "r", encoding="utf-8") as handle:
        patch = json.load(handle)
    with open(path, "r", encoding="utf-8") as handle:
        doc = json.load(handle)
    doc.setdefault("data", {}).update(patch.get("data", {}))
    with open(path, "w", encoding="utf-8") as handle:
        json.dump(doc, handle)
    sys.exit(0)

die("fake kubectl: unsupported command: %r" % (args,))
PY
FAKE
chmod +x "$FAKE_BIN/kubectl"

PASS_COUNT=0
fail() {
  echo "FAIL: $*" >&2
  exit 1
}
pass() {
  PASS_COUNT=$((PASS_COUNT + 1))
  echo "prepare-secrets-test: ok: $*"
}

# Canary values must never appear in output, logs, or kubectl argv.
CANARY_DB_URL='LEAKCANARY-database-url-1'
CANARY_DB_URL_NEW='LEAKCANARY-database-url-2'
CANARY_MIGRATION='LEAKCANARY-migration-url-3'
CANARY_LITELLM='LEAKCANARY-litellm-master-4'
CANARY_INTERNAL='LEAKCANARY-internal-token-5'
CANARY_CLAIMS='LEAKCANARY-claims-private-key-6'
CANARY_WEBHOOK='LEAKCANARY-webhook-secret-7'
CANARY_PULL_WEBHOOK='LEAKCANARY-pull-webhook-secret-8'
CANARY_TEMPORAL_API='LEAKCANARY-temporal-api-key-9'
CANARY_GIT_PEM='LEAKCANARY-git-private-key-10'
CANARY_GIT_APP_ID='LEAKCANARY-git-app-id-11'
CANARY_GIT_INSTALL='LEAKCANARY-git-install-id-12'
CANARY_BOARD_PEM='LEAKCANARY-board-private-key-13'
CANARY_BOARD_APP_ID='LEAKCANARY-board-app-id-14'
CANARY_BOARD_INSTALL='LEAKCANARY-board-install-id-15'
CANARY_TUNNEL='LEAKCANARY-tunnel-token-16'
CANARY_TLS_CRT='LEAKCANARY-tls-cert-17'
CANARY_TLS_KEY='LEAKCANARY-tls-key-18'
CANARY_PULL='LEAKCANARY-dockerconfigjson-19'
CANARY_GIT_USER='LEAKCANARY-git-username-20'
CANARY_GIT_PASS='LEAKCANARY-git-password-21'
CANARY_LESSONS_APP='LEAKCANARY-lessons-app-id-22'
CANARY_LESSONS_INSTALL='LEAKCANARY-lessons-install-id-23'
CANARY_LESSONS_PEM='LEAKCANARY-lessons-private-key-24'
CANARY_TEMPORAL_CA='LEAKCANARY-temporal-ca-25'
CANARY_BUILDER_APP='LEAKCANARY-builder-app-id-26'
CANARY_BUILDER_PEM='LEAKCANARY-builder-private-key-27'
CANARY_BUILDER_PLATFORM_INSTALL='LEAKCANARY-builder-platform-install-28'
CANARY_BUILDER_CONFIG_INSTALL='LEAKCANARY-builder-config-install-29'
ALL_CANARIES=(
  "$CANARY_DB_URL" "$CANARY_DB_URL_NEW" "$CANARY_MIGRATION" "$CANARY_LITELLM"
  "$CANARY_INTERNAL" "$CANARY_CLAIMS" "$CANARY_WEBHOOK" "$CANARY_PULL_WEBHOOK"
  "$CANARY_TEMPORAL_API" "$CANARY_GIT_PEM" "$CANARY_GIT_APP_ID" "$CANARY_GIT_INSTALL"
  "$CANARY_BOARD_PEM" "$CANARY_BOARD_APP_ID" "$CANARY_BOARD_INSTALL" "$CANARY_TUNNEL"
  "$CANARY_TLS_CRT" "$CANARY_TLS_KEY" "$CANARY_PULL" "$CANARY_GIT_USER"
  "$CANARY_GIT_PASS" "$CANARY_LESSONS_APP" "$CANARY_LESSONS_INSTALL"
  "$CANARY_LESSONS_PEM" "$CANARY_TEMPORAL_CA" "$CANARY_BUILDER_APP"
  "$CANARY_BUILDER_PEM" "$CANARY_BUILDER_PLATFORM_INSTALL" "$CANARY_BUILDER_CONFIG_INSTALL"
)

put_secret() {
  local rel="$1" value="$2"
  mkdir -p "$(dirname "$SECRETS/$rel")"
  printf '%s' "$value" > "$SECRETS/$rel"
  chmod 600 "$SECRETS/$rel"
}

populate_fixtures() {
  local db_value="${1:-$CANARY_DB_URL}"
  put_secret control-plane/databaseUrl "$db_value"
  put_secret control-plane/migrationDatabaseUrl "$CANARY_MIGRATION"
  put_secret control-plane/litellmMasterKey "$CANARY_LITELLM"
  put_secret control-plane/internalToken "$CANARY_INTERNAL"
  put_secret control-plane/claimsPrivateKey "$CANARY_CLAIMS"
  put_secret control-plane/githubWebhookSecret "$CANARY_WEBHOOK"
  put_secret control-plane/githubPullWebhookSecret "$CANARY_PULL_WEBHOOK"
  put_secret control-plane/temporalApiKey "$CANARY_TEMPORAL_API"
  put_secret git/platform/app_id "$CANARY_GIT_APP_ID"
  put_secret git/platform/installation_id "$CANARY_GIT_INSTALL"
  put_secret git/platform/private_key "$CANARY_GIT_PEM"
  put_secret board/platform/app_id "$CANARY_BOARD_APP_ID"
  put_secret board/platform/installation_id "$CANARY_BOARD_INSTALL"
  put_secret board/platform/private_key "$CANARY_BOARD_PEM"
  put_secret board/platform/webhook_secret "$CANARY_WEBHOOK"
  put_secret tunnel/tunnelToken "$CANARY_TUNNEL"
  put_secret tls/tls.crt "$CANARY_TLS_CRT"
  put_secret tls/tls.key "$CANARY_TLS_KEY"
  put_secret pull/registry-credentials/.dockerconfigjson "$CANARY_PULL"
  put_secret factory-git/username "$CANARY_GIT_USER"
  put_secret factory-git/password "$CANARY_GIT_PASS"
  put_secret lessons/app_id "$CANARY_LESSONS_APP"
  put_secret lessons/installation_id "$CANARY_LESSONS_INSTALL"
  put_secret lessons/private_key "$CANARY_LESSONS_PEM"
  put_secret builder/app_id "$CANARY_BUILDER_APP"
  put_secret builder/private_key "$CANARY_BUILDER_PEM"
  put_secret builder/platform_installation_id "$CANARY_BUILDER_PLATFORM_INSTALL"
  put_secret builder/config_installation_id "$CANARY_BUILDER_CONFIG_INSTALL"
}

standard_args() {
  STANDARD_ARGS=(
    --namespace agentarch
    --secrets-dir "$SECRETS"
    --workspace platform
    --create-namespace
    --tunnel-secret agentarch-tunnel
    --tls-secret agentarch-tls
    --pull-secret registry-credentials
    --factory-git-secret agentarch-factory-git
    --lessons-secret agentarch-lessons
    --builder-secret agentarch-builder
  )
}

reset_state() {
  rm -rf "$STATE/secrets" "$STATE/namespaces" "$RUN_TMP"
  mkdir -p "$STATE/secrets" "$STATE/namespaces" "$RUN_TMP"
  : > "$LOG"
}

OUT="$TEST_ROOT/out"
ERR="$TEST_ROOT/err"

run_helper() {
  : > "$OUT"
  : > "$ERR"
  set +e
  TMPDIR="$RUN_TMP" FAKE_KUBECTL_STATE="$STATE" FAKE_KUBECTL_LOG="$LOG" \
    PATH="$FAKE_BIN:$PATH" bash "$HELPER" "$@" >"$OUT" 2>"$ERR"
  RUN_STATUS=$?
  set -e
}

assert_no_canary_in() {
  local file="$1" canary
  for canary in "${ALL_CANARIES[@]}"; do
    if grep -Fq -- "$canary" "$file"; then
      fail "secret canary $canary leaked into $file"
    fi
  done
}

assert_output_clean() {
  assert_no_canary_in "$OUT"
  assert_no_canary_in "$ERR"
  assert_no_canary_in "$LOG"
}

assert_tmp_clean() {
  if [ -n "$(find "$RUN_TMP" -mindepth 1 -print -quit)" ]; then
    fail "helper left temporary files behind: $(find "$RUN_TMP" -mindepth 1)"
  fi
}

assert_no_writes_logged() {
  if grep -Eq '(^| )create (-f|namespace)| patch secret ' "$LOG"; then
    fail "helper performed a write despite a failure or dry-run: $(cat "$LOG")"
  fi
}

secret_key_value() {
  # secret_key_value NS NAME KEY -> decoded value
  python3 - "$STATE" "$1" "$2" "$3" <<'PY'
import base64
import json
import os
import sys
state, ns, name, key = sys.argv[1:5]
path = os.path.join(state, "secrets", ns, name + ".json")
with open(path, "r", encoding="utf-8") as handle:
    doc = json.load(handle)
data = doc.get("data", {})
if key not in data:
    print("<missing>")
else:
    print(base64.b64decode(data[key]).decode("utf-8"), end="")
PY
}

secret_keys() {
  # secret_keys NS NAME -> sorted comma-separated keys
  python3 - "$STATE" "$1" "$2" <<'PY'
import json
import os
import sys
state, ns, name = sys.argv[1:4]
path = os.path.join(state, "secrets", ns, name + ".json")
with open(path, "r", encoding="utf-8") as handle:
    doc = json.load(handle)
print(",".join(sorted(doc.get("data", {}).keys())))
PY
}

secret_type() {
  python3 - "$STATE" "$1" "$2" <<'PY'
import json
import os
import sys
state, ns, name = sys.argv[1:4]
path = os.path.join(state, "secrets", ns, name + ".json")
with open(path, "r", encoding="utf-8") as handle:
    doc = json.load(handle)
print(doc.get("type", ""))
PY
}

secret_exists() {
  [ -f "$STATE/secrets/$1/$2.json" ]
}

inject_extra_key() {
  python3 - "$STATE" "$1" "$2" <<'PY'
import base64
import json
import os
import sys
state, ns, name = sys.argv[1:4]
path = os.path.join(state, "secrets", ns, name + ".json")
with open(path, "r", encoding="utf-8") as handle:
    doc = json.load(handle)
doc.setdefault("data", {})["preexistingExtra"] = base64.b64encode(b"keep-me-intact").decode("ascii")
with open(path, "w", encoding="utf-8") as handle:
    json.dump(doc, handle)
PY
}

# ===========================================================================
# Test 1: dry-run plans every Secret and writes nothing.
# ===========================================================================
reset_state
populate_fixtures
standard_args
run_helper "${STANDARD_ARGS[@]}" --dry-run
[ "$RUN_STATUS" -eq 0 ] || fail "dry-run failed: $(cat "$ERR")"
assert_output_clean
assert_tmp_clean
assert_no_writes_logged
if [ -n "$(find "$STATE/secrets" -mindepth 1 -print -quit)" ]; then
  fail "dry-run wrote a Secret"
fi
if [ -e "$STATE/namespaces/agentarch" ]; then
  fail "dry-run created the namespace"
fi
for expected in \
  "plan: secret/agentarch-control-plane (create)" \
  "plan: secret/agentarch-git-platform (create)" \
  "plan: secret/agentarch-board-platform (create)" \
  "plan: secret/agentarch-tunnel (create)" \
  "plan: secret/agentarch-tls (create)" \
  "plan: secret/registry-credentials (create)" \
  "plan: secret/agentarch-factory-git (create)" \
  "plan: secret/agentarch-lessons (create)" \
  "plan: secret/agentarch-builder (create)" \
  "plan: namespace/agentarch (create)" \
  "dry-run: no cluster writes performed"; do
  grep -Fq -- "$expected" "$OUT" || fail "dry-run output missing: $expected"
done
grep -Fq "write=databaseUrl,migrationDatabaseUrl,litellmMasterKey,internalToken,claimsPrivateKey,githubWebhookSecret,githubPullWebhookSecret,temporalApiKey" "$OUT" \
  || fail "dry-run plan does not list the control-plane keys"
pass "dry-run plans all Secrets and writes nothing"

# ===========================================================================
# Test 2: missing required input fails before any write.
# ===========================================================================
reset_state
populate_fixtures
mv "$SECRETS/control-plane/internalToken" "$TEST_ROOT/internalToken.saved"
run_helper "${STANDARD_ARGS[@]}"
[ "$RUN_STATUS" -ne 0 ] || fail "missing input unexpectedly succeeded"
grep -Fq "missing input: agentarch-control-plane key internalToken" "$ERR" \
  || fail "missing-input error does not name the missing key: $(cat "$ERR")"
grep -Fq "nothing was written" "$ERR" || fail "missing-input error does not say nothing was written"
assert_output_clean
assert_tmp_clean
assert_no_writes_logged
if [ -n "$(find "$STATE/secrets" -mindepth 1 -print -quit)" ]; then
  fail "helper wrote a Secret despite missing input"
fi
if [ -e "$STATE/namespaces/agentarch" ]; then
  fail "helper created the namespace despite missing input"
fi
mv "$TEST_ROOT/internalToken.saved" "$SECRETS/control-plane/internalToken"
pass "missing required input fails before writing"

# ===========================================================================
# Test 3: creation writes the documented names, keys, types and values.
# ===========================================================================
reset_state
populate_fixtures
run_helper "${STANDARD_ARGS[@]}"
[ "$RUN_STATUS" -eq 0 ] || fail "creation failed: $(cat "$ERR")"
assert_output_clean
assert_tmp_clean
[ -e "$STATE/namespaces/agentarch" ] || fail "namespace was not created"
[ "$(secret_keys agentarch agentarch-control-plane)" = "claimsPrivateKey,databaseUrl,githubPullWebhookSecret,githubWebhookSecret,internalToken,litellmMasterKey,migrationDatabaseUrl,temporalApiKey" ] \
  || fail "control-plane keys unexpected: $(secret_keys agentarch agentarch-control-plane)"
[ "$(secret_type agentarch agentarch-control-plane)" = "Opaque" ] || fail "control-plane type unexpected"
[ "$(secret_key_value agentarch agentarch-control-plane databaseUrl)" = "$CANARY_DB_URL" ] || fail "databaseUrl value mismatch"
[ "$(secret_key_value agentarch agentarch-control-plane claimsPrivateKey)" = "$CANARY_CLAIMS" ] || fail "claimsPrivateKey value mismatch"
[ "$(secret_keys agentarch agentarch-git-platform)" = "app_id,installation_id,private_key" ] || fail "git Secret keys unexpected"
[ "$(secret_key_value agentarch agentarch-git-platform app_id)" = "$CANARY_GIT_APP_ID" ] || fail "git app_id mismatch"
[ "$(secret_keys agentarch agentarch-board-platform)" = "app_id,installation_id,private_key,webhook_secret" ] || fail "board Secret keys unexpected"
[ "$(secret_key_value agentarch agentarch-board-platform webhook_secret)" = "$CANARY_WEBHOOK" ] || fail "board webhook mismatch"
[ "$(secret_keys agentarch agentarch-tunnel)" = "tunnelToken" ] || fail "tunnel Secret keys unexpected"
[ "$(secret_key_value agentarch agentarch-tunnel tunnelToken)" = "$CANARY_TUNNEL" ] || fail "tunnel token mismatch"
[ "$(secret_type agentarch agentarch-tls)" = "kubernetes.io/tls" ] || fail "TLS Secret type unexpected"
[ "$(secret_keys agentarch agentarch-tls)" = "tls.crt,tls.key" ] || fail "TLS Secret keys unexpected"
[ "$(secret_type agentarch registry-credentials)" = "kubernetes.io/dockerconfigjson" ] || fail "pull Secret type unexpected"
[ "$(secret_key_value agentarch registry-credentials .dockerconfigjson)" = "$CANARY_PULL" ] || fail "pull Secret value mismatch"
[ "$(secret_keys agentarch agentarch-factory-git)" = "password,username" ] || fail "factory git Secret keys unexpected"
[ "$(secret_keys agentarch agentarch-lessons)" = "app_id,installation_id,private_key" ] || fail "lessons Secret keys unexpected"
[ "$(secret_keys agentarch agentarch-builder)" = "app_id,config_installation_id,platform_installation_id,private_key" ] || fail "builder Secret keys unexpected"
[ "$(secret_key_value agentarch agentarch-builder app_id)" = "$CANARY_BUILDER_APP" ] || fail "builder app_id mismatch"
[ "$(secret_key_value agentarch agentarch-builder private_key)" = "$CANARY_BUILDER_PEM" ] || fail "builder private_key mismatch"
[ "$(secret_key_value agentarch agentarch-builder platform_installation_id)" = "$CANARY_BUILDER_PLATFORM_INSTALL" ] || fail "builder platform_installation_id mismatch"
[ "$(secret_key_value agentarch agentarch-builder config_installation_id)" = "$CANARY_BUILDER_CONFIG_INSTALL" ] || fail "builder config_installation_id mismatch"
if secret_keys agentarch agentarch-control-plane | grep -q devAuthToken; then
  fail "production helper must not create a devAuthToken key"
fi
pass "creation writes documented Secret names, keys, types and values"

# ===========================================================================
# Test 4: rerun is idempotent, preserves existing keys and adds only missing ones.
# ===========================================================================
inject_extra_key agentarch agentarch-control-plane
put_secret control-plane/databaseUrl "$CANARY_DB_URL_NEW"
put_secret control-plane/temporalTlsCa "$CANARY_TEMPORAL_CA"
run_helper "${STANDARD_ARGS[@]}"
[ "$RUN_STATUS" -eq 0 ] || fail "rerun failed: $(cat "$ERR")"
assert_output_clean
assert_tmp_clean
[ "$(secret_key_value agentarch agentarch-control-plane databaseUrl)" = "$CANARY_DB_URL" ] \
  || fail "rerun overwrote an existing key without --rotate"
[ "$(secret_key_value agentarch agentarch-control-plane preexistingExtra)" = "keep-me-intact" ] \
  || fail "rerun dropped an unmanaged existing key"
[ "$(secret_key_value agentarch agentarch-control-plane temporalTlsCa)" = "$CANARY_TEMPORAL_CA" ] \
  || fail "rerun did not add a missing optional key"
grep -Fq "updated: secret/agentarch-control-plane" "$OUT" || fail "rerun did not report the control-plane update"
grep -Fq "kept=" "$OUT" || fail "rerun did not report kept keys"
grep -Fq "unchanged: secret/agentarch-tunnel" "$OUT" || fail "unchanged Secret was not reported as unchanged"
pass "rerun preserves existing keys and adds only missing keys"

run_helper "${STANDARD_ARGS[@]}"
[ "$RUN_STATUS" -eq 0 ] || fail "second rerun failed: $(cat "$ERR")"
assert_output_clean
assert_tmp_clean
unchanged_count="$(grep -c '^unchanged: secret/' "$OUT" || true)"
[ "$unchanged_count" -eq 9 ] || fail "expected 9 unchanged Secrets, got $unchanged_count: $(cat "$OUT")"
pass "second rerun is a no-op for all Secrets"

# ===========================================================================
# Test 5: explicit --rotate overwrites supplied keys and keeps unmanaged ones.
# ===========================================================================
run_helper "${STANDARD_ARGS[@]}" --rotate
[ "$RUN_STATUS" -eq 0 ] || fail "rotate run failed: $(cat "$ERR")"
assert_output_clean
assert_tmp_clean
[ "$(secret_key_value agentarch agentarch-control-plane databaseUrl)" = "$CANARY_DB_URL_NEW" ] \
  || fail "--rotate did not overwrite databaseUrl"
[ "$(secret_key_value agentarch agentarch-control-plane preexistingExtra)" = "keep-me-intact" ] \
  || fail "--rotate dropped an unmanaged existing key"
grep -Fq "updated: secret/agentarch-control-plane" "$OUT" || fail "rotate did not report the update"
pass "explicit --rotate overwrites supplied keys and preserves unmanaged keys"

# ===========================================================================
# Test 6: missing namespace without --create-namespace fails before writing.
# ===========================================================================
reset_state
populate_fixtures
ARGS_WITHOUT_NS=(
  --namespace agentarch-other
  --secrets-dir "$SECRETS"
  --workspace platform
)
run_helper "${ARGS_WITHOUT_NS[@]}"
[ "$RUN_STATUS" -ne 0 ] || fail "install without namespace unexpectedly succeeded"
grep -Fq "namespace agentarch-other does not exist" "$ERR" || fail "missing namespace not reported: $(cat "$ERR")"
assert_output_clean
assert_tmp_clean
assert_no_writes_logged
pass "missing namespace without --create-namespace fails before writing"

# ===========================================================================
# Test 7: mismatched board webhook secret is rejected before writing.
# ===========================================================================
reset_state
populate_fixtures
put_secret board/platform/webhook_secret "LEAKCANARY-mismatched-webhook-26"
run_helper "${STANDARD_ARGS[@]}"
[ "$RUN_STATUS" -ne 0 ] || fail "mismatched webhook secret unexpectedly succeeded"
grep -Fq "board/platform/webhook_secret must match control-plane/githubWebhookSecret" "$ERR" \
  || fail "webhook mismatch not reported: $(cat "$ERR")"
if [ -n "$(find "$STATE/secrets" -mindepth 1 -print -quit)" ]; then
  fail "helper wrote a Secret despite webhook mismatch"
fi
assert_tmp_clean
populate_fixtures
pass "mismatched board webhook secret fails before writing"

# ===========================================================================
# Test 8: secret directory inside the repository is refused.
# ===========================================================================
run_helper --secrets-dir "$REPO_ROOT/scripts/install" --dry-run
[ "$RUN_STATUS" -ne 0 ] || fail "in-repo secret directory unexpectedly accepted"
grep -Fq "secret directory must be outside the repository" "$ERR" || fail "in-repo directory error missing"
pass "secret directory inside the repository is refused"

echo "prepare-secrets-test: PASS ($PASS_COUNT checks)"
