#!/usr/bin/env bash
# End-to-end proof that a virtual-key shaped string written to a pod's stdout
# reaches Loki already redacted, while the rest of the line survives.
#
# The rendered-config fixture test (check-redaction.sh) proves the pattern; this
# proves the pipeline: Kubernetes discovery finds a pod, tailing reads its logs,
# the process stage rewrites the line, and Loki stores only the redacted form.
#
# Requires an installed observability release (make observability) and kubectl
# access. It creates one short-lived pod in AGENTARCH_NAMESPACE and removes it on
# exit. Nothing here touches the control plane.
#
# Usage: check-loki-redaction.sh
set -euo pipefail

namespace=${AGENTARCH_NAMESPACE:-control-plane}
loki_namespace=${OBSERVABILITY_NAMESPACE:-observability}
release=${OBSERVABILITY_RELEASE:-agentarch-observability}
# A fresh name per run: pod names are the stream label, and reusing one would
# mix this run's lines with an earlier pod's.
pod="agentarch-log-fixture-$(date +%s)"
# Not a real credential: the body is distinctive so a leak is detectable even
# after the sk- prefix is stripped, and it cannot match a live key.
key=sk-live-9Zx8Qw2Fixture
body=9Zx8Qw2Fixture
marker="handoff moved to review for card PVTI_fixture"

cleanup() {
	if [[ -n ${forward_pid:-} ]]; then
		kill "$forward_pid" 2>/dev/null || true
	fi
	kubectl -n "$namespace" delete pod "$pod" --ignore-not-found --wait=false >/dev/null 2>&1 || true
}
trap cleanup EXIT

kubectl -n "$namespace" get pods >/dev/null

kubectl -n "$namespace" delete pod "$pod" --ignore-not-found >/dev/null
kubectl -n "$namespace" run "$pod" \
	--image=docker.io/valkey/valkey:8.0 \
	--restart=Never --command -- /bin/sh -c \
	"echo 'fixture key $key at start'; echo '$marker'; sleep 180"
kubectl -n "$namespace" wait --for=condition=Ready "pod/$pod" --timeout=120s >/dev/null
echo "PASS fixture pod $namespace/$pod is Ready"

port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()')
kubectl -n "$loki_namespace" port-forward "svc/$release-loki" "$port:3100" >/dev/null 2>&1 &
forward_pid=$!

loki=http://127.0.0.1:$port
for _ in $(seq 1 60); do
	curl -sf "$loki/ready" >/dev/null 2>&1 && break
	sleep 1
done

start=$(($(date +%s) - 600))000000000
lines=""
for _ in $(seq 1 60); do
	lines=$(curl -sG "$loki/loki/api/v1/query_range" \
		--data-urlencode "query={namespace=\"$namespace\",pod=\"$pod\"}" \
		--data-urlencode "start=$start" \
		--data-urlencode 'limit=200' |
		python3 -c '
import json, sys
try:
    data = json.load(sys.stdin)
except Exception:
    sys.exit(0)
if data.get("status") != "success":
    sys.exit(0)
for stream in data["data"]["result"]:
    for _, line in stream.get("values", []):
        print(line)
')
	if grep -qF "$marker" <<<"$lines" && grep -qF "[REDACTED]" <<<"$lines"; then
		break
	fi
	sleep 1
done

if ! grep -qF "[REDACTED]" <<<"$lines"; then
	echo "FAIL Loki has no [REDACTED] line for $namespace/$pod" >&2
	exit 1
fi
if grep -qF "$body" <<<"$lines"; then
	echo "FAIL the fixture key body reached Loki unredacted" >&2
	grep -F "$body" <<<"$lines" >&2 || true
	exit 1
fi
if ! grep -qF "$marker" <<<"$lines"; then
	echo "FAIL the useful part of the line did not reach Loki intact" >&2
	exit 1
fi

echo "PASS Alloy shipped $namespace/$pod logs to Loki with the key redacted"
echo "PASS the rest of the line survived: $(grep -F "$marker" <<<"$lines" | head -1)"
