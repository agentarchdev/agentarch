#!/usr/bin/env bash
#
# Manual inbound edge for the GitHub App webhook route.
#
# `start` builds cmd/control-plane from the working tree, forwards the cluster
# services the host process needs, reads the cluster Secret and starts the
# control plane behind the named Cloudflare tunnel. It is manual only: no
# launchd or always-on service is installed, and GitHub does not retry a
# delivery while the edge is stopped.
#
# State, logs, and the temporary runtime env file live outside the repository
# under ~/.agentarch/inbound-edge/ (0700; env file 0600 and removed before the
# process starts). Secrets are never printed, written to argv, or committed.
#
# Usage:
#   bash scripts/dev/inbound-edge.sh start
#   bash scripts/dev/inbound-edge.sh status
#   bash scripts/dev/inbound-edge.sh stop
#
# Environment overrides:
#   EDGE_PORT=18280                  tunnel-facing local control-plane port
#   INBOUND_EDGE_STATE_DIR=...       state root (default ~/.agentarch/inbound-edge)
#   CLOUDFLARED_CONFIG=...           tunnel config (default ~/.cloudflared/config.yml)
#   INBOUND_EDGE_TUNNEL=...          tunnel name; default from the config's tunnel:
#   INBOUND_EDGE_HOSTNAME=...        public hostname; default from the config
#                                    ingress hostname routed to EDGE_PORT
#   GITHUB_BOARD_LOGINS=...          platform board logins (default agentarch-board)
#   GRAFANA_URL=...                  trace link base; default forwarded Grafana
#   FACTORY_WORKSPACES=...           comma-separated routed workspaces; default
#                                    from ConfigMap agentarch-control-plane or
#                                    cluster pointer ConfigMaps (conflicts fail)
#   GIT_REPOSITORIES=...             workspace=owner/repo map; default from the
#                                    ConfigMap, then empty
#   LESSON_MODEL, LESSON_GATEWAY_URL, ALLOWED_IMAGE_REGISTRIES,
#   MCP_ALLOWED_HOSTS, POLICY_MAX_TIMEOUT_SECONDS, POLICY_MAX_BUDGET_USD
#                                    env overrides; default from the ConfigMap
#                                    or chart defaults
#   RUN_KEY_TTL=24h
#   RUN_STARTUP_TIMEOUT=360s

set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
STATE_DIR="${INBOUND_EDGE_STATE_DIR:-$HOME/.agentarch/inbound-edge}"
BIN_DIR="$STATE_DIR/bin"
PIDS_DIR="$STATE_DIR/pids"
LOGS_DIR="$STATE_DIR/logs"
ENV_FILE="$STATE_DIR/control-plane.env"
STATE_FILE="$STATE_DIR/state.env"
BIN_PATH="$BIN_DIR/control-plane"
CONTROL_LOG="$LOGS_DIR/control-plane.log"
BUILD_LOG="$LOGS_DIR/build-control-plane.log"
CLOUDFLARED_LOG="$LOGS_DIR/cloudflared.log"
CLOUDFLARED_CONFIG="${CLOUDFLARED_CONFIG:-$HOME/.cloudflared/config.yml}"
EDGE_PORT="${EDGE_PORT:-18280}"
EDGE_HOSTNAME_OVERRIDE="${INBOUND_EDGE_HOSTNAME:-}"
TUNNEL_NAME_OVERRIDE="${INBOUND_EDGE_TUNNEL:-}"
BOARD_LOGINS_VALUE="${GITHUB_BOARD_LOGINS:-agentarch-board}"
GRAFANA_URL_OVERRIDE="${GRAFANA_URL:-}"

# Caller environment overrides for platform settings. A set-but-empty value is
# an explicit override; FACTORY_WORKSPACES itself must not resolve empty.
FACTORY_WORKSPACES_FROM_ENV=0
FACTORY_WORKSPACES_ENV_VALUE=""
if [ "${FACTORY_WORKSPACES+x}" = x ]; then
  FACTORY_WORKSPACES_FROM_ENV=1
  FACTORY_WORKSPACES_ENV_VALUE="$FACTORY_WORKSPACES"
fi
GIT_REPOSITORIES_FROM_ENV=0
GIT_REPOSITORIES_ENV_VALUE=""
if [ "${GIT_REPOSITORIES+x}" = x ]; then
  GIT_REPOSITORIES_FROM_ENV=1
  GIT_REPOSITORIES_ENV_VALUE="$GIT_REPOSITORIES"
fi
LESSON_MODEL_FROM_ENV=0
LESSON_MODEL_ENV_VALUE=""
if [ "${LESSON_MODEL+x}" = x ]; then
  LESSON_MODEL_FROM_ENV=1
  LESSON_MODEL_ENV_VALUE="$LESSON_MODEL"
fi
LESSON_GATEWAY_URL_FROM_ENV=0
LESSON_GATEWAY_URL_ENV_VALUE=""
if [ "${LESSON_GATEWAY_URL+x}" = x ]; then
  LESSON_GATEWAY_URL_FROM_ENV=1
  LESSON_GATEWAY_URL_ENV_VALUE="$LESSON_GATEWAY_URL"
fi
ALLOWED_IMAGE_REGISTRIES_FROM_ENV=0
ALLOWED_IMAGE_REGISTRIES_ENV_VALUE=""
if [ "${ALLOWED_IMAGE_REGISTRIES+x}" = x ]; then
  ALLOWED_IMAGE_REGISTRIES_FROM_ENV=1
  ALLOWED_IMAGE_REGISTRIES_ENV_VALUE="$ALLOWED_IMAGE_REGISTRIES"
fi
MCP_ALLOWED_HOSTS_FROM_ENV=0
MCP_ALLOWED_HOSTS_ENV_VALUE=""
if [ "${MCP_ALLOWED_HOSTS+x}" = x ]; then
  MCP_ALLOWED_HOSTS_FROM_ENV=1
  MCP_ALLOWED_HOSTS_ENV_VALUE="$MCP_ALLOWED_HOSTS"
