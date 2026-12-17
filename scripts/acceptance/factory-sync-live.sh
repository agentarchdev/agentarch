#!/usr/bin/env bash
#
# Live acceptance for the chart-managed factory git-sync path.
#
# Installs the AgentArch chart into an isolated namespace on the current
# cluster with control-plane.factory.gitSync.enabled=true, pointing at a
# disposable in-cluster git repository served over the native git protocol.
# The fixture uses the pinned git-sync image (which carries git and socat) and
# a tiny pkt-line wrapper that forwards upload-pack, so no extra image is
# pulled and no host directory is mounted.
#
# No host directory is mounted, no chart template is patched, and no GitHub
# credential is used. After the chart-managed factory-sync Deployment
# publishes the first snapshot, the script commits a change to the served
# repository and asserts that the platform publishes a new pointer version,
# snapshot ConfigMap, commit annotation and agent content, with the
# Deployment generation and pod restarts unchanged. It then uninstalls the
# release and deletes the namespace.
#
# Usage:
#   bash scripts/acceptance/factory-sync-live.sh
#   FACTORY_SYNC_LIVE_CHART=deploy bash scripts/acceptance/factory-sync-live.sh
#
# Environment overrides:
#   FACTORY_SYNC_LIVE_CHART       chart source (default: deploy)
#   FACTORY_SYNC_LIVE_NAMESPACE   isolated namespace (default: agentarch-gitsync-live)
#   FACTORY_SYNC_LIVE_RELEASE     helm release name (default: gitsync-live)
#   FACTORY_SYNC_LIVE_TIMEOUT     seconds to wait for publication (default: 240)
#   FACTORY_SYNC_LIVE_TRANSCRIPT  transcript path (default: ledger/evidence/factory-sync-live-<stamp>.md)
#   FACTORY_SYNC_LIVE_KEEP=1      leave the namespace on the cluster for debugging
#
# The script writes only non-secret observations to the transcript. Generated
# database credentials stay in shell variables and temporary files, and are
# never printed.

set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"

NS="${FACTORY_SYNC_LIVE_NAMESPACE:-agentarch-gitsync-live}"
RELEASE="${FACTORY_SYNC_LIVE_RELEASE:-gitsync-live}"
WORKSPACE="${FACTORY_SYNC_LIVE_WORKSPACE:-ws-gitsync}"
CHART_SOURCE="${FACTORY_SYNC_LIVE_CHART:-deploy}"
KEEP="${FACTORY_SYNC_LIVE_KEEP:-0}"
TIMEOUT="${FACTORY_SYNC_LIVE_TIMEOUT:-240}"
STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
TRANSCRIPT="${FACTORY_SYNC_LIVE_TRANSCRIPT:-$ROOT/ledger/evidence/factory-sync-live-$STAMP.md}"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/agentarch-gitsync-live.XXXXXX")"
chmod 700 "$TMP"

# Images pinned in deploy/values.yaml and the published control-plane release
# the production example pins. The fixture only reuses them; it publishes no
# new image.
MARKER_INITIAL="gitsync-live-initial"
MARKER_UPDATED="gitsync-live-updated-${STAMP}-$(python3 -c 'import secrets; print(secrets.token_hex(3))')"
POSTGRES_IMAGE="${FACTORY_SYNC_LIVE_POSTGRES_IMAGE:-postgres@sha256:81e77a4833487b8132fe4b00bedd39dc3f74b8641e387f19312a48f7de218c2e}"
GIT_SYNC_IMAGE="${FACTORY_SYNC_LIVE_GIT_SYNC_IMAGE:-registry.k8s.io/git-sync/git-sync@sha256:0330739a707a2969d617e859f096659ab6d149212658ac0ad7e550b59482ebf0}"
BUSYBOX_IMAGE="${FACTORY_SYNC_LIVE_BUSYBOX_IMAGE:-busybox@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662}"
CONTROL_PLANE_REPO="${FACTORY_SYNC_LIVE_CONTROL_PLANE_REPO:-ghcr.io/agentarchdev/agentarch/control-plane}"
CONTROL_PLANE_DIGEST="${FACTORY_SYNC_LIVE_CONTROL_PLANE_DIGEST:-sha256:e49a38a9a6803c0b9907ab39c9e14da089f83beae5404ce3ff7c8bb6c4094b9c}"
REPO_URL="git://fixture-git.$NS.svc.cluster.local:9418/repo.git"
SECRET_NAME="gitsync-live-secrets"
POINTER_NAME="agentarch-factory-$WORKSPACE"

