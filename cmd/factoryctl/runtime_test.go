package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/factory"
)

var (
	testCLIHarnessBase     = "ghcr.io/agentarchdev/agentarch/harness-base@sha256:" + strings.Repeat("a", 64)
	testCLIPlaceholderBase = "ghcr.io/agentarchdev/agentarch/harness-base@sha256:" + strings.Repeat("0", 64)
)

func TestRunValidateRecipeValidatesSingleFile(t *testing.T) {
	t.Setenv("RUNTIME_HARNESS_BASE", "")
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", "")
	recipe := "name: workbench\nbase: " + testCLIHarnessBase + "\nsetup:\n  - make --version\nenv: {}\ndefaults:\n  gate_commands:\n    - make test\n  verify_commands:\n    - make test\negress_hosts: []\nplatforms:\n  - linux/amd64\n"
	file := filepath.Join(t.TempDir(), "workbench.yaml")
	if err := os.WriteFile(file, []byte(recipe), 0o644); err != nil {
		t.Fatalf("write recipe: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"validate-recipe", "--file", file, "--harness-base", testCLIHarnessBase}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(validate-recipe) = %d; stderr %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"recipe workbench valid", "base " + testCLIHarnessBase, "digest " + factory.RecipeDigest([]byte(recipe))} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout = %q, want %q", out, want)
		}
	}
}

func TestRunValidateRejectsMalformedAllowListFlag(t *testing.T) {
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", "")
	t.Setenv("RUNTIME_HARNESS_BASE", "")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"validate", "--source", t.TempDir(), "--allowed-registries", "https://ghcr.io/acme"}, &stdout, &stderr); code != 2 {
		t.Fatalf("run(validate malformed allow-list) = %d, want 2; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "invalid --allowed-registries entry") {
		t.Fatalf("stderr = %q, want allow-list error", stderr.String())
	}
}

