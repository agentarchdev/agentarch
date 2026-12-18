#!/bin/sh
# Platform-hosted runtime build script.
#
# Runs inside the trusted platform-repo checkout of the runtime-build GitHub
# Actions workflow. It validates the dispatch inputs against the platform
# harness base manifest, generates the platform-controlled build context,
# authenticates to the registry with the trusted platform login hook, builds
# and pushes a digest-pinned multi-platform image, asserts the manifest, signs
# keyless best effort, and always writes the runtime-build-result JSON artifact.
#
# The recipe cannot control FROM, USER, ENTRYPOINT/CMD, secrets, the push
# target or the build context contents.
#
# Environment:
#   BUILD_ID, RUNTIME_NAME, RECIPE_B64, RECIPE_DIGEST, BASE_IMAGE, BASE_DIGEST,
#   PLATFORMS, IMAGE_REPOSITORY, TIMEOUT_MINUTES   workflow dispatch inputs
#   GITHUB_TOKEN, GITHUB_ACTOR    job-scoped runner credential (default hook)
#   BUILD_CPUS, BUILD_MEMORY, BUILD_DISK_GB, STAGE_TIMEOUT   resource bounds
#   IMAGE_POLICY_FILE             trusted platform push policy (default:
#                                 runtimes/builder/image-policy.yaml)
#   REGISTRY_LOGIN_HOOK           platform-owned registry login hook (default:
#                                 runtimes/builder/registry-login.sh)
#   RESULT_DIR                    artifact output directory (default: dist)
#   GENCONTEXT_BIN                prebuilt runtime-build-context binary
#   AGENTARCH_BUILD_SH_LIB_ONLY=1 source helper functions without running main

set -eu

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)

BUILD_ID="${BUILD_ID:-}"
RUNTIME_NAME="${RUNTIME_NAME:-}"
RECIPE_B64="${RECIPE_B64:-}"
RECIPE_DIGEST="${RECIPE_DIGEST:-}"
BASE_IMAGE="${BASE_IMAGE:-}"
BASE_DIGEST="${BASE_DIGEST:-}"
PLATFORMS="${PLATFORMS:-linux/amd64}"
IMAGE_REPOSITORY="${IMAGE_REPOSITORY:-}"
TIMEOUT_MINUTES="${TIMEOUT_MINUTES:-45}"
BUILD_CPUS="${BUILD_CPUS:-2}"
BUILD_MEMORY="${BUILD_MEMORY:-4g}"
BUILD_DISK_GB="${BUILD_DISK_GB:-10}"
STAGE_TIMEOUT="${STAGE_TIMEOUT:-}"
REGISTRY_HOST=""
RESULT_DIR="${RESULT_DIR:-dist}"
TMP_ROOT="${RUNNER_TEMP:-/tmp}/agentarch-build-${BUILD_ID:-local}"
LOG_FILE="$TMP_ROOT/build.log"
RESULT_FILE="$RESULT_DIR/runtime-build-result.json"
PLATFORM_COMMIT="${GITHUB_SHA:-unknown}"

FAIL_STAGE=""
FAIL_REASON=""
FAIL_STEP=""
FAIL_PLATFORM=""
FAIL_MESSAGE=""
CURRENT_STAGE="validation"
IMAGE_DIGEST=""
SIG_STATUS="unsigned"
SIG_REF=""
PROVENANCE_REF="inline in image"
SBOM_REF="inline in image"
STATUS="failed"

# scrub_stream masks token-like patterns in stdin.
scrub_stream() {
    sed -E \
        -e 's#-----BEGIN [A-Z ]*PRIVATE KEY-----.*#-----BEGIN PRIVATE KEY [redacted]#g' \
        -e 's#-----BEGIN [A-Z ]*PRIVATE KEY-----.*#-----BEGIN PRIVATE KEY [redacted]#g' \
        -e 's#(gh[pousr]_[A-Za-z0-9_]{8,})#[redacted github token]#g' \
        -e 's#(github_pat_[A-Za-z0-9_]{8,})#[redacted github token]#g' \
        -e 's#([^A-Za-z0-9]|^)sk[-_][A-Za-z0-9_-]{8,}#\1[redacted api key]#g' \
        -e 's#(Authorization:[[:space:]]*(Bearer|Basic|Token)[[:space:]]+)[^[:space:]"]+#\1[redacted]#g' \
        -e 's#(docker[[:space:]]+login)[^#]*#\1 [redacted]#g' \
        -e 's#AKIA[0-9A-Z]{16}#[redacted aws key]#g'
}