AP=0
AF=0
CLEANED=0
DB_PASSWORD="$(python3 -c 'import secrets; print(secrets.token_hex(16))')"

mkdir -p "$(dirname "$TRANSCRIPT")"
umask 077

record() { printf '%s\n' "$*" | tee -a "$TRANSCRIPT"; }
section() { printf '\n## %s\n\n' "$*" | tee -a "$TRANSCRIPT"; }
pass() { AP=$((AP + 1)); printf -- '- **PASS** %s\n' "$*" | tee -a "$TRANSCRIPT"; }
fail() { AF=$((AF + 1)); printf -- '- **FAIL** %s\n' "$*" | tee -a "$TRANSCRIPT"; }
note() { printf -- '  - %s\n' "$*" | tee -a "$TRANSCRIPT"; }

assert_eq() {
  if [ "$1" = "$2" ]; then pass "$3 = $1"; else fail "$3 = '$1', want '$2'"; fi
}
assert_ne() {
  if [ "$1" != "$2" ]; then pass "$3 is distinct"; else fail "$3 = '$1', expected a different value"; fi
}
assert_nonempty() {
  if [ -n "$1" ]; then pass "$2 is set"; else fail "$2 is empty"; fi
}

# Convert a check script's PASS/FAIL output lines into transcript assertions.
run_checks() {
  local label="$1" out rc
  shift
  set +e
  out=$(python3 "$@" 2>&1)
  rc=$?
  set -e
  if [ -z "$out" ]; then
    fail "$label produced no check output (exit $rc)"
    return 1
  fi
  while IFS= read -r line; do
    case "$line" in
      PASS\ *) pass "${line#PASS }" ;;
      FAIL\ *) fail "${line#FAIL }" ;;
      "") ;;
      *) note "$line" ;;
    esac
  done <<< "$out"
  return "$rc"
}

dump_diagnostics() {
  record ""
  record "### Diagnostics"
  record ""
  record '```'
  kubectl -n "$NS" get pods -o wide 2>&1 | tee -a "$TRANSCRIPT" || true
  record ''
  kubectl -n "$NS" get events --sort-by=.lastTimestamp 2>&1 | tail -n 30 | tee -a "$TRANSCRIPT" || true
  record ''
  kubectl -n "$NS" get deployment "$RELEASE-control-plane-factory-sync" -o yaml 2>&1 | tee -a "$TRANSCRIPT" || true
  record ''
  for pod in $(kubectl -n "$NS" get pods -l app.kubernetes.io/component=factory-sync -o name 2>/dev/null || true); do
    for container in factory-sync factory-git-sync; do
      record "--- logs $pod/$container (last 30 lines) ---"
      kubectl -n "$NS" logs "$pod" -c "$container" --tail=30 2>&1 | sed "s/$DB_PASSWORD/[redacted]/g" | tee -a "$TRANSCRIPT" || true
    done
  done
  record '```'
}

cleanup() {
  local rc=$?
  trap - EXIT
  if [ "$CLEANED" -eq 0 ] && [ "$KEEP" != "1" ] && [ -n "${NS_CREATED:-}" ]; then
    if [ "$AF" -gt 0 ] || [ "$rc" -ne 0 ]; then
      dump_diagnostics || true
    fi
    kubectl delete namespace "$NS" --ignore-not-found --wait=true --timeout=120s >/dev/null 2>&1 || true
  fi
  if [ "$KEEP" = "1" ] && [ -n "${NS_CREATED:-}" ]; then
    record ""
    record "Kept namespace $NS for debugging (FACTORY_SYNC_LIVE_KEEP=1)."
  fi
  rm -rf "$TMP"
  exit "$rc"
}
trap cleanup EXIT

section "Preflight"
record "- timestamp: $STAMP"
record "- namespace: $NS, release: $RELEASE, workspace: $WORKSPACE"
record "- chart source: $CHART_SOURCE"
record "- transcript: $TRANSCRIPT"

