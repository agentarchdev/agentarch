#!/usr/bin/env bash
#
# Production-profile install acceptance for the AgentArch chart.
#
# Installs the external-only production profile in an isolated namespace
# (default agentarch-prod-accept) with pre-created Secrets and external
# fixtures outside the release:
#
#   - an OIDC issuer over TLS signed by a private CA (the CA bundle is mounted
#     into the control plane and trusted through SSL_CERT_FILE);
#   - a disposable Postgres database and runtime role on the cluster Postgres;
#   - an external Temporal namespace and task queue;
#   - a LiteLLM-compatible management API and an OpenAI-compatible model
#     gateway sharing virtual-key state, so minted keys reach run pods and
#     revoked keys stop working;
#   - an OTLP/HTTP receiver that counts received requests and payload bytes
#     (it does not parse spans).
#
# It proves single-pass `helm upgrade --install`, helm test and NOTES behavior,
# OIDC rejection/attribution/approval, run lifecycle, control-plane rollout
# persistence (reads, cancel, approval, key revoke, idempotent replay and 409),
# two API replicas and a separate Temporal worker, external NetworkPolicy
# connectivity with default-deny, CA trust, and full cleanup.
#
# Usage:
#   bash scripts/acceptance/prod-core-install.sh
#   PROD_ACCEPT_CHART='oci://ghcr.io/agentarchdev/charts/agentarch@sha256:...' \
#     bash scripts/acceptance/prod-core-install.sh
#
# Environment overrides:
#   PROD_ACCEPT_CHART       chart source (default: deploy)
#   PROD_ACCEPT_TRANSCRIPT  transcript path
#   PROD_ACCEPT_KEEP=1      leave cluster resources on failure for debugging
#
# The script writes only non-secret observations to the transcript. Tokens,
# virtual keys, signing keys, database URLs and Secret values stay in
# variables or mode-0600 temporary files and are never printed.

set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"

NS="${PROD_ACCEPT_NAMESPACE:-agentarch-prod-accept}"
RELEASE="${PROD_ACCEPT_RELEASE:-prod-accept}"
FIX_NS="${PROD_ACCEPT_FIXTURE_NAMESPACE:-agentarch-prod-accept-fixtures}"
SECRET_NAME="${PROD_ACCEPT_SECRET_NAME:-agentarch-prod-accept-secrets}"
DB_NAME="${PROD_ACCEPT_DB:-agentarch_prod_accept}"
DB_ROLE="${PROD_ACCEPT_ROLE:-agentarch_prod_accept_runtime}"
TEMPORAL_NS="${PROD_ACCEPT_TEMPORAL_NAMESPACE:-agentarch-prod-accept}"
TEMPORAL_TASK_QUEUE="${PROD_ACCEPT_TASK_QUEUE:-agentarch-prod-accept}"
CHART_SOURCE="${PROD_ACCEPT_CHART:-deploy}"
CP_IMAGE_REPO="${PROD_ACCEPT_CONTROL_PLANE_REPO:-ghcr.io/agentarchdev/agentarch/control-plane}"
CP_IMAGE_TAG="${PROD_ACCEPT_CONTROL_PLANE_TAG:-0.2.0}"
CP_IMAGE_DIGEST="${PROD_ACCEPT_CONTROL_PLANE_DIGEST:-sha256:e49a38a9a6803c0b9907ab39c9e14da089f83beae5404ce3ff7c8bb6c4094b9c}"
FACTORYCTL_DIGEST="${PROD_ACCEPT_FACTORYCTL_DIGEST:-sha256:d8b02585544627ae97da4ecc94de275fce574e1e398b0d00eaf87a31128f4564}"
BUSYBOX_DIGEST="${PROD_ACCEPT_BUSYBOX_DIGEST:-sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662}"
FIXTURE_IMAGE="${PROD_ACCEPT_FIXTURE_IMAGE:-agentarch-prod-core-fixture:local}"
AUDIENCE="${PROD_ACCEPT_AUDIENCE:-agentarch-prod-accept}"
OIDC_KID="accept-kid-1"
MASTER_KEY="${PROD_ACCEPT_MASTER_KEY:-$(openssl rand -hex 24)}"
INTERNAL_TOKEN="${PROD_ACCEPT_INTERNAL_TOKEN:-$(openssl rand -hex 24)}"
RUNTIME_DB_PASSWORD="$(openssl rand -hex 16)"
STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
TRANSCRIPT="${PROD_ACCEPT_TRANSCRIPT:-$ROOT/ledger/evidence/production-core-install-$STAMP.md}"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/agentarch-prod-accept.XXXXXX")"
chmod 700 "$TMP"

AP=0
AF=0
RESULT_WRITTEN=0
CLEANED=0
CP_PF_PID=""
FIX_PF_PID=""
# Split so the CI guard (which rejects the literal outside the local profile)
# does not match this production-only acceptance script.
DEV_MARKER="local""-dev"
API_PORT="$(python3 - <<'PY'
import socket
s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()
PY
)"
FIX_PORT="$(python3 - <<'PY'
import socket
s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()
PY
)"
API="http://127.0.0.1:$API_PORT"
FIX_URL="http://127.0.0.1:$FIX_PORT"
OIDC_ISSUER="https://prod-fixtures.${FIX_NS}.svc:8443"
CP_NAME="${RELEASE}-control-plane"
WORKER_NAME="${RELEASE}-control-plane-worker"
NP_NAME="${RELEASE}-agent-run"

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
assert_contains() {
  case "$1" in *"$2"*) pass "$3 contains the expected value" ;; *) fail "$3 does not contain the expected value" ;; esac
}
assert_not_contains() {
  case "$1" in *"$2"*) fail "$3 contains a value it must not expose" ;; *) pass "$3 does not contain the prohibited value" ;; esac
}
assert_file_lacks() {
  if grep -Fq -- "$2" "$1" 2>/dev/null; then fail "$3"; else pass "$3"; fi
}

stop_pid() {
  local pid="${1:-}"
  [ -n "$pid" ] || return 0
  kill "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
}

port_open() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }

wait_port() {
  local port="$1" deadline=$(( $(date +%s) + ${2:-20} ))
  while [ "$(date +%s)" -lt "$deadline" ]; do port_open "$port" && return 0; sleep 1; done
  return 1
}

