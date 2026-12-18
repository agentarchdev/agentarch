#!/usr/bin/env bash
# Network-free tests for the helm-deps/observability-deps rebuild decision.
#
# A fake helm on PATH logs each invocation and returns a fixture for
# `helm dependency list`. The real Makefile recipes run in a temporary tree
# with the Chart.lock files present, so the rebuild branch is exercised
# without repositories or chart downloads. A stale `misnamed` archive (the old
# litellm-helm case), `missing` and `wrong version` must call
# `helm dependency build`; all-`ok` and `unpacked` trees stay on the no-op path.

set -Eeuo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/agentarch-helm-deps-test.XXXXXX")"
trap 'rm -rf "$TEST_ROOT"' EXIT

FAKE_BIN="$TEST_ROOT/bin"
LOG="$TEST_ROOT/helm.log"
mkdir -p "$FAKE_BIN" "$TEST_ROOT/deploy/observability"
: > "$TEST_ROOT/deploy/Chart.lock"
: > "$TEST_ROOT/deploy/observability/Chart.lock"

cat > "$FAKE_BIN/helm" <<'FAKE'
#!/usr/bin/env bash
set -Eeuo pipefail
printf '%s\n' "$*" >> "${FAKE_HELM_LOG:?}"
if [ "${1:-}" = "dependency" ] && [ "${2:-}" = "list" ]; then
  printf '%s\n' "${FAKE_HELM_LIST:?}"
  exit 0
fi
if [ "${1:-}" = "repo" ]; then
  exit 0
fi
if [ "${1:-}" = "dependency" ] && { [ "${2:-}" = "build" ] || [ "${2:-}" = "update" ]; }; then
  exit 0
fi
echo "fake helm: unexpected invocation: $*" >&2
exit 1
FAKE
chmod +x "$FAKE_BIN/helm"

fail() {
  echo "helm-deps-test: FAIL: $*" >&2
  cat "$LOG" >&2 || true
  exit 1
}

run_case() {
  local name="$1" target="$2" deps_dir="$3" list="$4" expect_build="$5"
  : > "$LOG"
  if ! FAKE_HELM_LOG="$LOG" FAKE_HELM_LIST="$list" PATH="$FAKE_BIN:$PATH" \
      make -s -C "$TEST_ROOT" -f "$REPO_ROOT/Makefile" "$target" >/dev/null; then
    fail "$name: recipe exited non-zero"
  fi
  local got_build=0
  if grep -Fq "dependency build $deps_dir" "$LOG"; then
    got_build=1
  fi
  if [ "$got_build" != "$expect_build" ]; then
    fail "$name: rebuild=$got_build, want $expect_build"
  fi
  echo "helm-deps-test: ok: $name"
}

deploy_ok=$'NAME\tVERSION\tREPOSITORY\tSTATUS\nagent-sandbox\t0.1.6\tfile://charts/agent-sandbox\tok\nlitellm\t1.114.1\toci://ghcr.io/berriai/litellm/chart\tok'
deploy_unpacked=$'NAME\tVERSION\tREPOSITORY\tSTATUS\nagent-sandbox\t0.1.6\tfile://charts/agent-sandbox\tunpacked\nlitellm\t1.114.1\toci://ghcr.io/berriai/litellm/chart\tok'
deploy_missing=$'NAME\tVERSION\tREPOSITORY\tSTATUS\nlitellm\t1.114.1\toci://ghcr.io/berriai/litellm/chart\tmissing'
deploy_wrong=$'NAME\tVERSION\tREPOSITORY\tSTATUS\nlitellm\t1.114.1\toci://ghcr.io/berriai/litellm/chart\twrong version'
deploy_misnamed=$'NAME\tVERSION\tREPOSITORY\tSTATUS\nlitellm\t1.114.1\toci://ghcr.io/berriai/litellm/chart\tmisnamed\n\nWARNING: "deploy/charts/litellm-helm-1.110.4.tgz" is not in Chart.yaml.'

obs_ok=$'NAME\tVERSION\tREPOSITORY\tSTATUS\nloki\t7.7.0\thttps://grafana.github.io/helm-charts\tok'
obs_misnamed=$'NAME\tVERSION\tREPOSITORY\tSTATUS\nloki\t7.7.0\thttps://grafana.github.io/helm-charts\tmisnamed\n\nWARNING: "deploy/observability/charts/loki-old-6.0.0.tgz" is not in Chart.yaml.'

run_case "deploy all ok" helm-deps deploy "$deploy_ok" 0
run_case "deploy unpacked" helm-deps deploy "$deploy_unpacked" 0
run_case "deploy missing" helm-deps deploy "$deploy_missing" 1
run_case "deploy wrong version" helm-deps deploy "$deploy_wrong" 1
run_case "deploy misnamed stale archive" helm-deps deploy "$deploy_misnamed" 1
run_case "observability all ok" observability-deps deploy/observability "$obs_ok" 0
run_case "observability misnamed stale archive" observability-deps deploy/observability "$obs_misnamed" 1