missing=0
for cmd in kubectl helm python3; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    fail "missing required command: $cmd"
    missing=1
  fi
done
[ "$missing" -eq 0 ] || { record ""; record '**RESULT: FAIL**'; exit 1; }

if ! kubectl cluster-info >/dev/null 2>&1; then
  fail "kubectl has no reachable cluster context"
  record ""
  record '**RESULT: FAIL**'
  exit 1
fi
pass "cluster reachable through the current kubectl context"

if kubectl get namespace "$NS" >/dev/null 2>&1; then
  fail "namespace $NS already exists; pick another FACTORY_SYNC_LIVE_NAMESPACE or delete it first"
  record ""
  record '**RESULT: FAIL**'
  exit 1
fi
pass "target namespace $NS is unused"

# ---------------------------------------------------------------------------
# Fixtures: disposable Postgres (the control plane pings it at startup) and a
# disposable HTTP-served git repository. Both are plain namespaced objects;
# nothing is mounted from the host.
# ---------------------------------------------------------------------------
section "Fixture deployment"

kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: $NS
  labels:
    app.kubernetes.io/part-of: agentarch-gitsync-live
EOF
NS_CREATED=1
pass "namespace $NS created"

kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Secret
metadata:
  name: fixture-postgres-auth
  namespace: $NS
type: Opaque
stringData:
  password: "$DB_PASSWORD"
---
apiVersion: v1
kind: Secret
metadata:
  name: $SECRET_NAME
  namespace: $NS
type: Opaque
stringData:
  databaseUrl: "postgresql://agentarch:$DB_PASSWORD@fixture-postgres.$NS.svc.cluster.local:5432/agentarch?sslmode=disable"
  migrationDatabaseUrl: "postgresql://agentarch:$DB_PASSWORD@fixture-postgres.$NS.svc.cluster.local:5432/agentarch?sslmode=disable"
  litellmMasterKey: "gitsync-live-litellm-master-key"
  internalToken: "gitsync-live-internal-token"
  devAuthToken: "gitsync-live-dev-auth-token"
EOF
pass "fixture database and control-plane Secrets created (values not printed)"

# The git daemon wrapper runs inside the pinned git-sync image. It consumes the
# git:// request pkt-line and hands the connection to `git upload-pack` for the
# disposable bare repository. Only upload-pack is offered; pushes stay local
# to the repository working tree inside the fixture pod.
cat > "$TMP/git-daemon.sh" <<'SH'
#!/bin/sh
set -eu
len=$(dd bs=1 count=4 2>/dev/null)
case "$len" in
  [0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]) ;;
  *) echo "git-daemon wrapper: bad pkt-line length" >&2; exit 1 ;;
esac
n=$(printf '%d' "0x$len")
if [ "$n" -lt 4 ]; then
  echo "git-daemon wrapper: short pkt-line" >&2
  exit 1
fi
dd bs=1 count=$((n - 4)) of=/dev/null 2>/dev/null
exec git upload-pack /srv/git/repo.git
SH
kubectl -n "$NS" create configmap fixture-git-daemon \
  --from-file=git-daemon.sh="$TMP/git-daemon.sh" \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
pass "fixture git daemon wrapper ConfigMap created"

kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Service
metadata:
  name: fixture-postgres
  namespace: $NS
  labels:
    app: fixture-postgres
spec:
  selector:
    app: fixture-postgres
  ports:
    - name: postgres
      port: 5432
      targetPort: 5432
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: fixture-postgres
  namespace: $NS
  labels:
    app: fixture-postgres
spec:
  replicas: 1
  selector:
    matchLabels:
      app: fixture-postgres
  template:
    metadata:
      labels:
        app: fixture-postgres
    spec:
      securityContext:
        runAsNonRoot: true
        runAsUser: 999
        runAsGroup: 999
        fsGroup: 999
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: postgres
          image: $POSTGRES_IMAGE
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
          env:
            - name: POSTGRES_USER
              value: agentarch
            - name: POSTGRES_DB
              value: agentarch
            - name: POSTGRES_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: fixture-postgres-auth
                  key: password
            - name: PGDATA
              value: /var/lib/postgresql/data/pgdata
          ports:
            - name: postgres
              containerPort: 5432
          readinessProbe:
            exec:
              command: ["pg_isready", "-U", "agentarch", "-d", "agentarch"]
            initialDelaySeconds: 2
            periodSeconds: 2
            timeoutSeconds: 2
            failureThreshold: 30
          volumeMounts:
            - name: data
              mountPath: /var/lib/postgresql/data
            - name: run
              mountPath: /var/run/postgresql
            - name: tmp
              mountPath: /tmp
      volumes:
        - name: data
          emptyDir: {}
        - name: run
          emptyDir: {}
        - name: tmp
          emptyDir: {}
