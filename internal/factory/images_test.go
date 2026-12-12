package factory

import (
	"errors"
	"strings"
	"testing"
)

var testDigest = strings.Repeat("a", 64)

func TestLoadRuntimeImages(t *testing.T) {
	image := "ghcr.io/acme/agent-runner@sha256:" + testDigest
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/runtime.yaml": "images:\n  stub-shell: " + image + "\n",
	}))
	tree, err := Load(root, LoadOptions{AllowedRegistries: []string{"ghcr.io"}})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	workspace := tree.Workspaces[0]
	if got := workspace.RuntimeImages["stub-shell"]; got != image {
		t.Fatalf("runtime image = %q, want %q", got, image)
	}
	snapshot, err := BuildSnapshot(workspace)
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	agent, _ := snapshot.Agent("coder")
	if agent.Image != image {
		t.Fatalf("resolved image = %q, want the team image", agent.Image)
	}
	if !agent.TeamImage {
		t.Fatal("snapshot agent is not marked as a team image; the adapter would keep the template command")
	}
}

// A catalogue image is not a team image: the adapter keeps the template's
// runner command for it.
func TestCatalogueImageIsNotATeamImage(t *testing.T) {
	root := writeTree(t, workspaceFiles(nil))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	snapshot, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	agent, _ := snapshot.Agent("coder")
	if agent.TeamImage {
		t.Fatal("catalogue image is marked as a team image")
	}
}

func TestLoadRuntimeImagesRejectsATag(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/runtime.yaml": "images:\n  stub-shell: ghcr.io/acme/runner:latest\n",
	}))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() succeeded, want a digest error")
	}
	var finding *FieldError
	for _, candidate := range flattenErrors(t, err) {
		var fieldErr *FieldError
		if errors.As(candidate, &fieldErr) && fieldErr.Field == "images.stub-shell" {
			finding = fieldErr
		}
	}
	if finding == nil {
		t.Fatalf("error = %v, want a finding for images.stub-shell", err)
	}
	for _, want := range []string{"must be pinned by digest", "(name@sha256:<64 hex>)", "ghcr.io/acme/runner:latest"} {
		if !strings.Contains(finding.Problem, want) {
			t.Fatalf("problem = %q, want %q", finding.Problem, want)
		}
	}
}

func TestLoadRuntimeImagesRejectsAnUnlistedRegistry(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/runtime.yaml": "images:\n  stub-shell: busybox@sha256:" + testDigest + "\n",
	}))
	_, err := Load(root, LoadOptions{AllowedRegistries: []string{"ghcr.io"}})
	if err == nil {
		t.Fatal("Load() succeeded, want a registry error")
	}
	if !strings.Contains(err.Error(), `registry "docker.io" is not allowed; allowed: ghcr.io`) {
		t.Fatalf("error = %v, want the registry and the allow-list", err)
	}
}

func TestLoadRuntimeImagesAcceptsACaseInsensitiveRegistry(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/runtime.yaml": "images:\n  stub-shell: GHCR.io/acme/runner@sha256:" + testDigest + "\n",
	}))
	if _, err := Load(root, LoadOptions{AllowedRegistries: []string{"ghcr.io"}}); err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
}

func TestLoadRuntimeImagesRejectsAnUnknownBundle(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/runtime.yaml": "images:\n  unknown: ghcr.io/acme/runner@sha256:" + testDigest + "\n",
	}))
	_, err := Load(root, LoadOptions{AllowedRegistries: []string{"ghcr.io"}})
	if err == nil {
		t.Fatal("Load() succeeded, want an unknown-bundle error")
	}
	for _, want := range []string{`unknown runtime bundle "unknown"`, "catalog.yaml"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want %q", err, want)
		}
	}
}

// An agent file cannot name an image: the image belongs in runtime.yaml, where
// the review and the digest rule apply.
func TestLoadAgentFileRejectsAnImage(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/agents/coder.yaml": validAgent + "image: ghcr.io/acme/runner@sha256:" + testDigest + "\n",
	}))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() succeeded, want an unknown-key error")
	}
	if !strings.Contains(err.Error(), `field "image"`) {
		t.Fatalf("error = %v, want the image key rejected", err)
	}
}

// The registry allow-list fails closed: a tree that pins a team image cannot
// load until the platform names the registry it trusts. Otherwise an
// unconfigured deployment would approve any registry a config PR names.
func TestLoadRuntimeImagesWithoutAnAllowListFailsClosed(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/runtime.yaml": "images:\n  stub-shell: ghcr.io/acme/runner@sha256:" + testDigest + "\n",
	}))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() succeeded with an empty registry allow-list, want a fail-closed error")
	}
	if !strings.Contains(err.Error(), "ALLOWED_IMAGE_REGISTRIES") ||
		!strings.Contains(err.Error(), `registry "ghcr.io" is not allowed`) {
		t.Fatalf("error = %v, want the unconfigured allow-list named", err)
	}
}

// A tree with no runtime.yaml is unaffected: the platform can deploy before
// it decides which registries a team may use.
func TestLoadWithoutRuntimeImagesNeedsNoAllowList(t *testing.T) {
	root := writeTree(t, workspaceFiles(nil))
	if _, err := Load(root, LoadOptions{}); err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
}

// A runtime image change versions the workspace through the resolved agent.
func TestRuntimeImageChangeMovesTheDigest(t *testing.T) {
	digest := func(image string) string {
		root := writeTree(t, workspaceFiles(map[string]string{
			"ws/runtime.yaml": "images:\n  stub-shell: " + image + "\n",
		}))
		tree, err := Load(root, LoadOptions{AllowedRegistries: []string{"ghcr.io"}})
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		snapshot, err := BuildSnapshot(tree.Workspaces[0])
		if err != nil {
			t.Fatalf("BuildSnapshot() unexpected error: %v", err)
		}
		return snapshot.Version
	}
	if digest("ghcr.io/acme/a@sha256:"+testDigest) == digest("ghcr.io/acme/b@sha256:"+testDigest) {
		t.Fatal("a runtime image change did not change the digest")
	}
}
