package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runtimebuild"
)

var (
	testCLIHarnessBase     = "ghcr.io/agentarchdev/agentarch/harness-base@sha256:" + strings.Repeat("a", 64)
	testCLIPlaceholderBase = "ghcr.io/agentarchdev/agentarch/harness-base@sha256:" + strings.Repeat("0", 64)
	testInternalBase       = "registry.internal.example.com:5000/team/harness-base@sha256:" + strings.Repeat("a", 64)
	testInternalImage      = "registry.internal.example.com:5000/team/runtimes/workbench@sha256:" + strings.Repeat("b", 64)
)

func cliRuntimeRecipe(name, base string) string {
	return "name: " + name + "\n" +
		"base: " + base + "\n" +
		"setup:\n  - make --version\n" +
		"env: {}\n" +
		"defaults:\n  gate_commands:\n    - make test\n  verify_commands:\n    - make test\n" +
		"egress_hosts: []\n" +
		"platforms:\n  - linux/arm64\n  - linux/amd64\n"
}

func writeCLIRuntimeRecipe(t *testing.T, source, name, base string) (string, []byte) {
	t.Helper()
	path := filepath.Join(source, "runtimes", name+".yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte(cliRuntimeRecipe(name, base))
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return path, body
}

func runtimePinArgs(source, image string) []string {
	return []string{
		"runtime-pin",
		"--source", source,
		"--runtime", "workbench",
		"--recipe", "runtimes/workbench.yaml",
		"--image", image,
		"--platforms", "linux/arm64,linux/amd64",
		"--built-from-commit", "0123456789abcdef0123456789abcdef01234567",
		"--built-at", "2026-12-17T12:00:00Z",
		"--provenance", "registry.internal/repo#build",
		"--sbom", "registry.internal/repo:sbom",
		"--signature", "signed",
		"--harness-base", testInternalBase,
		"--allowed-registries", "registry.internal.example.com:5000/team",
	}
}

func TestRunRuntimePinWritesExternalPinAndChecksDrift(t *testing.T) {
	t.Setenv("RUNTIME_HARNESS_BASE", "")
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", "")
	source := t.TempDir()
	_, recipeRaw := writeCLIRuntimeRecipe(t, source, "workbench", testInternalBase)
	var stdout, stderr bytes.Buffer
	if code := run(runtimePinArgs(source, testInternalImage), &stdout, &stderr); code != 0 {
		t.Fatalf("run(runtime-pin) = %d; stderr %s", code, stderr.String())
	}
	pinPath := filepath.Join(source, "runtimes", "pins", "workbench.yaml")
	first, err := os.ReadFile(pinPath)
	if err != nil {
		t.Fatalf("read pin: %v", err)
	}
	text := string(first)
	for _, want := range []string{
		"runtime: workbench",
		"recipe: runtimes/workbench.yaml",
		"recipe_digest: " + factory.RecipeDigest(recipeRaw),
		"base: " + testInternalBase,
		"image: " + testInternalImage,
		"platforms: [linux/amd64, linux/arm64]",
		"built_from_commit: 0123456789abcdef0123456789abcdef01234567",
		"built_at: 2026-12-17T12:00:00Z",
		"provenance: registry.internal/repo#build",
		"sbom: registry.internal/repo:sbom",
		"signature: signed",
		"builder: external",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("pin = %s, want %q", text, want)
		}
	}
	if strings.Contains(text, "build_id") {
		t.Fatalf("external pin must omit build_id:\n%s", text)
	}
	recipe, errs := factory.ValidateRecipe("runtimes/workbench.yaml", recipeRaw, factory.RecipeValidationOptions{
		HarnessBase: testInternalBase, ExpectedName: "workbench",
	})
	if len(errs) > 0 {
		t.Fatalf("recipe invalid: %v", errs)
	}
	pin, pinErrs := factory.ValidatePin("runtimes/pins/workbench.yaml", first, "workbench", recipe,
		factory.RecipeDigest(recipeRaw), []string{"registry.internal.example.com:5000/team"}, testInternalBase)
	if len(pinErrs) > 0 {
		t.Fatalf("rendered pin rejected by factory: %v", pinErrs)
	}
	if pin.Builder != factory.PinBuilderExternal || pin.BuildID != "" {
		t.Fatalf("pin = %+v", pin)
	}

	// Deterministic: a second run produces byte-identical content.
	stdout.Reset()
	stderr.Reset()
	if code := run(runtimePinArgs(source, testInternalImage), &stdout, &stderr); code != 0 {
		t.Fatalf("second run(runtime-pin) = %d; stderr %s", code, stderr.String())
	}
	second, err := os.ReadFile(pinPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("runtime-pin output is not deterministic:\nfirst:\n%s\nsecond:\n%s", first, second)
	}

	// --check is silent and zero when the pin is current.
	checkArgs := append(runtimePinArgs(source, testInternalImage), "--check")
	stdout.Reset()
	stderr.Reset()
	if code := run(checkArgs, &stdout, &stderr); code != 0 {
		t.Fatalf("run(runtime-pin --check current) = %d; stderr %s", code, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("current --check stdout = %q, want empty", stdout.String())
	}

	// Update writes the new pin without --check.
	updatedImage := "registry.internal.example.com:5000/team/runtimes/workbench@sha256:" + strings.Repeat("c", 64)
	stdout.Reset()
	stderr.Reset()
	if code := run(runtimePinArgs(source, updatedImage), &stdout, &stderr); code != 0 {
		t.Fatalf("run(runtime-pin update) = %d; stderr %s", code, stderr.String())
	}
	updated, err := os.ReadFile(pinPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), "image: "+updatedImage) {
		t.Fatalf("updated pin = %s", updated)
	}

	// --check with different desired content prints a diff, exits non-zero and
	// leaves the existing pin untouched.
	driftImage := "registry.internal.example.com:5000/team/runtimes/workbench@sha256:" + strings.Repeat("d", 64)
	stdout.Reset()
	stderr.Reset()
	if code := run(append(runtimePinArgs(source, driftImage), "--check"), &stdout, &stderr); code != 1 {
		t.Fatalf("run(runtime-pin --check drift) = %d; stderr %s", code, stderr.String())
	}
	diff := stdout.String()
	for _, want := range []string{
		"--- runtimes/pins/workbench.yaml (existing)",
		"+++ runtimes/pins/workbench.yaml (desired)",
		"-image: " + updatedImage,
		"+image: " + driftImage,
	} {
		if !strings.Contains(diff, want) {
			t.Fatalf("diff = %s, want %q", diff, want)
		}
	}
	afterDrift, err := os.ReadFile(pinPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(updated, afterDrift) {
		t.Fatal("--check modified the existing pin")
	}

	// --check with no existing pin shows an all-added diff and does not write.
	if err := os.Remove(pinPath); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(append(runtimePinArgs(source, testInternalImage), "--check"), &stdout, &stderr); code != 1 {
		t.Fatalf("run(runtime-pin --check missing) = %d; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "--- /dev/null") || !strings.Contains(stdout.String(), "+runtime: workbench") {
		t.Fatalf("missing-pin diff = %s", stdout.String())
	}
	if _, err := os.Stat(pinPath); !os.IsNotExist(err) {
		t.Fatalf("--check created pin file: %v", err)
	}
}

func TestRunRuntimePinRejectsInvalidInputs(t *testing.T) {
	t.Setenv("RUNTIME_HARNESS_BASE", "")
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", "")
	secret := "ghp_abcdefghijklmnopqrstuvwxyz0123"
	cases := []struct {
		name       string
		mutateArgs func([]string) []string
		mutateTree func(t *testing.T, source string)
		want       string
		notContain string
	}{
		{
			name: "tag image",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--image", "registry.internal.example.com:5000/team/runtimes/workbench:latest")
			},
			want: "must be pinned by digest",
		},
		{
			name: "digest without repository",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--image", "@sha256:"+strings.Repeat("b", 64))
			},
			want: "must be pinned by digest",
		},
		{
			name: "placeholder digest",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--image", "registry.internal.example.com:5000/team/runtimes/workbench@sha256:"+strings.Repeat("f", 64))
			},
			want: "placeholder digest",
		},
		{
			name: "disallowed registry",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--image", "ghcr.io/acme/runtimes/workbench@sha256:"+strings.Repeat("b", 64))
			},
			want: "not allowed",
		},
		{
			name: "host port sibling registry",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--image", "registry.internal.example.com:5000/team-evil/runtimes/workbench@sha256:"+strings.Repeat("b", 64))
			},
			want: "not allowed",
		},
		{
			name: "malformed allow-list",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--allowed-registries", "https://registry.internal.example.com")
			},
			want: "invalid --allowed-registries entry",
		},
		{
			name: "secret-like provenance",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--provenance", secret)
			},
			want: "secret-like literal", notContain: secret,
		},
		{
			name: "oversized provenance",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--provenance", strings.Repeat("p", factory.MaxPinProvenanceBytes+1))
			},
			want: "must be at most 512 bytes",
		},
		{
			name: "invalid built-from-commit",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--built-from-commit", "not-a-commit")
			},
			want: "40-hex commit or 64-hex sha256 digest",
		},
		{
			name: "invalid built-at",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--built-at", "2026-12-17 12:00:00")
			},
			want: "RFC 3339",
		},
		{
			name: "invalid signature",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--signature", "bogus-signature")
			},
			want: "must be signed, unsigned or failed", notContain: "bogus-signature",
		},
		{
			name: "platforms missing amd64",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--platforms", "linux/arm64")
			},
			want: "must include linux/amd64",
		},
		{
			name: "platforms mismatch recipe",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--platforms", "linux/amd64")
			},
			want: "must match the recipe platforms",
		},
		{
			name: "unsupported platform",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--platforms", "linux/amd64,windows/amd64")
			},
			want: "unsupported platform",
		},
		{
			name: "duplicate platform",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--platforms", "linux/amd64,linux/amd64")
			},
			want: "duplicate platform",
		},
		{
			name: "wrong harness base",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--harness-base", "registry.internal.example.com:5000/team/harness-base@sha256:"+strings.Repeat("e", 64))
			},
			want: "digest does not match",
		},
		{
			name: "placeholder harness base",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--harness-base", "registry.internal.example.com:5000/team/harness-base@sha256:"+strings.Repeat("0", 64))
			},
			want: "placeholder",
		},
		{
			name: "invalid recipe",
			mutateTree: func(t *testing.T, source string) {
				path := filepath.Join(source, "runtimes", "workbench.yaml")
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, append(raw, []byte("privileged: true\n")...), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			want: "privileged",
		},
		{
			name: "non-canonical recipe path",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--recipe", "other/workbench.yaml")
			},
			want: "must be runtimes/workbench.yaml",
		},
		{
			name: "missing runtime",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--runtime", "")
			},
			want: "--runtime is required",
		},
		{
			name: "missing image",
			mutateArgs: func(args []string) []string {
				return replaceArg(args, "--image", "")
			},
			want: "--image is required",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := t.TempDir()
			writeCLIRuntimeRecipe(t, source, "workbench", testInternalBase)
			if tc.mutateTree != nil {
				tc.mutateTree(t, source)
			}
			args := runtimePinArgs(source, testInternalImage)
			if tc.mutateArgs != nil {
				args = tc.mutateArgs(args)
			}
			var stdout, stderr bytes.Buffer
			code := run(args, &stdout, &stderr)
			if code == 0 {
				t.Fatalf("run(%v) = 0, want rejection", args)
			}
			if tc.want != "" && !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tc.want)
			}
			if tc.notContain != "" && strings.Contains(stderr.String(), tc.notContain) {
				t.Fatalf("stderr = %q, must not echo %q", stderr.String(), tc.notContain)
			}
			if _, err := os.Stat(filepath.Join(source, "runtimes", "pins", "workbench.yaml")); !os.IsNotExist(err) {
				t.Fatalf("invalid invocation wrote a pin: %v", err)
			}
		})
	}
}

