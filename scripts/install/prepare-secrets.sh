#!/usr/bin/env bash
#
# Pre-install Secret bootstrap for a production AgentArch install.
#
# This helper creates the pre-install Kubernetes Secrets named by the chart's
# existingSecret, tunnel.existingSecret, ingress.tls.secretName,
# images.pullSecrets and control-plane.factory.gitSync.existingSecret contracts
# from files under a secure directory outside the repository (default
# ~/.secure/agentarch). It never generates production credentials, never reads
# secret values from argv or the environment, and never prints secret values.
#
# Secret material layout (files are used verbatim; create them with printf or
# an editor so a stray trailing newline does not become part of the value):
#
#   control-plane/databaseUrl              required  key databaseUrl
#   control-plane/migrationDatabaseUrl     required  key migrationDatabaseUrl
#   control-plane/litellmMasterKey         required  key litellmMasterKey
#   control-plane/internalToken            required  key internalToken
#   control-plane/claimsPrivateKey         required  key claimsPrivateKey
#   control-plane/githubWebhookSecret      required  key githubWebhookSecret
#   control-plane/githubPullWebhookSecret  optional  key githubPullWebhookSecret
#   control-plane/temporalApiKey           optional  key temporalApiKey
#   control-plane/temporalTlsCa            optional  key temporalTlsCa
#   control-plane/temporalTlsCert          optional  key temporalTlsCert (pair)
#   control-plane/temporalTlsKey           optional  key temporalTlsKey  (pair)
#   control-plane/caBundle                 optional  key caBundle
#   control-plane/tunnelToken              optional  key tunnelToken (when
#                                          tunnel.existingSecret is the
#                                          control-plane Secret)
#
#   git/<workspace>/app_id                 required  Secret agentarch-git-<workspace>
#   git/<workspace>/installation_id        required
#   git/<workspace>/private_key            required
#   board/<workspace>/app_id               required  Secret agentarch-board-<workspace>
#   board/<workspace>/installation_id      required
#   board/<workspace>/private_key          required
#   board/<workspace>/webhook_secret       required  must equal githubWebhookSecret
#
# Optional Secrets enabled by flags:
#   --tunnel-secret NAME       tunnel/tunnelToken -> Secret NAME key tunnel.tokenKey
#   --tls-secret NAME          tls/tls.crt + tls/tls.key -> kubernetes.io/tls Secret NAME
#   --pull-secret NAME         pull/NAME/.dockerconfigjson -> kubernetes.io/dockerconfigjson Secret NAME
#   --factory-git-secret NAME  factory-git/username + password (or sshKey + optional
#                              knownHosts) -> Secret NAME for git-sync credentials
#   --lessons-secret NAME      lessons/app_id, installation_id, private_key -> Secret NAME
#   --builder-secret NAME      builder/app_id, private_key,
#                              platform_installation_id, config_installation_id
#                              -> Secret NAME for the runtime builder GitHub App
#
# Safety properties:
# - Preflight validates every required input and the namespace before writing.
# - Existing Secrets and keys are kept. Missing keys are added; supplied keys
#   overwrite existing values only with --rotate. Unmanaged keys are untouched.
# - --dry-run prints the plan (names, keys, actions) and writes nothing.
# - Temp files live under $TMPDIR (outside the repository), are created mode
#   0600, and are removed on exit. Secret values reach kubectl only through a
#   0600 file passed via --patch-file or -f, never through argv or stdout.
#
# Usage:
#   scripts/install/prepare-secrets.sh --namespace agentarch --create-namespace \
#     --workspace platform --tunnel-secret agentarch-tunnel \
#     --tls-secret agentarch-tls --pull-secret registry-credentials \
#     --factory-git-secret agentarch-factory-git
#
#   scripts/install/prepare-secrets.sh ... --dry-run
#   scripts/install/prepare-secrets.sh ... --rotate   # explicit rotation only
#
# This script is for production installs; it does not read dev values and does
# not replace scripts/dev/bootstrap-secrets.sh (local profile only).

