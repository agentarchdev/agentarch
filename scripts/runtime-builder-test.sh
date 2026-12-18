#!/usr/bin/env bash
# Cluster-free and Docker-free tests for runtimes/builder/build.sh.
#
# Stubs for docker, timeout, cosign and the context generator exercise the
# script's stage failure mapping, result JSON shape, log redaction/truncation,
# digest-only push arguments and the boundary that the push token is never
# visible to buildx.
set -Eeuo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
SCRIPT="$REPO_ROOT/runtimes/builder/build.sh"

TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/agentarch-runtime-builder-test.XXXXXX")"
trap 'rm -rf "$TEST_ROOT"' EXIT
BIN="$TEST_ROOT/bin"
mkdir -p "$BIN"

sh -n "$SCRIPT"
sh -n "$REPO_ROOT/runtimes/builder/registry-login.sh"
bash -n "$0"

cat > "$BIN/timeout" <<'EOF'
#!/usr/bin/env bash
shift
exec "$@"
EOF

cat > "$BIN/cosign" <<'EOF'
#!/usr/bin/env bash
printf 'cosign %s\n' "$*" >> "${FAKE_DOCKER_LOG:?}"
exit "${FAKE_COSIGN_EXIT:-0}"
EOF

cat > "$BIN/sudo" <<'EOF'
#!/usr/bin/env bash
[ "${1:-}" = "-n" ] && shift
exec "$@"
EOF

cat > "$BIN/truncate" <<'EOF'
#!/usr/bin/env bash
printf 'truncate %s\n' "$*" >> "${FAKE_DOCKER_LOG:?}"
exit 0
EOF

cat > "$BIN/mkfs.ext4" <<'EOF'
#!/usr/bin/env bash
printf 'mkfs.ext4 %s\n' "$*" >> "${FAKE_DOCKER_LOG:?}"
exit 0
EOF

cat > "$BIN/mount" <<'EOF'
#!/usr/bin/env bash
printf 'mount %s\n' "$*" >> "${FAKE_DOCKER_LOG:?}"
if [ "${FAKE_MOUNT_FAIL:-0}" = "1" ]; then
  printf 'mount: permission denied\n' >&2
  exit 1
fi
exit 0
EOF

cat > "$BIN/gencontext" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
if [ "${FAKE_GENCONTEXT_FAIL:-0}" = "1" ]; then
  printf '{"stage":"%s","reason":"%s","message":"%s"}\n' \
    "${FAKE_GENCONTEXT_STAGE:-validation}" "${FAKE_GENCONTEXT_REASON:-recipe_invalid}" "recipe rejected"
  exit 2
fi
out=""
while [ $# -gt 0 ]; do
  case "$1" in
    --out-dir) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
mkdir -p "$out"
printf 'FROM %s@%s\nUSER 0\nUSER 65534\n' "${BASE_IMAGE:-base}" "${BASE_DIGEST:-digest}" > "$out/Dockerfile"
printf '#!/bin/sh\nset -eu\n' > "$out/setup.sh"
printf '{"validated":true}\n'
EOF

cat > "$BIN/docker" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
log="${FAKE_DOCKER_LOG:?}"
{
  printf 'argv:'
  printf ' %s' "$@"
  printf '\n'
} >> "$log"

if [ "${1:-}" = "login" ]; then
  token=""
  if [ "${3:-}" = "-u" ]; then token=$(cat); else token=$(cat); fi
  printf 'login_token=%s\n' "$token" >> "$log"
  exit 0
fi
if [ "${1:-}" = "update" ]; then
  exit 0
fi
if [ "${1:-}" = "rm" ]; then
  exit 0
fi
if [ "${1:-}" = "run" ]; then
  if [ "${FAKE_DOCKER_RUN_FAIL:-0}" = "1" ]; then
    printf 'docker run failed\n' >&2
    exit 1
  fi
  exit 0