fi
POLICY_MAX_TIMEOUT_SECONDS_FROM_ENV=0
POLICY_MAX_TIMEOUT_SECONDS_ENV_VALUE=""
if [ "${POLICY_MAX_TIMEOUT_SECONDS+x}" = x ]; then
  POLICY_MAX_TIMEOUT_SECONDS_FROM_ENV=1
  POLICY_MAX_TIMEOUT_SECONDS_ENV_VALUE="$POLICY_MAX_TIMEOUT_SECONDS"
fi
POLICY_MAX_BUDGET_USD_FROM_ENV=0
POLICY_MAX_BUDGET_USD_ENV_VALUE=""
if [ "${POLICY_MAX_BUDGET_USD+x}" = x ]; then
  POLICY_MAX_BUDGET_USD_FROM_ENV=1
  POLICY_MAX_BUDGET_USD_ENV_VALUE="$POLICY_MAX_BUDGET_USD"
fi

CONTROL_PLANE_CONFIGMAP_PRESENT=0
CONTROL_PLANE_CONFIGMAP_JSON=""

usage() {
  awk 'NR > 1 { if ($0 ~ /^#/) { sub(/^# ?/, ""); print } else if ($0 != "") { exit } }' "$0"
}

die() {
  printf 'inbound-edge: %s\n' "$*" >&2
  exit 1
}

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || die "$1 is not on PATH"
}

pid_from_file() {
  local file="$1" pid
  [ -f "$file" ] || return 1
  pid=$(tr -d '[:space:]' <"$file" 2>/dev/null || true)
  case "$pid" in
    ''|*[!0-9]*) return 1 ;;
  esac
  printf '%s' "$pid"
}

pid_is_ours() {
  local pid="$1" marker="${2:-}" cmd
  kill -0 "$pid" 2>/dev/null || return 1
  if [ -n "$marker" ]; then
    cmd=$(ps -p "$pid" -o command= 2>/dev/null || true)
    case "$cmd" in
      *"$marker"*) ;;
      *) return 1 ;;
    esac
  fi
  return 0
}

pid_file_running() {
  local file="$1" marker="${2:-}" pid
  pid=$(pid_from_file "$file") || return 1
  pid_is_ours "$pid" "$marker"
}

stop_pid_file() {
  local file="$1" marker="${2:-}" wait_tenths="${3:-20}" pid cmd i=0
  [ -f "$file" ] || return 0
  pid=$(pid_from_file "$file" || true)
  rm -f "$file" 2>/dev/null || true
  [ -n "$pid" ] || return 0
  kill -0 "$pid" 2>/dev/null || return 0
  if [ -n "$marker" ]; then
    cmd=$(ps -p "$pid" -o command= 2>/dev/null || true)
    case "$cmd" in
      *"$marker"*) ;;
      *) return 0 ;;
    esac
  fi
  kill "$pid" 2>/dev/null || true
  while [ "$i" -lt "$wait_tenths" ]; do
    kill -0 "$pid" 2>/dev/null || return 0
    sleep 0.1
    i=$((i + 1))
  done
  kill -9 "$pid" 2>/dev/null || true
  return 0
}

stop_all_processes() {
  stop_pid_file "$PIDS_DIR/cloudflared.pid" "$CLOUDFLARED_CONFIG" 50
  # The control plane drains HTTP and Temporal for up to 10 seconds; allow 15
  # seconds before escalating so a normal stop does not truncate shutdown.
  stop_pid_file "$PIDS_DIR/control-plane.pid" "$BIN_PATH" 150
  stop_pid_file "$PIDS_DIR/litellm.pid" "svc/litellm"
  stop_pid_file "$PIDS_DIR/temporal.pid" "svc/temporal-frontend"
  stop_pid_file "$PIDS_DIR/tempo.pid" "svc/tempo"
  stop_pid_file "$PIDS_DIR/postgres.pid" "svc/agentarch-postgresql"
  stop_pid_file "$PIDS_DIR/gateway.pid" "svc/agentgateway"
  stop_pid_file "$PIDS_DIR/grafana.pid" "svc/agentarch-observability-grafana"
  rm -f "$ENV_FILE" "$STATE_FILE"
}

port_open() {
  python3 - "$1" <<'PY'
import socket, sys
sock = socket.socket()
sock.settimeout(0.5)
try:
    rc = sock.connect_ex(("127.0.0.1", int(sys.argv[1])))
finally:
    sock.close()
raise SystemExit(0 if rc == 0 else 1)
PY
}

port_available() {
  python3 - "$1" <<'PY'
import socket, sys
sock = socket.socket()
try:
    sock.bind(("127.0.0.1", int(sys.argv[1])))
except OSError:
    raise SystemExit(1)
finally:
    sock.close()
raise SystemExit(0)
PY
}

allocate_ports() {
  python3 - "$EDGE_PORT" <<'PY'
import socket, sys
edge = int(sys.argv[1])
socks = []
ports = []
try:
    while len(ports) < 6:
        sock = socket.socket()
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
        if port == edge or port in ports:
            sock.close()
            continue
        socks.append(sock)
        ports.append(port)
    sys.stdout.write(" ".join(str(port) for port in ports) + "\n")
finally:
    for sock in socks:
        sock.close()
PY
}

localize_db_url() {
  local port="$1"
  python3 -c '
import sys
port = sys.argv[1]
url = sys.stdin.read()
scheme, sep, rest = url.partition("://")
if not sep or scheme not in ("postgres", "postgresql") or "/" not in rest:
    raise SystemExit("invalid postgres URL")
authority, path = rest.split("/", 1)
userinfo, at, _ = authority.rpartition("@")
host = "127.0.0.1:" + port
if at:
    host = userinfo + "@" + host
print(scheme + "://" + host + "/" + path)
' "$port"
}