# truncate_tail keeps the last MAX bytes of stdin, prefixed when truncated.
truncate_tail() {
    max="$1"
    python3 -c '
import sys
max_bytes = int(sys.argv[1])
data = sys.stdin.buffer.read()
if len(data) > max_bytes:
    data = b"...(truncated)...\n" + data[-max_bytes:]
sys.stdout.buffer.write(data)
' "$max"
}

classify_build_failure() {
    # Reads LOG_FILE and sets FAIL_STAGE/REASON/STEP/PLATFORM/MESSAGE. The
    # mapping is deterministic and mirrors the spec §6/§8 taxonomy. Resource,
    # base and push failures take precedence over setup markers because a
    # successful setup layer leaves its markers in the log; setup is reported
    # only when a platform emitted a step marker without its completion marker.
    parsed=$(python3 - "$LOG_FILE" "$CURRENT_STAGE" "$PLATFORMS" <<'PY'
import re
import sys

log_path, current_stage, platforms_csv = sys.argv[1:4]
try:
    with open(log_path, encoding="utf-8", errors="replace") as fh:
        log = fh.read()
except Exception:
    log = ""
platforms = [p.strip() for p in platforms_csv.split(",") if p.strip()]


def emit(stage, reason, step="", platform="", message=""):
    print(stage)
    print(reason)
    print(step)
    print(platform)
    print(message)
    raise SystemExit(0)


if re.search(r"exit code:\s*137|out of memory|oomkilled|signal: killed", log, re.I):
    emit("build", "memory_limit", message="build exceeded the memory bound and was killed")
if re.search(r"no space left on device|enospc|disk quota exceeded", log, re.I):
    emit("build", "disk_exhausted", message="build ran out of disk space")
if re.search(r"failed to resolve source metadata|failed to pull|pull access denied|error: failed to solve.*from", log, re.I):
    emit("base", "base_pull_failed", message="failed to pull the platform harness base image")
if current_stage in ("push", "login") and re.search(
    r"unauthorized|authentication required|denied: requested access|incorrect username or password", log, re.I
):
    emit("push", "registry_auth_failed", message="registry authentication failed")
if re.search(r"failed to push|error: failed to solve.*push|unexpected status.*push", log, re.I):
    emit("push", "push_failed", message="pushing the image to the registry failed")

markers = {}
for match in re.finditer(r"agentarch-setup-step(?:\s+([a-z0-9]+/[a-z0-9]+))?\s+(\d+)", log):
    platform = match.group(1) or ""
    markers.setdefault(platform, []).append(int(match.group(2)))
complete = set(re.findall(r"agentarch-setup-complete(?:\s+([a-z0-9]+/[a-z0-9]+))?", log))
incomplete = []
for platform, steps in markers.items():
    if platform == "":
        if not complete:
            incomplete.append((platform, steps))
        continue
    if platform not in complete:
        incomplete.append((platform, steps))
for platform in platforms:
    if platform in markers and platform not in complete:
        if not any(existing == platform for existing, _ in incomplete):
            incomplete.append((platform, markers[platform]))
if incomplete:
    platform, steps = incomplete[0]
    step_number = max(steps)
    emit(
        "setup",
        "setup_failed",
        step=str(step_number - 1),
        platform=platform,
        message="recipe setup command %d failed" % step_number,
    )

platform_match = re.findall(r"platform=(linux/(?:amd64|arm64))", log)
if platform_match:
    failed = platform_match[-1]
    emit("build", "platform_build_failed", platform=failed, message="building for %s failed" % failed)
emit("build", "build_failed", message="build failed; see the workflow log")
PY
)
    {
        IFS= read -r FAIL_STAGE
        IFS= read -r FAIL_REASON
        IFS= read -r FAIL_STEP
        IFS= read -r FAIL_PLATFORM
        IFS= read -r FAIL_MESSAGE
    } <<EOF
$parsed
EOF
    return 0
}