fi
if [ "${1:-}" = "buildx" ] && [ "${2:-}" = "create" ]; then
  if [ "${FAKE_DOCKER_CREATE_FAIL:-0}" = "1" ]; then
    printf '%s\n' "${FAKE_DOCKER_CREATE_LOG:-failed to create builder}" >&2
    exit 1
  fi
  exit 0
fi
if [ "${1:-}" = "buildx" ] && [ "${2:-}" = "build" ]; then
  printf 'buildx_env_token=%s\n' "${GITHUB_TOKEN:-}" >> "$log"
  if [ "${FAKE_DOCKER_BUILD_FAIL:-0}" = "1" ]; then
    printf '%s\n' "${FAKE_DOCKER_BUILD_LOG:-build failed}" >&2
    if [ "${FAKE_DOCKER_BIG_LOG:-0}" = "1" ]; then
      i=0
      while [ "$i" -lt 1500 ]; do
        printf 'padding line %s 0123456789abcdefghijklmnopqrstuvwxyz\n' "$i" >&2
        i=$((i + 1))
      done
    fi
    if [ "${FAKE_DOCKER_TEST_SECRETS:-0}" = "1" ]; then
      printf '%s\n' 'ghp_abcdefgh12345678 sk-abcdefgh12345678 Authorization: Bearer supersecret' >&2
      printf '%s\n' '-----BEGIN RSA PRIVATE KEY----- MIIEsecretmaterial' >&2
      printf '%s\n' 'docker login -u user -p supersecret' >&2
    fi
    exit 1
  fi
  metadata=""
  prev=""
  for arg in "$@"; do
    if [ "$prev" = "--metadata-file" ]; then metadata="$arg"; fi
    prev="$arg"
  done
  [ -n "$metadata" ] || { echo "missing --metadata-file" >&2; exit 1; }
  printf '{"containerimage.digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}\n' > "$metadata"
  exit 0
fi
if [ "${1:-}" = "buildx" ] && [ "${2:-}" = "imagetools" ]; then
  case "${FAKE_MANIFEST_MODE:-multi}" in
    missing_arm64)
      printf '%s\n' '{"manifests":[{"digest":"sha256:1111111111111111111111111111111111111111111111111111111111111111","platform":{"os":"linux","architecture":"amd64"}}]}'
      ;;
    *)
      printf '%s\n' '{"manifests":[{"digest":"sha256:1111111111111111111111111111111111111111111111111111111111111111","platform":{"os":"linux","architecture":"amd64"}},{"digest":"sha256:2222222222222222222222222222222222222222222222222222222222222222","platform":{"os":"linux","architecture":"arm64"}}]}'
      ;;
  esac
  exit 0
fi
echo "fake docker: unexpected invocation: $*" >&2
exit 1
EOF

chmod +x "$BIN/timeout" "$BIN/cosign" "$BIN/gencontext" "$BIN/docker" \
  "$BIN/sudo" "$BIN/truncate" "$BIN/mkfs.ext4" "$BIN/mount"

RECIPE='name: workbench
base: ghcr.io/agentarchdev/agentarch/harness-base@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
setup:
  - echo hello
'
RECIPE_B64="$(printf '%s' "$RECIPE" | base64 | tr -d '\n')"
RECIPE_DIGEST="$(printf '%s' "$RECIPE" | python3 -c 'import hashlib,sys; print("sha256:"+hashlib.sha256(sys.stdin.buffer.read()).hexdigest())')"
BASE_IMAGE="ghcr.io/agentarchdev/agentarch/harness-base"
BASE_DIGEST="sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
IMAGE_REPOSITORY="ghcr.io/agentarchdev/agentarch/runtimes/workbench"
PYTHON_DIR="$(dirname "$(command -v python3)")"

HOOK_DIR="$TEST_ROOT/hooks"
mkdir -p "$HOOK_DIR"
cat > "$HOOK_DIR/login-host.sh" <<'EOF'
#!/bin/sh
set -eu
for name in REGISTRY_HOST IMAGE_REPOSITORY BASE_IMAGE BASE_DIGEST RUNTIME_NAME BUILD_ID PLATFORMS GITHUB_ACTOR; do
  eval "value=\${$name:-}"
  if [ -z "$value" ]; then
    printf 'hook missing required env %s\n' "$name" >&2
    exit 1
  fi
