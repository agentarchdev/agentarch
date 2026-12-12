#!/usr/bin/env bash
#
# Phase 1 smoke test: does one Sandbox reach Ready on the local cluster?
#
# agent-sandbox tests only against the newest Kubernetes release, so the local
# 1.34 cluster is inside its documented range but outside its test matrix. This
# script closes that gap with the smallest possible object: one Sandbox with an
# inline busybox pod, no SandboxTemplate, no Secret, no control plane.
#
# It exits non-zero on timeout so CI and a human get the same answer.
#
# Usage:
#   bash scripts/dev/sandbox-smoke.sh
#
# Environment:
#   NAMESPACE         namespace for the Sandbox (default: control-plane)
#   SANDBOX_NAME      object name (default: run-smoke)
#   TIMEOUT_SECONDS   readiness deadline (default: 120)
#   IMAGE             busybox image (default: busybox:1.36)

set -euo pipefail

NAMESPACE="${NAMESPACE:-control-plane}"
SANDBOX_NAME="${SANDBOX_NAME:-run-smoke}"
TIMEOUT_SECONDS="${TIMEOUT_SECONDS:-120}"
IMAGE="${IMAGE:-busybox:1.36}"
POLL_SECONDS=2

say() { printf '%s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

command -v kubectl >/dev/null 2>&1 || fail "kubectl is not on PATH"

# A missing CRD is an install problem, not a runtime problem: say which.
if ! kubectl get crd sandboxes.agents.x-k8s.io >/dev/null 2>&1; then
  fail "CRD sandboxes.agents.x-k8s.io is absent; install the chart first:
  helm install agentarch deploy -f deploy/values-local.yaml \\
    --namespace ${NAMESPACE} --create-namespace"
fi

# The control-plane namespace is where runs live. The umbrella chart installs
# into it but does not create it, so create it here if it is absent.
if ! kubectl get namespace "$NAMESPACE" >/dev/null 2>&1; then
  kubectl create namespace "$NAMESPACE" >/dev/null
fi

# Delete before create so a previous run's leftover object (with a different
# podTemplate) cannot satisfy the Ready check.
kubectl delete sandbox "$SANDBOX_NAME" -n "$NAMESPACE" --ignore-not-found \
  --wait=true --timeout=60s >/dev/null

# Always remove the object, including on timeout or interrupt.
cleanup() {
  kubectl delete sandbox "$SANDBOX_NAME" -n "$NAMESPACE" --ignore-not-found \
    --wait=false >/dev/null 2>&1 || true
}
trap cleanup EXIT

server_version="$(kubectl get --raw /version 2>/dev/null \
  | sed -n 's/.*"gitVersion": *"\([^"]*\)".*/\1/p')"
say "context:  $(kubectl config current-context)"
say "server:   ${server_version:-unknown}"
say "creating Sandbox ${NAMESPACE}/${SANDBOX_NAME} (${IMAGE})"

kubectl apply -n "$NAMESPACE" -f - >/dev/null <<EOF
apiVersion: agents.x-k8s.io/v1beta1
kind: Sandbox
metadata:
  name: ${SANDBOX_NAME}
  labels:
    agentarch.dev/smoke-test: "phase1"
spec:
  operatingMode: Running
  podTemplate:
    spec:
      # A crashing pod must be observable as Finished rather than restart forever.
      restartPolicy: Never
      containers:
        - name: busybox
          image: ${IMAGE}
          imagePullPolicy: IfNotPresent
          # Idle long enough for the controller to report Ready; the script
          # deletes the object when it is done.
          command: ["sh", "-c", "sleep 3600"]
EOF

print_conditions() {
  say "conditions:"
  local conditions
  conditions="$(kubectl get sandbox "$SANDBOX_NAME" -n "$NAMESPACE" \
    -o jsonpath='{range .status.conditions[*]}{.type}={.status}{" reason="}{.reason}{" message="}{.message}{"\n"}{end}' \
    2>/dev/null || true)"
  if [ -z "$conditions" ]; then
    say "  <none>"
  else
    # Command substitution strips the trailing newline of the last condition.
    printf '%s\n' "$conditions" | sed 's/^/  /'
  fi
}

print_pod() {
  local pod
  # Since v1.0.0 the controller names the backing pod after the Sandbox, so a
  # missing pod while Ready is true would mean the contract drifted.
  pod="$(kubectl get pod "$SANDBOX_NAME" -n "$NAMESPACE" \
    -o jsonpath='{.metadata.name}' 2>/dev/null || true)"
  say "pod:        ${pod:-<not found; expected ${SANDBOX_NAME}>}"
}

deadline=$((SECONDS + TIMEOUT_SECONDS))
start=$SECONDS
while :; do
  ready="$(kubectl get sandbox "$SANDBOX_NAME" -n "$NAMESPACE" \
    -o jsonpath='{range .status.conditions[?(@.type=="Ready")]}{.status}{end}' \
    2>/dev/null || true)"
  finished="$(kubectl get sandbox "$SANDBOX_NAME" -n "$NAMESPACE" \
    -o jsonpath='{range .status.conditions[?(@.type=="Finished")]}{.status}{end}' \
    2>/dev/null || true)"

  if [ "$ready" = "True" ]; then
    say "Sandbox became Ready after $((SECONDS - start))s"
    print_conditions
    print_pod
    say "PASS: Sandbox ${SANDBOX_NAME} is Ready on Kubernetes ${server_version:-?}"
    break
  fi

  # A pod that terminates before Ready can never become Ready; report it now
  # instead of burning the whole timeout.
  if [ "$finished" = "True" ]; then
    print_conditions
    print_pod
    fail "Sandbox ${SANDBOX_NAME} finished before becoming Ready"
  fi

  if [ "$SECONDS" -ge "$deadline" ]; then
    print_conditions
    print_pod
    fail "Sandbox ${SANDBOX_NAME} was not Ready within ${TIMEOUT_SECONDS}s"
  fi

  sleep "$POLL_SECONDS"
done