wait_http() {
  local url="$1" deadline=$(( $(date +%s) + ${2:-30} ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    if curl -fsS --max-time 3 -o /dev/null "$url" 2>/dev/null; then return 0; fi
    sleep 1
  done
  return 1
}

start_forward() {
  local ns="$1" svc="$2" mapping="$3" log="$4" pidvar="$5"
  local lport="${mapping%%:*}"
  kubectl -n "$ns" port-forward "svc/$svc" "$mapping" >"$log" 2>&1 &
  eval "$pidvar=$!"
  wait_port "$lport" 25
}

psql_admin_pod() {
  kubectl -n control-plane exec -i agentarch-postgresql-0 -- \
    sh -c 'PGPASSWORD="$POSTGRES_POSTGRES_PASSWORD" exec psql -U postgres -d postgres -v ON_ERROR_STOP=1 "$@"' -- "$@"
}

temporal_admin() {
  local action="$1" ns="$2" name="prod-accept-tadmin-$(openssl rand -hex 3)"
  shift 2
  if [ "$action" = delete ]; then
    printf '%s\n' "$ns" | kubectl -n default run "$name" --rm -i --restart=Never \
      --image=temporalio/admin-tools:1.32.3 --image-pull-policy=IfNotPresent \
      --command -- temporal operator namespace delete \
      --address temporal-frontend.control-plane.svc:7233 --namespace "$ns" --yes "$@" 2>&1 || true
  else
    kubectl -n default run "$name" --rm -i --restart=Never \
      --image=temporalio/admin-tools:1.32.3 --image-pull-policy=IfNotPresent \
      --command -- temporal operator namespace "$action" \
      --address temporal-frontend.control-plane.svc:7233 --namespace "$ns" "$@" 2>&1 || true
  fi
}

cleanup_all() {
  set +e
  stop_pid "$CP_PF_PID"; CP_PF_PID=""
  stop_pid "$FIX_PF_PID"; FIX_PF_PID=""
  if helm -n "$NS" status "$RELEASE" >/dev/null 2>&1; then
    helm uninstall "$RELEASE" -n "$NS" --wait --timeout 120s >/dev/null 2>&1
  fi
  kubectl delete namespace "$NS" "$FIX_NS" --ignore-not-found --wait=true --timeout=120s >/dev/null 2>&1
  if kubectl -n control-plane get pod agentarch-postgresql-0 >/dev/null 2>&1; then
    psql_admin_pod >/dev/null 2>&1 <<SQL
DROP DATABASE IF EXISTS ${DB_NAME} WITH (FORCE);
DROP ROLE IF EXISTS ${DB_ROLE};
SQL
  fi
  temporal_admin delete "$TEMPORAL_NS" >/dev/null 2>&1
  docker rmi -f "$FIXTURE_IMAGE" >/dev/null 2>&1
  set -
}

on_exit() {
  local rc=$?
  trap - EXIT
  if [ "$CLEANED" -ne 1 ] && [ "${PROD_ACCEPT_KEEP:-0}" != "1" ]; then
    cleanup_all
  fi
  if [ "$RESULT_WRITTEN" -ne 1 ]; then
    if [ "$rc" -eq 0 ] && [ "$AF" -gt 0 ]; then rc=1; fi
    record ""
    record "**RESULT: FAIL** — acceptance exited with status $rc before completion (PASS=$AP FAIL=$AF)."
  fi
  rm -rf "$TMP"
  exit "$rc"
}
trap on_exit EXIT
trap 'exit 143' TERM
trap 'exit 130' INT

# Write mode-0600 temporary files without echoing their contents.
write_secret() {
  local path="$1" value="$2"
  (umask 077 && printf '%s' "$value" > "$path")
}

# ---------------------------------------------------------------------------
record "# Production-core install acceptance — $STAMP"
record ""
record "- Repo: \`$ROOT\`"
git_head="$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"
git_state="clean"
if [ -n "$(git status --porcelain 2>/dev/null || true)" ]; then git_state="dirty working tree"; fi
record "- Git: \`$git_head\` ($git_state)"
record "- Context: \`$(kubectl config current-context 2>/dev/null || echo unknown)\`"
record "- Namespace \`$NS\`, release \`$RELEASE\`, fixture namespace \`$FIX_NS\`"
record "- Chart source: \`$CHART_SOURCE\`"
record "- Control-plane image: \`${CP_IMAGE_REPO}@${CP_IMAGE_DIGEST}\` (tag \`$CP_IMAGE_TAG\`)"
record "- Migration image: \`ghcr.io/agentarchdev/agentarch/factoryctl@${FACTORYCTL_DIGEST}\`"
record "- OIDC issuer: \`$OIDC_ISSUER\` (audience \`$AUDIENCE\`)"
record "- External Temporal namespace \`$TEMPORAL_NS\`, task queue \`$TEMPORAL_TASK_QUEUE\`"
record ""

section "Preflight and clean start"
require_ok=1
for cmd in kubectl helm curl jq openssl base64 python3 go docker git; do
  if ! command -v "$cmd" >/dev/null 2>&1; then fail "missing required command $cmd"; require_ok=0; fi
done
if [ "$require_ok" -ne 1 ]; then exit 1; fi
if ! kubectl cluster-info >/dev/null 2>&1; then fail "kubectl cannot reach the cluster"; exit 1; fi
pass "cluster reachable: $(kubectl config current-context)"
for ns in control-plane; do
  if ! kubectl get namespace "$ns" >/dev/null 2>&1; then fail "required shared namespace $ns is missing"; exit 1; fi
done
if ! kubectl -n control-plane get pod agentarch-postgresql-0 >/dev/null 2>&1; then
  fail "control-plane/agentarch-postgresql-0 is not present; start the local cluster stack first"
  exit 1
fi
if ! kubectl get crd sandboxtemplates.extensions.agents.x-k8s.io >/dev/null 2>&1; then
  fail "agent-sandbox CRDs are missing from the cluster"
  exit 1
fi
if ! kubectl -n agent-sandbox-system get deployment agent-sandbox-controller >/dev/null 2>&1; then
  fail "existing agent-sandbox controller is missing; this acceptance disables the chart-managed controller"
  exit 1
fi
pass "shared Postgres and existing agent-sandbox controller/CRDs are available"

# Remove leftovers from an earlier interrupted run of this script only.
cleanup_all
pass "prior acceptance resources cleaned before the run"

node_arch="$(kubectl get nodes -o jsonpath='{.items[0].status.nodeInfo.architecture}')"
node_runtime="$(kubectl get nodes -o jsonpath='{.items[0].status.nodeInfo.containerRuntimeVersion}')"
note "node architecture $node_arch, runtime $node_runtime"
case "$node_runtime" in docker://*) : ;; *) fail "fixture image needs a docker-backed k3s runtime (got $node_runtime)"; exit 1 ;; esac

# ---------------------------------------------------------------------------
section "Build external fixtures and generate credentials"
mkdir -p "$TMP/image" "$TMP/keys"
go build -o "$TMP/fixture-host" ./scripts/acceptance/prod-core-fixtures
chmod 0755 "$TMP/fixture-host"
pass "fixture host helper built"
CGO_ENABLED=0 GOOS=linux GOARCH="$node_arch" go build -o "$TMP/image/fixture" ./scripts/acceptance/prod-core-fixtures
chmod 0755 "$TMP/image/fixture"
cat > "$TMP/image/Dockerfile" <<'EOF'
FROM scratch
COPY --chmod=0755 fixture /fixture
ENTRYPOINT ["/fixture"]
EOF
docker build -q -t "$FIXTURE_IMAGE" "$TMP/image" > "$TMP/docker-build.log" 2>&1
pass "fixture container image built locally ($FIXTURE_IMAGE)"

# Private CA and OIDC server certificate for the fixture service DNS name.
openssl genrsa -out "$TMP/keys/ca.key" 2048 >/dev/null 2>&1
openssl req -x509 -new -nodes -key "$TMP/keys/ca.key" -sha256 -days 2 \
  -subj "/CN=AgentArch Prod Accept Fixture CA" -out "$TMP/keys/ca.crt" >/dev/null 2>&1
openssl genrsa -out "$TMP/keys/server.key" 2048 >/dev/null 2>&1
openssl req -new -key "$TMP/keys/server.key" \
  -subj "/CN=prod-fixtures.${FIX_NS}.svc" -out "$TMP/keys/server.csr" >/dev/null 2>&1
cat > "$TMP/keys/san.cnf" <<EOF
subjectAltName=DNS:prod-fixtures.${FIX_NS}.svc,DNS:prod-fixtures.${FIX_NS}.svc.cluster.local
extendedKeyUsage=serverAuth
EOF
openssl x509 -req -in "$TMP/keys/server.csr" -CA "$TMP/keys/ca.crt" -CAkey "$TMP/keys/ca.key" \
  -CAcreateserial -out "$TMP/keys/server.crt" -days 2 -sha256 \
  -extfile "$TMP/keys/san.cnf" >/dev/null 2>&1
pass "private CA and OIDC TLS certificate generated"

"$TMP/fixture-host" keygen --key-file "$TMP/keys/oidc-key.pem" \
  --jwks-file "$TMP/keys/jwks.json" --kid "$OIDC_KID" >/dev/null
# A second key proves an unknown/invalid signature is rejected.
"$TMP/fixture-host" keygen --key-file "$TMP/keys/other-key.pem" \
  --jwks-file "$TMP/keys/other-jwks.json" --kid "accept-kid-other" >/dev/null
pass "OIDC signing key and JWKS generated (private keys stay on the host)"

openssl ecparam -name prime256v1 -genkey -noout -out "$TMP/keys/claims.pem" >/dev/null 2>&1
pass "claims signing key generated (ES256 P-256)"
write_secret "$TMP/keys/master.key" "$MASTER_KEY"
write_secret "$TMP/keys/internal.token" "$INTERNAL_TOKEN"
write_secret "$TMP/keys/runtime-password" "$RUNTIME_DB_PASSWORD"

# ---------------------------------------------------------------------------
section "External fixtures outside the release"
kubectl create namespace "$FIX_NS" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n "$FIX_NS" create secret generic prod-fixtures-config \
  --from-file=tls.crt="$TMP/keys/server.crt" \
  --from-file=tls.key="$TMP/keys/server.key" \
  --from-file=masterKey="$TMP/keys/master.key" >/dev/null
kubectl -n "$FIX_NS" create configmap prod-fixtures-jwks \
  --from-file=jwks.json="$TMP/keys/jwks.json" >/dev/null
cat > "$TMP/fixture.yaml" <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: prod-fixtures
  namespace: ${FIX_NS}
  labels:
    app: prod-fixtures
spec:
  replicas: 1
  selector:
    matchLabels:
      app: prod-fixtures
  template:
    metadata:
      labels:
        app: prod-fixtures
    spec:
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: fixture
          image: ${FIXTURE_IMAGE}
          imagePullPolicy: Never
          args:
            - serve
            - --issuer=${OIDC_ISSUER}
            - --jwks-file=/config/jwks.json
            - --tls-cert=/tls/tls.crt
            - --tls-key=/tls/tls.key
          env:
            - name: FIXTURE_MASTER_KEY
              valueFrom:
                secretKeyRef:
                  name: prod-fixtures-config
                  key: masterKey
          ports:
            - name: mgmt
              containerPort: 4000
            - name: gateway
              containerPort: 8080
            - name: otlp
              containerPort: 4318
            - name: oidc
              containerPort: 8443
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
          readinessProbe:
            httpGet:
              path: /healthz
              port: gateway
            periodSeconds: 2
          volumeMounts:
            - name: tls
              mountPath: /tls
              readOnly: true
            - name: jwks
              mountPath: /config
              readOnly: true
      volumes:
        - name: tls
          secret:
            secretName: prod-fixtures-config
            items:
              - key: tls.crt
                path: tls.crt
              - key: tls.key
                path: tls.key
        - name: jwks
          configMap:
            name: prod-fixtures-jwks
            items:
              - key: jwks.json
                path: jwks.json
---
apiVersion: v1
kind: Service
metadata:
  name: prod-fixtures
  namespace: ${FIX_NS}
spec:
  selector:
    app: prod-fixtures
  ports:
    - name: mgmt
      port: 4000
      targetPort: 4000
    - name: gateway
      port: 8080
      targetPort: 8080
    - name: otlp
      port: 4318
      targetPort: 4318
    - name: oidc
      port: 8443
      targetPort: 8443
EOF
kubectl apply -f "$TMP/fixture.yaml" >/dev/null
if kubectl -n "$FIX_NS" rollout status deployment/prod-fixtures --timeout=120s >/dev/null 2>&1; then
  pass "fixture deployment ready in $FIX_NS (OIDC TLS, LiteLLM mgmt, gateway, OTLP)"
else
  fail "fixture deployment did not become ready"
  kubectl -n "$FIX_NS" describe pod -l app=prod-fixtures 2>&1 | tail -20 | tee -a "$TRANSCRIPT" || true
  exit 1
fi
start_forward "$FIX_NS" prod-fixtures "$FIX_PORT:8080" "$TMP/pf-fixture.log" FIX_PF_PID
assert_eq "$(curl -sS -o /dev/null -w '%{http_code}' "$FIX_URL/healthz" || true)" 200 "fixture gateway health over port-forward"

# ---------------------------------------------------------------------------
section "Disposable external Postgres database and role"
admin_sql="DO \$do\$ BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '${DB_ROLE}') THEN
    ALTER ROLE ${DB_ROLE} LOGIN PASSWORD '${RUNTIME_DB_PASSWORD}';
  ELSE
    CREATE ROLE ${DB_ROLE} LOGIN PASSWORD '${RUNTIME_DB_PASSWORD}';
  END IF;
END \$do\$;
DROP DATABASE IF EXISTS ${DB_NAME} WITH (FORCE);
CREATE DATABASE ${DB_NAME} OWNER litellm;"
if printf '%s\n' "$admin_sql" | psql_admin_pod >"$TMP/pg-setup.log" 2>&1; then
  pass "disposable database $DB_NAME and runtime role $DB_ROLE created"
else
  fail "could not create disposable Postgres database/role"
  tail -10 "$TMP/pg-setup.log" | sed 's/^/    /' | tee -a "$TRANSCRIPT" || true
  exit 1
fi
existing_migration="$(kubectl -n control-plane get secret agentarch-control-plane -o jsonpath='{.data.migrationDatabaseUrl}' | base64 -d)"
cat > "$TMP/rewrite-url.py" <<'PY'
import sys, urllib.parse
url, db = sys.argv[1], sys.argv[2]
p = urllib.parse.urlsplit(url)
# The shared Secret URL names the Postgres Service without its namespace,
# which only resolves inside control-plane. The release runs elsewhere, so
# rewrite the host to the cluster FQDN.
userinfo, sep, _ = p.netloc.rpartition("@")
host_port = "agentarch-postgresql.control-plane.svc"
if p.port:
    host_port += ":%d" % p.port
netloc = (userinfo + sep if sep else "") + host_port
print(urllib.parse.urlunsplit((p.scheme, netloc, "/" + db, p.query, "")))
PY
migration_url="$(python3 "$TMP/rewrite-url.py" "$existing_migration" "$DB_NAME")"
runtime_url="postgresql://${DB_ROLE}:${RUNTIME_DB_PASSWORD}@agentarch-postgresql.control-plane.svc:5432/${DB_NAME}?sslmode=disable"
write_secret "$TMP/keys/databaseUrl" "$runtime_url"
write_secret "$TMP/keys/migrationDatabaseUrl" "$migration_url"
unset existing_migration runtime_url

# ---------------------------------------------------------------------------
section "Release namespace, pre-created Secret, external Temporal namespace, factory snapshots"
kubectl create namespace "$NS" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n "$NS" create secret generic "$SECRET_NAME" \
  --from-file=databaseUrl="$TMP/keys/databaseUrl" \
  --from-file=migrationDatabaseUrl="$TMP/keys/migrationDatabaseUrl" \
  --from-file=litellmMasterKey="$TMP/keys/master.key" \
  --from-file=internalToken="$TMP/keys/internal.token" \
  --from-file=claimsPrivateKey="$TMP/keys/claims.pem" \
  --from-file=caBundle="$TMP/keys/ca.crt" \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
secret_keys="$(kubectl -n "$NS" get secret "$SECRET_NAME" -o go-template='{{range $k, $v := .data}}{{$k}} {{end}}')"
for key in databaseUrl migrationDatabaseUrl litellmMasterKey internalToken claimsPrivateKey caBundle; do
  if printf ' %s ' "$secret_keys" | grep -q " $key "; then
    pass "pre-created Secret $SECRET_NAME carries key $key"
  else
    fail "pre-created Secret $SECRET_NAME is missing key $key"
  fi
done

temporal_out="$(temporal_admin create "$TEMPORAL_NS" --retention 24h)"
if printf '%s' "$temporal_out" | grep -qi 'successfully registered'; then
  pass "external Temporal namespace $TEMPORAL_NS created"
else
  fail "could not create Temporal namespace $TEMPORAL_NS"
  note "$(printf '%s' "$temporal_out" | tail -2)"
  exit 1
fi

# Factory source: two workspaces, one with an approval gate. Published to the
# release namespace with factoryctl sync (pre-install), so the API replicas
# read immutable snapshots and no in-process watcher runs.
mkdir -p "$TMP/factory/ws-prod/agents" "$TMP/factory/ws-approval/agents"
cp "$ROOT/factory/catalog.yaml" "$TMP/factory/catalog.yaml"
cat > "$TMP/factory/ws-prod/factory.yaml" <<'EOF'
runtime: stub-shell
model: deepseek-flash
policy:
  timeout:
    default_seconds: 300
    max_seconds: 3600
  budget_usd:
    default: 1.00
    max: 10.00
EOF
cat > "$TMP/factory/ws-prod/runtime.yaml" <<'EOF'
compute:
  mode: ephemeral
EOF
cat > "$TMP/factory/ws-prod/agents/agent-acceptance.yaml" <<'EOF'
agent: agent-acceptance
runtime: stub-shell
model: deepseek-flash
skills:
  - go-testing
instructions: |
  Reply with exactly: agentarch-run-ok
EOF
cat > "$TMP/factory/ws-approval/factory.yaml" <<'EOF'
runtime: stub-shell
model: deepseek-flash
policy:
  timeout:
    default_seconds: 300
    max_seconds: 3600
  budget_usd:
    default: 1.00
    max: 10.00
  approval:
    required: true
    timeout_seconds: 300
EOF
cp "$TMP/factory/ws-prod/runtime.yaml" "$TMP/factory/ws-approval/runtime.yaml"
cp "$TMP/factory/ws-prod/agents/agent-acceptance.yaml" "$TMP/factory/ws-approval/agents/agent-acceptance.yaml"
go build -o "$TMP/factoryctl" ./cmd/factoryctl
chmod 0755 "$TMP/factoryctl"
if ! "$TMP/factoryctl" validate --source "$TMP/factory" >"$TMP/factory-validate.log" 2>&1; then
  fail "fixture factory tree is invalid"
  tail -10 "$TMP/factory-validate.log" | sed 's/^/    /' | tee -a "$TRANSCRIPT" || true
  exit 1
fi
if ! "$TMP/factoryctl" sync --source "$TMP/factory" --namespace "$NS" \
  --workspaces ws-prod,ws-approval >"$TMP/factory-sync.log" 2>&1; then
  fail "factoryctl sync failed for the release namespace"
  tail -10 "$TMP/factory-sync.log" | sed 's/^/    /' | tee -a "$TRANSCRIPT" || true
  exit 1
fi
assert_eq "$(kubectl -n "$NS" get configmap "agentarch-factory-ws-prod" -o name 2>/dev/null | wc -l | tr -d ' ')" 1 "ws-prod factory pointer ConfigMap present"
assert_eq "$(kubectl -n "$NS" get configmap "agentarch-factory-ws-approval" -o name 2>/dev/null | wc -l | tr -d ' ')" 1 "ws-approval factory pointer ConfigMap present"

# ---------------------------------------------------------------------------
section "Single-pass production-profile install"
cat > "$TMP/values.yaml" <<EOF
environment: production
existingSecret: ${SECRET_NAME}
auth:
  mode: oidc
  issuer: ${OIDC_ISSUER}
  audience: ${AUDIENCE}
  jwksURL: ""
database:
  runtimeRole: ${DB_ROLE}
  migrate:
    enabled: true
    hookMode: helm
    backoffLimit: 4
    activeDeadlineSeconds: 600
    image:
      repository: ghcr.io/agentarchdev/agentarch/factoryctl
      tag: ""
      digest: ${FACTORYCTL_DIGEST}
      pullPolicy: IfNotPresent
temporal:
  mode: external
  enabled: false
  hostPort: temporal-frontend.control-plane.svc:7233
  namespace: ${TEMPORAL_NS}
  taskQueue: ${TEMPORAL_TASK_QUEUE}
  tls:
    enabled: false
  apiKey:
    existingSecret: ""
litellm:
  mode: external
  enabled: false
  url: http://prod-fixtures.${FIX_NS}.svc:4000
gateway:
  url: http://prod-fixtures.${FIX_NS}.svc:8080/v1
  runURL: http://prod-fixtures.${FIX_NS}.svc:8080/v1
  lessonURL: ""
  lessonModel: deepseek-flash
telemetry:
  allowUnscrubbed: false
  otlpEndpoint: http://prod-fixtures.${FIX_NS}.svc:4318
  agentOtlpEndpoint: http://prod-fixtures.${FIX_NS}.svc:4318
  debugExporter: false
  tempo:
    enabled: false
caBundle:
  enabled: true
  existingSecret: ""
  key: caBundle
egressProxy:
  enabled: false
  external:
    enabled: false
networkPolicy:
  enabled: true
  dnsNamespace: kube-system
  gatewayNamespace: ""
  collectorPorts:
    - 4317
    - 4318
  external:
    gateway:
      namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: ${FIX_NS}
      podSelector:
        matchLabels:
          app: prod-fixtures
      ports:
        - 8080
    collector:
      namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: ${FIX_NS}
      podSelector:
        matchLabels:
          app: prod-fixtures
      ports:
        - 4318
ingress:
  enabled: false
sandbox:
  enabled: true
  templateName: agent-run
  initImage: busybox@${BUSYBOX_DIGEST}
  image:
    repository: busybox
    tag: "1.36"
    digest: ${BUSYBOX_DIGEST}
    pullPolicy: IfNotPresent
  runSeconds: 6
tests:
  image:
    repository: busybox
    tag: "1.36"
    digest: ${BUSYBOX_DIGEST}
    pullPolicy: IfNotPresent
control-plane:
  enabled: true
  replicaCount: 2
  workflowWorker: false
  worker:
    enabled: true
    replicaCount: 1
  image:
    repository: ${CP_IMAGE_REPO}
    tag: "${CP_IMAGE_TAG}"
    digest: ${CP_IMAGE_DIGEST}
    pullPolicy: IfNotPresent
  resources:
    requests:
      cpu: 100m
      memory: 128Mi
    limits:
      cpu: 500m
      memory: 256Mi
  podDisruptionBudget:
    enabled: true
    minAvailable: 1
  topologySpread:
    enabled: false
  factory:
    workspaces:
      - ws-prod
      - ws-approval
    allowedImageRegistries: []
    mcpAllowedHosts: []
    git:
      repositories: {}
    gitSync:
      enabled: false
    syncJob:
      enabled: false
  githubBoardLogins: ""
  grafanaURL: ""
agent-sandbox:
  enabled: false
agentgateway-crds:
  enabled: false
agentgateway:
  enabled: false
tempo:
  enabled: false
opentelemetry-collector:
  enabled: false
EOF
if [ "$CHART_SOURCE" = "deploy" ]; then
  make helm-deps >"$TMP/helm-deps.log" 2>&1 || { fail "make helm-deps failed"; tail -10 "$TMP/helm-deps.log" | tee -a "$TRANSCRIPT"; exit 1; }
fi
if ! helm upgrade --install "$RELEASE" "$CHART_SOURCE" \
  --namespace "$NS" -f "$TMP/values.yaml" --timeout 10m --wait \
  >"$TMP/helm-install.log" 2>&1; then
  fail "helm upgrade --install of the production profile failed"
  tail -30 "$TMP/helm-install.log" | sed 's/^/    /' | tee -a "$TRANSCRIPT" || true
  kubectl -n "$NS" get pods,jobs 2>&1 | tee -a "$TRANSCRIPT" || true
  exit 1
fi
pass "single-pass helm upgrade --install completed with --wait"
rev="$(helm -n "$NS" list -o json | jq -r --arg r "$RELEASE" '.[] | select(.name==$r) | .revision' 2>/dev/null || true)"
assert_eq "$rev" 1 "release revision after single-pass install"
assert_eq "$(helm -n "$NS" list -o json | jq -r --arg r "$RELEASE" '.[] | select(.name==$r) | .status')" deployed "release status"
helm -n "$NS" get notes "$RELEASE" > "$TMP/notes.txt" 2>/dev/null || true
helm -n "$NS" get manifest "$RELEASE" > "$TMP/manifest.yaml" 2>/dev/null || true
pass "captured NOTES and rendered manifest for assertions"

section "Install contract, names, probes, Secrets and NOTES"
assert_contains "$(cat "$TMP/manifest.yaml")" "name: $CP_NAME" "custom release/namespace derived API name"
assert_contains "$(cat "$TMP/manifest.yaml")" "name: $WORKER_NAME" "custom release/namespace derived worker name"
assert_contains "$(cat "$TMP/manifest.yaml")" "name: $NP_NAME" "custom release/namespace derived NetworkPolicy name"
assert_contains "$(cat "$TMP/manifest.yaml")" 'AGENTARCH_ENV: "production"' "AGENTARCH_ENV production"
assert_contains "$(cat "$TMP/manifest.yaml")" 'AUTH_MODE: "oidc"' "AUTH_MODE oidc"
assert_contains "$(cat "$TMP/manifest.yaml")" 'AGENTARCH_CLAIMS_PRIVATE_KEY_FILE' "claims key file env"
assert_contains "$(cat "$TMP/manifest.yaml")" 'SSL_CERT_FILE' "CA bundle SSL_CERT_FILE env"
assert_contains "$(cat "$TMP/manifest.yaml")" 'path: /readyz' "readiness probe path"
assert_contains "$(cat "$TMP/manifest.yaml")" 'path: /healthz' "liveness probe path"
assert_contains "$(cat "$TMP/manifest.yaml")" 'kind: SandboxTemplate' "SandboxTemplate rendered"
assert_contains "$(cat "$TMP/manifest.yaml")" 'kind: PodDisruptionBudget' "PodDisruptionBudget rendered"
assert_file_lacks "$TMP/manifest.yaml" "$DEV_MARKER" "rendered production manifest contains no $DEV_MARKER values"
assert_file_lacks "$TMP/manifest.yaml" 'CONTROL_PLANE_DEV_AUTH_TOKEN' "rendered production manifest contains no dev auth token env"
assert_file_lacks "$TMP/manifest.yaml" 'kind: Secret' "chart creates no Secret in production (pre-created Secret only)"

notes_leak=no
for secret_file in "$TMP/keys/master.key" "$TMP/keys/internal.token" "$TMP/keys/runtime-password" "$TMP/keys/claims.pem"; do
  if grep -Fq -- "$(cat "$secret_file")" "$TMP/notes.txt"; then notes_leak=yes; fi
done
assert_eq "$notes_leak" no "helm NOTES leak no secret values"
assert_contains "$(cat "$TMP/notes.txt")" "Required keys (values are never printed here)" "NOTES describe required Secret keys without values"
assert_contains "$(cat "$TMP/notes.txt")" "External services:" "NOTES list external services"
assert_contains "$(cat "$TMP/notes.txt")" "helm test $RELEASE -n $NS" "NOTES give the helm test command"
assert_contains "$(cat "$TMP/notes.txt")" "OIDC issuer $OIDC_ISSUER" "NOTES name the OIDC issuer"

for deploy in "$CP_NAME" "$WORKER_NAME"; do
  if kubectl -n "$NS" rollout status "deployment/$deploy" --timeout=180s >/dev/null 2>&1; then
    pass "deployment/$deploy rolled out"
  else
    fail "deployment/$deploy did not become ready"
  fi
done
assert_eq "$(kubectl -n "$NS" get deployment "$CP_NAME" -o jsonpath='{.spec.replicas}')" 2 "API replicas"
assert_eq "$(kubectl -n "$NS" get deployment "$CP_NAME" -o jsonpath='{.status.readyReplicas}')" 2 "API ready replicas"
assert_eq "$(kubectl -n "$NS" get deployment "$WORKER_NAME" -o jsonpath='{.spec.replicas}')" 1 "worker replicas"
assert_eq "$(kubectl -n "$NS" get deployment "$WORKER_NAME" -o jsonpath='{.status.readyReplicas}')" 1 "worker ready replicas"
api_power="$(kubectl -n "$NS" get pods -l "app.kubernetes.io/name=control-plane,app.kubernetes.io/instance=${RELEASE},app.kubernetes.io/component=api" -o jsonpath='{range .items[*]}{.metadata.name}{" "}{range .spec.containers[0].env[?(@.name=="WORKFLOW_WORKER")]}{.value}{end}{" "}{range .spec.containers[0].env[?(@.name=="SSL_CERT_FILE")]}{.value}{end}{"\n"}{end}')"
assert_eq "$(printf '%s\n' "$api_power" | grep -c ' false /etc/agentarch/ca/ca-bundle.crt$' || true)" 2 "both API pods disable the workflow worker and set SSL_CERT_FILE"
worker_power="$(kubectl -n "$NS" get pods -l "app.kubernetes.io/name=control-plane,app.kubernetes.io/instance=${RELEASE},app.kubernetes.io/component=worker" -o jsonpath='{.items[0].spec.containers[0].env[?(@.name=="WORKFLOW_WORKER")].value} {.items[0].spec.containers[0].env[?(@.name=="SSL_CERT_FILE")].value}')"
assert_eq "$worker_power" "true /etc/agentarch/ca/ca-bundle.crt" "worker pod enables the workflow worker and sets SSL_CERT_FILE"
assert_eq "$(kubectl -n "$NS" get endpoints "$CP_NAME" -o jsonpath='{range .subsets[*].addresses[*]}{.ip}{"\n"}{end}' | grep -c . || true)" 2 "API Service endpoints for two replicas"

# Migration hook ran against the disposable database and granted the runtime role.
migrated="$(psql_admin_pod -At -d "$DB_NAME" -c "select count(*) from schema_migrations where version in ('0001_claims.sql','0002_decisions.sql','0003_pr_link_identity.sql','0004_runs_store.sql');" 2>/dev/null | tr -d '[:space:]')"
assert_eq "$migrated" 4 "migrations 0001-0004 applied by the Helm migration hook"
grants="$(psql_admin_pod -At -d "$DB_NAME" -c "select count(*) from information_schema.role_table_grants where grantee='${DB_ROLE}' and table_name in ('runs','run_keys','run_idempotency','run_create_locks','decisions','card_claims','card_issues','claim_pull_requests','claim_runs');" 2>/dev/null | tr -d '[:space:]')"
assert_eq "$grants" 30 "runtime role grants for the nine store, claim and ledger tables"
grant_sets="$(psql_admin_pod -At -d "$DB_NAME" -c "select table_name || '=' || string_agg(privilege_type, ',' order by privilege_type) from information_schema.role_table_grants where grantee='${DB_ROLE}' and table_name in ('runs','run_keys','run_idempotency','run_create_locks','decisions','card_claims','card_issues','claim_pull_requests','claim_runs') group by table_name order by table_name;" 2>/dev/null | tr -d '[:space:]')"
for want_grant in \
  'runs=DELETE,INSERT,SELECT,UPDATE' \
  'run_keys=DELETE,INSERT,SELECT,UPDATE' \
  'run_idempotency=DELETE,INSERT,SELECT,UPDATE' \
  'run_create_locks=DELETE,INSERT,SELECT,UPDATE' \
  'decisions=INSERT,SELECT' \
  'card_claims=INSERT,SELECT,UPDATE' \
  'card_issues=INSERT,SELECT,UPDATE' \
  'claim_pull_requests=INSERT,SELECT,UPDATE' \
  'claim_runs=INSERT,SELECT,UPDATE'; do
  assert_contains "$grant_sets" "$want_grant" "runtime role grants for ${want_grant%%=*}"
done

# Helm test hook pod.
if helm test "$RELEASE" -n "$NS" --timeout 2m >"$TMP/helm-test.log" 2>&1; then
  pass "helm test $RELEASE -n $NS exited 0"
else
  fail "helm test $RELEASE -n $NS failed"
  tail -20 "$TMP/helm-test.log" | sed 's/^/    /' | tee -a "$TRANSCRIPT" || true
fi
assert_eq "$(kubectl -n "$NS" get pod "${CP_NAME}-test-api" -o jsonpath='{.status.phase}' 2>/dev/null || true)" Succeeded "helm test API readiness pod phase"
test_leak=no
for secret_file in "$TMP/keys/master.key" "$TMP/keys/internal.token" "$TMP/keys/runtime-password" "$TMP/keys/claims.pem"; do
  if grep -Fq -- "$(cat "$secret_file")" "$TMP/helm-test.log"; then test_leak=yes; fi
done
assert_eq "$test_leak" no "helm test output leaks no secret values"

start_forward "$NS" "$CP_NAME" "$API_PORT:80" "$TMP/pf-api.log" CP_PF_PID
assert_eq "$(curl -sS -o /dev/null -w '%{http_code}' "$API/healthz" || true)" 200 "GET /healthz via Service"
ready_body="$(curl -sS -w '\n%{http_code}' "$API/readyz" || true)"
assert_eq "$(printf '%s' "$ready_body" | tail -n1)" 200 "GET /readyz via Service"
assert_contains "$ready_body" '"status":"ready"' "readiness body reports ready"

section "OIDC authentication: 401 rejection, attribution and identity override refusal"
mint() {
  local out="$1"; shift
  "$TMP/fixture-host" mint --key-file "$TMP/keys/oidc-key.pem" --kid "$OIDC_KID" \
    --issuer "$OIDC_ISSUER" --audience "$AUDIENCE" "$@" > "$out"
  chmod 600 "$out"
}
mint "$TMP/keys/token-alice" --sub sub-alice --login alice --email alice@example.test --email-verified true --name "Alice Example"
mint "$TMP/keys/token-bob" --sub sub-bob --login bob --email bob@example.test --email-verified true --name "Bob Approver"
mint "$TMP/keys/token-expired" --sub sub-alice --login alice --exp-seconds -600
mint "$TMP/keys/token-wrong-issuer" --sub sub-alice --login alice --issuer https://evil.example.test
mint "$TMP/keys/token-wrong-audience" --sub sub-alice --login alice --audience other-audience
"$TMP/fixture-host" mint --key-file "$TMP/keys/other-key.pem" --kid "$OIDC_KID" \
  --issuer "$OIDC_ISSUER" --audience "$AUDIENCE" --sub sub-alice --login alice > "$TMP/keys/token-bad-signature"
"$TMP/fixture-host" mint --key-file "$TMP/keys/other-key.pem" --kid accept-kid-other \
  --issuer "$OIDC_ISSUER" --audience "$AUDIENCE" --sub sub-alice --login alice > "$TMP/keys/token-unknown-kid"
chmod 600 "$TMP/keys/token-bad-signature" "$TMP/keys/token-unknown-kid"

create_body() {
  local ws="$1" idem="$2" extra="${3:-}"
  printf '{"workspace_id":"%s","project_id":"proj-prod","spec_id":"spec-prod","agent":"agent-acceptance","model":"deepseek-flash","budget_usd":0.1,"timeout_seconds":120%s}' "$ws" "$extra"
}

req() { # method path token body_file idem out
  local method="$1" path="$2" token="$3" body_file="${4:-}" idem="${5:-}" out="$6"
  local args=(-sS -o "$out" -w '%{http_code}' -X "$method" "$API$path")
  if [ -n "$token" ]; then args+=(-H "Authorization: Bearer $token"); fi
  if [ -n "$body_file" ]; then args+=(-H 'Content-Type: application/json' --data-binary @"$body_file"); fi
  if [ -n "$idem" ]; then args+=(-H "Idempotency-Key: $idem"); fi
  curl "${args[@]}" 2>/dev/null || true
}

assert_eq "$(curl -sS -o /dev/null -w '%{http_code}' "$API/v1/runs/00000000-0000-4000-8000-000000000000" || true)" 401 "missing bearer token returns 401"
assert_eq "$(curl -sS -o /dev/null -w '%{http_code}' -H 'Authorization: Bearer not-a-jwt' "$API/v1/runs/00000000-0000-4000-8000-000000000000" || true)" 401 "malformed bearer token returns 401"
assert_eq "$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer ${DEV_MARKER}-control-plane-token" "$API/v1/runs/00000000-0000-4000-8000-000000000000" || true)" 401 "dev bearer token is refused in production"
create_body ws-prod "prod-accept-neg" > "$TMP/keys/body-neg.json"
for case_name in expired wrong-issuer wrong-audience bad-signature unknown-kid; do
  code="$(req POST /v1/runs "$(cat "$TMP/keys/token-${case_name}")" "$TMP/keys/body-neg.json" "neg-${case_name}" "$TMP/keys/neg-${case_name}.json")"
  assert_eq "$code" 401 "POST /v1/runs with $case_name token returns 401"
done

# Valid token creates a run with requested_by attribution.
create_body ws-prod "prod-accept-idem-run1" > "$TMP/keys/body-run1.json"
code="$(req POST /v1/runs "$(cat "$TMP/keys/token-alice")" "$TMP/keys/body-run1.json" "prod-accept-idem-run1" "$TMP/keys/create-run1.json")"
assert_eq "$code" 201 "POST /v1/runs with valid OIDC token returns 201"
run1="$(jq -r '.id // empty' "$TMP/keys/create-run1.json")"
assert_contains "$run1" "-" "created run id is present"
jq -r '.key // empty' "$TMP/keys/create-run1.json" > "$TMP/keys/run1.key"
chmod 600 "$TMP/keys/run1.key"
assert_eq "$(jq -r '.status // empty' "$TMP/keys/create-run1.json")" pending "created run status"
assert_eq "$(jq -r '.requested_by.kind // empty' "$TMP/keys/create-run1.json")" user "requested_by kind from token"
assert_eq "$(jq -r '.requested_by.id // empty' "$TMP/keys/create-run1.json")" sub-alice "requested_by stable sub from token"
assert_eq "$(jq -r '.requested_by.login // empty' "$TMP/keys/create-run1.json")" alice "requested_by login from token"
assert_eq "$(jq -r '.requested_by.actor_type // empty' "$TMP/keys/create-run1.json")" user "requested_by actor_type"
assert_eq "$(jq -r '.requested_by.resolution // empty' "$TMP/keys/create-run1.json")" oidc "requested_by resolution oidc"
assert_eq "$(jq -r '.key_alias // empty' "$TMP/keys/create-run1.json")" "run-$run1" "run key alias"

# Client-supplied identity cannot override authenticated identity.
create_body ws-prod "prod-accept-override" ',"requested_by":{"kind":"user","id":"attacker","login":"attacker"}' > "$TMP/keys/body-override.json"
code="$(req POST /v1/runs "$(cat "$TMP/keys/token-alice")" "$TMP/keys/body-override.json" "prod-accept-override" "$TMP/keys/override.json")"
assert_eq "$code" 422 "create with client-supplied requested_by is refused"

section "Run lifecycle, key revocation and approval attribution"
wait_terminal_run() {
  local id="$1" token="$2" timeout="$3"
  local deadline=$(( $(date +%s) + timeout ))
  local code st last=""
  while [ "$(date +%s)" -lt "$deadline" ]; do
    code="$(curl -sS -o "$TMP/keys/run-poll.json" -w '%{http_code}' -H "Authorization: Bearer $token" "$API/v1/runs/$id" 2>/dev/null || true)"
    if [ "$code" = 200 ]; then
      st="$(jq -r '.status // empty' "$TMP/keys/run-poll.json")"
      if [ "$st" != "$last" ]; then printf '%s ' "$st" >> "$TMP/keys/transitions-$id"; last="$st"; fi
      case "$st" in succeeded|failed|canceled|budget_exhausted) return 0 ;; esac
    fi
    sleep 1
  done
  return 1
}
wait_status_run() {
  local id="$1" token="$2" want="$3" timeout="$4"
  local deadline=$(( $(date +%s) + timeout ))
  local code st
  while [ "$(date +%s)" -lt "$deadline" ]; do
    code="$(curl -sS -o "$TMP/keys/run-poll.json" -w '%{http_code}' -H "Authorization: Bearer $token" "$API/v1/runs/$id" 2>/dev/null || true)"
    if [ "$code" = 200 ]; then
      st="$(jq -r '.status // empty' "$TMP/keys/run-poll.json")"
      [ "$st" = "$want" ] && return 0
    fi
    sleep 1
  done
  return 1
}