done
context_file="${RUNNER_TEMP:-}/agentarch-build-${BUILD_ID}/context/Dockerfile"
if [ ! -f "$context_file" ]; then
  printf 'hook ran before the build context was generated\n' >&2
  exit 1
fi
printf 'hook-env-ok\n' >> "${FAKE_DOCKER_LOG:?}"
printf '%s' "${GITHUB_TOKEN:-}" | docker login "$REGISTRY_HOST" -u "$GITHUB_ACTOR" --password-stdin
EOF
cat > "$HOOK_DIR/exit2.sh" <<'EOF'
#!/bin/sh
printf 'base login failed for %s\n' "${BASE_IMAGE:-}" >&2
printf 'Authorization: Bearer supersecret12345678\n' >&2
exit 2
EOF
cat > "$HOOK_DIR/fail.sh" <<'EOF'
#!/bin/sh
printf 'registry denied: ghp_abcdefgh12345678 Authorization: Bearer supersecret12345678\n' >&2
exit 1
EOF
chmod +x "$HOOK_DIR/login-host.sh" "$HOOK_DIR/exit2.sh" "$HOOK_DIR/fail.sh"

cat > "$TEST_ROOT/policy-port.yaml" <<'EOF'
registry: registry.example.com:5000
image_prefix: team/runtimes
EOF
cat > "$TEST_ROOT/policy-bad-port.yaml" <<'EOF'
registry: registry.example.com:70000
image_prefix: team/runtimes
EOF

run_case() {
  case_name="$1"
  shift
  CASE_DIR="$TEST_ROOT/$case_name"
  mkdir -p "$CASE_DIR"
  set +e
  env -i \
    PATH="$BIN:$PYTHON_DIR:/usr/bin:/bin:/usr/sbin:/sbin" \
    HOME="$TEST_ROOT" \
    RUNNER_TEMP="$TEST_ROOT/tmp-$case_name" \
    BUILD_ID="${CASE_BUILD_ID:-rb_11111111-1111-4111-8111-111111111111}" \
    RUNTIME_NAME="workbench" \
    RECIPE_B64="$RECIPE_B64" \
    RECIPE_DIGEST="$RECIPE_DIGEST" \
    BASE_IMAGE="$BASE_IMAGE" \
    BASE_DIGEST="$BASE_DIGEST" \
    PLATFORMS="${CASE_PLATFORMS:-linux/amd64,linux/arm64}" \
    IMAGE_REPOSITORY="$IMAGE_REPOSITORY" \
    TIMEOUT_MINUTES="${CASE_TIMEOUT_MINUTES:-45}" \
    BUILDKIT_DISK_MOUNT="$CASE_DIR/disk-mount" \
    IMAGE_POLICY_FILE="$REPO_ROOT/runtimes/builder/image-policy.yaml" \
    GITHUB_TOKEN="ghp_supersecrettoken" \
    GITHUB_ACTOR="agentarch-builder" \
    GENCONTEXT_BIN="$BIN/gencontext" \
    RESULT_DIR="$CASE_DIR/dist" \
    FAKE_DOCKER_LOG="$CASE_DIR/docker.log" \
    FAKE_MOUNT_FAIL="${CASE_MOUNT_FAIL:-0}" \
    FAKE_GENCONTEXT_FAIL="${CASE_GENCONTEXT_FAIL:-0}" \
    FAKE_GENCONTEXT_STAGE="${CASE_GENCONTEXT_STAGE:-}" \
    FAKE_GENCONTEXT_REASON="${CASE_GENCONTEXT_REASON:-}" \
    FAKE_DOCKER_CREATE_FAIL="${CASE_CREATE_FAIL:-0}" \
    FAKE_DOCKER_CREATE_LOG="${CASE_CREATE_LOG:-}" \
    FAKE_DOCKER_BUILD_FAIL="${CASE_BUILD_FAIL:-0}" \
    FAKE_DOCKER_BUILD_LOG="${CASE_BUILD_LOG:-}" \
    FAKE_DOCKER_TEST_SECRETS="${CASE_TEST_SECRETS:-0}" \
    FAKE_DOCKER_BIG_LOG="${CASE_BIG_LOG:-0}" \
    FAKE_MANIFEST_MODE="${CASE_MANIFEST_MODE:-multi}" \
    FAKE_COSIGN_EXIT="${CASE_COSIGN_EXIT:-0}" \
    "$@" \
    sh "$SCRIPT" > "$CASE_DIR/stdout" 2> "$CASE_DIR/stderr"
  CASE_RC=$?
  set -e
}

