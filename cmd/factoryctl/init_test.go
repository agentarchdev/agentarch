package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunInitGeneratesAValidConfigurationRepository(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config-repo")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"init", "--dir", dir, "--workspace", "team-alpha"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(init) = %d, want 0; stderr %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"wrote 8 files to " + dir,
		"factory: 1 workspace and 2 agents valid",
		"replacements:",
		"board.project_number",
		"members.yaml",
		"next steps:",
		"factoryctl board-init",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout = %q, want %q", out, want)
		}
	}

	for _, rel := range []string{
		"catalog.yaml",
		"team-alpha/factory.yaml",
		"team-alpha/squad.yaml",
		"team-alpha/members.yaml",
		"team-alpha/agents/implementation.yaml",
		"team-alpha/agents/verifier.yaml",
		".github/CODEOWNERS",
		".github/workflows/factory.yml",
	} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("generated file %s: %v", rel, err)
		}
	}

	codeowners, err := os.ReadFile(filepath.Join(dir, ".github", "CODEOWNERS"))
	if err != nil {
		t.Fatalf("read CODEOWNERS: %v", err)
	}
	if !strings.Contains(string(codeowners), "/team-alpha/ @replace-with-team") ||
		!strings.Contains(string(codeowners), "/catalog.yaml @platform-team") {
		t.Fatalf("CODEOWNERS = %q, want workspace and catalogue rules", codeowners)
	}
	workflow, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "factory.yml"))
	if err != nil {
		t.Fatalf("read workflow: %v", err)
	}
	for _, want := range []string{
		"uses: agentarchdev/agentarch/.github/workflows/factory-validate.yml@main",
		"source-path: .",
		"validator-image: ghcr.io/agentarchdev/agentarch/factoryctl@sha256:",
	} {
		if !strings.Contains(string(workflow), want) {
			t.Fatalf("workflow = %q, want %q", workflow, want)
		}
	}

	// The generated tree passes `factoryctl validate`.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"validate", "--source", dir}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(validate) on generated tree = %d; stderr %s", code, stderr.String())
	}
}

func TestRunInitRefusesToOverwriteWithoutForce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config-repo")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"init", "--dir", dir, "--workspace", "ws"}, &stdout, &stderr); code != 0 {
		t.Fatalf("first run(init) = %d; stderr %s", code, stderr.String())
	}
	factoryPath := filepath.Join(dir, "ws", "factory.yaml")
	original, err := os.ReadFile(factoryPath)
	if err != nil {
		t.Fatalf("read factory.yaml: %v", err)
	}
	if err := os.WriteFile(factoryPath, []byte("custom: true\n"), 0o644); err != nil {
		t.Fatalf("modify factory.yaml: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"init", "--dir", dir, "--workspace", "ws"}, &stdout, &stderr); code == 0 {
		t.Fatal("second run(init) = 0, want refusal without --force")
	}
	if !strings.Contains(stderr.String(), "refusing to overwrite existing files") {
		t.Fatalf("stderr = %q, want the refusal", stderr.String())
	}
	data, err := os.ReadFile(factoryPath)
	if err != nil {
		t.Fatalf("read factory.yaml: %v", err)
	}
	if string(data) != "custom: true\n" {
		t.Fatalf("factory.yaml = %q, want the existing content preserved", data)
	}

	// --force replaces the generated files.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"init", "--dir", dir, "--workspace", "ws", "--force"}, &stdout, &stderr); code != 0 {
		t.Fatalf("forced run(init) = %d; stderr %s", code, stderr.String())
	}
	data, err = os.ReadFile(factoryPath)
	if err != nil {
		t.Fatalf("read factory.yaml: %v", err)
	}
	if string(data) != string(original) {
		t.Fatalf("forced factory.yaml = %q, want generated content", data)
	}
}

func TestRunInitDryRunListsFilesWithoutWriting(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config-repo")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"init", "--dir", dir, "--workspace", "ws", "--dry-run"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(init --dry-run) = %d, want 0; stderr %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"dry-run: no files written",
		"would write catalog.yaml",
		"would write ws/factory.yaml",
		"would write .github/CODEOWNERS",
		"would write .github/workflows/factory.yml",
		"replacements:",
		"next steps:",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout = %q, want %q", out, want)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("dry run created %s", dir)
	}
}

func TestRunInitValidatesWithPlatformLimitsBeforeWriting(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config-repo")
	t.Setenv("POLICY_MAX_TIMEOUT_SECONDS", "100")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"init", "--dir", dir, "--workspace", "ws"}, &stdout, &stderr); code == 0 {
		t.Fatal("run(init) = 0, want the platform timeout ceiling enforced")
	}
	if !strings.Contains(stderr.String(), "generated tree is invalid") {
		t.Fatalf("stderr = %q, want the validation failure named", stderr.String())
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("invalid scaffold wrote %s", dir)
	}
}

func TestRunInitCopiesTheSuppliedCatalogue(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	catalog := filepath.Join(root, "factory", "catalog.yaml")
	dir := filepath.Join(t.TempDir(), "config-repo")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"init", "--dir", dir, "--workspace", "ws", "--catalog", catalog}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(init --catalog) = %d; stderr %s", code, stderr.String())
	}
	want, err := os.ReadFile(catalog)
	if err != nil {
		t.Fatalf("read catalogue: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "catalog.yaml"))
	if err != nil {
		t.Fatalf("read generated catalogue: %v", err)
	}
	if string(got) != string(want) {
		t.Fatal("generated catalog.yaml does not match the supplied catalogue")
	}
}

func TestRunInitRejectsAnInvalidCatalogue(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "catalog.yaml")
	if err := os.WriteFile(bad, []byte("bundles: {}\nmodels: {}\n"), 0o644); err != nil {
		t.Fatalf("write bad catalogue: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "config-repo")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"init", "--dir", dir, "--workspace", "ws", "--catalog", bad}, &stdout, &stderr); code == 0 {
		t.Fatal("run(init) = 0, want an invalid catalogue rejected")
	}
	if !strings.Contains(stderr.String(), "generated tree is invalid") {
		t.Fatalf("stderr = %q, want the validation failure named", stderr.String())
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("invalid scaffold wrote %s", dir)
	}
}

func TestRunInitRequiresDirAndValidWorkspace(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{name: "no dir", args: []string{"init"}, want: "--dir is required"},
		{name: "bad workspace", args: []string{"init", "--dir", t.TempDir(), "--workspace", "Bad_ID"}, want: "not valid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(test.args, &stdout, &stderr); code != 2 {
				t.Fatalf("run(%v) = %d, want 2; stderr %s", test.args, code, stderr.String())
			}
			if !strings.Contains(stderr.String(), test.want) {
				t.Fatalf("stderr = %q, want %q", stderr.String(), test.want)
			}
		})
	}
}