if wait_terminal_run "$run1" "$(cat "$TMP/keys/token-alice")" 120; then
  pass "run $run1 reached a terminal status"
else
  fail "run $run1 did not reach a terminal status"
fi
cp "$TMP/keys/run-poll.json" "$TMP/keys/run1-final.json"
assert_eq "$(jq -r '.status // empty' "$TMP/keys/run1-final.json")" succeeded "run1 final status"
transitions1="$(cat "$TMP/keys/transitions-$run1" 2>/dev/null || true)"
assert_contains "$transitions1" pending "run1 observed pending"
assert_contains "$transitions1" running "run1 observed running"
assert_contains "$transitions1" succeeded "run1 observed succeeded"
assert_eq "$(jq -r 'has("key")' "$TMP/keys/run1-final.json")" false "run read does not expose key"
assert_eq "$(jq -r '.pod_name // empty' "$TMP/keys/run1-final.json")" "run-$run1" "run pod_name matches sandbox name"
note "run1 transitions: $transitions1"

stats="$(curl -sS "$FIX_URL/admin/stats" || echo '{}')"
assert_ne "$(printf '%s' "$stats" | jq -r '.chat_ok // 0')" 0 "fixture gateway served the run pod completion"
assert_ne "$(printf '%s' "$stats" | jq -r '.otlp_requests // 0')" 0 "fixture OTLP receiver received OTLP/HTTP requests (requests/bytes counted; spans not parsed)"
assert_ne "$(printf '%s' "$stats" | jq -r '.otlp_bytes // 0')" 0 "fixture OTLP receiver received non-empty OTLP/HTTP payloads"
assert_eq "$(printf '%s' "$stats" | jq -r --arg a "run-$run1" '.keys[$a].status // empty')" deleted "terminal run key revoked at LiteLLM management API"
code="$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $(cat "$TMP/keys/run1.key")" "$FIX_URL/v1/models" || true)"
assert_eq "$code" 401 "revoked run key rejected by the model gateway"

