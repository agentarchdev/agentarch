#!/usr/bin/env bash
# Live k3s transport probe for the mid-run steering design spike. Runs a
# busybox stub runner that watches a bounded control file, writes one steer,
# and verifies the acknowledged result and log. Product code is not wired.
set -euo pipefail
cd "$(dirname "$0")/../.."

KUBECONFIG="${KUBECONFIG:-$HOME/.kube/agentarch.yaml}"
export KUBECONFIG
NAMESPACE="${STEER_PROBE_NAMESPACE:-control-plane}"
NODE_SSH="${STEER_PROBE_NODE_SSH:-agentarch@192.168.0.108}"
HOST_DIR="${STEER_PROBE_HOST_DIR:-/var/tmp/agentarch-steer-probe}"
POD="agentarch-steer-probe"
IMAGE="${STEER_PROBE_IMAGE:-busybox@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662}"
MESSAGE="bounded probe instruction"

cleanup() {
  kubectl -n "$NAMESPACE" delete pod "$POD" --ignore-not-found --wait=false >/dev/null 2>&1 || true
  ssh -o BatchMode=yes "$NODE_SSH" "rm -rf '$HOST_DIR'" >/dev/null 2>&1 || true
}
trap cleanup EXIT

ssh -o BatchMode=yes "$NODE_SSH" "mkdir -p '$HOST_DIR' && rm -f '$HOST_DIR/status' '$HOST_DIR/ack.txt' '$HOST_DIR/steer.txt'"
kubectl -n "$NAMESPACE" delete pod "$POD" --ignore-not-found --wait=false >/dev/null 2>&1 || true
kubectl apply -f - <<YAML >/dev/null
apiVersion: v1
kind: Pod
metadata:
  name: $POD
  namespace: $NAMESPACE
spec:
  restartPolicy: Never
  containers:
    - name: probe
      image: $IMAGE
      imagePullPolicy: IfNotPresent
      command:
        - sh
        - -c
        - |
          mkdir -p /probe
          echo ready > /probe/status
          i=0
          while [ "\$i" -lt 60 ]; do
            if [ -f /probe/steer.txt ]; then
              msg="\$(cat /probe/steer.txt)"
              echo "STEERED:\$msg"
              printf 'ack:%s' "\$msg" > /probe/ack.txt
              rm -f /probe/steer.txt
            fi
            i=\$((i+1))
            sleep 1
          done
      volumeMounts:
        - name: probe
          mountPath: /probe
  volumes:
    - name: probe
      hostPath:
        path: $HOST_DIR
        type: Directory
YAML
kubectl -n "$NAMESPACE" wait --for=condition=Ready "pod/$POD" --timeout=60s >/dev/null
for _ in $(seq 1 20); do
  if ssh -o BatchMode=yes "$NODE_SSH" "test -f '$HOST_DIR/status'" 2>/dev/null; then break; fi
  sleep 0.5
done
ssh -o BatchMode=yes "$NODE_SSH" "test \"\$(cat '$HOST_DIR/status')\" = ready"
printf '%s' "$MESSAGE" | ssh -o BatchMode=yes "$NODE_SSH" "cat > '$HOST_DIR/steer.txt'"
for _ in $(seq 1 30); do
  if ssh -o BatchMode=yes "$NODE_SSH" "test -f '$HOST_DIR/ack.txt'" 2>/dev/null; then break; fi
  sleep 1
done
ACK="$(ssh -o BatchMode=yes "$NODE_SSH" "cat '$HOST_DIR/ack.txt'")"
if [ "$ACK" != "ack:$MESSAGE" ]; then
  echo "steering probe: ack mismatch: $ACK" >&2
  exit 1
fi
LOGS="$(kubectl -n "$NAMESPACE" logs "$POD")"
case "$LOGS" in
  *"STEERED:$MESSAGE"*) ;;
  *) echo "steering probe: log missing STEERED line: $LOGS" >&2; exit 1 ;;
esac
echo "steering probe: ok result=$ACK log=STEERED"
go test ./internal/steering -run 'TestSteerTransportDeliversBoundedEffectToStubRunner|TestSteerAuthorizationAuditAndSanitization|TestSteeringVersionGateReplaySafety' -count=1
if [ -n "${TEST_DATABASE_URL:-}" ]; then
  go test ./internal/steering -run TestSteerAuditEntryPersistsInPostgresLedger -count=1
fi
echo "steering probe: audit=ok"
