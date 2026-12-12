#!/usr/bin/env bash
#
# Post one synthetic OTLP/HTTP span so the scrubbing pipeline can be proven
# without waiting for an agent run.
#
# The span carries the four run identifiers as resource attributes (the same
# ones the run Sandbox sets through OTEL_RESOURCE_ATTRIBUTES), the virtual-key
# alias the run was issued, and a fake key embedded in gen_ai.prompt,
# gen_ai.completion, and mcp.tool.arguments. The Collector should turn every
# occurrence into [REDACTED].
#
# Usage:
#   bash scripts/dev/emit-span.sh
#   OTLP_HTTP_ENDPOINT=http://collector:4318 bash scripts/dev/emit-span.sh
#   DRY_RUN=1 bash scripts/dev/emit-span.sh   # print the payload only
#
# DRY_RUN exists for clusters where the Collector binds to its pod IP and a
# host port-forward cannot reach it: pipe the payload through a pod instead.
#
# TRACE_ID/SPAN_ID override the generated ids, so the synthetic run span can
# join an existing trace (for example the trace a LiteLLM call produced).
#
# Environment:
#   OTLP_HTTP_ENDPOINT  base URL (default: http://localhost:4318)
#   FAKE_KEY            value to embed (default: sk-FAKEKEY0123456789abcdef)
#   WORKSPACE_ID / PROJECT_ID / SPEC_ID / AGENT_NAME / KEY_ALIAS / MODEL
#                       overrides for the dimensions above
#   TRACE_ID / SPAN_ID  fixed OTLP ids instead of random ones

set -euo pipefail

OTLP_HTTP_ENDPOINT="${OTLP_HTTP_ENDPOINT:-http://localhost:4318}"
FAKE_KEY="${FAKE_KEY:-sk-FAKEKEY0123456789abcdef}"
WORKSPACE_ID="${WORKSPACE_ID:-ws-smoke}"
PROJECT_ID="${PROJECT_ID:-proj-smoke}"
SPEC_ID="${SPEC_ID:-spec-smoke}"
AGENT_NAME="${AGENT_NAME:-agent-smoke}"
KEY_ALIAS="${KEY_ALIAS:-key-smoke}"
MODEL="${MODEL:-deepseek-flash}"

command -v curl >/dev/null 2>&1 || { echo "FAIL: curl is not on PATH" >&2; exit 1; }
command -v openssl >/dev/null 2>&1 || { echo "FAIL: openssl is not on PATH" >&2; exit 1; }

# OTLP IDs are hex: 16 bytes for a trace, 8 for a span.
trace_id="${TRACE_ID:-$(openssl rand -hex 16)}"
span_id="${SPAN_ID:-$(openssl rand -hex 8)}"
# Seconds are enough resolution for one span; the Collector does not care.
now="$(date +%s)000000000"

payload() {
  cat <<EOF
{
  "resourceSpans": [
    {
      "resource": {
        "attributes": [
          {"key": "service.name", "value": {"stringValue": "agentarch-emit-span"}},
          {"key": "org.workspace_id", "value": {"stringValue": "${WORKSPACE_ID}"}},
          {"key": "app.project_id", "value": {"stringValue": "${PROJECT_ID}"}},
          {"key": "app.spec_id", "value": {"stringValue": "${SPEC_ID}"}},
          {"key": "gen_ai.agent.name", "value": {"stringValue": "${AGENT_NAME}"}},
          {"key": "user_api_key_alias", "value": {"stringValue": "${KEY_ALIAS}"}}
        ]
      },
      "scopeSpans": [
        {
          "scope": {"name": "agentarch.dev/emit-span", "version": "0.1.0"},
          "spans": [
            {
              "traceId": "${trace_id}",
              "spanId": "${span_id}",
              "name": "agentarch.synthetic.run",
              "kind": 1,
              "startTimeUnixNano": "${now}",
              "endTimeUnixNano": "${now}",
              "attributes": [
                {"key": "gen_ai.prompt", "value": {"stringValue": "hello, my key is ${FAKE_KEY} - please do not leak it"}},
                {"key": "gen_ai.completion", "value": {"stringValue": "understood, I will not repeat ${FAKE_KEY}"}},
                {"key": "mcp.tool.arguments", "value": {"stringValue": "{\"token\": \"${FAKE_KEY}\"}"}},
                {"key": "gen_ai.request.model", "value": {"stringValue": "${MODEL}"}},
                {"key": "user.id", "value": {"stringValue": "user-smoke"}}
              ],
              "status": {"code": 1}
            }
          ]
        }
      ]
    }
  ]
}
EOF
}

if [ "${DRY_RUN:-0}" = "1" ]; then
  # Payload on stdout, diagnostics on stderr, so it can be piped.
  echo "trace_id=${trace_id}" >&2
  payload
  exit 0
fi

echo "posting one OTLP/HTTP span to ${OTLP_HTTP_ENDPOINT}/v1/traces"
echo "trace_id=${trace_id}"

payload | curl -sS --fail-with-body -X POST "${OTLP_HTTP_ENDPOINT}/v1/traces" \
  -H 'Content-Type: application/json' \
  --data-binary @-

echo
echo "sent. The fake key was ${FAKE_KEY}; it must not appear in the exporter output."