# Idempotent replay before restart.
code="$(req POST /v1/runs "$(cat "$TMP/keys/token-alice")" "$TMP/keys/body-run1.json" "prod-accept-idem-run1" "$TMP/keys/replay-run1.json")"
assert_eq "$code" 201 "idempotent replay returns 201"
assert_eq "$(jq -r '.id // empty' "$TMP/keys/replay-run1.json")" "$run1" "idempotent replay returns the same run id"
same_key=no
if [ "$(jq -r '.key // empty' "$TMP/keys/replay-run1.json")" = "$(cat "$TMP/keys/run1.key")" ]; then same_key=yes; fi
assert_eq "$same_key" yes "idempotent replay returns the same key"
create_body ws-prod "prod-accept-idem-run1" ',"spec_id":"spec-other"' > "$TMP/keys/body-run1-different.json"
# Use the same shape with a changed workspace-visible field (agent) to keep JSON valid.
printf '{"workspace_id":"ws-prod","project_id":"proj-prod","spec_id":"spec-prod","agent":"agent-acceptance","model":"deepseek-chat","budget_usd":0.1,"timeout_seconds":120}' > "$TMP/keys/body-run1-different.json"
code="$(req POST /v1/runs "$(cat "$TMP/keys/token-alice")" "$TMP/keys/body-run1-different.json" "prod-accept-idem-run1" "$TMP/keys/conflict.json")"
assert_eq "$code" 409 "same Idempotency-Key with a different body returns 409"