---
apiVersion: v1
kind: Service
metadata:
  name: fixture-git
  namespace: $NS
  labels:
    app: fixture-git
spec:
  selector:
    app: fixture-git
  ports:
    - name: git
      port: 9418
      targetPort: 9418
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: fixture-git
  namespace: $NS
  labels:
    app: fixture-git
spec:
  replicas: 1
  selector:
    matchLabels:
      app: fixture-git
  template:
    metadata:
      labels:
        app: fixture-git
    spec:
      securityContext:
        runAsNonRoot: true
        runAsUser: 65533
        runAsGroup: 65533
        fsGroup: 65533
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: git-repo
          image: $GIT_SYNC_IMAGE
          command: ["/bin/sh", "-c"]
          args:
            - |
              trap 'kill 0 2>/dev/null || true; exit 0' TERM INT
              socat TCP-LISTEN:9418,reuseaddr,fork EXEC:/etc/git-daemon/git-daemon.sh &
              while :; do sleep 3600 & wait \$!; done
          env:
            - name: HOME
              value: /tmp
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
          ports:
            - name: git
              containerPort: 9418
          readinessProbe:
            tcpSocket:
              port: 9418
            initialDelaySeconds: 1
            periodSeconds: 2
            failureThreshold: 30
          volumeMounts:
            - name: repo
              mountPath: /srv/git
            - name: tmp
              mountPath: /tmp
            - name: daemon
              mountPath: /etc/git-daemon
              readOnly: true
      volumes:
        - name: repo
          emptyDir: {}
        - name: tmp
          emptyDir: {}
        - name: daemon
          configMap:
            name: fixture-git-daemon
            defaultMode: 0755
EOF
pass "fixture Postgres and git server manifests applied"

if kubectl -n "$NS" rollout status deployment/fixture-postgres --timeout=180s >"$TMP/postgres-rollout.log" 2>&1; then
  pass "fixture Postgres is ready"
else
  fail "fixture Postgres did not become ready"
  tail -n 20 "$TMP/postgres-rollout.log" | sed 's/^/    /' | tee -a "$TRANSCRIPT" || true
  record ""
  record '**RESULT: FAIL**'
  exit 1
fi
if kubectl -n "$NS" rollout status deployment/fixture-git --timeout=180s >"$TMP/git-rollout.log" 2>&1; then
  pass "fixture git server is ready"
else
  fail "fixture git server did not become ready"
  tail -n 20 "$TMP/git-rollout.log" | sed 's/^/    /' | tee -a "$TRANSCRIPT" || true
  record ""
  record '**RESULT: FAIL**'
  exit 1
fi

# Seed the disposable config repository inside the fixture pod. The working
# tree is committed on main and pushed to a bare repository served read-only
# over git:// upload-pack.
kubectl -n "$NS" exec -i deploy/fixture-git -c git-repo -- sh -s <<EOS
set -eu
export HOME=/tmp
mkdir -p /srv/git/work/$WORKSPACE/agents
cd /srv/git/work
git init -q -b main
git config user.name "gitsync-live"
git config user.email "gitsync-live@example.invalid"
cat > catalog.yaml <<'YAML'
bundles:
  stub-shell:
    image: $BUSYBOX_IMAGE
    default_model: deepseek-flash
    models:
      - deepseek-flash
    env:
      - name: AGENTARCH_RUNNER
        value: stub-shell
models:
  deepseek-flash:
    provider: deepseek
YAML
cat > $WORKSPACE/factory.yaml <<'YAML'
runtime: stub-shell
model: deepseek-flash
policy:
  timeout:
    default_seconds: 900
    max_seconds: 7200
  budget_usd:
    default: 1.00
    max: 10.00