check_result() {
  python3 - "$CASE_DIR/dist/runtime-build-result.json" "$@" <<'PY'
import json
import sys

path = sys.argv[1]
checks = sys.argv[2:]
with open(path, encoding="utf-8") as fh:
    doc = json.load(fh)


def get(dotted):
    node = doc
    for part in dotted.split("."):
        if not isinstance(node, dict) or part not in node:
            return None
        node = node[part]
    return node


for check in checks:
    key, want = check.split("=", 1)
    got = get(key)
    if isinstance(got, bool):
        got_repr = "true" if got else "false"
    elif got is None:
        got_repr = ""
    else:
        got_repr = str(got)
    if got_repr != want:
        raise SystemExit(f"{key}={got_repr!r}, want {want!r}\n{doc}")
PY
}

assert_rc() {
  if [ "$CASE_RC" -ne "$1" ]; then
    echo "case rc=$CASE_RC, want $1" >&2
    cat "$CASE_DIR/stdout" >&2 || true
    cat "$CASE_DIR/stderr" >&2 || true
    exit 1
  fi
}

# 1. Success: multi-platform digest push, provenance/SBOM, signed, result JSON.
run_case success
assert_rc 0
check_result \
  build_id=rb_11111111-1111-4111-8111-111111111111 \
  runtime_name=workbench \
  status=success \
  image_digest=sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb \
  platform_digests.linux/amd64=sha256:1111111111111111111111111111111111111111111111111111111111111111 \
  platform_digests.linux/arm64=sha256:2222222222222222222222222222222222222222222222222222222222222222 \
  signature_status=signed \
  provenance_ref="inline in image"
grep -q 'push-by-digest=true' "$CASE_DIR/docker.log"
grep -q -- '--provenance=mode=max' "$CASE_DIR/docker.log"
grep -q -- '--sbom=true' "$CASE_DIR/docker.log"
grep -q 'login_token=ghp_supersecrettoken' "$CASE_DIR/docker.log"
grep -q '^buildx_env_token=$' "$CASE_DIR/docker.log"
grep -q -- '--mount type=bind,src=.*/disk-mount,dst=/var/lib/buildkit' "$CASE_DIR/docker.log"
grep -q -- '--driver remote tcp://127.0.0.1:12345' "$CASE_DIR/docker.log"
grep -q '^mount .*-o loop ' "$CASE_DIR/docker.log"
if grep -q 'push-by-digest' "$CASE_DIR/dist/runtime-build-result.json"; then
  echo "result artifact contains push arguments" >&2
  exit 1
fi

# 2. Invalid input fails validation with a result artifact.
CASE_BUILD_ID="bad" run_case bad-input
assert_rc 1
check_result status=failed failure.stage=validation failure.reason=bad_request

# 3. Context generator failure maps its bounded stage/reason.
CASE_GENCONTEXT_FAIL=1 CASE_GENCONTEXT_STAGE=validation CASE_GENCONTEXT_REASON=base_digest_mismatch run_case gencontext-fail
assert_rc 1
check_result status=failed failure.stage=validation failure.reason=base_digest_mismatch

# 4. Builder memory kill maps to build/memory_limit.
CASE_CREATE_FAIL=1 CASE_CREATE_LOG="buildkit exited: out of memory" run_case memory-limit
assert_rc 1
check_result status=failed failure.stage=build failure.reason=memory_limit