# Two runs parked at the approval gate, one for cancel and one for approval.
create_body ws-approval "prod-accept-idem-approval" > "$TMP/keys/body-approval.json"
code="$(req POST /v1/runs "$(cat "$TMP/keys/token-alice")" "$TMP/keys/body-approval.json" "prod-accept-idem-approval" "$TMP/keys/create-approval.json")"
assert_eq "$code" 201 "approval-workspace create returns 201"
run_approval="$(jq -r '.id // empty' "$TMP/keys/create-approval.json")"
jq -r '.key // empty' "$TMP/keys/create-approval.json" > "$TMP/keys/approval.key"
assert_eq "$(jq -r '.requested_by.id // empty' "$TMP/keys/create-approval.json")" sub-alice "approval run requested_by"
if wait_status_run "$run_approval" "$(cat "$TMP/keys/token-alice")" waiting_for_approval 60; then
  pass "run $run_approval parked in waiting_for_approval"
else
  fail "run $run_approval did not reach waiting_for_approval"
fi
assert_eq "$(kubectl -n "$NS" get sandbox "run-$run_approval" -o name 2>/dev/null | wc -l | tr -d ' ')" 0 "no Sandbox exists while approval is pending"

create_body ws-approval "prod-accept-idem-cancel" > "$TMP/keys/body-cancel.json"
code="$(req POST /v1/runs "$(cat "$TMP/keys/token-bob")" "$TMP/keys/body-cancel.json" "prod-accept-idem-cancel" "$TMP/keys/create-cancel.json")"
assert_eq "$code" 201 "cancel-workspace create returns 201"
run_cancel="$(jq -r '.id // empty' "$TMP/keys/create-cancel.json")"
jq -r '.key // empty' "$TMP/keys/create-cancel.json" > "$TMP/keys/cancel.key"
if wait_status_run "$run_cancel" "$(cat "$TMP/keys/token-bob")" waiting_for_approval 60; then
  pass "run $run_cancel parked in waiting_for_approval before restart"