func TestRunValidateRecipeReportsFindingsAndRequiresHarnessBase(t *testing.T) {
	t.Setenv("RUNTIME_HARNESS_BASE", "")
	valid := "name: workbench\nbase: " + testCLIHarnessBase + "\nsetup: [make]\n"
	invalid := valid + "privileged: true\n"
	validFile := filepath.Join(t.TempDir(), "workbench.yaml")
	if err := os.WriteFile(validFile, []byte(valid), 0o644); err != nil {
		t.Fatal(err)
	}
	invalidFile := filepath.Join(t.TempDir(), "workbench.yaml")
	if err := os.WriteFile(invalidFile, []byte(invalid), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := run([]string{"validate-recipe", "--file", validFile}, &stdout, &stderr); code != 1 {
		t.Fatalf("run(validate-recipe without base) = %d, want 1; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "platform harness base is not configured") {
		t.Fatalf("stderr = %q, want unconfigured base error", stderr.String())
	}

	stderr.Reset()
	if code := run([]string{"validate-recipe", "--file", invalidFile, "--harness-base", testCLIHarnessBase}, &stdout, &stderr); code != 1 {
		t.Fatalf("run(validate-recipe with bad recipe) = %d, want 1; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "privileged") {
		t.Fatalf("stderr = %q, want unknown-field finding", stderr.String())
	}

	stderr.Reset()
	if code := run([]string{"validate-recipe", "--file", validFile, "--harness-base", testCLIPlaceholderBase}, &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "placeholder") {
		t.Fatalf("run(validate-recipe placeholder base) = %d; stderr %q, want placeholder error", code, stderr.String())
	}

	stderr.Reset()
	t.Setenv("RUNTIME_HARNESS_BASE", testCLIPlaceholderBase)
	if code := run([]string{"validate-recipe", "--file", validFile}, &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "placeholder") {
		t.Fatalf("run(validate-recipe env placeholder base) = %d; stderr %q, want placeholder error", code, stderr.String())
	}
	t.Setenv("RUNTIME_HARNESS_BASE", "")

	stderr.Reset()
	if code := run([]string{"validate-recipe", "--file", validFile, "--harness-base-manifest", "does-not-exist.yaml"}, &stdout, &stderr); code != 2 {
		t.Fatalf("run(validate-recipe missing base manifest) = %d, want 2; stderr %s", code, stderr.String())
	}

	stderr.Reset()
	if code := run([]string{"validate-recipe"}, &stdout, &stderr); code != 2 {
		t.Fatalf("run(validate-recipe without --file) = %d, want 2", code)
	}
}

func TestRunValidateRecipeHarnessBaseManifestPlaceholderException(t *testing.T) {
	t.Setenv("RUNTIME_HARNESS_BASE", "")
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", "")
	dir := t.TempDir()
	placeholderManifest := filepath.Join(dir, "harness-base.yaml")
	body := "repository: registry.internal.example.com:5000/team/harness-base\n" +
		"digest: sha256:" + strings.Repeat("0", 64) + "\n" +
		"version: 0.1.0\n" +
		"platforms:\n  - linux/amd64\n"
	if err := os.WriteFile(placeholderManifest, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	recipe := filepath.Join(dir, "workbench.yaml")
	recipeBody := "name: workbench\nbase: registry.internal.example.com:5000/team/harness-base@sha256:" + strings.Repeat("0", 64) +
		"\nsetup: [make]\n"
	if err := os.WriteFile(recipe, []byte(recipeBody), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"validate-recipe", "--file", recipe, "--harness-base-manifest", placeholderManifest}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(validate-recipe pre-publication placeholder manifest) = %d; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "recipe workbench valid") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	// Explicit placeholder bases remain rejected even with the manifest option.
	stderr.Reset()
	if code := run([]string{"validate-recipe", "--file", recipe, "--harness-base-manifest", placeholderManifest, "--harness-base", "registry.internal.example.com:5000/team/harness-base@sha256:" + strings.Repeat("0", 64)}, &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "placeholder") {
		t.Fatalf("run(validate-recipe explicit placeholder) = %d; stderr %q, want placeholder error", code, stderr.String())
	}
	// Malformed published digests still fail the pre-publication path.
	tagManifest := filepath.Join(dir, "tag-manifest.yaml")
	if err := os.WriteFile(tagManifest, []byte(strings.Replace(body, "sha256:"+strings.Repeat("0", 64), "latest", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if code := run([]string{"validate-recipe", "--file", recipe, "--harness-base-manifest", tagManifest}, &stdout, &stderr); code == 0 {
		t.Fatalf("run(validate-recipe tag manifest) = %d, want failure", code)
	}
}

func TestRunValidateRecipeUsesRepositoryManifest(t *testing.T) {
	t.Setenv("RUNTIME_HARNESS_BASE", "")
	recipe := filepath.Join("..", "..", "runtimes", "recipes", "go-helm.yaml")
	manifest := filepath.Join("..", "..", "runtimes", "harness-base.yaml")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"validate-recipe", "--file", recipe, "--harness-base-manifest", manifest}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(validate-recipe go-helm) = %d; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "recipe go-helm valid") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestRunInitWithRuntimeRecipeAndPin(t *testing.T) {
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", "")
	t.Setenv("RUNTIME_HARNESS_BASE", "")
	dir := t.TempDir()
	image := "ghcr.io/agentarchdev/agentarch/runtimes/go-helm@sha256:" + strings.Repeat("b", 64)
	var stdout, stderr bytes.Buffer
	if code := run([]string{
		"init", "--dir", dir, "--workspace", "ws", "--runtime", "go-helm", "--runtime-image", image,
		"--harness-base", testCLIHarnessBase, "--allowed-registries", "ghcr.io",
	}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(init --runtime) = %d; stderr %s", code, stderr.String())
	}
	recipe, err := os.ReadFile(filepath.Join(dir, "runtimes", "go-helm.yaml"))
	if err != nil {
		t.Fatalf("read recipe: %v", err)
	}
	if !strings.Contains(string(recipe), "base: "+testCLIHarnessBase) {
		t.Fatalf("recipe missing harness base: %s", recipe)
	}
	pin, err := os.ReadFile(filepath.Join(dir, "runtimes", "pins", "go-helm.yaml"))
	if err != nil {
		t.Fatalf("read pin: %v", err)
	}
	if !strings.Contains(string(pin), "recipe_digest: "+factory.RecipeDigest(recipe)) || !strings.Contains(string(pin), "image: "+image) {
		t.Fatalf("pin = %s", pin)
	}
	workflow, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "factory.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"runtime-harness-base: " + testCLIHarnessBase,
		"validator-image: source",
		"validator-ref: main",
		"allowed-registries: ghcr.io",
	} {
		if !strings.Contains(string(workflow), want) {
			t.Fatalf("workflow = %s, want %q", workflow, want)
		}
	}
	impl, err := os.ReadFile(filepath.Join(dir, "ws", "agents", "implementation.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(impl), "runtime: go-helm\nkind: coding\n") {
		t.Fatalf("implementation agent = %s", impl)
	}
	verifier, err := os.ReadFile(filepath.Join(dir, "ws", "agents", "verifier.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(verifier), "runtime: go-helm\nkind: verify\n") {
		t.Fatalf("verifier agent = %s", verifier)
	}
	settings, err := os.ReadFile(filepath.Join(dir, "ws", "factory.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(settings), "runtime: go-helm\n") {
		t.Fatalf("workspace settings = %s", settings)
	}
	if !strings.Contains(stdout.String(), "validate-recipe") {
		t.Fatalf("stdout = %q, want recipe validation next step", stdout.String())
	}
	// The written tree loads from disk using the same settings the generated
	// workflow passes through env and inputs.
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", "ghcr.io")
	t.Setenv("RUNTIME_HARNESS_BASE", testCLIHarnessBase)
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"validate", "--source", dir}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(validate) on generated tree = %d; stderr %s", code, stderr.String())
	}
}

func TestRunInitWithRuntimeRecipeAloneKeepsCatalogueBinding(t *testing.T) {
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", "")
	t.Setenv("RUNTIME_HARNESS_BASE", "")
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	if code := run([]string{"init", "--dir", dir, "--workspace", "ws", "--runtime", "rust-tools", "--harness-base", testCLIHarnessBase}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(init --runtime) = %d; stderr %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "runtimes", "rust-tools.yaml")); err != nil {
		t.Fatalf("recipe not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "runtimes", "pins", "rust-tools.yaml")); !os.IsNotExist(err) {
		t.Fatalf("pin should not be written without --runtime-image: %v", err)
	}
	settings, err := os.ReadFile(filepath.Join(dir, "ws", "factory.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(settings), "runtime: coding\n") {
		t.Fatalf("workspace settings = %s, want catalogue runtime", settings)
	}
	workflow, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "factory.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(workflow), "runtime-harness-base: "+testCLIHarnessBase) {
		t.Fatalf("workflow = %s, want runtime harness base input", workflow)
	}
}

func TestRunInitRuntimeImageRequiresAllowedRegistries(t *testing.T) {
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", "")
	t.Setenv("RUNTIME_HARNESS_BASE", "")
	dir := t.TempDir()
	image := "ghcr.io/agentarchdev/agentarch/runtimes/tools@sha256:" + strings.Repeat("b", 64)
	var stdout, stderr bytes.Buffer
	code := run([]string{"init", "--dir", dir, "--workspace", "ws", "--runtime", "tools", "--runtime-image", image, "--harness-base", testCLIHarnessBase}, &stdout, &stderr)
	if code == 0 || !strings.Contains(stderr.String(), "ALLOWED_IMAGE_REGISTRIES") {
		t.Fatalf("run(init without allowed registries) = %d; stderr %q, want registry guidance", code, stderr.String())
	}
}

func TestRunInitRejectsInvalidRuntimeFlags(t *testing.T) {
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", "ghcr.io")
	t.Setenv("RUNTIME_HARNESS_BASE", "")
	image := "ghcr.io/agentarchdev/agentarch/runtimes/tools@sha256:" + strings.Repeat("b", 64)
	cases := [][]string{
		{"init", "--dir", t.TempDir(), "--workspace", "ws", "--runtime-image", image},
		{"init", "--dir", t.TempDir(), "--workspace", "ws", "--runtime", "../escape", "--harness-base", testCLIHarnessBase},
		{"init", "--dir", t.TempDir(), "--workspace", "ws", "--runtime", "tools", "--runtime-image", "ghcr.io/agentarchdev/agentarch/runtimes/tools:latest", "--harness-base", testCLIHarnessBase},
		{"init", "--dir", t.TempDir(), "--workspace", "ws", "--runtime", "tools", "--runtime-image", image, "--harness-base", "ghcr.io/agentarchdev/agentarch/harness-base:latest"},
		{"init", "--dir", t.TempDir(), "--workspace", "ws", "--runtime", "tools"},
		{"init", "--dir", t.TempDir(), "--workspace", "ws", "--runtime", "tools", "--harness-base", testCLIPlaceholderBase},
		{"init", "--dir", t.TempDir(), "--workspace", "ws", "--runtime", "tools", "--runtime-image", image, "--harness-base", testCLIPlaceholderBase},
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		if code := run(args, &stdout, &stderr); code == 0 {
			t.Fatalf("run(%v) = 0, want rejection", args)
		}
	}
}
