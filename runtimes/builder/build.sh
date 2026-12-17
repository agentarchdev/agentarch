#!/bin/sh
# Platform-hosted runtime build script.
#
# Runs inside the trusted platform-repo checkout of the runtime-build GitHub
# Actions workflow. It validates the dispatch inputs against the platform
# harness base manifest, generates the platform-controlled build context,
# builds and pushes a digest-pinned multi-platform image with the job-scoped
# GITHUB_TOKEN, asserts the manifest, signs keyless best effort, and always
# writes the runtime-build-result JSON artifact.
#
# The recipe cannot control FROM, USER, ENTRYPOINT/CMD, secrets, the push
# target or the build context contents.
#
# Environment:
#   BUILD_ID, RUNTIME_NAME, RECIPE_B64, RECIPE_DIGEST, BASE_IMAGE, BASE_DIGEST,
#   PLATFORMS, IMAGE_REPOSITORY   workflow dispatch inputs
#   GITHUB_TOKEN, GITHUB_ACTOR    job-scoped runner credential (login only)
#   BUILD_CPUS, BUILD_MEMORY, BUILD_DISK_GB, STAGE_TIMEOUT   resource bounds
#   RESULT_DIR                    artifact output directory (default: dist)
#   GENCONTEXT_BIN                prebuilt runtime-build-context binary
#   AGENTARCH_BUILD_SH_LIB_ONLY=1 source helper functions without running main

set -eu

BUILD_ID="${BUILD_ID:-}"
RUNTIME_NAME="${RUNTIME_NAME:-}"
RECIPE_B64="${RECIPE_B64:-}"
RECIPE_DIGEST="${RECIPE_DIGEST:-}"
BASE_IMAGE="${BASE_IMAGE:-}"
BASE_DIGEST="${BASE_DIGEST:-}"
PLATFORMS="${PLATFORMS:-linux/amd64}"
IMAGE_REPOSITORY="${IMAGE_REPOSITORY:-}"
BUILD_CPUS="${BUILD_CPUS:-2}"
BUILD_MEMORY="${BUILD_MEMORY:-4g}"
BUILD_DISK_GB="${BUILD_DISK_GB:-10}"
STAGE_TIMEOUT="${STAGE_TIMEOUT:-1800}"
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
    # mapping is deterministic and mirrors the spec §6/§8 taxonomy.
    step_marker=$(grep -o 'agentarch-setup-step [0-9][0-9]*' "$LOG_FILE" 2>/dev/null | tail -n 1 || true)
    if [ -n "$step_marker" ]; then
        marker_number=${step_marker##* }
        FAIL_STAGE="setup"
        FAIL_REASON="setup_failed"
        FAIL_STEP=$((marker_number - 1))
        FAIL_MESSAGE="recipe setup command $marker_number failed"
        return 0
    fi
    if grep -Eqi 'exit code: 137|out of memory|oomkilled|signal: killed' "$LOG_FILE" 2>/dev/null; then
        FAIL_STAGE="build"
        FAIL_REASON="memory_limit"
        FAIL_MESSAGE="build exceeded the memory bound and was killed"
        return 0
    fi
    if grep -Eqi 'no space left on device|enospc|disk quota exceeded' "$LOG_FILE" 2>/dev/null; then
        FAIL_STAGE="build"
        FAIL_REASON="disk_exhausted"
        FAIL_MESSAGE="build ran out of disk space"
        return 0
    fi
    if grep -Eqi 'failed to resolve source metadata|failed to pull|pull access denied|error: failed to solve.*from' "$LOG_FILE" 2>/dev/null; then
        FAIL_STAGE="base"
        FAIL_REASON="base_pull_failed"
        FAIL_MESSAGE="failed to pull the platform harness base image"
        return 0
    fi
    if grep -Eqi 'unauthorized|authentication required|denied: requested access|incorrect username or password' "$LOG_FILE" 2>/dev/null; then
        if [ "$CURRENT_STAGE" = "push" ] || [ "$CURRENT_STAGE" = "login" ]; then
            FAIL_STAGE="push"
            FAIL_REASON="registry_auth_failed"
            FAIL_MESSAGE="registry authentication failed"
            return 0
        fi
    fi
    if grep -Eqi 'failed to push|error: failed to solve.*push|unexpected status.*push' "$LOG_FILE" 2>/dev/null; then
        FAIL_STAGE="push"
        FAIL_REASON="push_failed"
        FAIL_MESSAGE="pushing the image to the registry failed"
        return 0
    fi
    failed_platform=$(grep -oE 'platform=linux/(amd64|arm64)' "$LOG_FILE" 2>/dev/null | tail -n 1 | sed 's/^platform=//' || true)
    if [ -n "$failed_platform" ]; then
        FAIL_STAGE="build"
        FAIL_REASON="platform_build_failed"
        FAIL_PLATFORM="$failed_platform"
        FAIL_MESSAGE="building for $failed_platform failed"
        return 0
    fi
    FAIL_STAGE="build"
    FAIL_REASON="build_failed"
    FAIL_MESSAGE="build failed; see the workflow log"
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
    printf '%s' "$IMAGE_REPOSITORY" | grep -Eq '^[a-z0-9.-]+/[a-z0-9._/-]+$' || \
        fail "validation" "registry_not_allowed" "" "" "image_repository must be a registry/repository path"
    for platform in $(printf '%s' "$PLATFORMS" | tr ',' ' '); do
        case "$platform" in
            linux/amd64|linux/arm64) ;;
            *) fail "validation" "platforms_invalid" "" "" "unsupported platform $platform" ;;
        esac
    done
    printf '%s' "$PLATFORMS" | grep -q 'linux/amd64' || \
        fail "validation" "platforms_invalid" "" "" "platforms must include linux/amd64"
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