set -Eeuo pipefail
umask 077

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
NAMESPACE="agentarch"
CONTROL_PLANE_SECRET="agentarch-control-plane"
SECRETS_DIR="${AGENTARCH_SECRETS_DIR:-$HOME/.secure/agentarch}"
CREATE_NAMESPACE=false
DRY_RUN=false
ROTATE=false
TUNNEL_SECRET=""
TUNNEL_TOKEN_KEY="tunnelToken"
TLS_SECRET=""
FACTORY_GIT_SECRET=""
LESSONS_SECRET=""
BUILDER_SECRET=""
WORKSPACES=()
PULL_SECRETS=()

usage() {
  sed -n '2,70p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' | sed 's/^#//'
  cat <<'EOF'

Flags:
  --namespace NAME              release namespace (default: agentarch)
  --secrets-dir DIR             directory holding secret files (default: ~/.secure/agentarch)
  --control-plane-secret NAME   pre-created control-plane Secret name
                                (default: agentarch-control-plane)
  --workspace ID                onboard a workspace; repeatable. Creates
                                agentarch-git-<ID> and agentarch-board-<ID>.
  --create-namespace            create the namespace when missing (idempotent)
  --dry-run, --plan             print the plan and write nothing
  --rotate                      overwrite supplied keys in existing Secrets;
                                without it existing keys are preserved
  --tunnel-secret NAME          create the dedicated tunnel token Secret NAME
  --tunnel-token-key KEY        tunnel token key in that Secret (default: tunnelToken)
  --tls-secret NAME             create the kubernetes.io/tls Secret NAME from tls/
  --pull-secret NAME            create the kubernetes.io/dockerconfigjson Secret
                                NAME from pull/NAME/; repeatable
  --factory-git-secret NAME     create the git-sync credential Secret NAME
  --lessons-secret NAME         create the lesson publisher App Secret NAME
  --builder-secret NAME         create the runtime builder App Secret NAME
  -h, --help                    show this help
EOF
}

fail() {
  echo "ERROR: $*" >&2
  exit 1
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --namespace)
      [ "$#" -ge 2 ] || fail "--namespace needs a value"
      NAMESPACE="$2"; shift 2 ;;
    --control-plane-secret)
      [ "$#" -ge 2 ] || fail "--control-plane-secret needs a value"
      CONTROL_PLANE_SECRET="$2"; shift 2 ;;
    --secrets-dir)
      [ "$#" -ge 2 ] || fail "--secrets-dir needs a value"
      SECRETS_DIR="$2"; shift 2 ;;
    --workspace)
      [ "$#" -ge 2 ] || fail "--workspace needs a value"
      WORKSPACES+=("$2"); shift 2 ;;
    --create-namespace)
      CREATE_NAMESPACE=true; shift ;;
    --dry-run|--plan)
      DRY_RUN=true; shift ;;
    --rotate)
      ROTATE=true; shift ;;
    --tunnel-secret)
      [ "$#" -ge 2 ] || fail "--tunnel-secret needs a value"
      TUNNEL_SECRET="$2"; shift 2 ;;
    --tunnel-token-key)
      [ "$#" -ge 2 ] || fail "--tunnel-token-key needs a value"
      TUNNEL_TOKEN_KEY="$2"; shift 2 ;;
    --tls-secret)
      [ "$#" -ge 2 ] || fail "--tls-secret needs a value"
      TLS_SECRET="$2"; shift 2 ;;
    --pull-secret)
      [ "$#" -ge 2 ] || fail "--pull-secret needs a value"
      PULL_SECRETS+=("$2"); shift 2 ;;
    --factory-git-secret)
      [ "$#" -ge 2 ] || fail "--factory-git-secret needs a value"
      FACTORY_GIT_SECRET="$2"; shift 2 ;;
    --lessons-secret)
      [ "$#" -ge 2 ] || fail "--lessons-secret needs a value"
      LESSONS_SECRET="$2"; shift 2 ;;
    --builder-secret)
      [ "$#" -ge 2 ] || fail "--builder-secret needs a value"
      BUILDER_SECRET="$2"; shift 2 ;;
    -h|--help)
      usage; exit 0 ;;
    *)
      fail "unknown argument: $1 (use --help)" ;;
  esac
done

for cmd in kubectl python3; do
  command -v "$cmd" >/dev/null 2>&1 || fail "$cmd is not on PATH"
done