# 5. Setup command failure carries the 0-based step and redacts/truncates logs.
CASE_BUILD_FAIL=1 CASE_TEST_SECRETS=1 CASE_BIG_LOG=1 \
  CASE_BUILD_LOG="error: process did not complete successfully
#4 [linux/amd64 3/4] RUN sh /tmp/agentarch-setup.sh
#4 0.1 agentarch-setup-step 2
#4 ERROR: process exited with code 1" run_case setup-fail
assert_rc 1
check_result status=failed failure.stage=setup failure.reason=setup_failed failure.step=1
python3 - "$CASE_DIR/dist/runtime-build-result.json" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as fh:
    doc = json.load(fh)
excerpt = doc.get("logs_excerpt", "")
assert len(excerpt) <= 4096 + len("...(truncated)...\n"), len(excerpt)
for leaked in ("ghp_abcdefgh12345678", "sk-abcdefgh12345678", "Bearer supersecret", "MIIEsecretmaterial", "supersecret"):
    assert leaked not in excerpt, f"log excerpt leaked {leaked}"
assert "[redacted" in excerpt, excerpt[:300]
PY

# 6. Push failure maps to push/push_failed.
CASE_BUILD_FAIL=1 CASE_BUILD_LOG="ERROR: failed to push ghcr.io/agentarchdev/agentarch/runtimes/workbench" run_case push-fail
assert_rc 1
check_result status=failed failure.stage=push failure.reason=push_failed

# 7. Missing requested platform fails manifest/platform_missing naming arm64.
CASE_MANIFEST_MODE=missing_arm64 run_case manifest-missing
assert_rc 1
check_result status=failed failure.stage=manifest failure.reason=platform_missing failure.platform=linux/arm64

# 8. Signature failure is non-fatal and recorded.
CASE_COSIGN_EXIT=1 run_case sign-fail
assert_rc 0
check_result status=success signature_status=failed
grep -q '^cosign sign --yes ' "$CASE_DIR/docker.log"

# 9. Push target must match the trusted platform image policy; an arbitrary
# registry or path is rejected before any docker login.
run_case registry-host-rejected IMAGE_REPOSITORY=evil.example/agentarchdev/agentarch/runtimes/workbench
assert_rc 1
check_result status=failed failure.stage=validation failure.reason=registry_not_allowed
if grep -q 'login_token=' "$CASE_DIR/docker.log" 2>/dev/null; then
  echo "registry-not-allowed case logged in to a registry" >&2
  exit 1
fi

run_case registry-path-rejected IMAGE_REPOSITORY=ghcr.io/attacker/runtimes/workbench
assert_rc 1
check_result status=failed failure.stage=validation failure.reason=registry_not_allowed

# 10. The loop disk bound is mandatory: mount failure fails closed after the
# registry login hook but before BuildKit starts.
CASE_MOUNT_FAIL=1 run_case disk-mount-fail
assert_rc 1
check_result status=failed failure.stage=build failure.reason=build_failed
if grep -Eq 'argv: (run|buildx create)' "$CASE_DIR/docker.log" 2>/dev/null; then
  echo "disk-mount-fail case started BuildKit despite mount failure" >&2
  exit 1
fi

# 11. Timeout input is validated and bounded.
CASE_TIMEOUT_MINUTES=61 run_case timeout-invalid
assert_rc 1
check_result status=failed failure.stage=validation failure.reason=bad_request

# 12. Post-setup failures are not misclassified as setup failures even though
# successful setup markers remain in the log.
SETUP_OK_LOG="#4 [linux/amd64 3/4] RUN sh /tmp/agentarch-setup.sh
#4 0.1 agentarch-setup-step linux/amd64 1
#4 0.2 agentarch-setup-complete linux/amd64"
CASE_PLATFORMS=linux/amd64 CASE_BUILD_FAIL=1 CASE_BUILD_LOG="$SETUP_OK_LOG
ERROR: failed to push ghcr.io/agentarchdev/agentarch/runtimes/workbench" run_case post-setup-push
assert_rc 1
check_result status=failed failure.stage=push failure.reason=push_failed

