package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runtimebuild"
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
	gotRecipe, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(customRecipePath)))
	if err != nil {
		t.Fatalf("read materialized recipe: %v", err)
	}
	if string(gotRecipe) != string(recipe) {
		t.Fatalf("materialized recipe = %q, want %q", gotRecipe, recipe)
	}
	for _, rel := range []string{"catalog.yaml", "ws/factory.yaml", "ws-gatefail/factory.yaml", "ws-verifyfail/factory.yaml"} {
		info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("materialized workspace file %s: %v", rel, err)
		}
		if info.IsDir() {
			t.Fatalf("materialized workspace path %s is a directory", rel)
		}
	}
}

func TestPrebuiltAllowListPrefix(t *testing.T) {
	const host = "localhost:5000"
	allowed := prebuiltAllowedRegistry(host)
	disallowed := prebuiltDisallowedRegistry(host)
	image := host + "/" + prebuiltRuntimeImagePrefix
	reference := image + "@sha256:" + strings.Repeat("a", 64)
	if !factory.RepositoryAllowed(image, []string{allowed}) {
		t.Fatalf("factory.RepositoryAllowed rejected %s under %s", image, allowed)
	}
	if factory.RepositoryAllowed(image, []string{disallowed}) {
		t.Fatalf("factory.RepositoryAllowed accepted %s under non-matching %s", image, disallowed)
	}
	if errs := factory.ValidatePinImage("runtimes/pins/node-workbench.yaml", reference, []string{allowed}); len(errs) > 0 {
		t.Fatalf("factory.ValidatePinImage rejected %s under %s: %v", reference, allowed, errs)
	}
	if errs := factory.ValidatePinImage("runtimes/pins/node-workbench.yaml", reference, []string{disallowed}); len(errs) == 0 {
		t.Fatalf("factory.ValidatePinImage accepted %s under non-matching %s", reference, disallowed)
	}
	if !runtimebuild.RegistryAllowed(host, image, []string{allowed}) {
		t.Fatalf("runtimebuild.RegistryAllowed rejected %s under %s", image, allowed)
	}
	if runtimebuild.RegistryAllowed(host, image, []string{disallowed}) {
		t.Fatalf("runtimebuild.RegistryAllowed accepted %s under non-matching %s", image, disallowed)
	}
}