YAML
cat > $WORKSPACE/agents/agent-sync.yaml <<'YAML'
agent: agent-sync
runtime: stub-shell
model: deepseek-flash
instructions: |
  $MARKER_INITIAL
YAML
git add -A
git commit -q -m "initial factory config"
git init -q --bare /srv/git/repo.git
git -C /srv/git/repo.git symbolic-ref HEAD refs/heads/main
git remote add origin /srv/git/repo.git
git push -q origin main
git -C /srv/git/repo.git update-server-info
EOS
INITIAL_COMMIT="$(kubectl -n "$NS" exec deploy/fixture-git -c git-repo -- git -C /srv/git/work rev-parse HEAD | tr -d '\r\n')"
assert_nonempty "$INITIAL_COMMIT" "initial config commit"
case "$INITIAL_COMMIT" in
  ????????????????????????????????????????) pass "initial config commit is a full git SHA ($INITIAL_COMMIT)" ;;
  *) fail "initial config commit is not a full git SHA: '$INITIAL_COMMIT'" ;;
esac

# ---------------------------------------------------------------------------
# Chart install with the chart-managed git-sync path.
# ---------------------------------------------------------------------------
section "Chart install with gitSync enabled"

cat > "$TMP/values.yaml" <<EOF
environment: development
existingSecret: $SECRET_NAME
auth:
  mode: dev
database:
  migrate:
    enabled: false
agent-sandbox:
  enabled: false
sandbox:
  enabled: false
egressProxy:
  enabled: false
networkPolicy:
  enabled: false
control-plane:
  enabled: true
  replicaCount: 1
  workflowWorker: false
  image:
    repository: $CONTROL_PLANE_REPO
    digest: $CONTROL_PLANE_DIGEST
    pullPolicy: IfNotPresent
  factory:
    sourceDir: ""
    workspaces:
      - $WORKSPACE
    syncInterval: 2s
    gitSync:
      enabled: true
      repository: $REPO_URL
      revision: main
      period: 2s
EOF

if helm upgrade --install "$RELEASE" "$CHART_SOURCE" -n "$NS" -f "$TMP/values.yaml" \
  >"$TMP/helm-install.log" 2>&1; then
  pass "helm installed the chart with control-plane.factory.gitSync.enabled=true"
else
  fail "helm install failed"
  tail -n 30 "$TMP/helm-install.log" | sed 's/^/    /' | tee -a "$TRANSCRIPT" || true
  record ""
  record '**RESULT: FAIL**'
  exit 1
fi
helm status "$RELEASE" -n "$NS" >"$TMP/helm-status.log" 2>&1 || true

if kubectl -n "$NS" get deployment "$RELEASE-control-plane-factory-sync" >/dev/null 2>&1; then
  pass "chart rendered the dedicated factory-sync Deployment"
else
  fail "factory-sync Deployment is missing"
fi