[ -d "$SECRETS_DIR" ] || fail "secret directory not found: $SECRETS_DIR"
SECRETS_DIR_REAL="$(cd "$SECRETS_DIR" && pwd -P)"
case "$SECRETS_DIR_REAL/" in
  "$REPO_ROOT/"*) fail "secret directory must be outside the repository: $SECRETS_DIR_REAL" ;;
esac

valid_name() {
  # DNS-1123 subdomain is what Kubernetes accepts for Secret names.
  printf '%s' "$1" | grep -Eq '^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$' && [ "${#1}" -le 253 ]
}

valid_workspace() {
  printf '%s' "$1" | grep -Eq '^[a-z0-9]([-a-z0-9]*[a-z0-9])?$' && [ "${#1}" -le 40 ]
}

valid_name "$NAMESPACE" || fail "invalid namespace: $NAMESPACE"
valid_name "$CONTROL_PLANE_SECRET" || fail "invalid control-plane Secret name: $CONTROL_PLANE_SECRET"
[ -n "$TUNNEL_TOKEN_KEY" ] || fail "--tunnel-token-key must not be empty"
if [ -n "$TUNNEL_SECRET" ]; then valid_name "$TUNNEL_SECRET" || fail "invalid tunnel Secret name: $TUNNEL_SECRET"; fi
if [ -n "$TLS_SECRET" ]; then valid_name "$TLS_SECRET" || fail "invalid TLS Secret name: $TLS_SECRET"; fi
if [ -n "$FACTORY_GIT_SECRET" ]; then valid_name "$FACTORY_GIT_SECRET" || fail "invalid factory git Secret name: $FACTORY_GIT_SECRET"; fi
if [ -n "$LESSONS_SECRET" ]; then valid_name "$LESSONS_SECRET" || fail "invalid lessons Secret name: $LESSONS_SECRET"; fi
if [ -n "$BUILDER_SECRET" ]; then valid_name "$BUILDER_SECRET" || fail "invalid builder Secret name: $BUILDER_SECRET"; fi
if [ "${#WORKSPACES[@]}" -gt 0 ]; then
  for ws in "${WORKSPACES[@]}"; do
    valid_workspace "$ws" || fail "invalid workspace id: $ws"
  done
fi
if [ "${#PULL_SECRETS[@]}" -gt 0 ]; then
  for ps in "${PULL_SECRETS[@]}"; do
    valid_name "$ps" || fail "invalid pull Secret name: $ps"
  done
fi

# Temp directory outside the repository, mode 0700; all files inside are
# created with umask 077 (0600) and removed on exit.
TMP_BASE="${TMPDIR:-/tmp}"
TMP_BASE_REAL="$(cd "$TMP_BASE" && pwd -P)"
case "$TMP_BASE_REAL/" in
  "$REPO_ROOT/"*) TMP_BASE="/tmp" ;;