kget_secret() {
  local ns="$1" name="$2" key="$3"
  kubectl -n "$ns" get secret "$name" -o "jsonpath={.data.$key}" 2>/dev/null |
    python3 -c '
import base64, sys
raw = sys.stdin.read().strip()
sys.stdout.write(base64.b64decode(raw).decode() if raw else "")
' || true
}

load_secret() {
  local key="$1" value
  value=$(kget_secret control-plane agentarch-control-plane "$key" || true)
  [ -n "$value" ] || return 1
  printf '%s' "$value"
}

load_control_plane_configmap() {
  local raw
  if ! raw=$(kubectl -n control-plane get configmap agentarch-control-plane -o json --ignore-not-found 2>/dev/null); then
    die "could not read ConfigMap control-plane/agentarch-control-plane"
  fi
  if [ -n "$raw" ]; then
    CONTROL_PLANE_CONFIGMAP_PRESENT=1
    CONTROL_PLANE_CONFIGMAP_JSON="$raw"
  else
    CONTROL_PLANE_CONFIGMAP_PRESENT=0
    CONTROL_PLANE_CONFIGMAP_JSON=""
  fi
}

configmap_value() {
  local key="$1"
  [ "$CONTROL_PLANE_CONFIGMAP_PRESENT" = "1" ] || return 0
  printf '%s' "$CONTROL_PLANE_CONFIGMAP_JSON" | python3 -c '
import json, sys
cm = json.load(sys.stdin)
data = cm.get("data") or {}
value = data.get(sys.argv[1], "")
sys.stdout.write("" if value is None else str(value))
' "$key"
}

# resolve_platform_setting applies caller env override > control-plane
# ConfigMap value > chart default. A set-but-empty caller value is explicit.
resolve_platform_setting() {
  local env_set="$1" env_value="$2" cm_key="$3" default_value="$4" cm_value=""
  if [ "$env_set" = "1" ]; then
    printf '%s' "$env_value"
    return 0
  fi
  if [ "$CONTROL_PLANE_CONFIGMAP_PRESENT" = "1" ]; then
    cm_value=$(configmap_value "$cm_key")
    if [ -n "$cm_value" ]; then
      printf '%s' "$cm_value"
      return 0
    fi
  fi
  printf '%s' "$default_value"
}

# resolve_workspaces selects the workspaces the child control plane loads its
# board routes from. Without an explicit override or ConfigMap value it derives
# them from cluster pointer ConfigMaps, then rejects duplicates and zero routes
# so the edge never starts silently unable to route board deliveries.
resolve_workspaces() {
  local mode candidate source resolution
  if [ "$FACTORY_WORKSPACES_FROM_ENV" = "1" ]; then
    mode="list"
    candidate="$FACTORY_WORKSPACES_ENV_VALUE"
    source="environment override"
  else
    candidate=""
    if [ "$CONTROL_PLANE_CONFIGMAP_PRESENT" = "1" ]; then
      candidate=$(configmap_value FACTORY_WORKSPACES)
    fi
    if [ -n "$candidate" ]; then
      mode="list"
      source="ConfigMap control-plane/agentarch-control-plane"
    else
      mode="pointers"
      candidate=""
      source="cluster pointer ConfigMaps"
    fi
  fi

  if ! resolution=$(python3 - "$mode" "$candidate" <<'PY'
import json, subprocess, sys

mode = sys.argv[1]
raw = sys.argv[2]


def fail(message):
    sys.stderr.write("inbound-edge: " + message + "\n")
    raise SystemExit(1)


def kube(*args):
    proc = subprocess.run(
        ["kubectl", "-n", "control-plane", *args, "-o", "json"],
        capture_output=True, text=True,
    )
    if proc.returncode != 0:
        detail = proc.stderr.strip() or proc.stdout.strip()
        fail("kubectl " + " ".join(args) + " failed: " + detail)
    try:
        return json.loads(proc.stdout)
    except Exception as exc:
        fail("could not parse kubectl output for " + " ".join(args) + ": " + str(exc))


def pointer_workspaces():
    listing = kube("get", "configmaps", "-l", "agentarch/factory=pointer")
    pointers = {}
    for item in listing.get("items", []):
        meta = item.get("metadata") or {}
        labels = meta.get("labels") or {}
        workspace = (labels.get("agentarch/factory.workspace") or "").strip()
        if not workspace:
            fail("pointer ConfigMap %s has no agentarch/factory.workspace label" % meta.get("name", "?"))
        if workspace in pointers:
            fail("multiple pointer ConfigMaps name workspace %s" % workspace)
        pointers[workspace] = item
    return pointers


def parse_list(value):
    if value.strip() == "":
        fail("FACTORY_WORKSPACES is empty; set one or more workspace names (for example FACTORY_WORKSPACES=agentarch-live)")
    names = []
    for part in value.split(","):
        name = part.strip()
        if not name:
            fail("FACTORY_WORKSPACES %r contains an empty entry" % value)
        if any(ch.isspace() for ch in name):
            fail("FACTORY_WORKSPACES workspace %r contains whitespace" % name)
        if name not in names:
            names.append(name)
    return names


pointers = pointer_workspaces()
if mode == "pointers":
    names = sorted(pointers)
    if not names:
        fail("no factory pointer ConfigMaps found in namespace control-plane (label agentarch/factory=pointer); publish a workspace and set FACTORY_WORKSPACES=<workspace>")
else:
    names = parse_list(raw)
    missing = [name for name in names if name not in pointers]
    if missing:
        available = ", ".join(sorted(pointers)) or "(none)"
        fail("FACTORY_WORKSPACES names workspace(s) %s with no factory pointer ConfigMap in namespace control-plane; available pointer workspaces: %s" % (", ".join(missing), available))

owners = {}
routes = []
unrouted = []
for name in names:
    pointer = pointers[name]
    data = pointer.get("data") or {}
    current = (data.get("current") or "").strip()
    if not current:
        fail("pointer ConfigMap for workspace %s has no current snapshot" % name)
    snapshot = kube("get", "configmap", current)
    sdata = snapshot.get("data") or {}
    raw_factory = sdata.get("factory") or ""
    if not str(raw_factory).strip():
        fail("snapshot %s for workspace %s has no factory data" % (current, name))
    try:
        factory = json.loads(raw_factory)
    except Exception as exc:
        fail("snapshot %s for workspace %s has invalid factory JSON: %s" % (current, name, exc))
    board = factory.get("board") or {}
    provider = str(board.get("provider") or "").strip()
    project = str(board.get("project_number") or "").strip()
    squad = sdata.get("squad")
    has_squad = bool(str(squad).strip()) if squad is not None else False
    if provider and project and has_squad:
        key = (provider, project)
        if key in owners and owners[key] != name:
            fail(
                "selected workspaces %s and %s both claim %s project %s; one board belongs to one workspace. "
                "Old or scratch pointer ConfigMaps can conflict; set FACTORY_WORKSPACES=<workspace> explicitly "
                "(for example FACTORY_WORKSPACES=agentarch-live)" % (owners[key], name, provider, project)
            )
        owners[key] = name
        routes.append("%s -> %s project %s" % (name, provider, project))
    else:
        unrouted.append(name)

if not routes:
    fail(
        "selected workspaces %s have no board route (a current snapshot with a board mapping and a squad is required); "
        "board deliveries would be silently unrouted. Set FACTORY_WORKSPACES to a routed workspace "
        "(for example FACTORY_WORKSPACES=agentarch-live)" % ", ".join(names)
    )
if unrouted:
    sys.stderr.write(
        "inbound-edge: note: selected workspace(s) %s have no board route and will not receive board deliveries\n"
        % ", ".join(unrouted)
    )
sys.stdout.write(",".join(names) + "\n")
sys.stdout.write("; ".join(routes) + "\n")
sys.stdout.write(str(len(names)) + "\n")
PY
  ); then
    return 1
  fi

  WORKSPACES_CSV=$(printf '%s\n' "$resolution" | sed -n '1p')
  ROUTE_SUMMARY=$(printf '%s\n' "$resolution" | sed -n '2p')
  WORKSPACE_COUNT=$(printf '%s\n' "$resolution" | sed -n '3p')
  WORKSPACE_SOURCE="$source"
  [ -n "$WORKSPACES_CSV" ] || die "workspace resolution returned no workspaces"
}