func replaceArg(args []string, flagName, value string) []string {
	out := append([]string(nil), args...)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == flagName {
			out[i+1] = value
			return out
		}
	}
	return append(out, flagName, value)
}

func TestRunRuntimeContextMatchesGeneratorAndMirrorBase(t *testing.T) {
	t.Setenv("RUNTIME_HARNESS_BASE", "")
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", "")
	source := t.TempDir()
	recipePath, recipeRaw := writeCLIRuntimeRecipe(t, source, "workbench", testInternalBase)
	outDir := filepath.Join(t.TempDir(), "context")
	commit := "0123456789abcdef0123456789abcdef01234567"
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"runtime-context",
		"--file", recipePath,
		"--harness-base", testInternalBase,
		"--out", outDir,
		"--commit", commit,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run(runtime-context) = %d; stderr %s", code, stderr.String())
	}
	recipe, errs := factory.ValidateRecipe(recipePath, recipeRaw, factory.RecipeValidationOptions{
		HarnessBase: testInternalBase, ExpectedName: "workbench",
	})
	if len(errs) > 0 {
		t.Fatalf("recipe invalid: %v", errs)
	}
	ref, err := factory.ParseImageReference(testInternalBase)
	if err != nil {
		t.Fatal(err)
	}
	wantDockerfile := runtimebuild.GenerateDockerfile(recipe, runtimebuild.BaseRef{
		Image: ref.Repository, Digest: ref.Digest,
	}, factory.RecipeDigest(recipeRaw), commit)
	wantSetup := runtimebuild.GenerateSetupScript(recipe)
	gotDockerfile, err := os.ReadFile(filepath.Join(outDir, "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	gotSetup, err := os.ReadFile(filepath.Join(outDir, "setup.sh"))
	if err != nil {
		t.Fatalf("read setup.sh: %v", err)
	}
	if string(gotDockerfile) != wantDockerfile {
		t.Fatalf("Dockerfile mismatch:\ngot:\n%s\nwant:\n%s", gotDockerfile, wantDockerfile)
	}
	if string(gotSetup) != wantSetup {
		t.Fatalf("setup.sh mismatch:\ngot:\n%s\nwant:\n%s", gotSetup, wantSetup)
	}
	if !strings.HasPrefix(string(gotDockerfile), "FROM "+testInternalBase+"\n") {
		t.Fatalf("mirror FROM missing:\n%s", gotDockerfile)
	}
	if !strings.Contains(string(gotDockerfile), `LABEL org.opencontainers.image.base.name="registry.internal.example.com:5000/team/harness-base"`) {
		t.Fatalf("mirror base label missing:\n%s", gotDockerfile)
	}
	if !strings.Contains(stdout.String(), "Dockerfile") || !strings.Contains(stdout.String(), "setup.sh") {
		t.Fatalf("stdout = %q", stdout.String())
	}

	// Default commit is empty and matches the same generator call.
	outDefault := filepath.Join(t.TempDir(), "context-default")
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{
		"runtime-context", "--file", recipePath, "--harness-base", testInternalBase, "--out", outDefault,
	}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(runtime-context no commit) = %d; stderr %s", code, stderr.String())
	}
	wantDefault := runtimebuild.GenerateDockerfile(recipe, runtimebuild.BaseRef{
		Image: ref.Repository, Digest: ref.Digest,
	}, factory.RecipeDigest(recipeRaw), "")
	gotDefault, err := os.ReadFile(filepath.Join(outDefault, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotDefault) != wantDefault {
		t.Fatalf("default-commit Dockerfile mismatch:\ngot:\n%s\nwant:\n%s", gotDefault, wantDefault)
	}

	// Invalid recipe/base and missing required flags fail without writing.
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing file", []string{"runtime-context", "--harness-base", testInternalBase, "--out", t.TempDir()}},
		{"missing out", []string{"runtime-context", "--file", recipePath, "--harness-base", testInternalBase}},
		{"wrong base", []string{"runtime-context", "--file", recipePath, "--harness-base", testCLIHarnessBase, "--out", t.TempDir()}},
		{"placeholder base", []string{"runtime-context", "--file", recipePath, "--harness-base", testCLIPlaceholderBase, "--out", t.TempDir()}},
		{"unconfigured base", []string{"runtime-context", "--file", recipePath, "--out", t.TempDir()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout.Reset()
			stderr.Reset()
			if code := run(tc.args, &stdout, &stderr); code == 0 {
				t.Fatalf("run(%v) = 0, want rejection", tc.args)
			}
		})
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"help"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(help) = %d", code)
	}
	for _, want := range []string{"runtime-pin", "runtime-context"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("usage = %q, want %q", stdout.String(), want)
		}
	}
}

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