esac
TMP_DIR="$(mktemp -d "$TMP_BASE_REAL/agentarch-install-secrets.XXXXXX")"
chmod 700 "$TMP_DIR"
cleanup() {
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

SPEC="$TMP_DIR/spec.tsv"
: > "$SPEC"
MISSING=()
ERRORS=()

add_required() {
  # add_required SECRET TYPE KEY RELPATH
  local secret="$1" type="$2" key="$3" rel="$4" path
  path="$SECRETS_DIR/$rel"
  if [ ! -f "$path" ]; then
    MISSING+=("$secret key $key: missing file $path")
  elif [ ! -s "$path" ]; then
    MISSING+=("$secret key $key: empty file $path")
  else
    printf '%s\t%s\t%s\t%s\n' "$secret" "$type" "$key" "$path" >> "$SPEC"
  fi
}

add_optional() {
  # add_optional SECRET TYPE KEY RELPATH
  local secret="$1" type="$2" key="$3" rel="$4" path
  path="$SECRETS_DIR/$rel"
  if [ -f "$path" ]; then
    if [ ! -s "$path" ]; then
      MISSING+=("$secret key $key: empty file $path")
    else
      printf '%s\t%s\t%s\t%s\n' "$secret" "$type" "$key" "$path" >> "$SPEC"
    fi
  fi
}

# --- control-plane Secret ---------------------------------------------------
add_required "$CONTROL_PLANE_SECRET" "Opaque" "databaseUrl" "control-plane/databaseUrl"
add_required "$CONTROL_PLANE_SECRET" "Opaque" "migrationDatabaseUrl" "control-plane/migrationDatabaseUrl"
add_required "$CONTROL_PLANE_SECRET" "Opaque" "litellmMasterKey" "control-plane/litellmMasterKey"
add_required "$CONTROL_PLANE_SECRET" "Opaque" "internalToken" "control-plane/internalToken"
add_required "$CONTROL_PLANE_SECRET" "Opaque" "claimsPrivateKey" "control-plane/claimsPrivateKey"
add_required "$CONTROL_PLANE_SECRET" "Opaque" "githubWebhookSecret" "control-plane/githubWebhookSecret"
add_optional "$CONTROL_PLANE_SECRET" "Opaque" "githubPullWebhookSecret" "control-plane/githubPullWebhookSecret"
add_optional "$CONTROL_PLANE_SECRET" "Opaque" "temporalApiKey" "control-plane/temporalApiKey"
add_optional "$CONTROL_PLANE_SECRET" "Opaque" "temporalTlsCa" "control-plane/temporalTlsCa"
add_optional "$CONTROL_PLANE_SECRET" "Opaque" "temporalTlsCert" "control-plane/temporalTlsCert"
add_optional "$CONTROL_PLANE_SECRET" "Opaque" "temporalTlsKey" "control-plane/temporalTlsKey"
add_optional "$CONTROL_PLANE_SECRET" "Opaque" "caBundle" "control-plane/caBundle"
add_optional "$CONTROL_PLANE_SECRET" "Opaque" "tunnelToken" "control-plane/tunnelToken"

# Temporal mTLS is a pair: reject a half-provided client certificate.
tls_cert="$SECRETS_DIR/control-plane/temporalTlsCert"
tls_key="$SECRETS_DIR/control-plane/temporalTlsKey"
if [ -f "$tls_cert" ] && [ ! -f "$tls_key" ]; then
  MISSING+=("$CONTROL_PLANE_SECRET key temporalTlsKey: missing file $tls_key (temporalTlsCert is present)")
elif [ ! -f "$tls_cert" ] && [ -f "$tls_key" ]; then
  MISSING+=("$CONTROL_PLANE_SECRET key temporalTlsCert: missing file $tls_cert (temporalTlsKey is present)")
fi

# --- per-workspace coding and board App credentials -------------------------
if [ "${#WORKSPACES[@]}" -gt 0 ]; then
  for ws in "${WORKSPACES[@]}"; do
    git_secret="agentarch-git-$ws"
    board_secret="agentarch-board-$ws"
    add_required "$git_secret" "Opaque" "app_id" "git/$ws/app_id"
    add_required "$git_secret" "Opaque" "installation_id" "git/$ws/installation_id"
    add_required "$git_secret" "Opaque" "private_key" "git/$ws/private_key"
    add_required "$board_secret" "Opaque" "app_id" "board/$ws/app_id"
    add_required "$board_secret" "Opaque" "installation_id" "board/$ws/installation_id"
    add_required "$board_secret" "Opaque" "private_key" "board/$ws/private_key"
    add_required "$board_secret" "Opaque" "webhook_secret" "board/$ws/webhook_secret"
  done
fi

# The board Secret's webhook_secret must match the platform githubWebhookSecret.
CF_WEBHOOK="$SECRETS_DIR/control-plane/githubWebhookSecret"
if [ "${#WORKSPACES[@]}" -gt 0 ]; then
  for ws in "${WORKSPACES[@]}"; do
    BOARD_WEBHOOK="$SECRETS_DIR/board/$ws/webhook_secret"
    if [ -s "$CF_WEBHOOK" ] && [ -s "$BOARD_WEBHOOK" ]; then
      if ! cmp -s "$CF_WEBHOOK" "$BOARD_WEBHOOK"; then
        ERRORS+=("board/$ws/webhook_secret must match control-plane/githubWebhookSecret (values differ; not printed)")
      fi
    fi
  done
fi

# --- optional Secrets -------------------------------------------------------
if [ -n "$TUNNEL_SECRET" ]; then
  add_required "$TUNNEL_SECRET" "Opaque" "$TUNNEL_TOKEN_KEY" "tunnel/tunnelToken"
fi
if [ -n "$TLS_SECRET" ]; then
  add_required "$TLS_SECRET" "kubernetes.io/tls" "tls.crt" "tls/tls.crt"
  add_required "$TLS_SECRET" "kubernetes.io/tls" "tls.key" "tls/tls.key"
fi
if [ "${#PULL_SECRETS[@]}" -gt 0 ]; then
  for ps in "${PULL_SECRETS[@]}"; do
    add_required "$ps" "kubernetes.io/dockerconfigjson" ".dockerconfigjson" "pull/$ps/.dockerconfigjson"
  done
fi
if [ -n "$FACTORY_GIT_SECRET" ]; then
  if [ -f "$SECRETS_DIR/factory-git/sshKey" ]; then
    add_required "$FACTORY_GIT_SECRET" "Opaque" "sshKey" "factory-git/sshKey"
    add_optional "$FACTORY_GIT_SECRET" "Opaque" "knownHosts" "factory-git/knownHosts"
  else
    add_required "$FACTORY_GIT_SECRET" "Opaque" "username" "factory-git/username"
    add_required "$FACTORY_GIT_SECRET" "Opaque" "password" "factory-git/password"
  fi
fi
if [ -n "$LESSONS_SECRET" ]; then
  add_required "$LESSONS_SECRET" "Opaque" "app_id" "lessons/app_id"
  add_required "$LESSONS_SECRET" "Opaque" "installation_id" "lessons/installation_id"
  add_required "$LESSONS_SECRET" "Opaque" "private_key" "lessons/private_key"
fi
if [ -n "$BUILDER_SECRET" ]; then
  add_required "$BUILDER_SECRET" "Opaque" "app_id" "builder/app_id"
  add_required "$BUILDER_SECRET" "Opaque" "private_key" "builder/private_key"
  add_required "$BUILDER_SECRET" "Opaque" "platform_installation_id" "builder/platform_installation_id"
  add_required "$BUILDER_SECRET" "Opaque" "config_installation_id" "builder/config_installation_id"
fi

# --- namespace preflight ----------------------------------------------------
NS_EXISTS=false
if kubectl get namespace "$NAMESPACE" >/dev/null 2>&1; then
  NS_EXISTS=true
elif [ "$CREATE_NAMESPACE" != true ]; then
  ERRORS+=("namespace $NAMESPACE does not exist (pass --create-namespace to create it)")
fi

if [ "${#MISSING[@]}" -gt 0 ] || [ "${#ERRORS[@]}" -gt 0 ]; then
  if [ "${#MISSING[@]}" -gt 0 ]; then
    for msg in "${MISSING[@]}"; do
      echo "missing input: $msg" >&2
    done
  fi
  if [ "${#ERRORS[@]}" -gt 0 ]; then
    for msg in "${ERRORS[@]}"; do
      echo "ERROR: $msg" >&2
    done
  fi
  echo "ERROR: nothing was written; fix the inputs above and rerun" >&2
  exit 1
fi

# --- helpers for applying Secrets -------------------------------------------
write_manifest() {
  # write_manifest OUT SECRET TYPE MAPPING MODE(create|patch)
  local out="$1" secret="$2" type="$3" mapping="$4" mode="$5"
  python3 - "$mode" "$secret" "$NAMESPACE" "$type" "$mapping" > "$out" <<'PY'
import base64
import json
import sys

mode, name, namespace, secret_type, mapping = sys.argv[1:6]
data = {}
with open(mapping, "r", encoding="utf-8") as handle:
    for line in handle:
        line = line.rstrip("\n")
        if not line:
            continue
        key, path = line.split("\t", 1)
        with open(path, "rb") as source:
            data[key] = base64.b64encode(source.read()).decode("ascii")

if mode == "create":
    doc = {
        "apiVersion": "v1",
        "kind": "Secret",
        "metadata": {"name": name, "namespace": namespace},
        "type": secret_type or "Opaque",
        "data": data,
    }
else:
    doc = {"data": data}
print(json.dumps(doc))
PY
  chmod 600 "$out"
}

join_by_comma() {
  local IFS=,
  printf '%s' "$*"
}

namespace_ready=false

for secret in $(awk -F'\t' '!seen[$1]++ {print $1}' "$SPEC"); do
  secret_type="$(awk -F'\t' -v s="$secret" '$1 == s {print $2; exit}' "$SPEC")"
  map_file="$TMP_DIR/map.tsv"
  : > "$map_file"
  keys_all=()
  while IFS=$'\t' read -r key path; do
    keys_all+=("$key")
    printf '%s\t%s\n' "$key" "$path" >> "$map_file"
  done < <(awk -F'\t' -v s="$secret" '$1 == s {print $3 "\t" $4}' "$SPEC")

  exists=false
  existing_keys=""
  if kubectl -n "$NAMESPACE" get secret "$secret" >/dev/null 2>&1; then
    exists=true
    existing_keys="$(kubectl -n "$NAMESPACE" get secret "$secret" \
      -o go-template='{{range $k, $v := .data}}{{$k}}{{"\n"}}{{end}}')"
  fi

  write_keys=()
  keep_keys=()
  if [ "$exists" = false ]; then
    write_keys=("${keys_all[@]}")
  else
    for key in "${keys_all[@]}"; do
      if printf '%s\n' "$existing_keys" | grep -Fxq "$key"; then
        if [ "$ROTATE" = true ]; then
          write_keys+=("$key")
        else
          keep_keys+=("$key")
        fi
      else
        write_keys+=("$key")
      fi
    done
  fi

  if [ "$exists" = false ]; then
    action="create"
  elif [ "${#write_keys[@]}" -gt 0 ]; then
    action="update"
  else
    action="unchanged"
  fi

  if [ "$DRY_RUN" = true ]; then
    line="plan: secret/$secret ($action)"
    if [ "$exists" = true ]; then
      line="$line keep=$(join_by_comma ${keep_keys[@]+"${keep_keys[@]}"})"
    fi
    if [ "${#write_keys[@]}" -gt 0 ]; then
      line="$line write=$(join_by_comma "${write_keys[@]}")"
    fi
    echo "$line"
    continue
  fi

  if [ "$action" = "unchanged" ]; then
    echo "unchanged: secret/$secret (all supplied keys already present; use --rotate to overwrite)"
    continue
  fi

  if [ "$namespace_ready" = false ] && [ "$NS_EXISTS" = false ]; then
    kubectl create namespace "$NAMESPACE" >/dev/null
    echo "created: namespace/$NAMESPACE"
    namespace_ready=true
  fi

  # Build a mapping containing only keys this run writes.
  write_map="$TMP_DIR/write-map.tsv"
  : > "$write_map"
  if [ "${#write_keys[@]}" -gt 0 ]; then
    for key in "${write_keys[@]}"; do
      awk -F'\t' -v k="$key" '$1 == k {print $1 "\t" $2; exit}' "$map_file" >> "$write_map"
    done
  fi

  if [ "$exists" = false ]; then
    manifest="$TMP_DIR/secret.json"
    write_manifest "$manifest" "$secret" "$secret_type" "$write_map" create
    kubectl -n "$NAMESPACE" create -f "$manifest" >/dev/null
    echo "created: secret/$secret keys=$(join_by_comma "${write_keys[@]}")"
  else
    patch_file="$TMP_DIR/patch.json"
    write_manifest "$patch_file" "$secret" "$secret_type" "$write_map" patch
    kubectl -n "$NAMESPACE" patch secret "$secret" --type merge --patch-file "$patch_file" >/dev/null
    echo "updated: secret/$secret wrote=$(join_by_comma "${write_keys[@]}") kept=$(join_by_comma ${keep_keys[@]+"${keep_keys[@]}"})"
  fi
done

if [ "$DRY_RUN" = false ] && [ "$NS_EXISTS" = false ] && [ "$namespace_ready" = false ] && [ -s "$SPEC" ]; then
  # No Secret needed a write (for example every key was already present).
  kubectl create namespace "$NAMESPACE" >/dev/null
  echo "created: namespace/$NAMESPACE"
fi

if [ "$DRY_RUN" = true ]; then
  if [ "$NS_EXISTS" = false ] && [ "$CREATE_NAMESPACE" = true ]; then
    echo "plan: namespace/$NAMESPACE (create)"
  elif [ "$NS_EXISTS" = true ]; then
    echo "plan: namespace/$NAMESPACE (exists)"
  fi
  echo "dry-run: no cluster writes performed"
else
  echo "secrets ready in namespace $NAMESPACE"
fi