write_result() {
    mkdir -p "$RESULT_DIR" 2>/dev/null || true
    status="$STATUS"
    if [ -z "$FAIL_STAGE" ] && [ -n "$IMAGE_DIGEST" ]; then
        status="success"
    fi
    # Scrub and bound the log before it is embedded in the result artifact.
    excerpt=""
    if [ -f "$LOG_FILE" ]; then
        excerpt=$(scrub_stream < "$LOG_FILE" | truncate_tail 4096 || true)
    fi
    LOG_EXCERPT="$excerpt" \
    RESULT_STATUS="$status" \
    BUILD_ID="$BUILD_ID" RUNTIME_NAME="$RUNTIME_NAME" RECIPE_DIGEST="$RECIPE_DIGEST" \
    BASE_IMAGE="$BASE_IMAGE" BASE_DIGEST="$BASE_DIGEST" IMAGE_REPOSITORY="$IMAGE_REPOSITORY" \
    IMAGE_DIGEST="$IMAGE_DIGEST" PROVENANCE_REF="$PROVENANCE_REF" SBOM_REF="$SBOM_REF" \
    SIG_STATUS="$SIG_STATUS" SIG_REF="$SIG_REF" \
    R_FAIL_STAGE="$FAIL_STAGE" R_FAIL_REASON="$FAIL_REASON" R_FAIL_STEP="$FAIL_STEP" \
    R_FAIL_PLATFORM="$FAIL_PLATFORM" R_FAIL_MESSAGE="$FAIL_MESSAGE" \
    R_PLATFORMS="$PLATFORMS" R_PLATFORM_DIGESTS="$(cat "$TMP_ROOT/platform-digests.json" 2>/dev/null || echo '{}')" \
    python3 - "$RESULT_FILE" <<'PY'
import json, os, sys

def env(name):
    return os.environ.get(name, "")

platforms = [p.strip() for p in env("R_PLATFORMS").split(",") if p.strip()]
try:
    platform_digests = json.loads(env("R_PLATFORM_DIGESTS") or "{}")
except Exception:
    platform_digests = {}

result = {
    "build_id": env("BUILD_ID"),
    "runtime_name": env("RUNTIME_NAME"),
    "recipe_digest": env("RECIPE_DIGEST"),
    "base_image": env("BASE_IMAGE"),
    "base_digest": env("BASE_DIGEST"),
    "platforms": platforms,
    "image_repository": env("IMAGE_REPOSITORY"),
    "image_digest": env("IMAGE_DIGEST"),
    "platform_digests": platform_digests,
    "provenance_ref": env("PROVENANCE_REF"),
    "sbom_ref": env("SBOM_REF"),
    "signature_status": env("SIG_STATUS") or "unsigned",
    "signature_ref": env("SIG_REF"),
    "status": env("RESULT_STATUS"),
    "logs_excerpt": env("LOG_EXCERPT"),
}
step = env("R_FAIL_STEP")
failure = None
if env("R_FAIL_STAGE"):
    failure = {
        "stage": env("R_FAIL_STAGE"),
        "reason": env("R_FAIL_REASON"),
        "message": env("R_FAIL_MESSAGE"),
    }
    if step.isdigit():
        failure["step"] = int(step)
    if env("R_FAIL_PLATFORM"):
        failure["platform"] = env("R_FAIL_PLATFORM")
    result["failure"] = failure

with open(sys.argv[1], "w", encoding="utf-8") as fh:
    json.dump(result, fh, indent=2, sort_keys=True)
    fh.write("\n")
PY
}