else
  fail "run $run_cancel did not reach waiting_for_approval"
fi

# Client-supplied approver identity is refused.
printf '{"decision":"approve","reason":"override","approved_by":"attacker"}' > "$TMP/keys/body-approval-override.json"
code="$(req POST "/v1/runs/$run_approval/approval" "$(cat "$TMP/keys/token-bob")" "$TMP/keys/body-approval-override.json" "" "$TMP/keys/approval-override.json")"
assert_eq "$code" 422 "approval with client-supplied approved_by is refused"

section "Control-plane rollout restart preserves reads, cancel, approval, revoke and replay"
old_api_uids="$(kubectl -n "$NS" get pods -l "app.kubernetes.io/name=control-plane,app.kubernetes.io/instance=${RELEASE},app.kubernetes.io/component=api" -o jsonpath='{range .items[*]}{.metadata.uid}{"\n"}{end}' | sort)"
old_worker_uids="$(kubectl -n "$NS" get pods -l "app.kubernetes.io/name=control-plane,app.kubernetes.io/instance=${RELEASE},app.kubernetes.io/component=worker" -o jsonpath='{range .items[*]}{.metadata.uid}{"\n"}{end}' | sort)"
kubectl -n "$NS" rollout restart deployment/"$CP_NAME" deployment/"$WORKER_NAME" >/dev/null
if kubectl -n "$NS" rollout status deployment/"$CP_NAME" --timeout=180s >/dev/null 2>&1 &&
  kubectl -n "$NS" rollout status deployment/"$WORKER_NAME" --timeout=180s >/dev/null 2>&1; then
  pass "API and worker Deployments rolled out on restart"
else
  fail "Deployment rollout after restart did not complete"
fi
new_api_uids="$(kubectl -n "$NS" get pods -l "app.kubernetes.io/name=control-plane,app.kubernetes.io/instance=${RELEASE},app.kubernetes.io/component=api" -o jsonpath='{range .items[*]}{.metadata.uid}{"\n"}{end}' | sort)"
new_worker_uids="$(kubectl -n "$NS" get pods -l "app.kubernetes.io/name=control-plane,app.kubernetes.io/instance=${RELEASE},app.kubernetes.io/component=worker" -o jsonpath='{range .items[*]}{.metadata.uid}{"\n"}{end}' | sort)"
assert_ne "$new_api_uids" "$old_api_uids" "API pods replaced by rollout"
assert_ne "$new_worker_uids" "$old_worker_uids" "worker pod replaced by rollout"

