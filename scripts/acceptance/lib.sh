#!/usr/bin/env bash
#
# Shared helpers for scripts/acceptance/run-slice.sh. Source this file; it is
# not executable on its own. Every helper writes only non-secret values to the
# transcript: key material stays in shell variables and is reported as a shape,
# never as a value.

if [ -z "${BASH_VERSION:-}" ]; then
  echo "lib.sh requires bash" >&2
  return 1 2>/dev/null || exit 1
fi

ACCEPT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ACCEPT_TMP="${ACCEPT_TMP:-$(mktemp -d)}"
ACCEPT_EVIDENCE="${ACCEPT_EVIDENCE:-$ACCEPT_ROOT/ledger/evidence}"
ACCEPT_STAMP="${ACCEPT_STAMP:-$(date -u +%Y%m%dT%H%M%SZ)}"
ACCEPT_TRANSCRIPT="${ACCEPT_TRANSCRIPT:-$ACCEPT_EVIDENCE/acceptance-$ACCEPT_STAMP.md}"
ACCEPT_START="$(date +%s)"
ACCEPT_FAIL=0

mkdir -p "$ACCEPT_EVIDENCE"

record() { printf '%s\n' "$*" | tee -a "$ACCEPT_TRANSCRIPT"; }
section() { printf '\n## %s\n\n' "$*" | tee -a "$ACCEPT_TRANSCRIPT"; }
pass() { printf -- '- **PASS** %s\n' "$*" | tee -a "$ACCEPT_TRANSCRIPT"; }
fail() {
  ACCEPT_FAIL=1
  printf -- '- **FAIL** %s\n' "$*" | tee -a "$ACCEPT_TRANSCRIPT"
}
note() { printf -- '  - %s\n' "$*" | tee -a "$ACCEPT_TRANSCRIPT"; }
detail() { printf '    %s\n' "$*" | tee -a "$ACCEPT_TRANSCRIPT"; }

elapsed() { printf '%ss' "$(( $(date +%s) - ACCEPT_START ))"; }

require_cmd() {
  local missing=0 c
  for c in "$@"; do
    if ! command -v "$c" >/dev/null 2>&1; then
      fail "missing required command: $c"
      missing=1
    fi
  done
  return "$missing"
}

assert_eq() {
  local got="$1" want="$2" what="$3"
  if [ "$got" = "$want" ]; then
    pass "$what = $got"
  else
    fail "$what = '$got', want '$want'"
  fi
}

assert_contains() {
  local haystack="$1" needle="$2" what="$3"
  case "$haystack" in
    *"$needle"*) pass "$what contains the expected value" ;;
    *) fail "$what does not contain the expected value" ;;
  esac
}

assert_not_contains() {
  local haystack="$1" needle="$2" what="$3"
  case "$haystack" in
    *"$needle"*) fail "$what contains a value it must not expose" ;;
    *) pass "$what does not contain the prohibited value" ;;
  esac
}

port_open() {
  (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null
}

wait_for_port() {
  local port="$1"
  local timeout="${2:-20}"
  local deadline=$(( $(date +%s) + timeout ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    if port_open "$port"; then return 0; fi
    sleep 1
  done
  return 1
}

wait_for_http() {
  local url="$1"
  local timeout="${2:-20}"
  local deadline=$(( $(date +%s) + timeout ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    if curl -fsS --max-time 5 -o /dev/null "$url" 2>/dev/null; then return 0; fi
    if [ -n "${CP_PID:-}" ] && ! kill -0 "$CP_PID" 2>/dev/null; then return 1; fi
    sleep 1
  done
  return 1
}

free_port() {
  python3 - <<'PY'
import socket

s = socket.socket()
s.bind(("127.0.0.1", 0))
print(s.getsockname()[1])
s.close()
PY
}

kget_secret() {
  local ns="$1" name="$2" key="$3"
  kubectl -n "$ns" get secret "$name" -o "jsonpath={.data.$key}" 2>/dev/null | base64 -d
}

stop_pid() {
  local pid="$1"
  [ -n "$pid" ] || return 0
  kill "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
}

key_shape() {
  local k="$1"
  if [ "${#k}" -eq 0 ]; then
    printf 'absent'
    return
  fi
  case "$k" in
    sk-*) printf 'sk- prefix, %d chars' "${#k}" ;;
    *) printf 'unexpected shape, %d chars' "${#k}" ;;
  esac
}