finish() {
    rc=$?
    set +e
    write_result
    if [ -n "$FAIL_STAGE" ]; then
        printf 'runtime build failed: %s/%s: %s\n' "$FAIL_STAGE" "$FAIL_REASON" "$FAIL_MESSAGE"
    elif [ "$rc" -eq 0 ]; then
        printf 'runtime build succeeded: %s@%s\n' "$IMAGE_REPOSITORY" "$IMAGE_DIGEST"
    fi
    exit "$rc"
}

fail() {
    FAIL_STAGE="$1"
    FAIL_REASON="$2"
    FAIL_STEP="${3:-}"
    FAIL_PLATFORM="${4:-}"
    FAIL_MESSAGE="$5"
    printf 'runtime build failed: %s/%s: %s\n' "$FAIL_STAGE" "$FAIL_REASON" "$FAIL_MESSAGE"
    exit 1
}

run_logged() {
    # Runs a command with output appended to the build log.
    "$@" >>"$LOG_FILE" 2>&1
}

gencontext_failure() {
    # Parses the failure JSON emitted by runtime-build-context on stdout.
    json_file="$1"
    parsed=$(python3 - "$json_file" <<'PY'
import json, sys
try:
    with open(sys.argv[1], encoding="utf-8") as fh:
        doc = json.load(fh)
    print(doc.get("stage", "validation"))
    print(doc.get("reason", "recipe_invalid"))
    print(doc.get("message", "recipe validation failed"))
except Exception:
    print("validation")
    print("recipe_invalid")
    print("recipe validation failed")
PY
)
    FAIL_STAGE=$(printf '%s\n' "$parsed" | sed -n '1p')
    FAIL_REASON=$(printf '%s\n' "$parsed" | sed -n '2p')
    FAIL_MESSAGE=$(printf '%s\n' "$parsed" | sed -n '3p')
    printf 'runtime build failed: %s/%s: %s\n' "$FAIL_STAGE" "$FAIL_REASON" "$FAIL_MESSAGE"
    exit 1
}

load_image_policy() {
    # The push target is bound to trusted platform-repository configuration,
    # never to an arbitrary dispatch input. The policy file is checked out with
    # the platform workflow at the trusted workflow ref.
    policy_file="${IMAGE_POLICY_FILE:-runtimes/builder/image-policy.yaml}"
    if [ ! -f "$policy_file" ]; then
        fail "validation" "registry_not_allowed" "" "" "platform image policy is missing: $policy_file"
    fi
    parsed=$(python3 - "$policy_file" <<'PY'
import re
import sys

try:
    with open(sys.argv[1], encoding="utf-8") as fh:
        lines = fh.read().splitlines()
except Exception:
    raise SystemExit(2)
doc = {}
for raw in lines:
    line = raw.strip()
    if not line or line.startswith("#"):
        continue
    if ":" not in line:
        raise SystemExit(2)
    key, value = line.split(":", 1)
    key = key.strip()
    value = value.strip()
    if key not in ("registry", "image_prefix") or key in doc:
        raise SystemExit(2)
    if len(value) >= 2 and value[0] == value[-1] and value[0] in ('"', "'"):
        value = value[1:-1]
    doc[key] = value
if set(doc) != {"registry", "image_prefix"}:
    raise SystemExit(2)
registry = doc["registry"]
if ":" in registry:
    host, _, port = registry.rpartition(":")
    if not re.fullmatch(r"[0-9]+", port) or not (1 <= int(port) <= 65535):
        raise SystemExit(2)
else:
    host = registry
if not re.fullmatch(r"[a-z0-9]([a-z0-9.-]*[a-z0-9])?", host):
    raise SystemExit(2)
if not re.fullmatch(r"[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*", doc["image_prefix"]):
    raise SystemExit(2)
print(registry)
print(doc["image_prefix"])
PY
) || fail "validation" "registry_not_allowed" "" "" "platform image policy is invalid"
    policy_registry=$(printf '%s\n' "$parsed" | sed -n '1p')
    policy_prefix=$(printf '%s\n' "$parsed" | sed -n '2p')
    expected="${policy_registry}/${policy_prefix}/${RUNTIME_NAME}"
    if [ "$IMAGE_REPOSITORY" != "$expected" ]; then
        fail "validation" "registry_not_allowed" "" "" \
            "image_repository must match the platform image policy: $expected"
    fi
    REGISTRY_HOST="$policy_registry"
}