CASE_PLATFORMS=linux/amd64 CASE_BUILD_FAIL=1 CASE_BUILD_LOG="$SETUP_OK_LOG
buildkit exited: out of memory" run_case post-setup-oom
assert_rc 1
check_result status=failed failure.stage=build failure.reason=memory_limit

CASE_PLATFORMS=linux/amd64 CASE_BUILD_FAIL=1 CASE_BUILD_LOG="$SETUP_OK_LOG
write /var/lib/buildkit: no space left on device" run_case post-setup-disk
assert_rc 1
check_result status=failed failure.stage=build failure.reason=disk_exhausted

CASE_PLATFORMS=linux/amd64 CASE_BUILD_FAIL=1 CASE_BUILD_LOG="$SETUP_OK_LOG
failed to pull ghcr.io/agentarchdev/agentarch/harness-base" run_case post-setup-base
assert_rc 1
check_result status=failed failure.stage=base failure.reason=base_pull_failed

CASE_PLATFORMS=linux/amd64 CASE_BUILD_FAIL=1 CASE_BUILD_LOG="$SETUP_OK_LOG
ERROR: failed to solve: unexpected build error" run_case post-setup-generic
assert_rc 1
check_result status=failed failure.stage=build failure.reason=build_failed

# 13. Multi-platform logs report the incomplete platform's setup step.
CASE_PLATFORMS=linux/amd64,linux/arm64 CASE_BUILD_FAIL=1 \
  CASE_BUILD_LOG="#4 [linux/amd64 3/4] RUN sh /tmp/agentarch-setup.sh
#4 0.1 agentarch-setup-step linux/amd64 1
#4 0.2 agentarch-setup-complete linux/amd64
#8 [linux/arm64 3/4] RUN sh /tmp/agentarch-setup.sh
#8 0.1 agentarch-setup-step linux/arm64 2
#8 ERROR: process exited with code 1" run_case multi-platform-setup-fail
assert_rc 1
check_result status=failed failure.stage=setup failure.reason=setup_failed failure.step=1 failure.platform=linux/arm64

# 14. A non-GHCR image policy with host:port is accepted, the hook receives the
# environment contract after context generation, and a custom hook can log in
# to the port-qualified registry.
run_case registry-port-custom-hook \
  IMAGE_POLICY_FILE="$TEST_ROOT/policy-port.yaml" \
  IMAGE_REPOSITORY="registry.example.com:5000/team/runtimes/workbench" \
  REGISTRY_LOGIN_HOOK="$HOOK_DIR/login-host.sh"
assert_rc 0
check_result \
  status=success \
  image_repository=registry.example.com:5000/team/runtimes/workbench
grep -q 'hook-env-ok' "$CASE_DIR/docker.log"
grep -q 'argv: login registry.example.com:5000 -u agentarch-builder --password-stdin' "$CASE_DIR/docker.log"
grep -q 'login_token=ghp_supersecrettoken' "$CASE_DIR/docker.log"
grep -q '^buildx_env_token=$' "$CASE_DIR/docker.log"

# 15. The default hook refuses a non-ghcr.io registry host without sending the
# job token to it, and the result artifact is still written.
run_case registry-port-default-hook-refused \
  IMAGE_POLICY_FILE="$TEST_ROOT/policy-port.yaml" \
  IMAGE_REPOSITORY="registry.example.com:5000/team/runtimes/workbench"
assert_rc 1
check_result status=failed failure.stage=push failure.reason=registry_auth_failed
if grep -Eq 'argv: login|login_token=' "$CASE_DIR/docker.log" 2>/dev/null; then
  echo "default hook attempted login to a non-ghcr registry" >&2
  exit 1
fi
python3 - "$CASE_DIR/dist/runtime-build-result.json" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as fh:
    doc = json.load(fh)
assert "ghp_supersecrettoken" not in json.dumps(doc)
assert doc.get("status") == "failed", doc
assert doc["failure"]["stage"] == "push", doc
assert doc["failure"]["reason"] == "registry_auth_failed", doc
PY

