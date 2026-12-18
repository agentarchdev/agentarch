package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runtimebuild"
)

const (
	testBaseDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testMirrorBase = "registry.internal.example.com:5000/team/harness-base"
)

func writeManifest(t *testing.T, mirrors ...string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("repository: " + testMirrorBase + "\n")
	b.WriteString("digest: " + testBaseDigest + "\n")
	b.WriteString("version: 0.1.0\n")
	b.WriteString("platforms:\n  - linux/amd64\n  - linux/arm64\n")
	b.WriteString("published_commit: 0123456789abcdef0123456789abcdef01234567\n")
	if len(mirrors) > 0 {
		b.WriteString("mirrors:\n")
		for _, mirror := range mirrors {
			b.WriteString("  - " + mirror + "\n")
		}
	}
	path := filepath.Join(t.TempDir(), "harness-base.yaml")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return path
}

func writeRecipe(t *testing.T, base string) (string, string) {
	t.Helper()
	raw := []byte("name: workbench\nbase: " + base + "\nsetup:\n  - echo hello\n")
	path := filepath.Join(t.TempDir(), "workbench.yaml")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write recipe: %v", err)
	}
	return path, factory.RecipeDigest(raw)
}

func runContext(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String()
}

func failureReason(t *testing.T, stdout string) string {
	t.Helper()
	var doc failureDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &doc); err != nil {
		t.Fatalf("failure output is not JSON: %v; %q", err, stdout)
	}
	if doc.Stage != "validation" {
		t.Fatalf("failure stage = %q, want validation", doc.Stage)
	}
	return doc.Reason
}

func TestRuntimeBuildContextAcceptsManifestAndMirrorBase(t *testing.T) {
	ghcr := "ghcr.io/agentarchdev/agentarch/harness-base"
	manifest := writeManifest(t, ghcr)
	for _, tc := range []struct {
		name     string
		baseRepo string
	}{
		{"manifest repository", testMirrorBase},
		{"mirror repository", ghcr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseRef := tc.baseRepo + "@" + testBaseDigest
			recipePath, digest := writeRecipe(t, baseRef)
			outDir := filepath.Join(t.TempDir(), "context")
			code, stdout := runContext(t,
				"--recipe", recipePath,
				"--runtime", "workbench",
				"--build-id", "rb_11111111-1111-4111-8111-111111111111",
				"--recipe-digest", digest,
				"--base-image", tc.baseRepo,
				"--base-digest", testBaseDigest,
				"--platforms", "linux/amd64",
				"--commit", "0123456789abcdef0123456789abcdef01234567",
				"--harness-manifest", manifest,
				"--out-dir", outDir,
			)
			if code != 0 {
				t.Fatalf("run() = %d; stdout %s", code, stdout)
			}
			dockerfile, err := os.ReadFile(filepath.Join(outDir, "Dockerfile"))
			if err != nil {
				t.Fatalf("read Dockerfile: %v", err)
			}
			text := string(dockerfile)
			rawRecipe, err := os.ReadFile(recipePath)
			if err != nil {
				t.Fatalf("read recipe: %v", err)
			}
			recipe, errs := factory.ValidateRecipe("runtimes/workbench.yaml", rawRecipe, factory.RecipeValidationOptions{
				HarnessBase: baseRef, ExpectedName: "workbench",
			})
			if len(errs) > 0 {
				t.Fatalf("recipe invalid: %v", errs)
			}
			want := runtimebuild.GenerateDockerfile(recipe, runtimebuild.BaseRef{
				Image: tc.baseRepo, Digest: testBaseDigest,
			}, digest, "0123456789abcdef0123456789abcdef01234567")
			if text != want {
				t.Fatalf("Dockerfile mismatch:\ngot:\n%s\nwant:\n%s", text, want)
			}
			if !strings.HasPrefix(text, "FROM "+baseRef+"\n") {
				t.Fatalf("Dockerfile FROM = %q, want FROM %s", strings.Split(text, "\n")[0], baseRef)
			}
			if !strings.Contains(text, `LABEL org.opencontainers.image.base.name="`+tc.baseRepo+`"`) {
				t.Fatalf("base name label does not name %s:\n%s", tc.baseRepo, text)
			}
			if !strings.Contains(text, `LABEL org.opencontainers.image.base.digest="`+testBaseDigest+`"`) {
				t.Fatalf("base digest label missing:\n%s", text)
			}
			if !strings.Contains(stdout, `"validated":true`) {
				t.Fatalf("success output = %q", stdout)
			}
		})
	}
}

func TestRuntimeBuildContextRejectsUntrustedBase(t *testing.T) {
	ghcr := "ghcr.io/agentarchdev/agentarch/harness-base"
	manifest := writeManifest(t, ghcr)
	otherDigest := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	for _, tc := range []struct {
		name       string
		recipeBase string
		baseImage  string
		baseDigest string
		wantReason string
	}{
		{
			name:       "foreign repository at manifest digest",
			recipeBase: "ghcr.io/attacker/harness-base@" + testBaseDigest,
			baseImage:  "ghcr.io/attacker/harness-base",
			baseDigest: testBaseDigest,
			wantReason: "base_not_harness",
		},
		{
			name:       "mirror with wrong digest",
			recipeBase: ghcr + "@" + otherDigest,
			baseImage:  ghcr,
			baseDigest: otherDigest,
			wantReason: "base_digest_mismatch",
		},
		{
			name:       "recipe not on verified dispatched mirror",
			recipeBase: testMirrorBase + "@" + testBaseDigest,
			baseImage:  ghcr,
			baseDigest: testBaseDigest,
			wantReason: "base_not_harness",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recipePath, digest := writeRecipe(t, tc.recipeBase)
			outDir := filepath.Join(t.TempDir(), "context")
			code, stdout := runContext(t,
				"--recipe", recipePath,
				"--runtime", "workbench",
				"--build-id", "rb_11111111-1111-4111-8111-111111111111",
				"--recipe-digest", digest,
				"--base-image", tc.baseImage,
				"--base-digest", tc.baseDigest,
				"--platforms", "linux/amd64",
				"--harness-manifest", manifest,
				"--out-dir", outDir,
			)
			if code != 2 {
				t.Fatalf("run() = %d, want 2; stdout %s", code, stdout)
			}
			if got := failureReason(t, stdout); got != tc.wantReason {
				t.Fatalf("failure reason = %q, want %q; stdout %s", got, tc.wantReason, stdout)
			}
			if _, err := os.Stat(filepath.Join(outDir, "Dockerfile")); !os.IsNotExist(err) {
				t.Fatalf("failed validation wrote Dockerfile: %v", err)
			}
		})
	}
}