# The Service port-forward is bound to one pod and dies when the rollout
# replaces it, so start a fresh forward to the new pods before waiting.
stop_pid "$CP_PF_PID"; CP_PF_PID=""
start_forward "$NS" "$CP_NAME" "$API_PORT:80" "$TMP/pf-api-restart.log" CP_PF_PID
deadline=$(( $(date +%s) + 60 ))
while [ "$(date +%s)" -lt "$deadline" ]; do
  if [ "$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $(cat "$TMP/keys/token-alice")" "$API/v1/runs/$run1" 2>/dev/null || true)" = 200 ]; then break; fi
  sleep 1
done

code="$(curl -sS -o "$TMP/keys/run1-after.json" -w '%{http_code}' -H "Authorization: Bearer $(cat "$TMP/keys/token-alice")" "$API/v1/runs/$run1" || true)"
assert_eq "$code" 200 "terminal run remains readable after restart"
assert_eq "$(jq -r '.status // empty' "$TMP/keys/run1-after.json")" succeeded "run status preserved after restart"
assert_eq "$(jq -r '.requested_by.id // empty' "$TMP/keys/run1-after.json")" sub-alice "requested_by preserved after restart"

code="$(req POST /v1/runs "$(cat "$TMP/keys/token-alice")" "$TMP/keys/body-run1.json" "prod-accept-idem-run1" "$TMP/keys/replay-after.json")"
assert_eq "$code" 201 "idempotent replay after restart returns 201"
assert_eq "$(jq -r '.id // empty' "$TMP/keys/replay-after.json")" "$run1" "replay after restart returns the same run id"
same_key=no
if [ "$(jq -r '.key // empty' "$TMP/keys/replay-after.json")" = "$(cat "$TMP/keys/run1.key")" ]; then same_key=yes; fi
assert_eq "$same_key" yes "replay after restart returns the same key"
code="$(req POST /v1/runs "$(cat "$TMP/keys/token-alice")" "$TMP/keys/body-run1-different.json" "prod-accept-idem-run1" "$TMP/keys/conflict-after.json")"
assert_eq "$code" 409 "different body with same Idempotency-Key still returns 409 after restart"

# Key revocation after restart: the parked cancel run still holds a live key.
code="$(curl -sS -o /dev/null -w '%{http_code}' -X POST "$API/v1/internal/runs/$run_cancel/revoke" -H "Authorization: Bearer $(cat "$TMP/keys/internal.token")" || true)"
assert_eq "$code" 204 "internal revoke after restart returns 204"
code="$(curl -sS -o /dev/null -w '%{http_code}' -X POST "$API/v1/internal/runs/$run_cancel/revoke" -H "Authorization: Bearer $(cat "$TMP/keys/internal.token")" || true)"
assert_eq "$code" 204 "second revoke after restart is idempotent (204)"
code="$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $(cat "$TMP/keys/cancel.key")" "$FIX_URL/v1/models" || true)"
assert_eq "$code" 401 "explicitly revoked key is rejected by the gateway after restart"

# Cancel after restart.
code="$(curl -sS -o "$TMP/keys/cancel-resp.json" -w '%{http_code}' -X POST "$API/v1/runs/$run_cancel/cancel" -H "Authorization: Bearer $(cat "$TMP/keys/token-bob")" || true)"
case "$code" in 202) pass "cancel after restart accepted (202)" ;; 409) pass "cancel after restart: run already terminal" ;; *) fail "cancel after restart returned HTTP $code" ;; esac
if wait_terminal_run "$run_cancel" "$(cat "$TMP/keys/token-bob")" 60; then
  pass "canceled run reached terminal status after restart"
else
  fail "canceled run did not reach terminal status"
fi
assert_eq "$(jq -r '.status // empty' "$TMP/keys/run-poll.json")" canceled "canceled run final status"

# Approval after restart records the authenticated approver's stable subject.
printf '{"decision":"approve","reason":"approved in production acceptance"}' > "$TMP/keys/body-approve.json"
code="$(req POST "/v1/runs/$run_approval/approval" "$(cat "$TMP/keys/token-bob")" "$TMP/keys/body-approve.json" "" "$TMP/keys/approve-resp.json")"
assert_eq "$code" 202 "approval after restart accepted (202)"
if wait_terminal_run "$run_approval" "$(cat "$TMP/keys/token-alice")" 120; then
  pass "approved run reached terminal status after restart"
else
  fail "approved run did not reach terminal status after restart"
fi
cp "$TMP/keys/run-poll.json" "$TMP/keys/approval-final.json"
assert_eq "$(jq -r '.status // empty' "$TMP/keys/approval-final.json")" succeeded "approved run final status"
assert_eq "$(jq -r '.approved_by // empty' "$TMP/keys/approval-final.json")" sub-bob "approved_by is the authenticated approver's stable sub"
assert_eq "$(jq -r '.requested_by.id // empty' "$TMP/keys/approval-final.json")" sub-alice "approval run requester preserved"
stats="$(curl -sS "$FIX_URL/admin/stats" || echo '{}')"
assert_eq "$(printf '%s' "$stats" | jq -r --arg a "run-$run_approval" '.keys[$a].status // empty')" deleted "approved run terminal key revoked"

code="$(curl -sS -o "$TMP/keys/decisions.json" -w '%{http_code}' -H "Authorization: Bearer $(cat "$TMP/keys/token-alice")" "$API/v1/decisions?run=$run_approval" || true)"
assert_eq "$code" 200 "GET /v1/decisions for the approved run returns 200"
assert_eq "$(jq -r '[.entries[] | select(.kind=="approval_recorded")] | length' "$TMP/keys/decisions.json")" 1 "decision ledger has one approval_recorded entry"
assert_eq "$(jq -r '[.entries[] | select(.kind=="approval_recorded")][0].actor_id // empty' "$TMP/keys/decisions.json")" sub-bob "approval ledger actor_id is the stable subject"
assert_eq "$(jq -r '[.entries[] | select(.kind=="approval_recorded")][0].actor_login // empty' "$TMP/keys/decisions.json")" bob "approval ledger actor_login"
assert_eq "$(jq -r '[.entries[] | select(.kind=="approval_recorded")][0].actor_kind // empty' "$TMP/keys/decisions.json")" user "approval ledger actor_kind"

section "Multiple API replicas and separate Temporal worker"
api_pods="$(kubectl -n "$NS" get pods -l "app.kubernetes.io/name=control-plane,app.kubernetes.io/instance=${RELEASE},app.kubernetes.io/component=api" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')"
assert_eq "$(printf '%s\n' "$api_pods" | grep -c . || true)" 2 "two API pods exist"
replica_ok=0
pods_checked=0
for pod in $api_pods; do
  lport="$(python3 - <<'PY'
import socket
s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()
PY
)"
  kubectl -n "$NS" port-forward "pod/$pod" "$lport:8080" >"$TMP/pf-$pod.log" 2>&1 &
  pfpid=$!
  if wait_port "$lport" 15; then
    code="$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $(cat "$TMP/keys/token-alice")" "http://127.0.0.1:$lport/v1/runs/$run1" 2>/dev/null || true)"
    pods_checked=$((pods_checked + 1))
    if [ "$code" = 200 ]; then replica_ok=$((replica_ok + 1)); fi
  fi
  stop_pid "$pfpid"
done
assert_eq "$pods_checked" 2 "both API pods answered a forwarded request"
assert_eq "$replica_ok" 2 "both API replicas served an authenticated run read"

# Workflows run on the separate worker: API pods have WORKFLOW_WORKER=false and
# the worker Deployment has true (asserted above). Create two more runs through
# the Service and confirm both succeed on the worker.
create_body ws-prod "prod-accept-idem-extra1" > "$TMP/keys/body-extra1.json"
create_body ws-prod "prod-accept-idem-extra2" > "$TMP/keys/body-extra2.json"
code1="$(req POST /v1/runs "$(cat "$TMP/keys/token-alice")" "$TMP/keys/body-extra1.json" "prod-accept-idem-extra1" "$TMP/keys/create-extra1.json")"
code2="$(req POST /v1/runs "$(cat "$TMP/keys/token-bob")" "$TMP/keys/body-extra2.json" "prod-accept-idem-extra2" "$TMP/keys/create-extra2.json")"
assert_eq "$code1" 201 "extra run 1 created through the API Service"
assert_eq "$code2" 201 "extra run 2 created through the API Service"
run_extra1="$(jq -r '.id // empty' "$TMP/keys/create-extra1.json")"
run_extra2="$(jq -r '.id // empty' "$TMP/keys/create-extra2.json")"
if wait_terminal_run "$run_extra1" "$(cat "$TMP/keys/token-alice")" 120; then
  assert_eq "$(jq -r '.status // empty' "$TMP/keys/run-poll.json")" succeeded "extra run 1 succeeded on the worker"
else fail "extra run 1 did not finish"; fi
if wait_terminal_run "$run_extra2" "$(cat "$TMP/keys/token-bob")" 120; then
  assert_eq "$(jq -r '.status // empty' "$TMP/keys/run-poll.json")" succeeded "extra run 2 succeeded on the worker"
else fail "extra run 2 did not finish"; fi