validate_inputs() {
    case "$BUILD_ID" in
        rb_*) ;;
        *) fail "validation" "bad_request" "" "" "build_id must name an rb_<uuid> build record" ;;
    esac
    printf '%s' "$RUNTIME_NAME" | grep -Eq '^[a-z0-9][a-z0-9-]{0,62}$' || \
        fail "validation" "bad_request" "" "" "runtime_name is not a valid runtime name"
    printf '%s' "$RECIPE_DIGEST" | grep -Eq '^sha256:[a-f0-9]{64}$' || \
        fail "validation" "recipe_invalid" "" "" "recipe_digest must be sha256:<64 hex>"
    [ -n "$RECIPE_B64" ] || fail "validation" "bad_request" "" "" "recipe_b64 is required"
    [ -n "$RECIPE_DIGEST" ] || fail "validation" "bad_request" "" "" "recipe_digest is required"
    [ -n "$BASE_IMAGE" ] || fail "validation" "base_not_harness" "" "" "base_image is required"
    [ -n "$BASE_DIGEST" ] || fail "validation" "base_digest_mismatch" "" "" "base_digest is required"
    [ -n "$IMAGE_REPOSITORY" ] || fail "validation" "registry_not_allowed" "" "" "image_repository is required"
    printf '%s' "$IMAGE_REPOSITORY" | python3 -c '
import re, sys
value = sys.stdin.read()
if "/" not in value:
    raise SystemExit(1)
host, path = value.split("/", 1)
if ":" in host:
    name, _, port = host.rpartition(":")
    if not re.fullmatch(r"[0-9]+", port) or not (1 <= int(port) <= 65535):
        raise SystemExit(1)
    host = name
if not re.fullmatch(r"[a-z0-9]([a-z0-9.-]*[a-z0-9])?", host):
    raise SystemExit(1)
if not re.fullmatch(r"[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*", path):
    raise SystemExit(1)
' || fail "validation" "registry_not_allowed" "" "" "image_repository must be a registry[:port]/repository path"
    for platform in $(printf '%s' "$PLATFORMS" | tr ',' ' '); do
        case "$platform" in
            linux/amd64|linux/arm64) ;;
            *) fail "validation" "platforms_invalid" "" "" "unsupported platform $platform" ;;
        esac
    done
    printf '%s' "$PLATFORMS" | grep -q 'linux/amd64' || \
        fail "validation" "platforms_invalid" "" "" "platforms must include linux/amd64"
    case "$TIMEOUT_MINUTES" in
        ''|*[!0-9]*) fail "validation" "bad_request" "" "" "timeout_minutes must be an integer between 1 and 60" ;;
    esac
    if [ "$TIMEOUT_MINUTES" -lt 1 ] || [ "$TIMEOUT_MINUTES" -gt 60 ]; then
        fail "validation" "bad_request" "" "" "timeout_minutes must be an integer between 1 and 60"
    fi
    case "$BUILD_DISK_GB" in
        ''|*[!0-9]*) fail "validation" "bad_request" "" "" "BUILD_DISK_GB must be a positive integer" ;;
    esac
    if [ "$BUILD_DISK_GB" -lt 1 ]; then
        fail "validation" "bad_request" "" "" "BUILD_DISK_GB must be a positive integer"
    fi
    if [ -z "$STAGE_TIMEOUT" ]; then
        stage_timeout=$((TIMEOUT_MINUTES * 60 - 120))
        if [ "$stage_timeout" -lt 30 ]; then
            stage_timeout=30
        fi
        STAGE_TIMEOUT="$stage_timeout"
    fi
    load_image_policy
}