# Wait for the chart pod processes to start. The control plane readiness
# endpoint also probes Temporal, which this fixture does not run, so the pods
# are Running rather than Ready; the watcher only needs startup and Postgres.
# WORKFLOW_WORKER is false so the API pod does not try to start a Temporal
# worker either.
wait_component_running() {
  local component="$1" deadline=$(( $(date +%s) + 240 ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    local phase
    phase=$(kubectl -n "$NS" get pods -l "app.kubernetes.io/component=$component" \
      -o jsonpath='{.items[0].status.phase}' 2>/dev/null || true)
    if [ "$phase" = "Running" ]; then
      return 0
    fi
    sleep 2
  done
  return 1
}

if wait_component_running factory-sync; then
  pass "factory-sync pod is Running"
else
  fail "factory-sync pod did not reach Running"
fi
if wait_component_running api; then
  pass "control-plane API pod is Running"
else
  fail "control-plane API pod did not reach Running"
fi
FACTORY_SYNC_POD="$(kubectl -n "$NS" get pods -l app.kubernetes.io/component=factory-sync -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
assert_nonempty "$FACTORY_SYNC_POD" "factory-sync pod name"

# ---------------------------------------------------------------------------
# Wait for the first snapshot published from the fixture repository.
# ---------------------------------------------------------------------------
section "Initial publication from the served git repository"

wait_pointer() {
  local exclude_version="$1" timeout="$2"
  local deadline=$(( $(date +%s) + timeout ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    local version current
    version=$(kubectl -n "$NS" get configmap "$POINTER_NAME" -o jsonpath='{.data.version}' 2>/dev/null || true)
    current=$(kubectl -n "$NS" get configmap "$POINTER_NAME" -o jsonpath='{.data.current}' 2>/dev/null || true)
    if [ -n "$version" ] && [ "$version" != "$exclude_version" ] && [ -n "$current" ]; then
      if kubectl -n "$NS" get configmap "$current" >/dev/null 2>&1; then
        return 0
      fi
    fi
    sleep 1
  done
  return 1
}

if wait_pointer "" "$TIMEOUT"; then
  pass "pointer $POINTER_NAME published within ${TIMEOUT}s"
else
  fail "pointer $POINTER_NAME was not published within ${TIMEOUT}s"
fi
INITIAL_VERSION="$(kubectl -n "$NS" get configmap "$POINTER_NAME" -o jsonpath='{.data.version}' 2>/dev/null || true)"
INITIAL_CURRENT="$(kubectl -n "$NS" get configmap "$POINTER_NAME" -o jsonpath='{.data.current}' 2>/dev/null || true)"
assert_nonempty "$INITIAL_VERSION" "initial pointer version"
assert_nonempty "$INITIAL_CURRENT" "initial pointer current snapshot"

cat > "$TMP/check_model.py" <<'PY'
import json
import sys

repo_url, expected_commit, expected_marker, forbidden_marker = sys.argv[1:5]
pointer_name = sys.argv[5]
pointer = json.load(open(sys.argv[6]))
snapshot = json.load(open(sys.argv[7]))
deploy = json.load(open(sys.argv[8]))
configmap = json.load(open(sys.argv[9]))

failures = 0

def check(ok, message):
    global failures
    if ok:
        print(f"PASS {message}")
    else:
        failures += 1
        print(f"FAIL {message}")

pdata = pointer.get("data", {})
pann = pointer.get("metadata", {}).get("annotations", {})
sdata = snapshot.get("data", {})
sann = snapshot.get("metadata", {}).get("annotations", {})
sname = snapshot.get("metadata", {}).get("name", "")
pversion = pdata.get("version", "")

check(bool(pversion), "pointer has a non-empty version digest")
check(pdata.get("current") == sname, "pointer current names the snapshot ConfigMap")
check(sdata.get("version") == pversion, "snapshot version equals pointer version")
check(sname == f"{pointer_name}-{pversion[:12]}", "snapshot name carries the version prefix")
check(snapshot.get("immutable") is True, "snapshot ConfigMap is immutable")
check(pann.get("agentarch/factory.source.repository") == repo_url,
      "pointer records the served repository URL as provenance")
check(pann.get("agentarch/factory.source.commit") == expected_commit,
      "pointer records the published commit as provenance")
check(sann.get("agentarch/factory.source.commit") == expected_commit,
      "snapshot records the published commit as provenance")

agent_raw = sdata.get("agent.agent-sync")
check(isinstance(agent_raw, str) and agent_raw, "snapshot contains the agent-sync definition")
if isinstance(agent_raw, str) and agent_raw:
    agent = json.loads(agent_raw)
    instructions = agent.get("instructions", "")
    check(expected_marker in instructions, "snapshot agent instructions contain the committed marker")
    if forbidden_marker:
        check(forbidden_marker not in instructions,
              "snapshot agent instructions no longer contain the previous marker")

# Chart wiring: the chart-managed git-sync sidecar feeds an emptyDir volume,
# never a hostPath; the API ConfigMap keeps FACTORY_SOURCE_DIR empty.
spec = deploy.get("spec", {}).get("template", {}).get("spec", {})
volumes = {v.get("name"): v for v in spec.get("volumes", [])}
check(all("hostPath" not in v for v in spec.get("volumes", [])),
      "factory-sync Deployment has no hostPath volume")
check(volumes.get("factory", {}).get("emptyDir") == {},
      "factory-sync Deployment feeds git-sync through an emptyDir volume")
sidecars = [c for c in spec.get("containers", []) if c.get("name") == "factory-git-sync"]
check(len(sidecars) == 1, "factory-sync Deployment runs the git-sync sidecar")
if sidecars:
    sidecar = sidecars[0]
    args = sidecar.get("args", [])
    check(any(a == f"--repo={repo_url}" for a in args),
          "git-sync sidecar clones the fixture repository URL")
    check("--root=/factory" in args and "--link=source" in args,
          "git-sync sidecar publishes through /factory/source")
    check("@sha256:" in sidecar.get("image", ""),
          "git-sync sidecar image is digest-pinned")
readers = [c for c in spec.get("containers", []) if c.get("name") == "factory-sync"]
check(len(readers) == 1, "factory-sync Deployment runs the chart-managed watcher")
if readers:
    env = {e.get("name"): e.get("value") for e in readers[0].get("env", [])}
    check(env.get("FACTORY_SOURCE_DIR") == "/factory/source",
          "chart-managed watcher reads the git-sync checkout at /factory/source")
    mounts = {m.get("name"): m for m in readers[0].get("volumeMounts", [])}
    check(mounts.get("factory", {}).get("mountPath") == "/factory",
          "chart-managed watcher mounts the shared factory volume at /factory")

check(configmap.get("data", {}).get("FACTORY_SOURCE_DIR", "") == "",
      "control-plane ConfigMap leaves FACTORY_SOURCE_DIR empty for API and worker pods")

sys.exit(1 if failures else 0)
PY

kubectl -n "$NS" get configmap "$POINTER_NAME" -o json >"$TMP/pointer-initial.json"
kubectl -n "$NS" get configmap "$INITIAL_CURRENT" -o json >"$TMP/snapshot-initial.json"
kubectl -n "$NS" get deployment "$RELEASE-control-plane-factory-sync" -o json >"$TMP/deploy.json"
kubectl -n "$NS" get configmap "$RELEASE-control-plane" -o json >"$TMP/configmap.json"
if ! run_checks "initial snapshot" "$TMP/check_model.py" \
  "$REPO_URL" "$INITIAL_COMMIT" "$MARKER_INITIAL" "" "$POINTER_NAME" \
  "$TMP/pointer-initial.json" "$TMP/snapshot-initial.json" "$TMP/deploy.json" "$TMP/configmap.json"; then
  fail "initial snapshot checks failed"
fi
DEPLOY_GENERATION_BEFORE="$(kubectl -n "$NS" get deployment "$RELEASE-control-plane-factory-sync" -o jsonpath='{.metadata.generation}' 2>/dev/null || true)"

# ---------------------------------------------------------------------------
# Commit new configuration inside the served repository and wait for the
# chart-managed watcher to publish it. Nothing is patched or restarted.
# ---------------------------------------------------------------------------
section "Commit publishes a new snapshot version"

kubectl -n "$NS" exec -i deploy/fixture-git -c git-repo -- sh -s "$MARKER_UPDATED" <<'EOS' >"$TMP/commit.log" 2>&1
set -eu
export HOME=/tmp
marker="$1"
cd /srv/git/work
cat > ws-gitsync/agents/agent-sync.yaml <<YAML
agent: agent-sync
runtime: stub-shell
model: deepseek-flash
instructions: |
  $marker
YAML
git add -A
git commit -q -m "update agent instructions"
git push -q origin main
git -C /srv/git/repo.git update-server-info
git rev-parse HEAD
EOS
NEW_COMMIT="$(tail -n 1 "$TMP/commit.log" | tr -d '\r\n')"
assert_nonempty "$NEW_COMMIT" "new config commit"
assert_ne "$NEW_COMMIT" "$INITIAL_COMMIT" "new config commit differs from the initial commit"

if wait_pointer "$INITIAL_VERSION" "$TIMEOUT"; then
  pass "pointer version moved after the new commit within ${TIMEOUT}s"
else
  fail "pointer version did not move within ${TIMEOUT}s after the new commit"
fi
NEW_VERSION="$(kubectl -n "$NS" get configmap "$POINTER_NAME" -o jsonpath='{.data.version}' 2>/dev/null || true)"
NEW_CURRENT="$(kubectl -n "$NS" get configmap "$POINTER_NAME" -o jsonpath='{.data.current}' 2>/dev/null || true)"
assert_nonempty "$NEW_VERSION" "published version after commit"
assert_ne "$NEW_VERSION" "$INITIAL_VERSION" "published version after commit"
assert_ne "$NEW_CURRENT" "$INITIAL_CURRENT" "published snapshot name after commit"
assert_eq "$NEW_COMMIT" "$(kubectl -n "$NS" get configmap "$POINTER_NAME" -o jsonpath='{.metadata.annotations.agentarch/factory\.source\.commit}' 2>/dev/null || true)" "pointer provenance commit"

kubectl -n "$NS" get configmap "$POINTER_NAME" -o json >"$TMP/pointer-updated.json"
if [ -n "$NEW_CURRENT" ]; then
  kubectl -n "$NS" get configmap "$NEW_CURRENT" -o json >"$TMP/snapshot-updated.json"
else
  echo '{}' >"$TMP/snapshot-updated.json"
fi
kubectl -n "$NS" get deployment "$RELEASE-control-plane-factory-sync" -o json >"$TMP/deploy-updated.json"
kubectl -n "$NS" get configmap "$RELEASE-control-plane" -o json >"$TMP/configmap-updated.json"
if ! run_checks "updated snapshot" "$TMP/check_model.py" \
  "$REPO_URL" "$NEW_COMMIT" "$MARKER_UPDATED" "$MARKER_INITIAL" "$POINTER_NAME" \
  "$TMP/pointer-updated.json" "$TMP/snapshot-updated.json" "$TMP/deploy-updated.json" "$TMP/configmap-updated.json"; then
  fail "updated snapshot checks failed"
fi

DEPLOY_GENERATION_AFTER="$(kubectl -n "$NS" get deployment "$RELEASE-control-plane-factory-sync" -o jsonpath='{.metadata.generation}' 2>/dev/null || true)"
assert_eq "$DEPLOY_GENERATION_AFTER" "$DEPLOY_GENERATION_BEFORE" "factory-sync Deployment generation stayed unchanged (no manual patch)"

wait_pod_restart_free() {
  local deadline=$(( $(date +%s) + 30 ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    local pods restarts
    pods=$(kubectl -n "$NS" get pods -l app.kubernetes.io/component=factory-sync -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null || true)
    if [ "$pods" = "$FACTORY_SYNC_POD" ]; then
      restarts=$(kubectl -n "$NS" get pod "$FACTORY_SYNC_POD" \
        -o jsonpath='{.status.containerStatuses[*].restartCount}' 2>/dev/null || true)
      if [ "$restarts" = "0 0" ] || [ "$restarts" = "0" ]; then
        return 0
      fi
    fi
    sleep 1
  done
  return 1
}
if wait_pod_restart_free; then
  pass "same factory-sync pod, zero restarts after publication"
else
  fail "factory-sync pod changed or restarted during publication"
fi

# ---------------------------------------------------------------------------
# Clean teardown: uninstall the release and remove the isolated namespace.
# ---------------------------------------------------------------------------
section "Teardown"

if helm uninstall "$RELEASE" -n "$NS" >"$TMP/helm-uninstall.log" 2>&1; then
  pass "helm release $RELEASE uninstalled"
else
  fail "helm uninstall failed"
  tail -n 20 "$TMP/helm-uninstall.log" | sed 's/^/    /' | tee -a "$TRANSCRIPT" || true
fi
if [ "$KEEP" = "1" ]; then
  note "FACTORY_SYNC_LIVE_KEEP=1; leaving namespace $NS in place"
  CLEANED=1
else
  if kubectl delete namespace "$NS" --wait=true --timeout=120s >"$TMP/ns-delete.log" 2>&1; then
    pass "namespace $NS deleted"
  else
    fail "namespace $NS delete failed"
    tail -n 20 "$TMP/ns-delete.log" | sed 's/^/    /' | tee -a "$TRANSCRIPT" || true
  fi
  if kubectl get namespace "$NS" >/dev/null 2>&1; then
    fail "namespace $NS still exists after teardown"
  else
    pass "namespace $NS is absent after teardown"
  fi
  CLEANED=1
fi

section "Result"
record "- assertions passed: $AP"
record "- assertions failed: $AF"
if [ "$AF" -eq 0 ]; then
  record ""
  record '**RESULT: PASS**'
else
  record ""
  record '**RESULT: FAIL**'
fi
echo "Transcript: $TRANSCRIPT"
[ "$AF" -eq 0 ]
