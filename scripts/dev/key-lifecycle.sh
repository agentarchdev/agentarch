#!/usr/bin/env bash
# Generates, inspects, deletes, and re-deletes one LiteLLM virtual key.
#
# Talks directly to the dev proxy (make dev-litellm), so it does not need the
# control plane. The key value is never printed: the script reports its shape,
# spend, and whether it still authorizes.
#
#   bash scripts/dev/key-lifecycle.sh
#   LITELLM_URL=http://localhost:4000 bash scripts/dev/key-lifecycle.sh
set -euo pipefail
umask 077

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ENV_FILE="${ENV_FILE:-$ROOT/dev/.env.local}"
LITELLM_URL="${LITELLM_URL:-http://localhost:4000}"
LITELLM_URL="${LITELLM_URL%/}"

for tool in curl jq; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "missing required tool: $tool" >&2
    exit 1
  fi
done

if [[ -z "${LITELLM_MASTER_KEY:-}" && -f "$ENV_FILE" ]]; then
  # Read the one line we need instead of sourcing a file that holds the
  # upstream model credential.
  LITELLM_MASTER_KEY="$(grep -E '^LITELLM_MASTER_KEY=' "$ENV_FILE" | tail -n1 | cut -d= -f2- | tr -d '\r' || true)"
fi
LITELLM_MASTER_KEY="${LITELLM_MASTER_KEY%\"}"
LITELLM_MASTER_KEY="${LITELLM_MASTER_KEY#\"}"
if [[ -z "$LITELLM_MASTER_KEY" ]]; then
  echo "LITELLM_MASTER_KEY is not set; add it to $ENV_FILE (see dev/.env.example)" >&2
  exit 1
fi

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

generate_file="$workdir/generate.json"
info_file="$workdir/info.json"
delete_file="$workdir/delete.json"
replay_file="$workdir/replay.json"
after_file="$workdir/after.json"
models_file="$workdir/models.json"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

type_of() {
  jq -r '.error.type // .info.status // empty' "$1" 2>/dev/null || true
}

wait_for_proxy() {
  local attempt
  for attempt in $(seq 1 30); do
    if curl -fsS -o /dev/null "$LITELLM_URL/health/liveliness" 2>/dev/null; then
      return 0
    fi
    sleep 1
  done
  fail "LiteLLM is not answering at $LITELLM_URL; run make dev-litellm"
}

post_json() {
  local path="$1" body="$2" out="$3"
  curl -sS -o "$out" -w '%{http_code}' -X POST "$LITELLM_URL$path" \
    -H "Authorization: Bearer $LITELLM_MASTER_KEY" \
    -H 'Content-Type: application/json' \
    --data-binary @- <<<"$body"
}

get_info_status() {
  local key="$1" out="$2"
  curl -sS -o "$out" -w '%{http_code}' -G "$LITELLM_URL/key/info" \
    -H "Authorization: Bearer $LITELLM_MASTER_KEY" \
    --data-urlencode "key=$key"
}

wait_for_proxy

alias_name="run-lifecycle-$(date +%s)"
ttl="1h"
generate_body="$(printf '{"key_alias":"%s","duration":"%s","models":["deepseek-flash"],"max_budget":0.01,"metadata":{"agentarch.test":"key-lifecycle"}}' "$alias_name" "$ttl")"

code="$(post_json /key/generate "$generate_body" "$generate_file")"
if [[ "$code" != "200" ]]; then
  fail "generate returned HTTP $code type=$(type_of "$generate_file")"
fi

key="$(jq -r '.key // empty' "$generate_file")"
generated_alias="$(jq -r '.key_alias // empty' "$generate_file")"
expires="$(jq -r '.expires // empty' "$generate_file")"

if [[ -z "$key" ]]; then
  fail "generate returned no key"
fi
if [[ "$key" != sk-* ]]; then
  fail "generated key does not start with sk-"
fi
if [[ -z "$generated_alias" ]]; then
  fail "generate returned no alias"
fi

echo "generated key"
echo "  alias:   $generated_alias"
echo "  ttl:     $ttl (expires $expires)"
echo "  key:     sk- prefix yes, non-empty yes, length ${#key} (value not printed)"

info_code="$(get_info_status "$key" "$info_file")"
if [[ "$info_code" != "200" ]]; then
  fail "/key/info returned HTTP $info_code type=$(type_of "$info_file")"
fi
spend="$(jq -r '.info.spend // empty' "$info_file")"
max_budget="$(jq -r '.info.max_budget // "none"' "$info_file")"
info_alias="$(jq -r '.info.key_alias // empty' "$info_file")"
info_status="$(jq -r '.info.status // "active"' "$info_file")"

if [[ "$info_alias" != "$generated_alias" ]]; then
  fail "/key/info alias $info_alias does not match $generated_alias"
fi
if [[ -z "$spend" ]]; then
  fail "/key/info returned no spend"
fi

echo "key info"
echo "  alias:      $info_alias"
echo "  spend:      \$$spend"
echo "  max_budget: \$$max_budget"
echo "  status:     $info_status"

delete_body="$(printf '{"keys":["%s"]}' "$key")"
delete_code="$(post_json /key/delete "$delete_body" "$delete_file")"
deleted_count="$(jq -r '.deleted_keys | length' "$delete_file" 2>/dev/null || echo 0)"
echo "delete"
echo "  status:       HTTP $delete_code"
echo "  deleted_keys: $deleted_count"
if [[ "$delete_code" != "200" ]]; then
  fail "/key/delete returned HTTP $delete_code type=$(type_of "$delete_file")"
fi
if [[ "$deleted_count" != "1" ]]; then
  fail "/key/delete deleted $deleted_count keys, want 1"
fi

replay_code="$(post_json /key/delete "$delete_body" "$replay_file")"
if [[ "$replay_code" == "200" ]]; then
  replay_count="$(jq -r '.deleted_keys | length' "$replay_file" 2>/dev/null || echo 0)"
  echo "delete replay"
  echo "  status:       HTTP 200"
  echo "  deleted_keys: $replay_count (already deleted)"
elif [[ "$replay_code" == "404" ]]; then
  echo "delete replay"
  echo "  status:       HTTP 404 (already deleted)"
else
  fail "/key/delete replay returned HTTP $replay_code type=$(type_of "$replay_file")"
fi

after_code="$(get_info_status "$key" "$after_file")"
if [[ "$after_code" == "200" ]]; then
  after_status="$(jq -r '.info.status // "active"' "$after_file")"
  echo "key info after delete"
  echo "  status: HTTP 200, key status=$after_status"
  if [[ "$after_status" != "deleted" ]]; then
    fail "key still reads as $after_status after delete"
  fi
else
  echo "key info after delete"
  echo "  status: HTTP $after_code type=$(type_of "$after_file")"
fi

models_code="$(curl -sS -o "$models_file" -w '%{http_code}' "$LITELLM_URL/v1/models" \
  -H "Authorization: Bearer $key")"
models_type="$(type_of "$models_file")"
echo "authorization after delete"
echo "  status: HTTP $models_code type=${models_type:-none}"
if [[ "$models_code" != "401" ]]; then
  fail "the deleted key still authorizes (HTTP $models_code)"
fi

echo "PASS: key minted, readable, deleted, and no longer authorizes"