generate_context() {
    CURRENT_STAGE="validation"
    recipe_file="$TMP_ROOT/recipe.yaml"
    context_dir="$TMP_ROOT/context"
    mkdir -p "$TMP_ROOT" "$context_dir"
    printf '%s' "$RECIPE_B64" | base64 --decode > "$recipe_file"
    if [ -n "${GENCONTEXT_BIN:-}" ] && [ -x "${GENCONTEXT_BIN:-}" ]; then
        set +e
        "$GENCONTEXT_BIN" \
            --recipe "$recipe_file" \
            --runtime "$RUNTIME_NAME" \
            --build-id "$BUILD_ID" \
            --recipe-digest "$RECIPE_DIGEST" \
            --base-image "$BASE_IMAGE" \
            --base-digest "$BASE_DIGEST" \
            --platforms "$PLATFORMS" \
            --commit "$PLATFORM_COMMIT" \
            --harness-manifest "runtimes/harness-base.yaml" \
            --out-dir "$context_dir" > "$TMP_ROOT/gencontext.json" 2>>"$LOG_FILE"
        gen_rc=$?
        set -e
    else
        set +e
        go run ./cmd/runtime-build-context \
            --recipe "$recipe_file" \
            --runtime "$RUNTIME_NAME" \
            --build-id "$BUILD_ID" \
            --recipe-digest "$RECIPE_DIGEST" \
            --base-image "$BASE_IMAGE" \
            --base-digest "$BASE_DIGEST" \
            --platforms "$PLATFORMS" \
            --commit "$PLATFORM_COMMIT" \
            --harness-manifest "runtimes/harness-base.yaml" \
            --out-dir "$context_dir" > "$TMP_ROOT/gencontext.json" 2>>"$LOG_FILE"
        gen_rc=$?
        set -e
    fi
    if [ "$gen_rc" -ne 0 ]; then
        cp "$TMP_ROOT/gencontext.json" "$TMP_ROOT/gencontext-error.json"
        gencontext_failure "$TMP_ROOT/gencontext-error.json"
    fi
    CONTEXT_DIR="$context_dir"
}

run_privileged() {
    if [ "$(id -u)" = "0" ]; then
        "$@"
    elif command -v sudo >/dev/null 2>&1; then
        sudo -n "$@"
    else
        return 1
    fi
}

start_builder() {
    CURRENT_STAGE="builder"
    # The BuildKit container's state root is a loopback ext4 filesystem sized
    # to BUILD_DISK_GB. The bound is mandatory: fail closed if it cannot be
    # established. The container also gets the CPU, memory and pids limits.
    disk_image="${TMP_ROOT}/builder.ext4"
    disk_mount="${BUILDKIT_DISK_MOUNT:-/mnt/agentarch-buildkit}"
    if ! run_logged truncate -s "${BUILD_DISK_GB}G" "$disk_image"; then
        fail "build" "build_failed" "" "" "could not create the bounded BuildKit disk image"
    fi
    if ! run_logged mkfs.ext4 -F -q "$disk_image"; then
        fail "build" "build_failed" "" "" "could not format the bounded BuildKit disk image"
    fi
    if ! run_logged run_privileged mkdir -p "$disk_mount"; then
        fail "build" "build_failed" "" "" "could not create the bounded BuildKit mount point"
    fi
    if ! run_logged run_privileged mount -o loop "$disk_image" "$disk_mount"; then
        fail "build" "build_failed" "" "" "could not mount the bounded BuildKit disk; the loop disk bound is required"
    fi
    docker rm -f agentarch-buildkit >>"$LOG_FILE" 2>&1 || true
    if ! run_logged docker run -d --name agentarch-buildkit --privileged \
        --cpus "$BUILD_CPUS" --memory "$BUILD_MEMORY" --pids-limit 1024 \
        --mount "type=bind,src=${disk_mount},dst=/var/lib/buildkit" \
        -p 127.0.0.1:12345:1234 \
        "${BUILDKIT_IMAGE:-moby/buildkit:buildx-stable-1}" \
        --addr tcp://0.0.0.0:1234 --root /var/lib/buildkit; then
        classify_build_failure
        fail "$FAIL_STAGE" "$FAIL_REASON" "$FAIL_STEP" "$FAIL_PLATFORM" \
            "${FAIL_MESSAGE:-failed to start the bounded buildkit container}"
    fi
    if ! run_logged docker buildx create --name agentarch-builder --driver remote tcp://127.0.0.1:12345 \
        --timeout 60s --use --bootstrap; then
        classify_build_failure
        fail "$FAIL_STAGE" "$FAIL_REASON" "$FAIL_STEP" "$FAIL_PLATFORM" \
            "${FAIL_MESSAGE:-failed to start the bounded buildkit builder}"
    fi
}

