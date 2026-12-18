package main

import (
	"context"
	"strings"
	"testing"
)

func TestAssertRuntimePullSecretManifest(t *testing.T) {
	valid := `
apiVersion: agent-sandbox.io/v1alpha1
kind: SandboxTemplate
metadata:
  name: agent-run
spec:
  podTemplate:
    spec:
      imagePullSecrets:
        - name: shared-pull
        - name: image-only
        - name: runtime-only
        - name: runtime-two
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: agentarch-control-plane
spec:
  template:
    spec:
      imagePullSecrets:
        - name: shared-pull
        - name: image-only
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: agentarch-control-plane-worker
spec:
  template:
    spec:
      imagePullSecrets:
        - name: shared-pull
        - name: image-only
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: agentarch-control-plane-factory-sync
spec:
  template:
    spec:
      imagePullSecrets:
        - name: shared-pull
        - name: image-only
`
	if err := assertRuntimePullSecretManifest(valid); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}

	leaked := strings.Replace(valid, "        - name: shared-pull\n        - name: image-only\n---\napiVersion: apps/v1", "        - name: runtime-only\n        - name: shared-pull\n        - name: image-only\n---\napiVersion: apps/v1", 1)
	if err := assertRuntimePullSecretManifest(leaked); err == nil {
		t.Fatal("expected a failure when runtime pull secrets change SandboxTemplate ordering")
	}

	wrongDeployment := strings.Replace(valid,
		"kind: Deployment\nmetadata:\n  name: agentarch-control-plane\nspec:\n  template:\n    spec:\n      imagePullSecrets:\n        - name: shared-pull\n        - name: image-only",
		"kind: Deployment\nmetadata:\n  name: agentarch-control-plane\nspec:\n  template:\n    spec:\n      imagePullSecrets:\n        - name: shared-pull", 1)
	if err := assertRuntimePullSecretManifest(wrongDeployment); err == nil {
		t.Fatal("expected a failure when a Deployment loses its image pull secrets")
	}

	leakDoc := valid + `---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: unrelated
spec:
  template:
    spec:
      imagePullSecrets:
        - name: runtime-only
`
	if err := assertRuntimePullSecretManifest(leakDoc); err == nil || !strings.Contains(err.Error(), "leaked") {
		t.Fatalf("expected runtime-only leak failure, got %v", err)
	}
}

func TestAssertDisabledRuntimeBuildAPI(t *testing.T) {
	const (
		registryHost = "localhost:5000"
		baseRef      = "ghcr.io/agentarchdev/agentarch/harness-base@sha256:904522942f1fdb7205110f5e6bcdb8318a3014f8aaa33e0dacd16beabc9bce25"
		digest       = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	if err := assertDisabledRuntimeBuildAPI(context.Background(), registryHost, baseRef, digest); err != nil {
		t.Fatalf("disabled runtime build API proof failed: %v", err)
	}
}

func TestMaterializePrebuiltConfig(t *testing.T) {
	fixture := "fixture/custom-runtime"
	recipe := []byte("name: node-workbench\n")
	dir := t.TempDir()
	if err := materializePrebuiltConfig(dir, fixture, recipe); err != nil {
		t.Fatalf("materializePrebuiltConfig: %v", err)
	}
}