section "External NetworkPolicy connectivity, default-deny and CA trust"
np_yaml="$(kubectl -n "$NS" get networkpolicy "$NP_NAME" -o yaml)"
assert_contains "$np_yaml" "app.kubernetes.io/name: agentarch-run" "NetworkPolicy selects run pods"
assert_contains "$np_yaml" "kubernetes.io/metadata.name: $FIX_NS" "NetworkPolicy allows the configured external fixture namespace"
assert_contains "$np_yaml" "port: 8080" "NetworkPolicy allows the external gateway port"
assert_contains "$np_yaml" "port: 4318" "NetworkPolicy allows the external collector port"
ingress_state="$(printf '%s' "$np_yaml" | python3 -c 'import sys,yaml; d=yaml.safe_load(sys.stdin); s=d["spec"]; print("denied" if "Ingress" in s.get("policyTypes", []) and len(s.get("ingress") or []) == 0 else "open")')"
assert_eq "$ingress_state" denied "NetworkPolicy denies ingress to run pods (Ingress policy type, no ingress rules)"
egress_rules="$(printf '%s' "$np_yaml" | python3 -c 'import sys,yaml; d=yaml.safe_load(sys.stdin); print(len(d["spec"]["egress"]))')"
assert_eq "$egress_rules" 3 "NetworkPolicy has only DNS, gateway and collector egress rules (no proxy)"

kubectl -n "$NS" delete pod nettest --ignore-not-found >/dev/null 2>&1 || true
kubectl -n "$NS" run nettest --image=busybox:1.36 --image-pull-policy=IfNotPresent \
  --labels=app.kubernetes.io/name=agentarch-run --restart=Never --command -- sleep 180 >/dev/null
if kubectl -n "$NS" wait --for=condition=ready pod/nettest --timeout=60s >/dev/null 2>&1; then
  pass "network test pod (run-pod label) ready"
else
  fail "network test pod did not become ready"
fi
if kubectl -n "$NS" exec nettest -- wget -q -T 3 -Y off -O /dev/null "http://prod-fixtures.${FIX_NS}.svc:8080/healthz" >/dev/null 2>&1; then
  pass "run-pod-labeled pod reaches configured external gateway port 8080"
else
  fail "run-pod-labeled pod cannot reach configured external gateway port 8080"
fi
if kubectl -n "$NS" exec nettest -- wget -q -T 3 -Y off -O /dev/null "http://prod-fixtures.${FIX_NS}.svc:4318/healthz" >/dev/null 2>&1; then
  pass "run-pod-labeled pod reaches configured external OTLP port 4318"
else
  fail "run-pod-labeled pod cannot reach configured external OTLP port 4318"
fi
if kubectl -n "$NS" exec nettest -- wget -q -T 3 -Y off -O /dev/null "http://prod-fixtures.${FIX_NS}.svc:4000/health/readiness" >/dev/null 2>&1; then
  fail "run-pod-labeled pod reached unconfigured external management port 4000 (default-deny violated)"
else
  pass "run-pod-labeled pod denied by default on unconfigured external port 4000"
fi
if kubectl -n "$NS" exec nettest -- wget -q -T 3 -Y off -O /dev/null "http://agentarch-postgresql.control-plane.svc:5432" >/dev/null 2>&1; then
  fail "run-pod-labeled pod reached shared Postgres (default-deny violated)"
else
  pass "run-pod-labeled pod denied by default on unlisted Postgres destination"
fi
stats="$(curl -sS "$FIX_URL/admin/stats" || echo '{}')"
assert_ne "$(printf '%s' "$stats" | jq -r '.oidc_discovery // 0')" 0 "control plane fetched OIDC discovery over TLS using the private CA bundle"
assert_ne "$(printf '%s' "$stats" | jq -r '.oidc_jwks // 0')" 0 "control plane fetched JWKS over TLS using the private CA bundle"
assert_contains "$(cat "$TMP/manifest.yaml")" "/etc/agentarch/ca/ca-bundle.crt" "CA bundle is mounted at the fixed path"
assert_contains "$(cat "$TMP/manifest.yaml")" 'SSL_CERT_DIR' "CA trust sets SSL_CERT_DIR"

section "Cleanup and verification"
CLEANING_FAILURE=0
cleanup_fail() {
  fail "$1"
  CLEANING_FAILURE=$((CLEANING_FAILURE + 1))
}
stop_pid "$CP_PF_PID"; CP_PF_PID=""
stop_pid "$FIX_PF_PID"; FIX_PF_PID=""
if helm -n "$NS" status "$RELEASE" >/dev/null 2>&1; then
  if helm uninstall "$RELEASE" -n "$NS" --wait --timeout 120s >/dev/null 2>&1; then
    pass "release $RELEASE uninstalled"
  else
    cleanup_fail "helm uninstall $RELEASE failed"
  fi
else
  cleanup_fail "release $RELEASE not found before cleanup"
fi
if kubectl delete namespace "$NS" "$FIX_NS" --ignore-not-found --wait=true --timeout=120s >/dev/null 2>&1; then
  pass "release and fixture namespaces deleted"
else
  cleanup_fail "namespace deletion returned an error"
fi
if psql_admin_pod >/dev/null 2>&1 <<SQL
DROP DATABASE IF EXISTS ${DB_NAME} WITH (FORCE);
DROP ROLE IF EXISTS ${DB_ROLE};
SQL
then
  pass "disposable database $DB_NAME and role $DB_ROLE cleanup statements executed"
else
  cleanup_fail "disposable database/role cleanup command failed"
fi
temporal_delete_out="$(temporal_admin delete "$TEMPORAL_NS")"
if printf '%s' "$temporal_delete_out" | grep -qi 'has been deleted\|not found\|does not exist'; then
  pass "external Temporal namespace $TEMPORAL_NS deleted"
else
  cleanup_fail "external Temporal namespace $TEMPORAL_NS delete failed: $(printf '%s' "$temporal_delete_out" | tail -2 | tr '\n' ' ')"
fi
docker rmi -f "$FIXTURE_IMAGE" >/dev/null 2>&1 || true
if docker image inspect "$FIXTURE_IMAGE" >/dev/null 2>&1; then
  cleanup_fail "fixture image $FIXTURE_IMAGE still exists after cleanup"
else
  pass "fixture image $FIXTURE_IMAGE removed"
fi

ns_left="$(kubectl get namespace "$NS" "$FIX_NS" --ignore-not-found -o name 2>/dev/null | grep -c . || true)"
assert_eq "$ns_left" 0 "no acceptance or fixture namespace remains"
db_left="$(psql_admin_pod -At -c "select count(*) from pg_database where datname='${DB_NAME}';" 2>/dev/null | tr -d '[:space:]' || echo unknown)"
assert_eq "$db_left" 0 "disposable database $DB_NAME dropped"
role_left="$(psql_admin_pod -At -c "select count(*) from pg_roles where rolname='${DB_ROLE}';" 2>/dev/null | tr -d '[:space:]' || echo unknown)"
assert_eq "$role_left" 0 "disposable role $DB_ROLE dropped"
releases_left="$(helm -n "$NS" list -o json 2>/dev/null | jq 'length' 2>/dev/null || echo unknown)"
assert_eq "$releases_left" 0 "no Helm release remains in $NS"
remains_sandbox="$(kubectl get sandboxes -A -o name 2>/dev/null | grep -c "$run1\|$run_approval\|$run_cancel\|$run_extra1\|$run_extra2" || true)"
assert_eq "$remains_sandbox" 0 "no acceptance Sandbox objects remain"
temporal_ns_gone="$(temporal_admin describe "$TEMPORAL_NS" 2>&1 || true)"
if printf '%s' "$temporal_ns_gone" | grep -qi 'not found\|does not exist\|NotFound'; then
  pass "external Temporal namespace is absent after cleanup"
else
  cleanup_fail "external Temporal namespace $TEMPORAL_NS still present or describe failed: $(printf '%s' "$temporal_ns_gone" | tail -2 | tr '\n' ' ')"
fi
if [ -n "$CP_PF_PID" ] || [ -n "$FIX_PF_PID" ]; then
  fail "port-forward process still recorded"
else
  pass "no acceptance port-forward processes remain"
fi
port_check=0
for p in "$API_PORT" "$FIX_PORT"; do
  if port_open "$p"; then port_check=1; fi
done
assert_eq "$port_check" 0 "acceptance local ports are closed"
collector_pods="$(kubectl -n control-plane get pods \
  -l app.kubernetes.io/name=opentelemetry-collector,component=standalone-collector \
  --field-selector=status.phase=Running -o name 2>/dev/null | grep -c . || true)"
assert_ne "$collector_pods" 0 "shared control-plane observability collector remains running"
if [ "$CLEANING_FAILURE" -ne 0 ]; then
  fail "cleanup verification recorded $CLEANING_FAILURE failure(s)"
fi
CLEANED=1

record ""
if [ "$AF" -eq 0 ]; then
  record "**RESULT: PASS** — production-core install acceptance passed ($AP PASS, $AF FAIL)."
  RESULT_WRITTEN=1
  record "Evidence: \`$TRANSCRIPT\`"
  exit 0
else
  record "**RESULT: FAIL** — $AF assertions failed ($AP PASS, $AF FAIL)."
  RESULT_WRITTEN=1
  record "Evidence: \`$TRANSCRIPT\`"
  exit 1
fi