start_builder() {
    CURRENT_STAGE="builder"
    # Loopback ext4 image bounds the builder's disk; the container bounds CPU,
    # memory and pids. Both are best effort where the runner lacks loop or
    # privileged capabilities, and the job timeout is the final bound.
    if [ "${BUILDKIT_LOOP_DISK:-1}" = "1" ] && command -v mkfs.ext4 >/dev/null 2>&1; then
        disk_image="${TMP_ROOT}/builder.ext4"
        truncate -s "${BUILD_DISK_GB}G" "$disk_image" 2>/dev/null || true
        if mkfs.ext4 -F -q "$disk_image" >/dev/null 2>&1; then
            mkdir -p /mnt/agentarch-buildkit 2>/dev/null || true
            mount -o loop "$disk_image" /mnt/agentarch-buildkit >/dev/null 2>&1 || true
        fi
    fi
    run_logged docker buildx create --name agentarch-builder --driver docker-container --use --bootstrap || {
        classify_build_failure
        fail "$FAIL_STAGE" "$FAIL_REASON" "$FAIL_STEP" "$FAIL_PLATFORM" "${FAIL_MESSAGE:-failed to start the bounded buildkit builder}"
    }
    builder_container="buildx_buildkit_agentarch-builder0"
    run_logged docker update --cpus "$BUILD_CPUS" --memory "$BUILD_MEMORY" --pids-limit 1024 "$builder_container" || true
}

registry_login() {
    CURRENT_STAGE="login"
    registry_host=${IMAGE_REPOSITORY%%/*}
    actor="${GITHUB_ACTOR:-github-actions}"
    printf '%s' "${GITHUB_TOKEN:-}" | docker login "$registry_host" -u "$actor" --password-stdin >>"$LOG_FILE" 2>&1 || {
        classify_build_failure
        if [ "$FAIL_STAGE" = "build" ]; then
            FAIL_STAGE="push"
            FAIL_REASON="registry_auth_failed"
            FAIL_MESSAGE="registry login failed"
        fi
        fail "$FAIL_STAGE" "$FAIL_REASON" "$FAIL_STEP" "$FAIL_PLATFORM" "$FAIL_MESSAGE"
    }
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
    start_builder
    registry_login
    # The push credential is used only for docker login; the build, manifest
    # and signing steps never inherit it.
    unset GITHUB_TOKEN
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