forward_ready() {
  local name="$1" port="$2"
  case "$name" in
    litellm) curl -fsS --max-time 3 -o /dev/null "http://127.0.0.1:$port/health/readiness" 2>/dev/null ;;
    temporal | postgres) port_open "$port" ;;
    tempo) curl -fsS --max-time 3 -o /dev/null "http://127.0.0.1:$port/ready" 2>/dev/null ;;
    gateway) curl -sS --max-time 3 -o /dev/null "http://127.0.0.1:$port/v1/models" 2>/dev/null ;;
    grafana) curl -fsS --max-time 3 -o /dev/null "http://127.0.0.1:$port/api/health" 2>/dev/null ;;
    *) port_open "$port" ;;
  esac
}

wait_for_http() {
  local url="$1" timeout="$2" pidfile="${3:-}" marker="${4:-}"
  local deadline=$(( $(date +%s) + timeout ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    if curl -fsS --max-time 5 -o /dev/null "$url" 2>/dev/null; then
      return 0
    fi
    if [ -n "$pidfile" ] && ! pid_file_running "$pidfile" "$marker"; then
      return 1
    fi
    sleep 1
  done
  return 1
}

start_forward() {
  local name="$1" ns="$2" svc="$3" local_port="$4" remote_port="$5"
  local marker="svc/$svc"
  local log="$LOGS_DIR/${name}-forward.log"
  local pidfile="$PIDS_DIR/${name}.pid"
  kubectl -n "$ns" port-forward --address 127.0.0.1 "svc/$svc" "$local_port:$remote_port" >"$log" 2>&1 &
  local pid=$!
  printf '%s\n' "$pid" >"$pidfile"
  local deadline=$(( $(date +%s) + 30 ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    if forward_ready "$name" "$local_port"; then
      return 0
    fi
    if ! pid_file_running "$pidfile" "$marker"; then
      break
    fi
    sleep 1
  done
  printf 'inbound-edge: port-forward %s did not become ready on 127.0.0.1:%s; see %s\n' \
    "$name" "$local_port" "$log" >&2
  return 1
}

resolve_tunnel_config() {
  [ -f "$CLOUDFLARED_CONFIG" ] || die "cloudflared config not found at $CLOUDFLARED_CONFIG; create a named tunnel config or set CLOUDFLARED_CONFIG"
  [ -r "$CLOUDFLARED_CONFIG" ] || die "cloudflared config is not readable: $CLOUDFLARED_CONFIG"
  local parsed config_tunnel config_hostname config_first_host
  parsed=$(python3 - "$CLOUDFLARED_CONFIG" "$EDGE_PORT" <<'PY'
import re, sys
path, port = sys.argv[1], sys.argv[2]

def clean(value):
    value = re.sub(r"\s+#.*$", "", value).strip()
    if len(value) >= 2 and value[0] == value[-1] and value[0] in "\"'":
        value = value[1:-1]
    return value.strip()

tunnel = ""
host_for_port = ""
first_host = ""
current_host = None
with open(path, encoding="utf-8") as handle:
    for raw in handle:
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        if line.startswith("- "):
            line = line[2:].strip()
        match = re.match(r"tunnel\s*:\s*(.*)$", line)
        if match and not tunnel:
            tunnel = clean(match.group(1))
            continue
        match = re.match(r"hostname\s*:\s*(.*)$", line)
        if match:
            current_host = clean(match.group(1))
            if current_host and not first_host:
                first_host = current_host
            continue
        match = re.match(r"service\s*:\s*(.*)$", line)
        if match and current_host:
            service = clean(match.group(1))
            if re.search(r"(?::|/|^)" + re.escape(port) + r"(?:/|$)", service) and not host_for_port:
                host_for_port = current_host
            current_host = None
sys.stdout.write(tunnel + "\n" + host_for_port + "\n" + first_host + "\n")
PY
) || die "could not parse cloudflared config: $CLOUDFLARED_CONFIG"
  config_tunnel=$(printf '%s\n' "$parsed" | sed -n '1p')
  config_hostname=$(printf '%s\n' "$parsed" | sed -n '2p')
  config_first_host=$(printf '%s\n' "$parsed" | sed -n '3p')

  if [ -n "$TUNNEL_NAME_OVERRIDE" ]; then
    TUNNEL_NAME="$TUNNEL_NAME_OVERRIDE"
  else
    TUNNEL_NAME="$config_tunnel"
  fi
  [ -n "$TUNNEL_NAME" ] || die "no tunnel name in $CLOUDFLARED_CONFIG; set INBOUND_EDGE_TUNNEL or add tunnel: to the config"

  if [ -n "$EDGE_HOSTNAME_OVERRIDE" ]; then
    EDGE_HOSTNAME="$EDGE_HOSTNAME_OVERRIDE"
  else
    EDGE_HOSTNAME="$config_hostname"
  fi
  if [ -z "$EDGE_HOSTNAME" ]; then
    if [ -n "$config_first_host" ]; then
      die "cloudflared config has ingress hostname $config_first_host but no service routed to 127.0.0.1:$EDGE_PORT; update the config or set EDGE_PORT to the configured port"
    fi
    die "no ingress hostname in $CLOUDFLARED_CONFIG; set INBOUND_EDGE_HOSTNAME or update the config"
  fi
  EDGE_HOSTNAME="${EDGE_HOSTNAME#https://}"
  EDGE_HOSTNAME="${EDGE_HOSTNAME%/}"
  case "$EDGE_HOSTNAME" in
    ''|*[!A-Za-z0-9.-]*) die "invalid edge hostname: $EDGE_HOSTNAME" ;;
  esac
}

write_state() {
  umask 077
  {
    printf 'EDGE_PORT=%q\n' "$EDGE_PORT"
    printf 'EDGE_HOSTNAME=%q\n' "$EDGE_HOSTNAME"
    printf 'CLOUDFLARED_CONFIG=%q\n' "$CLOUDFLARED_CONFIG"
    printf 'TUNNEL_NAME=%q\n' "$TUNNEL_NAME"
    printf 'LITELLM_PORT=%q\n' "$LITELLM_PORT"
    printf 'TEMPORAL_PORT=%q\n' "$TEMPORAL_PORT"
    printf 'TEMPO_PORT=%q\n' "$TEMPO_PORT"
    printf 'POSTGRES_PORT=%q\n' "$POSTGRES_PORT"
    printf 'GATEWAY_PORT=%q\n' "$GATEWAY_PORT"
    printf 'GRAFANA_PORT=%q\n' "${GRAFANA_PORT_VALUE:-}"
    printf 'GRAFANA_URL=%q\n' "${GRAFANA_URL_VALUE:-}"
    printf 'FACTORY_WORKSPACES=%q\n' "$WORKSPACES_CSV"
    printf 'WORKSPACE_COUNT=%q\n' "$WORKSPACE_COUNT"
    printf 'WORKSPACE_SOURCE=%q\n' "$WORKSPACE_SOURCE"
    printf 'BOARD_ROUTES=%q\n' "$ROUTE_SUMMARY"
    printf 'PLATFORM_CONFIG_SOURCE=%q\n' "$PLATFORM_CONFIG_SOURCE"
  } >"$STATE_FILE"
  chmod 600 "$STATE_FILE"
}

write_control_plane_env() {
  umask 077
  {
    printf 'PORT=%q\n' "$EDGE_PORT"
    printf 'LITELLM_MASTER_KEY=%q\n' "$LITELLM_MASTER_KEY"
    printf 'INTERNAL_SERVICE_TOKEN=%q\n' "$INTERNAL_TOKEN"
    printf 'CONTROL_PLANE_DEV_AUTH_TOKEN=%q\n' "$DEV_TOKEN"
    printf 'RUNTIME_MODE=%q\n' sandbox
    printf 'LITELLM_URL=%q\n' "$LITELLM_URL"
    printf 'GRAFANA_URL=%q\n' "${GRAFANA_URL_VALUE:-}"
    printf 'TEMPORAL_HOSTPORT=%q\n' "$TEMPORAL_HOSTPORT"
    printf 'TEMPORAL_NAMESPACE=%q\n' default
    printf 'TEMPORAL_TASK_QUEUE=%q\n' agentarch-runs
    printf 'WORKFLOW_WORKER=%q\n' true
    printf 'RUN_KEY_TTL=%q\n' "${RUN_KEY_TTL:-24h}"
    printf 'RUN_STARTUP_TIMEOUT=%q\n' "${RUN_STARTUP_TIMEOUT:-360s}"
    printf 'SANDBOX_NAMESPACE=%q\n' control-plane
    printf 'SANDBOX_TEMPLATE=%q\n' agent-run
    printf 'GATEWAY_URL=%q\n' "http://127.0.0.1:$GATEWAY_PORT/v1"
    printf 'RUN_GATEWAY_URL=%q\n' 'http://agentgateway.agentgateway-system.svc/v1'
    printf 'AGENT_OTEL_EXPORTER_OTLP_ENDPOINT=%q\n' 'http://agentarch-otel-collector.control-plane.svc:4318'
    printf 'OTEL_EXPORTER_OTLP_ENDPOINT=%q\n' 'http://agentarch-otel-collector.control-plane.svc:4317'
    printf 'TELEMETRY_ALLOW_UNSCRUBBED=%q\n' false
    printf 'BOARD_PROVIDER=%q\n' github
    printf 'BOARD_API_URL=%q\n' https://api.github.com
    printf 'GITHUB_WEBHOOK_SECRET=%q\n' "$WEBHOOK_SECRET"
    printf 'GITHUB_PULL_WEBHOOK_SECRET=%q\n' "$PULL_WEBHOOK_SECRET"
    printf 'GITHUB_BOARD_LOGINS=%q\n' "$BOARD_LOGINS_VALUE"
    printf 'FACTORY_WORKSPACES=%q\n' "$WORKSPACES_CSV"
    printf 'GIT_REPOSITORIES=%q\n' "$PLATFORM_GIT_REPOSITORIES"
    printf 'LESSON_MODEL=%q\n' "$PLATFORM_LESSON_MODEL"
    printf 'LESSON_GATEWAY_URL=%q\n' "$PLATFORM_LESSON_GATEWAY_URL"
    printf 'ALLOWED_IMAGE_REGISTRIES=%q\n' "$PLATFORM_ALLOWED_IMAGE_REGISTRIES"
    printf 'MCP_ALLOWED_HOSTS=%q\n' "$PLATFORM_MCP_ALLOWED_HOSTS"
    printf 'POLICY_MAX_TIMEOUT_SECONDS=%q\n' "$PLATFORM_POLICY_MAX_TIMEOUT_SECONDS"
    printf 'POLICY_MAX_BUDGET_USD=%q\n' "$PLATFORM_POLICY_MAX_BUDGET_USD"
    printf 'DATABASE_URL=%q\n' "$DATABASE_LOCAL_URL"
    printf 'DATABASE_RUNTIME_ROLE=%q\n' agentarch_runtime
  } >"$ENV_FILE"
  chmod 600 "$ENV_FILE"
}

ensure_not_running() {
  local label="$1" file="$2" marker="$3"
  if pid_file_running "$file" "$marker"; then
    die "inbound edge is already running ($label pid $(pid_from_file "$file")); run '$0 stop' first"
  fi
  rm -f "$file"
}

cleanup_failed_start() {
  local rc=$?
  trap - EXIT
  if [ "$rc" -ne 0 ]; then
    printf 'inbound-edge: start failed; stopping processes started by this run\n' >&2
    stop_all_processes >/dev/null 2>&1 || true
  fi
  exit "$rc"
}

start_edge() {
  local WORKSPACES_CSV ROUTE_SUMMARY WORKSPACE_COUNT WORKSPACE_SOURCE PLATFORM_CONFIG_SOURCE
  local PLATFORM_GIT_REPOSITORIES PLATFORM_LESSON_MODEL PLATFORM_LESSON_GATEWAY_URL
  local PLATFORM_ALLOWED_IMAGE_REGISTRIES PLATFORM_MCP_ALLOWED_HOSTS
  local PLATFORM_POLICY_MAX_TIMEOUT_SECONDS PLATFORM_POLICY_MAX_BUDGET_USD
  require_cmd kubectl
  require_cmd curl
  require_cmd go
  require_cmd python3
  require_cmd cloudflared
  case "$EDGE_PORT" in
    ''|*[!0-9]*) die "invalid EDGE_PORT: $EDGE_PORT (must be 1-65535)" ;;
  esac
  if [ "$EDGE_PORT" -lt 1 ] || [ "$EDGE_PORT" -gt 65535 ]; then
    die "invalid EDGE_PORT: $EDGE_PORT (must be 1-65535)"
  fi
  kubectl cluster-info >/dev/null 2>&1 || die "kubectl cannot reach a cluster"
  resolve_tunnel_config
  port_available "$EDGE_PORT" || die "EDGE_PORT $EDGE_PORT is already in use; stop the process on it or chose another EDGE_PORT"
  ensure_not_running "cloudflared" "$PIDS_DIR/cloudflared.pid" "$CLOUDFLARED_CONFIG"
  ensure_not_running "control plane" "$PIDS_DIR/control-plane.pid" "$BIN_PATH"
  ensure_not_running "litellm forward" "$PIDS_DIR/litellm.pid" "svc/litellm"
  ensure_not_running "temporal forward" "$PIDS_DIR/temporal.pid" "svc/temporal-frontend"
  ensure_not_running "tempo forward" "$PIDS_DIR/tempo.pid" "svc/tempo"
  ensure_not_running "postgres forward" "$PIDS_DIR/postgres.pid" "svc/agentarch-postgresql"
  ensure_not_running "gateway forward" "$PIDS_DIR/gateway.pid" "svc/agentgateway"
  ensure_not_running "grafana forward" "$PIDS_DIR/grafana.pid" "svc/agentarch-observability-grafana"

  load_control_plane_configmap
  resolve_workspaces || exit 1

  umask 077
  mkdir -p "$BIN_DIR" "$PIDS_DIR" "$LOGS_DIR"
  chmod 700 "$STATE_DIR" "$BIN_DIR" "$PIDS_DIR" "$LOGS_DIR"
  rm -f "$ENV_FILE" "$STATE_FILE"

  local ports
  ports=$(allocate_ports) || die "could not allocate local ports"
  read -r LITELLM_PORT TEMPORAL_PORT TEMPO_PORT POSTGRES_PORT GATEWAY_PORT GRAFANA_PORT <<<"$ports"

  local WEBHOOK_SECRET PULL_WEBHOOK_SECRET DEV_TOKEN INTERNAL_TOKEN LITELLM_MASTER_KEY
  local MIGRATION_SECRET_URL RUNTIME_SECRET_URL DATABASE_LOCAL_URL
  local LITELLM_URL TEMPORAL_HOSTPORT
  local GRAFANA_URL_VALUE="" GRAFANA_PORT_VALUE="" GRAFANA_FORWARD=0

  DEV_TOKEN=$(load_secret devAuthToken) ||
    die "Secret control-plane/agentarch-control-plane is missing required key devAuthToken"
  INTERNAL_TOKEN=$(load_secret internalToken) ||
    die "Secret control-plane/agentarch-control-plane is missing required key internalToken"
  LITELLM_MASTER_KEY=$(load_secret litellmMasterKey) ||
    die "Secret control-plane/agentarch-control-plane is missing required key litellmMasterKey"
  MIGRATION_SECRET_URL=$(load_secret migrationDatabaseUrl) ||
    die "Secret control-plane/agentarch-control-plane is missing required key migrationDatabaseUrl"
  RUNTIME_SECRET_URL=$(load_secret databaseUrl) ||
    die "Secret control-plane/agentarch-control-plane is missing required key databaseUrl"
  WEBHOOK_SECRET=$(load_secret githubWebhookSecret) ||
    die "Secret control-plane/agentarch-control-plane is missing required key githubWebhookSecret (the unified route cannot verify deliveries)"
  PULL_WEBHOOK_SECRET=$(kget_secret control-plane agentarch-control-plane githubPullWebhookSecret || true)
  if [ -z "$PULL_WEBHOOK_SECRET" ]; then
    printf 'inbound-edge: note: Secret key githubPullWebhookSecret is absent; the dedicated /v1/hooks/github/pull route will answer 503\n' >&2
  fi
  printf '%s' "$MIGRATION_SECRET_URL" | localize_db_url "$POSTGRES_PORT" >/dev/null ||
    die "migrationDatabaseUrl is not a valid postgres URL"
  unset MIGRATION_SECRET_URL
  DATABASE_LOCAL_URL=$(printf '%s' "$RUNTIME_SECRET_URL" | localize_db_url "$POSTGRES_PORT") ||
    die "databaseUrl is not a valid postgres URL"
  unset RUNTIME_SECRET_URL

  LITELLM_URL="http://127.0.0.1:$LITELLM_PORT"
  TEMPORAL_HOSTPORT="127.0.0.1:$TEMPORAL_PORT"
  if [ -n "$GRAFANA_URL_OVERRIDE" ]; then
    GRAFANA_URL_VALUE="${GRAFANA_URL_OVERRIDE%/}"
  elif kubectl -n observability get svc agentarch-observability-grafana >/dev/null 2>&1; then
    GRAFANA_FORWARD=1
    GRAFANA_PORT_VALUE="$GRAFANA_PORT"
    GRAFANA_URL_VALUE="http://127.0.0.1:$GRAFANA_PORT"
  else
    GRAFANA_URL_VALUE=$(configmap_value GRAFANA_URL)
    GRAFANA_URL_VALUE="${GRAFANA_URL_VALUE%/}"
  fi

  PLATFORM_GIT_REPOSITORIES=$(resolve_platform_setting "$GIT_REPOSITORIES_FROM_ENV" "$GIT_REPOSITORIES_ENV_VALUE" GIT_REPOSITORIES "")
  PLATFORM_LESSON_MODEL=$(resolve_platform_setting "$LESSON_MODEL_FROM_ENV" "$LESSON_MODEL_ENV_VALUE" LESSON_MODEL deepseek-flash)
  PLATFORM_LESSON_GATEWAY_URL=$(resolve_platform_setting "$LESSON_GATEWAY_URL_FROM_ENV" "$LESSON_GATEWAY_URL_ENV_VALUE" LESSON_GATEWAY_URL "")
  PLATFORM_ALLOWED_IMAGE_REGISTRIES=$(resolve_platform_setting "$ALLOWED_IMAGE_REGISTRIES_FROM_ENV" "$ALLOWED_IMAGE_REGISTRIES_ENV_VALUE" ALLOWED_IMAGE_REGISTRIES "")
  PLATFORM_MCP_ALLOWED_HOSTS=$(resolve_platform_setting "$MCP_ALLOWED_HOSTS_FROM_ENV" "$MCP_ALLOWED_HOSTS_ENV_VALUE" MCP_ALLOWED_HOSTS "")
  PLATFORM_POLICY_MAX_TIMEOUT_SECONDS=$(resolve_platform_setting "$POLICY_MAX_TIMEOUT_SECONDS_FROM_ENV" "$POLICY_MAX_TIMEOUT_SECONDS_ENV_VALUE" POLICY_MAX_TIMEOUT_SECONDS 86400)
  PLATFORM_POLICY_MAX_BUDGET_USD=$(resolve_platform_setting "$POLICY_MAX_BUDGET_USD_FROM_ENV" "$POLICY_MAX_BUDGET_USD_ENV_VALUE" POLICY_MAX_BUDGET_USD 50)
  if [ "$CONTROL_PLANE_CONFIGMAP_PRESENT" = "1" ]; then
    PLATFORM_CONFIG_SOURCE="ConfigMap control-plane/agentarch-control-plane with environment overrides"
  else
    PLATFORM_CONFIG_SOURCE="chart defaults with environment overrides"
  fi

  trap cleanup_failed_start EXIT
  (cd "$ROOT" && go build -o "$BIN_PATH" ./cmd/control-plane) >"$BUILD_LOG" 2>&1 || {
    printf 'inbound-edge: go build ./cmd/control-plane failed; see %s\n' "$BUILD_LOG" >&2
    tail -n 20 "$BUILD_LOG" >&2 || true
    exit 1
  }

  start_forward litellm control-plane litellm "$LITELLM_PORT" 4000 || exit 1
  start_forward temporal control-plane temporal-frontend "$TEMPORAL_PORT" 7233 || exit 1
  start_forward tempo control-plane tempo "$TEMPO_PORT" 3200 || exit 1
  start_forward postgres control-plane agentarch-postgresql "$POSTGRES_PORT" 5432 || exit 1
  start_forward gateway agentgateway-system agentgateway "$GATEWAY_PORT" 80 || exit 1
  if [ "$GRAFANA_FORWARD" = "1" ]; then
    start_forward grafana observability agentarch-observability-grafana "$GRAFANA_PORT" 80 || exit 1
  fi

  write_control_plane_env
  ( set -a; . "$ENV_FILE"; set +a; rm -f "$ENV_FILE"; \
    unset FACTORY_SOURCE_DIR; \
    exec "$BIN_PATH" ) >"$CONTROL_LOG" 2>&1 &
  local cp_pid=$!
  printf '%s\n' "$cp_pid" >"$PIDS_DIR/control-plane.pid"
  unset DEV_TOKEN INTERNAL_TOKEN LITELLM_MASTER_KEY WEBHOOK_SECRET PULL_WEBHOOK_SECRET DATABASE_LOCAL_URL

  if ! wait_for_http "http://127.0.0.1:$EDGE_PORT/healthz" 30 "$PIDS_DIR/control-plane.pid" "$BIN_PATH"; then
    die "control plane did not answer /healthz on :$EDGE_PORT; see $CONTROL_LOG"
  fi

  write_state
  cloudflared tunnel --config "$CLOUDFLARED_CONFIG" run "$TUNNEL_NAME" >"$CLOUDFLARED_LOG" 2>&1 &
  local cf_pid=$!
  printf '%s\n' "$cf_pid" >"$PIDS_DIR/cloudflared.pid"
  if ! wait_for_http "https://$EDGE_HOSTNAME/healthz" 180 "$PIDS_DIR/cloudflared.pid" "$CLOUDFLARED_CONFIG"; then
    die "public health check https://$EDGE_HOSTNAME/healthz did not become healthy; see $CLOUDFLARED_LOG"
  fi
  trap - EXIT
  printf 'inbound edge started\n'
  printf '  local:  http://127.0.0.1:%s/healthz\n' "$EDGE_PORT"
  printf '  public: https://%s/healthz\n' "$EDGE_HOSTNAME"
  printf '  workspaces: %s (%s; source: %s)\n' "$WORKSPACES_CSV" "$WORKSPACE_COUNT" "$WORKSPACE_SOURCE"
  printf '  board routes: %s\n' "$ROUTE_SUMMARY"
  printf '  platform config: %s\n' "$PLATFORM_CONFIG_SOURCE"
  printf '  state:  %s\n' "$STATE_DIR"
  printf '  logs:   %s\n' "$LOGS_DIR"
  printf 'Stop it with: bash %s stop\n' "$0"
}

stop_edge() {
  local had_state=0
  if [ -f "$STATE_FILE" ]; then
    # The state file carries only non-secret process metadata and URLs.
    # shellcheck disable=SC1090
    . "$STATE_FILE"
    had_state=1
  fi
  stop_all_processes
  if [ "$had_state" = "1" ]; then
    printf 'inbound edge stopped (state: %s)\n' "$STATE_DIR"
  else
    printf 'inbound edge is not running (state: %s)\n' "$STATE_DIR"
  fi
}

status_process() {
  local label="$1" file="$2" marker="$3" pid
  if pid_file_running "$file" "$marker"; then
    pid=$(pid_from_file "$file" || true)
    printf '%-22s running (pid %s)\n' "$label" "$pid"
    return 0
  fi
  printf '%-22s stopped\n' "$label"
  return 1
}

status_edge() {
  if [ ! -f "$STATE_FILE" ]; then
    printf 'inbound edge: stopped (state: %s)\n' "$STATE_DIR"
    return 0
  fi
  # shellcheck disable=SC1090
  . "$STATE_FILE"
  printf 'state dir: %s\n' "$STATE_DIR"
  if [ -n "${FACTORY_WORKSPACES:-}" ]; then
    printf 'workspaces:            %s (%s; source: %s)\n' \
      "$FACTORY_WORKSPACES" "${WORKSPACE_COUNT:-?}" "${WORKSPACE_SOURCE:-?}"
  else
    printf 'workspaces:            (not recorded)\n'
  fi
  if [ -n "${BOARD_ROUTES:-}" ]; then
    printf 'board routes:          %s\n' "$BOARD_ROUTES"
  fi
  if [ -n "${PLATFORM_CONFIG_SOURCE:-}" ]; then
    printf 'platform config:       %s\n' "$PLATFORM_CONFIG_SOURCE"
  fi
  local cf_running=0
  status_process "control plane" "$PIDS_DIR/control-plane.pid" "$BIN_PATH" || true
  if status_process "cloudflared tunnel" "$PIDS_DIR/cloudflared.pid" "$CLOUDFLARED_CONFIG"; then
    cf_running=1
  fi
  status_process "forward litellm" "$PIDS_DIR/litellm.pid" "svc/litellm" || true
  status_process "forward temporal" "$PIDS_DIR/temporal.pid" "svc/temporal-frontend" || true
  status_process "forward tempo" "$PIDS_DIR/tempo.pid" "svc/tempo" || true
  status_process "forward postgres" "$PIDS_DIR/postgres.pid" "svc/agentarch-postgresql" || true
  status_process "forward gateway" "$PIDS_DIR/gateway.pid" "svc/agentgateway" || true
  if [ -n "${GRAFANA_PORT:-}" ]; then
    status_process "forward grafana" "$PIDS_DIR/grafana.pid" "svc/agentarch-observability-grafana" || true
  fi
  if command -v curl >/dev/null 2>&1; then
    local body=""
    if [ -n "${EDGE_PORT:-}" ]; then
      body=$(curl -fsS --max-time 3 "http://127.0.0.1:$EDGE_PORT/healthz" 2>/dev/null || true)
    fi
    if [ -n "$body" ]; then
      printf 'local health:          ok (%s)\n' "$body"
    else
      printf 'local health:          unavailable\n'
    fi
    if [ -n "${EDGE_HOSTNAME:-}" ] && [ "$cf_running" = "1" ]; then
      body=$(curl -fsS --max-time 5 "https://$EDGE_HOSTNAME/healthz" 2>/dev/null || true)
      if [ -n "$body" ]; then
        printf 'public health:         ok (%s)\n' "$body"
      else
        printf 'public health:         unavailable\n'
      fi
    elif [ -n "${EDGE_HOSTNAME:-}" ]; then
      printf 'public health:         skipped (cloudflared stopped)\n'
    fi
  fi
  return 0
}

main() {
  local cmd="${1:-}"
  case "$cmd" in
    start) start_edge ;;
    stop) stop_edge ;;
    status) status_edge ;;
    -h|--help|help) usage ;;
    *)
      usage >&2
      exit 2
      ;;
  esac
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  main "$@"
fi