# 16. Malformed host/port/path values in an image repository or policy are
# rejected at validation before any login hook or docker call.
for port_case in zero:registry.example.com:0 large:registry.example.com:70000 alpha:registry.example.com:abc; do
  case_name="bad-port-${port_case%%:*}"
  bad_repo="${port_case#*:}/team/runtimes/workbench"
  run_case "$case_name" \
    IMAGE_POLICY_FILE="$TEST_ROOT/policy-port.yaml" \
    IMAGE_REPOSITORY="$bad_repo" \
    REGISTRY_LOGIN_HOOK="$HOOK_DIR/login-host.sh"
  assert_rc 1
  check_result status=failed failure.stage=validation failure.reason=registry_not_allowed
  if grep -Eq 'hook-env-ok|argv: login' "$CASE_DIR/docker.log" 2>/dev/null; then
    echo "$case_name invoked the login hook or docker" >&2
    exit 1
  fi
done
run_case bad-path IMAGE_POLICY_FILE="$TEST_ROOT/policy-port.yaml" \
  IMAGE_REPOSITORY="registry.example.com:5000/team/runtimes/" \
  REGISTRY_LOGIN_HOOK="$HOOK_DIR/login-host.sh"
assert_rc 1
check_result status=failed failure.stage=validation failure.reason=registry_not_allowed
if grep -Eq 'hook-env-ok|argv: login' "$CASE_DIR/docker.log" 2>/dev/null; then
  echo "bad-path invoked the login hook or docker" >&2
  exit 1
fi
run_case bad-policy-port IMAGE_POLICY_FILE="$TEST_ROOT/policy-bad-port.yaml" \
  IMAGE_REPOSITORY="registry.example.com:5000/team/runtimes/workbench"
assert_rc 1
check_result status=failed failure.stage=validation failure.reason=registry_not_allowed

# 17. Hook exit 2 maps to base/base_pull_failed through build.sh, the result
# JSON is still emitted, and BuildKit is never started. Hook output is scrubbed
# into the build log and result excerpt.
run_case hook-exit2 REGISTRY_LOGIN_HOOK="$HOOK_DIR/exit2.sh"
assert_rc 1
check_result status=failed failure.stage=base failure.reason=base_pull_failed
if grep -Eq 'argv: (run|buildx create)' "$CASE_DIR/docker.log" 2>/dev/null; then
  echo "hook-exit2 started BuildKit after hook failure" >&2
  exit 1
fi
python3 - "$CASE_DIR/dist/runtime-build-result.json" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as fh:
    doc = json.load(fh)
excerpt = doc.get("logs_excerpt", "")
assert "supersecret12345678" not in excerpt, excerpt
assert "[redacted]" in excerpt, excerpt
assert doc.get("status") == "failed", doc
assert doc["failure"]["stage"] == "base", doc
assert doc["failure"]["reason"] == "base_pull_failed", doc
PY

# 18. Any other hook non-zero exit maps to push/registry_auth_failed, still
# emits the result JSON, never starts BuildKit, and scrubs hook output.
run_case hook-auth-fail REGISTRY_LOGIN_HOOK="$HOOK_DIR/fail.sh"
assert_rc 1
check_result status=failed failure.stage=push failure.reason=registry_auth_failed
if grep -Eq 'argv: (run|buildx create)' "$CASE_DIR/docker.log" 2>/dev/null; then
  echo "hook-auth-fail started BuildKit after hook failure" >&2
  exit 1
fi
python3 - "$CASE_DIR/dist/runtime-build-result.json" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as fh:
    doc = json.load(fh)
excerpt = doc.get("logs_excerpt", "")
assert "ghp_abcdefgh12345678" not in excerpt, excerpt
assert "supersecret12345678" not in excerpt, excerpt
assert "[redacted" in excerpt, excerpt
assert doc.get("status") == "failed", doc
assert doc["failure"]["stage"] == "push", doc
assert doc["failure"]["reason"] == "registry_auth_failed", doc
PY

echo "runtime-builder-test: ok"