registry_login() {
    CURRENT_STAGE="login"
    registry_host="${REGISTRY_HOST:-}"
    if [ -z "$registry_host" ]; then
        fail "validation" "registry_not_allowed" "" "" "platform image policy did not provide a registry host"
    fi
    hook="${REGISTRY_LOGIN_HOOK:-$SCRIPT_DIR/registry-login.sh}"
    if [ ! -f "$hook" ]; then
        fail "push" "registry_auth_failed" "" "" "platform registry login hook is missing: $hook"
    fi
    actor="${GITHUB_ACTOR:-github-actions}"
    hook_log="$TMP_ROOT/registry-login.log"
    : > "$hook_log"
    set +e
    if [ -x "$hook" ]; then
        REGISTRY_HOST="$registry_host" \
        IMAGE_REPOSITORY="$IMAGE_REPOSITORY" \
        BASE_IMAGE="$BASE_IMAGE" \
        BASE_DIGEST="$BASE_DIGEST" \
        RUNTIME_NAME="$RUNTIME_NAME" \
        BUILD_ID="$BUILD_ID" \
        PLATFORMS="$PLATFORMS" \
        GITHUB_ACTOR="$actor" \
            "$hook" > "$hook_log" 2>&1
        hook_rc=$?
    else
        REGISTRY_HOST="$registry_host" \
        IMAGE_REPOSITORY="$IMAGE_REPOSITORY" \
        BASE_IMAGE="$BASE_IMAGE" \
        BASE_DIGEST="$BASE_DIGEST" \
        RUNTIME_NAME="$RUNTIME_NAME" \
        BUILD_ID="$BUILD_ID" \
        PLATFORMS="$PLATFORMS" \
        GITHUB_ACTOR="$actor" \
            sh "$hook" > "$hook_log" 2>&1
        hook_rc=$?
    fi
    set -e
    if [ -s "$hook_log" ]; then
        scrub_stream < "$hook_log" >> "$LOG_FILE"
    fi
    rm -f "$hook_log"
    if [ "$hook_rc" -eq 0 ]; then
        return 0
    fi
    if [ "$hook_rc" -eq 2 ]; then
        fail "base" "base_pull_failed" "" "" "base registry authentication failed"
    fi
    fail "push" "registry_auth_failed" "" "" "registry authentication failed"
}

build_and_push() {
    CURRENT_STAGE="push"
    metadata_file="$TMP_ROOT/metadata.json"
    output_spec="type=image,name=${IMAGE_REPOSITORY},push=true,push-by-digest=true,name-canonical=false"
    if ! timeout "$STAGE_TIMEOUT" docker buildx build \
        --builder agentarch-builder \
        --platform "$PLATFORMS" \
        --file "$CONTEXT_DIR/Dockerfile" \
        --provenance=mode=max \
        --sbom=true \
        --metadata-file "$metadata_file" \
        --output "$output_spec" \
        "$CONTEXT_DIR" >>"$LOG_FILE" 2>&1; then
        classify_build_failure
        fail "$FAIL_STAGE" "$FAIL_REASON" "$FAIL_STEP" "$FAIL_PLATFORM" "$FAIL_MESSAGE"
    fi
    IMAGE_DIGEST=$(python3 - "$metadata_file" <<'PY'
import json, sys
try:
    with open(sys.argv[1], encoding="utf-8") as fh:
        doc = json.load(fh)
except Exception:
    print("")
    raise SystemExit(0)
digest = doc.get("containerimage.digest", "")
if not digest:
    descriptor = doc.get("containerimage.descriptor") or {}
    digest = descriptor.get("digest", "")
print(digest if isinstance(digest, str) else "")
PY
)
    if [ -z "$IMAGE_DIGEST" ]; then
        fail "build" "build_failed" "" "" "buildx did not report an image digest"
    fi
    case "$IMAGE_DIGEST" in
        sha256:*) ;;
        *) fail "build" "build_failed" "" "" "buildx reported an invalid image digest" ;;
    esac
}

verify_manifest() {
    CURRENT_STAGE="manifest"
    manifest_file="$TMP_ROOT/manifest.json"
    if ! docker buildx imagetools inspect --raw "${IMAGE_REPOSITORY}@${IMAGE_DIGEST}" > "$manifest_file" 2>>"$LOG_FILE"; then
        fail "manifest" "digest_missing" "" "" "could not read the pushed image manifest"
    fi
    missing=$(python3 - "$manifest_file" "$PLATFORMS" "$IMAGE_DIGEST" "$TMP_ROOT/platform-digests.json" <<'PY'
import json, sys
manifest_path, platforms_csv, image_digest, out_path = sys.argv[1:5]
platforms = [p.strip() for p in platforms_csv.split(",") if p.strip()]
try:
    with open(manifest_path, encoding="utf-8") as fh:
        manifest = json.load(fh)
except Exception:
    print(platforms[0] if platforms else "all")
    raise SystemExit(0)
digests = {}
if isinstance(manifest, dict) and isinstance(manifest.get("manifests"), list):
    for entry in manifest["manifests"]:
        platform = entry.get("platform") or {}
        os_name = platform.get("os", "")
        arch = platform.get("architecture", "")
        if not os_name or not arch or arch == "unknown":
            continue
        key = f"{os_name}/{arch}"
        digest = entry.get("digest", "")
        if digest:
            digests[key] = digest
elif isinstance(manifest, dict) and manifest.get("config"):
    # Single-platform manifest index-less fallback.
    arch = (manifest.get("architecture") or "")
    # OCI config media type carries the architecture; buildx requested order
    # means a single requested platform uses the image digest itself.
    if len(platforms) == 1:
        digests[platforms[0]] = image_digest
missing = [p for p in platforms if p not in digests]
with open(out_path, "w", encoding="utf-8") as fh:
    json.dump(digests, fh, sort_keys=True)
print(" ".join(missing))
PY
)
    if [ -n "$missing" ]; then
        first_missing=${missing%% *}
        fail "manifest" "platform_missing" "" "$first_missing" "pushed manifest is missing requested platforms: $missing"
    fi
}

sign_image() {
    CURRENT_STAGE="sign"
    if [ "${SKIP_SIGNING:-0}" = "1" ]; then
        SIG_STATUS="unsigned"
        return 0
    fi
    if command -v cosign >/dev/null 2>&1; then
        if timeout 180 cosign sign --yes "${IMAGE_REPOSITORY}@${IMAGE_DIGEST}" >>"$LOG_FILE" 2>&1; then
            SIG_STATUS="signed"
            SIG_REF="${IMAGE_REPOSITORY}@${IMAGE_DIGEST}"
        else
            # Signing is best effort; failure is recorded, never fatal.
            SIG_STATUS="failed"
        fi
    else
        SIG_STATUS="unsigned"
    fi
    return 0
}

main() {
    mkdir -p "$TMP_ROOT" "$RESULT_DIR"
    : > "$LOG_FILE"
    trap finish EXIT
    validate_inputs
    generate_context
    # Login before starting BuildKit so a registry authentication failure fails
    # fast without booting the builder container.
    registry_login
    # The job token is used only by the default login hook; the builder,
    # buildx, manifest and signing steps never inherit it.
    unset GITHUB_TOKEN
    start_builder
    build_and_push
    verify_manifest
    sign_image
    STATUS="success"
    rm -rf "$CONTEXT_DIR"
    exit 0
}

if [ "${AGENTARCH_BUILD_SH_LIB_ONLY:-0}" != "1" ]; then
    main "$@"
fi
