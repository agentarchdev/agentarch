package factory

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"
)

const (
	testHarnessRepository = "ghcr.io/agentarchdev/agentarch/harness-base"
	testHarnessDigest     = "1111111111111111111111111111111111111111111111111111111111111111"
	testRuntimeDigest     = "2222222222222222222222222222222222222222222222222222222222222222"
)

func testHarnessBase() string {
	return testHarnessRepository + "@sha256:" + testHarnessDigest
}

func placeholderHarnessBase(fill string) string {
	return testHarnessRepository + "@sha256:" + strings.Repeat(fill, 64)
}

func testRuntimeImage() string {
	return "ghcr.io/agentarchdev/agentarch/runtimes/workbench@sha256:" + testRuntimeDigest
}

func validRecipe(name string) string {
	return `name: ` + name + `
base: ` + testHarnessBase() + `
setup:
  - apt-get update && apt-get install -y --no-install-recommends make
env:
  TOOL_HOME: /opt/tools
defaults:
  gate_commands:
    - make test
  verify_commands:
    - make check
egress_hosts:
  - registry.npmjs.org
platforms:
  - linux/amd64
  - linux/arm64
`
}

func validPin(name, recipe string) string {
	digest := RecipeDigest([]byte(recipe))
	return `runtime: ` + name + `
recipe: runtimes/` + name + `.yaml
recipe_digest: ` + digest + `
base: ` + testHarnessBase() + `
image: ` + testRuntimeImage() + `
platforms:
  - linux/amd64
  - linux/arm64
build_id: rb_test
signature: unsigned
`
}

func runtimeFiles(recipe, pin string) map[string]string {
	files := map[string]string{
		"catalog.yaml":            checksCatalogYAML,
		"runtimes/workbench.yaml": recipe,
		"ws/factory.yaml":         "runtime: workbench\nmodel: deepseek-flash\n",
		"ws/agents/coder.yaml":    "agent: coder\nruntime: workbench\nkind: coding\ninstructions: code\n",
		"ws/agents/verifier.yaml": "agent: verifier\nruntime: workbench\nkind: verify\ninstructions: verify\n",
	}
	if pin != "" {
		files["runtimes/pins/workbench.yaml"] = pin
	}
	return files
}

func TestValidateRecipeAcceptsValidRecipe(t *testing.T) {
	raw := []byte(validRecipe("workbench"))
	recipe, errs := ValidateRecipe("runtimes/workbench.yaml", raw, RecipeValidationOptions{
		HarnessBase:  testHarnessBase(),
		ExpectedName: "workbench",
	})
	if len(errs) != 0 {
		t.Fatalf("ValidateRecipe() unexpected errors: %v", errs)
	}
	if recipe.Name != "workbench" || recipe.Base != testHarnessBase() {
		t.Fatalf("recipe = %+v", recipe)
	}
	if got := recipe.RecipePlatforms(); strings.Join(got, ",") != "linux/amd64,linux/arm64" {
		t.Fatalf("platforms = %v", got)
	}
	if digest := RecipeDigest(raw); !strings.HasPrefix(digest, "sha256:") || len(digest) != 71 {
		t.Fatalf("digest = %q", digest)
	}
	if RecipeDigest(raw) == RecipeDigest(append(raw, '\n')) {
		t.Fatal("recipe digest did not change with bytes")
	}
}

func TestValidateRecipeRejectsInvalidContent(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(string) string
		opts   RecipeValidationOptions
		field  string
		text   string
	}{
		{
			name:   "missing name",
			mutate: func(s string) string { return strings.Replace(s, "name: workbench\n", "", 1) },
			field:  "name",
			text:   "is required",
		},
		{
			name:   "name mismatch",
			mutate: func(s string) string { return s },
			opts:   RecipeValidationOptions{HarnessBase: testHarnessBase(), ExpectedName: "other"},
			field:  "name",
			text:   "must match the file name",
		},
		{
			name:   "unknown field",
			mutate: func(s string) string { return s + "privileged: true\n" },
			field:  "privileged",
			text:   "not found",
		},
		{
			name: "base tag",
			mutate: func(s string) string {
				return strings.Replace(s, testHarnessBase(), testHarnessRepository+":latest", 1)
			},
			field: "base",
			text:  "must be pinned by digest",
		},
		{
			name: "base wrong repository",
			mutate: func(s string) string {
				return strings.Replace(s, testHarnessBase(), "docker.io/library/debian@sha256:"+testHarnessDigest, 1)
			},
			field: "base",
			text:  "must be the platform harness base",
		},
		{
			name:   "base wrong digest",
			mutate: func(s string) string { return strings.Replace(s, testHarnessDigest, strings.Repeat("3", 64), 1) },
			field:  "base",
			text:   "digest does not match the current platform harness base",
		},
		{
			name:   "configured harness base placeholder",
			mutate: func(s string) string { return s },
			opts:   RecipeValidationOptions{HarnessBase: placeholderHarnessBase("0")},
			field:  "base",
			text:   "placeholder digest",
		},
		{
			name: "recipe base placeholder",
			mutate: func(s string) string {
				return strings.Replace(s, testHarnessBase(), placeholderHarnessBase("0"), 1)
			},
			field: "base",
			text:  "placeholder harness base digest",
		},
		{
			name:   "configured harness base other repository",
			mutate: func(s string) string { return s },
			opts:   RecipeValidationOptions{HarnessBase: "registry.internal.example.com:5000/team/harness-base@sha256:" + testHarnessDigest},
			field:  "base",
			text:   "must be the platform harness base registry.internal.example.com:5000/team/harness-base",
		},
		{
			name:   "unconfigured harness base",
			mutate: func(s string) string { return s },
			opts:   RecipeValidationOptions{},
			field:  "base",
			text:   "platform harness base is not configured",
		},
		{
			name: "blank setup command",
			mutate: func(s string) string {
				return strings.Replace(s, "  - apt-get update && apt-get install -y --no-install-recommends make", `  - "   "`, 1)
			},
			field: "setup[0]",
			text:  "must not be empty",
		},
		{
			name: "oversized setup command",
			mutate: func(s string) string {
				return strings.Replace(s, "  - apt-get update && apt-get install -y --no-install-recommends make", "  - "+strings.Repeat("x", MaxRecipeSetupCommandBytes+1), 1)
			},
			field: "setup[0]",
			text:  "must be at most",
		},
		{
			name: "too many setup commands",
			mutate: func(s string) string {
				return strings.Replace(s, "setup:\n", "setup:\n"+strings.Repeat("  - echo hi\n", MaxRecipeSetupCommands+1), 1)
			},
			field: "setup",
			text:  "must have at most",
		},
		{
			name: "secret-like setup command",
			mutate: func(s string) string {
				return strings.Replace(s, "  - apt-get update && apt-get install -y --no-install-recommends make",
					`  - "curl -H 'Authorization: Bearer sk-abcdefghijklmnop'"`, 1)
			},
			field: "setup[0]",
			text:  "secret-like literal",
		},
		{
			name: "secret-like env value",
			mutate: func(s string) string {
				return strings.Replace(s, "TOOL_HOME: /opt/tools", "TOOL_HOME: ghp_abcdefghijklmnopqrstuvwxyz0123", 1)
			},
			field: "env.TOOL_HOME",
			text:  "secret-like literal",
		},
		{
			name: "reserved env name",
			mutate: func(s string) string {
				return strings.Replace(s, "TOOL_HOME: /opt/tools", "AGENTARCH_TASK: override", 1)
			},
			field: "env.AGENTARCH_TASK",
			text:  "reserved for the platform adapter",
		},
		{
			name:   "invalid env name",
			mutate: func(s string) string { return strings.Replace(s, "TOOL_HOME: /opt/tools", "not-valid: x", 1) },
			field:  "env.not-valid",
			text:   "must match",
		},
		{
			name: "platforms without amd64",
			mutate: func(s string) string {
				return strings.Replace(s, "platforms:\n  - linux/amd64\n  - linux/arm64\n", "platforms:\n  - linux/arm64\n", 1)
			},
			field: "platforms",
			text:  "must include linux/amd64",
		},
		{
			name:   "unsupported platform",
			mutate: func(s string) string { return strings.Replace(s, "  - linux/arm64\n", "  - windows/amd64\n", 1) },
			field:  "platforms[1]",
			text:   "unsupported platform",
		},
		{
			name: "invalid egress host",
			mutate: func(s string) string {
				return strings.Replace(s, "  - registry.npmjs.org", "  - https://registry.npmjs.org/path", 1)
			},
			field: "egress_hosts[0]",
			text:  "bare hostname",
		},
		{
			name: "duplicate egress host",
			mutate: func(s string) string {
				return strings.Replace(s, "  - registry.npmjs.org", "  - registry.npmjs.org\n  - registry.npmjs.org", 1)
			},
			field: "egress_hosts[1]",
			text:  "duplicate host",
		},
		{
			name:   "blank default command",
			mutate: func(s string) string { return strings.Replace(s, "    - make test\n", "    - \"  \"\n", 1) },
			field:  "defaults.gate_commands[0]",
			text:   "must not be empty",
		},
		{
			name:   "oversized recipe",
			mutate: func(s string) string { return s + strings.Repeat("# padding\n", MaxRecipeBytes/9) },
			field:  "",
			text:   "must be at most",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.mutate(validRecipe("workbench")))
			opts := tc.opts
			if opts.HarnessBase == "" && tc.name != "unconfigured harness base" {
				opts.HarnessBase = testHarnessBase()
			}
			_, errs := ValidateRecipe("runtimes/workbench.yaml", raw, opts)
			if len(errs) == 0 {
				t.Fatal("ValidateRecipe() succeeded, want an error")
			}
			joined := joinErrors(errs).Error()
			if tc.field != "" && !strings.Contains(joined, tc.field) {
				t.Fatalf("errors = %v, want field %q", joined, tc.field)
			}
			if tc.text != "" && !strings.Contains(joined, tc.text) {
				t.Fatalf("errors = %v, want %q", joined, tc.text)
			}
		})
	}
}

func TestLoadConfigRepositoryRuntimeBundleSelectsCodingAndVerify(t *testing.T) {
	recipe := validRecipe("workbench")
	root := writeTree(t, runtimeFiles(recipe, validPin("workbench", recipe)))
	tree, err := Load(root, LoadOptions{
		AllowedRegistries: []string{"ghcr.io"},
		HarnessBase:       testHarnessBase(),
	})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	bundle, ok := tree.Runtimes.Bundles["workbench"]
	if !ok {
		t.Fatalf("runtime bundle workbench missing: %+v", tree.Runtimes)
	}
	if bundle.Image != testRuntimeImage() || bundle.Base != testHarnessBase() {
		t.Fatalf("bundle = %+v", bundle)
	}
	workspace := tree.Workspaces[0]
	var coder, verifier Agent
	for _, agent := range workspace.Agents {
		switch agent.Name {
		case "coder":
			coder = agent
		case "verifier":
			verifier = agent
		}
	}
	if !coder.Coding() || !verifier.Verify() {
		t.Fatalf("agent kinds = coding:%q verify:%q", coder.Kind, verifier.Kind)
	}
	if coder.Image != verifier.Image || coder.Image != testRuntimeImage() {
		t.Fatalf("coding image %q verify image %q, want one runtime image %q", coder.Image, verifier.Image, testRuntimeImage())
	}
	if strings.Join(coder.GateCommands, ",") != "make test" {
		t.Fatalf("coder gate = %v, want recipe default", coder.GateCommands)
	}
	if strings.Join(coder.Checks, ",") != "make check" || strings.Join(verifier.Checks, ",") != "make check" {
		t.Fatalf("checks coder=%v verifier=%v, want recipe verify_commands", coder.Checks, verifier.Checks)
	}
	if coder.MaxExecutionSeconds != DefaultRuntimeCodingMaxExecutionSeconds ||
		verifier.MaxExecutionSeconds != DefaultRuntimeVerifyMaxExecutionSeconds {
		t.Fatalf("execution caps coder=%d verifier=%d", coder.MaxExecutionSeconds, verifier.MaxExecutionSeconds)
	}
	if coder.Resources == nil || verifier.Resources == nil || len(coder.Bundle.Env) != 1 || coder.Bundle.Env[0].Name != "TOOL_HOME" {
		t.Fatalf("runtime resources/env not applied: coder=%+v verifier=%+v", coder, verifier)
	}

	snapshot, err := BuildSnapshot(workspace)
	if err != nil {
		t.Fatalf("BuildSnapshot() error: %v", err)
	}
	pinned, ok := snapshot.Runtimes["workbench"]
	if !ok {
		t.Fatalf("snapshot runtimes = %+v, want workbench recorded", snapshot.Runtimes)
	}
	if pinned.RecipeDigest != RecipeDigest([]byte(recipe)) || pinned.Image != testRuntimeImage() ||
		pinned.Base != testHarnessBase() || strings.Join(pinned.EgressHosts, ",") != "registry.npmjs.org" {
		t.Fatalf("snapshot runtime = %+v", pinned)
	}
	data, err := snapshot.data()
	if err != nil {
		t.Fatalf("snapshot.data() error: %v", err)
	}
	if !strings.Contains(data[DataRuntimes], `"recipe_digest"`) {
		t.Fatalf("snapshot data missing runtimes: %s", data[DataRuntimes])
	}
}

func TestLoadConfigRepositoryRuntimeRejectsStaleOrMissingPin(t *testing.T) {
	recipe := validRecipe("workbench")

	cases := []struct {
		name  string
		files func() map[string]string
		field string
		text  string
	}{
		{
			name: "missing pin",
			files: func() map[string]string {
				return runtimeFiles(recipe, "")
			},
			field: "runtime",
			text:  "is not selectable",
		},
		{
			name: "recipe edited after pin",
			files: func() map[string]string {
				edited := recipe + "# changed after pin\n"
				return runtimeFiles(edited, validPin("workbench", recipe))
			},
			field: "recipe_digest",
			text:  "does not match the recipe",
		},
		{
			name: "pin base mismatch",
			files: func() map[string]string {
				pin := strings.Replace(validPin("workbench", recipe), testHarnessDigest, strings.Repeat("4", 64), 1)
				return runtimeFiles(recipe, pin)
			},
			field: "base",
			text:  "must equal the recipe base",
		},
		{
			name: "pin tag image",
			files: func() map[string]string {
				pin := strings.Replace(validPin("workbench", recipe), testRuntimeImage(), "ghcr.io/agentarchdev/agentarch/runtimes/workbench:latest", 1)
				return runtimeFiles(recipe, pin)
			},
			field: "image",
			text:  "must be pinned by digest",
		},
		{
			name: "pin placeholder base",
			files: func() map[string]string {
				pin := strings.Replace(validPin("workbench", recipe), testHarnessBase(), placeholderHarnessBase("0"), 1)
				return runtimeFiles(recipe, pin)
			},
			field: "base",
			text:  "placeholder harness base digest",
		},
		{
			name: "pin placeholder image",
			files: func() map[string]string {
				pin := strings.Replace(validPin("workbench", recipe), testRuntimeDigest, strings.Repeat("f", 64), 1)
				return runtimeFiles(recipe, pin)
			},
			field: "image",
			text:  "placeholder digest",
		},
		{
			name: "pin disallowed registry",
			files: func() map[string]string {
				return runtimeFiles(recipe, validPin("workbench", recipe))
			},
			field: "image",
			text:  "is not allowed",
		},
		{
			name: "pin name mismatch",
			files: func() map[string]string {
				pin := strings.Replace(validPin("workbench", recipe), "runtime: workbench", "runtime: other", 1)
				return runtimeFiles(recipe, pin)
			},
			field: "runtime",
			text:  "must match the pin file name",
		},
		{
			name: "pin recipe path mismatch",
			files: func() map[string]string {
				pin := strings.Replace(validPin("workbench", recipe), "recipe: runtimes/workbench.yaml", "recipe: other/workbench.yaml", 1)
				return runtimeFiles(recipe, pin)
			},
			field: "recipe",
			text:  "must be",
		},
		{
			name: "pin platforms mismatch",
			files: func() map[string]string {
				pin := strings.Replace(validPin("workbench", recipe), "  - linux/arm64\nbuild_id", "build_id", 1)
				return runtimeFiles(recipe, pin)
			},
			field: "platforms",
			text:  "must match the recipe platforms",
		},
		{
			name: "pin without recipe",
			files: func() map[string]string {
				files := runtimeFiles(recipe, validPin("workbench", recipe))
				files["runtimes/pins/orphan.yaml"] = validPin("orphan", "name: orphan\nbase: "+testHarnessBase()+"\n")
				return files
			},
			field: "runtime",
			text:  "has no recipe",
		},
		{
			name: "recipe wrong base digest",
			files: func() map[string]string {
				wrong := strings.Replace(recipe, testHarnessDigest, strings.Repeat("5", 64), 1)
				return runtimeFiles(wrong, validPin("workbench", wrong))
			},
			field: "base",
			text:  "digest does not match the current platform harness base",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allowed := []string{"ghcr.io"}
			if tc.name == "pin disallowed registry" {
				allowed = []string{"quay.io"}
			}
			root := writeTree(t, tc.files())
			_, err := Load(root, LoadOptions{
				AllowedRegistries: allowed,
				HarnessBase:       testHarnessBase(),
			})
			if err == nil {
				t.Fatal("Load() succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("error = %v, want field %q", err, tc.field)
			}
			if !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("error = %v, want %q", err, tc.text)
			}
		})
	}
}

func TestLoadConfigRepositoryRuntimePinPlatformsIgnoreOrder(t *testing.T) {
	recipe := validRecipe("workbench")
	pin := strings.Replace(validPin("workbench", recipe),
		"  - linux/amd64\n  - linux/arm64\nbuild_id",
		"  - linux/arm64\n  - linux/amd64\nbuild_id", 1)
	if pin == validPin("workbench", recipe) {
		t.Fatal("test setup did not reorder pin platforms")
	}
	root := writeTree(t, runtimeFiles(recipe, pin))
	if _, err := Load(root, LoadOptions{
		AllowedRegistries: []string{"ghcr.io"},
		HarnessBase:       testHarnessBase(),
	}); err != nil {
		t.Fatalf("Load() with reordered pin platforms error: %v", err)
	}
}

func TestConfigRuntimeAgentRequiresKindAndModelAndKeepsWorkspaceOverrides(t *testing.T) {
	recipe := validRecipe("workbench")
	pin := validPin("workbench", recipe)

	t.Run("agent kind required", func(t *testing.T) {
		files := runtimeFiles(recipe, pin)
		files["ws/agents/coder.yaml"] = "agent: coder\nruntime: workbench\ninstructions: code\n"
		root := writeTree(t, files)
		_, err := Load(root, LoadOptions{AllowedRegistries: []string{"ghcr.io"}, HarnessBase: testHarnessBase()})
		if err == nil || !strings.Contains(err.Error(), "kind") || !strings.Contains(err.Error(), "is required for runtime bundle") {
			t.Fatalf("error = %v, want required kind", err)
		}
	})

	t.Run("kind rejected on catalogue bundle", func(t *testing.T) {
		files := workspaceFiles(map[string]string{
			"ws/agents/coder.yaml": "agent: coder\nruntime: coding\nkind: coding\ninstructions: code\n",
		})
		root := writeTree(t, files)
		_, err := Load(root, LoadOptions{})
		if err == nil || !strings.Contains(err.Error(), "only valid for a config-repository runtime bundle") {
			t.Fatalf("error = %v, want catalogue kind rejection", err)
		}
	})

	t.Run("workspace checks override recipe defaults", func(t *testing.T) {
		files := runtimeFiles(recipe, pin)
		files["ws/factory.yaml"] = "runtime: workbench\nmodel: deepseek-flash\nchecks:\n  coding:\n    gate:\n      - npm test\n  verify:\n    - npm run check\n"
		root := writeTree(t, files)
		tree, err := Load(root, LoadOptions{AllowedRegistries: []string{"ghcr.io"}, HarnessBase: testHarnessBase()})
		if err != nil {
			t.Fatalf("Load() error: %v", err)
		}
		for _, agent := range tree.Workspaces[0].Agents {
			switch agent.Name {
			case "coder":
				if strings.Join(agent.GateCommands, ",") != "npm test" || strings.Join(agent.Checks, ",") != "npm run check" {
					t.Fatalf("coder gate=%v checks=%v", agent.GateCommands, agent.Checks)
				}
			case "verifier":
				if strings.Join(agent.Checks, ",") != "npm run check" {
					t.Fatalf("verifier checks=%v", agent.Checks)
				}
			}
		}
	})

	t.Run("runtime image cannot be overridden in runtime.yaml", func(t *testing.T) {
		files := runtimeFiles(recipe, pin)
		files["ws/runtime.yaml"] = "images:\n  workbench: ghcr.io/agentarchdev/agentarch/runtimes/workbench@sha256:" + strings.Repeat("6", 64) + "\n"
		root := writeTree(t, files)
		_, err := Load(root, LoadOptions{AllowedRegistries: []string{"ghcr.io"}, HarnessBase: testHarnessBase()})
		if err == nil || !strings.Contains(err.Error(), "fixed by its pin") {
			t.Fatalf("error = %v, want runtime.yaml override rejected", err)
		}
	})

	t.Run("snapshot digest follows recipe and pin changes", func(t *testing.T) {
		version := func() string {
			root := writeTree(t, runtimeFiles(recipe, pin))
			tree, err := Load(root, LoadOptions{AllowedRegistries: []string{"ghcr.io"}, HarnessBase: testHarnessBase()})
			if err != nil {
				t.Fatalf("Load() error: %v", err)
			}
			snapshot, err := BuildSnapshot(tree.Workspaces[0])
			if err != nil {
				t.Fatal(err)
			}
			return snapshot.Version
		}
		base := version()

		changedRecipe := strings.Replace(recipe, "    - make check", "    - make check-all", 1)
		root := writeTree(t, runtimeFiles(changedRecipe, validPin("workbench", changedRecipe)))
		tree, err := Load(root, LoadOptions{AllowedRegistries: []string{"ghcr.io"}, HarnessBase: testHarnessBase()})
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := BuildSnapshot(tree.Workspaces[0])
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.Version == base {
			t.Fatal("recipe default change did not change the snapshot digest")
		}
	})
}

func TestHarnessBaseManifestPlaceholderAndRecipeMatch(t *testing.T) {
	manifest, err := LoadHarnessBaseManifest("../../runtimes/harness-base.yaml")
	if err != nil {
		t.Fatalf("LoadHarnessBaseManifest() error: %v", err)
	}
	if manifest.Reference() != testHarnessBase() {
		// The shipped manifest pins the published digest, not the test digest;
		// only the shape is asserted here.
		if !strings.HasPrefix(manifest.Reference(), testHarnessRepository+"@sha256:") {
			t.Fatalf("manifest reference = %q", manifest.Reference())
		}
	}
	resolved, err := ResolveHarnessBase("", "../../runtimes/harness-base.yaml")
	if err != nil {
		t.Fatalf("ResolveHarnessBase() error: %v", err)
	}
	if resolved != manifest.Reference() {
		t.Fatalf("resolved = %q, want %q", resolved, manifest.Reference())
	}
	if got, err := ResolveHarnessBase(testHarnessBase(), "../../runtimes/harness-base.yaml"); err != nil || got != testHarnessBase() {
		t.Fatalf("explicit base = %q, %v", got, err)
	}
	for _, fill := range []string{"0", "f", "F"} {
		placeholder := placeholderHarnessBase(fill)
		if !IsPlaceholderHarnessBase(placeholder) {
			t.Fatalf("IsPlaceholderHarnessBase(%q) = false", placeholder)
		}
		if _, err := ResolveHarnessBase(placeholder, "../../runtimes/harness-base.yaml"); err == nil || !strings.Contains(err.Error(), "placeholder") {
			t.Fatalf("ResolveHarnessBase(placeholder %q) = %v, want placeholder error", fill, err)
		}
		if err := ValidateConfiguredHarnessBase(placeholder); err == nil || !strings.Contains(err.Error(), "placeholder") {
			t.Fatalf("ValidateConfiguredHarnessBase(placeholder %q) = %v, want placeholder error", fill, err)
		}
	}
	if err := ValidateConfiguredHarnessBase(testHarnessBase()); err != nil {
		t.Fatalf("ValidateConfiguredHarnessBase(real) error: %v", err)
	}
	if err := ValidateConfiguredHarnessBase(""); err != nil {
		t.Fatalf("ValidateConfiguredHarnessBase(empty) error: %v", err)
	}
	if err := ValidateConfiguredHarnessBase("registry.internal.example.com:5000/team/harness-base@sha256:" + testHarnessDigest); err != nil {
		t.Fatalf("ValidateConfiguredHarnessBase(internal repo) = %v, want acceptance", err)
	}
	for _, malformed := range []string{
		"registry.internal.example.com:5000/team/harness-base:latest",
		"https://registry.internal.example.com:5000/team/harness-base@sha256:" + testHarnessDigest,
		"registry.internal.example.com:0/team/harness-base@sha256:" + testHarnessDigest,
		"registry.internal.example.com:5000/team/harness-base",
	} {
		if err := ValidateConfiguredHarnessBase(malformed); err == nil {
			t.Fatalf("ValidateConfiguredHarnessBase(%q) = nil, want rejection", malformed)
		}
	}
}

func TestConfiguredPlaceholderHarnessBaseRejectedByLoad(t *testing.T) {
	recipe := strings.Replace(validRecipe("workbench"), testHarnessBase(), placeholderHarnessBase("0"), 1)
	pin := strings.Replace(validPin("workbench", recipe), testHarnessBase(), placeholderHarnessBase("0"), 1)
	root := writeTree(t, runtimeFiles(recipe, pin))
	_, err := Load(root, LoadOptions{
		AllowedRegistries: []string{"ghcr.io"},
		HarnessBase:       placeholderHarnessBase("0"),
	})
	if err == nil || !strings.Contains(err.Error(), "placeholder") {
		t.Fatalf("Load() with placeholder base = %v, want placeholder error", err)
	}
	_, err = Load(root, LoadOptions{
		AllowedRegistries: []string{"ghcr.io"},
		HarnessBase:       testHarnessBase(),
	})
	if err == nil || !strings.Contains(err.Error(), "placeholder harness base digest") {
		t.Fatalf("Load() with placeholder recipe = %v, want placeholder error", err)
	}
}

func TestSnapshotRuntimesReaderRoundTrip(t *testing.T) {
	recipe := validRecipe("workbench")
	root := writeTree(t, runtimeFiles(recipe, validPin("workbench", recipe)))
	tree, err := Load(root, LoadOptions{
		AllowedRegistries: []string{"ghcr.io"},
		HarnessBase:       testHarnessBase(),
	})
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	client := fake.NewSimpleClientset()
	ctx := context.Background()
	syncer := Syncer{Client: client, Namespace: "agentarch"}
	if _, err := syncer.Sync(ctx, tree, false); err != nil {
		t.Fatalf("Sync() error: %v", err)
	}
	reader := Reader{Client: client, Namespace: "agentarch"}
	got, err := reader.Current(ctx, "ws")
	if err != nil {
		t.Fatalf("Current() error: %v", err)
	}
	want := tree.Workspaces[0]
	snapshot, err := BuildSnapshot(want)
	if err != nil {
		t.Fatalf("BuildSnapshot() error: %v", err)
	}
	if !reflect.DeepEqual(got.Runtimes, snapshot.Runtimes) {
		t.Fatalf("read runtimes = %+v, want %+v", got.Runtimes, snapshot.Runtimes)
	}
	if got.Runtimes["workbench"].RecipeDigest != RecipeDigest([]byte(recipe)) ||
		got.Runtimes["workbench"].Image != testRuntimeImage() ||
		got.Runtimes["workbench"].Base != testHarnessBase() {
		t.Fatalf("read runtime = %+v", got.Runtimes["workbench"])
	}
}

func TestPinAllowListSharedContractMatrix(t *testing.T) {
	recipeRaw := []byte(validRecipe("workbench"))
	recipe, errs := ValidateRecipe("runtimes/workbench.yaml", recipeRaw, RecipeValidationOptions{
		HarnessBase: testHarnessBase(), ExpectedName: "workbench",
	})
	if len(errs) != 0 {
		t.Fatalf("ValidateRecipe() unexpected errors: %v", errs)
	}
	recipeDigest := RecipeDigest(recipeRaw)
	for _, tc := range []struct {
		name    string
		image   string
		allowed []string
		wantErr string
	}{
		{"host path accepted", "ghcr.io/acme/runtimes/workbench@sha256:" + testRuntimeDigest, []string{"ghcr.io/acme"}, ""},
		{"host path sibling rejected", "ghcr.io/acme-evil/runtimes/workbench@sha256:" + testRuntimeDigest, []string{"ghcr.io/acme"}, "not allowed"},
		{"host prefix rejected", "ghcr.io.evil/acme/workbench@sha256:" + testRuntimeDigest, []string{"ghcr.io/acme"}, "not allowed"},
		{"port host path accepted", "registry.example.com:5000/team/workbench@sha256:" + testRuntimeDigest, []string{"registry.example.com:5000/team"}, ""},
		{"port host without port rejected", "registry.example.com/team/workbench@sha256:" + testRuntimeDigest, []string{"registry.example.com:5000/team"}, "not allowed"},
		{"port other port rejected", "registry.example.com:50000/team/workbench@sha256:" + testRuntimeDigest, []string{"registry.example.com:5000/team"}, "not allowed"},
		{"docker.io default accepted", "busybox@sha256:" + testRuntimeDigest, []string{"docker.io"}, ""},
		{"empty allow-list fails closed", "ghcr.io/acme/workbench@sha256:" + testRuntimeDigest, []string{}, "ALLOWED_IMAGE_REGISTRIES"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pin := strings.Replace(validPin("workbench", string(recipeRaw)), testRuntimeImage(), tc.image, 1)
			_, errs := ValidatePin("runtimes/pins/workbench.yaml", []byte(pin), "workbench",
				recipe, recipeDigest, tc.allowed, testHarnessBase())
			if tc.wantErr == "" {
				if len(errs) != 0 {
					t.Fatalf("ValidatePin() unexpected errors: %v", errs)
				}
				return
			}
			if len(errs) == 0 {
				t.Fatal("ValidatePin() succeeded, want error")
			}
			joined := joinFieldErrors(t, errs)
			if !strings.Contains(joined, tc.wantErr) {
				t.Fatalf("ValidatePin() errors = %q, want %q", joined, tc.wantErr)
			}
		})
	}
}

func joinFieldErrors(t *testing.T, errs []error) string {
	t.Helper()
	parts := make([]string, 0, len(errs))
	for _, err := range errs {
		parts = append(parts, err.Error())
	}
	return strings.Join(parts, "\n")
}

func writeHarnessManifest(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "harness-base.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return path
}

func TestHarnessBaseManifestMirrorsAndPlaceholderOptions(t *testing.T) {
	validBody := "repository: registry.internal.example.com:5000/team/harness-base\n" +
		"digest: sha256:" + testHarnessDigest + "\n" +
		"version: 0.1.0\n" +
		"platforms:\n  - linux/amd64\n" +
		"published_commit: 0123456789abcdef0123456789abcdef01234567\n" +
		"mirrors:\n  - ghcr.io/acme/harness-base\n  - registry.example.com:5000/mirror/harness-base\n"
	manifest, err := LoadHarnessBaseManifest(writeHarnessManifest(t, validBody))
	if err != nil {
		t.Fatalf("LoadHarnessBaseManifest() error: %v", err)
	}
	if manifest.Reference() != "registry.internal.example.com:5000/team/harness-base@sha256:"+testHarnessDigest {
		t.Fatalf("manifest reference = %q", manifest.Reference())
	}
	if len(manifest.Mirrors) != 2 {
		t.Fatalf("mirrors = %v", manifest.Mirrors)
	}
	// A mirror repository is usable as the configured base at the manifest digest.
	mirrorBase := manifest.Mirrors[0] + "@" + manifest.Digest
	if err := ValidateConfiguredHarnessBase(mirrorBase); err != nil {
		t.Fatalf("ValidateConfiguredHarnessBase(mirror) = %v", err)
	}
	mirrorRecipe := []byte(strings.Replace(validRecipe("workbench"), testHarnessBase(), mirrorBase, 1))
	if _, errs := ValidateRecipe("runtimes/workbench.yaml", mirrorRecipe, RecipeValidationOptions{
		HarnessBase: mirrorBase, ExpectedName: "workbench",
	}); len(errs) != 0 {
		t.Fatalf("mirror recipe rejected: %v", errs)
	}
	mirrorPin := strings.Replace(validPin("workbench", string(mirrorRecipe)), testHarnessBase(), mirrorBase, 1)
	mirrorTree, err := Load(writeTree(t, runtimeFiles(string(mirrorRecipe), mirrorPin)), LoadOptions{
		HarnessBase:       mirrorBase,
		AllowedRegistries: []string{"ghcr.io"},
	})
	if err != nil {
		t.Fatalf("Load() with mirror base recipe/pin error: %v", err)
	}
	if bundle := mirrorTree.Runtimes.Bundles["workbench"]; bundle.Base != mirrorBase {
		t.Fatalf("mirror bundle base = %q, want %q", bundle.Base, mirrorBase)
	}

	for name, mutate := range map[string]func(string) string{
		"duplicate repository": func(s string) string {
			return strings.Replace(s, "ghcr.io/acme/harness-base", "registry.internal.example.com:5000/team/harness-base", 1)
		},
		"duplicate mirror": func(s string) string {
			return strings.Replace(s, "registry.example.com:5000/mirror/harness-base", "ghcr.io/acme/harness-base", 1)
		},
		"mirror with digest": func(s string) string {
			return strings.Replace(s, "ghcr.io/acme/harness-base", "ghcr.io/acme/harness-base@sha256:"+testHarnessDigest, 1)
		},
		"placeholder mirror repository": func(s string) string {
			return strings.Replace(s, "ghcr.io/acme/harness-base", "ghcr.io/acme/placeholder", 1)
		},
		"malformed mirror": func(s string) string {
			return strings.Replace(s, "ghcr.io/acme/harness-base", "ghcr.io/acme/harness-base:latest", 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadHarnessBaseManifest(writeHarnessManifest(t, mutate(validBody))); err == nil {
				t.Fatal("LoadHarnessBaseManifest() succeeded, want error")
			}
		})
	}

	placeholderBody := "repository: registry.internal.example.com:5000/team/harness-base\n" +
		"digest: sha256:" + strings.Repeat("0", 64) + "\n" +
		"version: 0.1.0\n" +
		"platforms:\n  - linux/amd64\n"
	placeholderPath := writeHarnessManifest(t, placeholderBody)
	if _, err := LoadHarnessBaseManifest(placeholderPath); err == nil || !strings.Contains(err.Error(), "placeholder") {
		t.Fatalf("LoadHarnessBaseManifest(placeholder) = %v, want placeholder error", err)
	}
	if _, err := ResolveHarnessBase("", placeholderPath); err == nil || !strings.Contains(err.Error(), "placeholder") {
		t.Fatalf("ResolveHarnessBase(placeholder manifest) = %v, want placeholder error", err)
	}
	manifest, err = LoadHarnessBaseManifestWithOptions(placeholderPath, HarnessBaseManifestOptions{AllowPlaceholderHarnessBase: true})
	if err != nil {
		t.Fatalf("LoadHarnessBaseManifestWithOptions(pre-publication placeholder) = %v", err)
	}
	if manifest.Digest != "sha256:"+strings.Repeat("0", 64) {
		t.Fatalf("pre-publication digest = %q", manifest.Digest)
	}
	resolved, err := ResolveHarnessBaseWithOptions("", placeholderPath, HarnessBaseManifestOptions{AllowPlaceholderHarnessBase: true})
	if err != nil || resolved != manifest.Reference() {
		t.Fatalf("ResolveHarnessBaseWithOptions(pre-publication) = %q, %v", resolved, err)
	}
	// An explicit configured base never accepts a placeholder, even with the
	// validation option set for a manifest.
	if _, err := ResolveHarnessBaseWithOptions(placeholderHarnessBase("0"), placeholderPath, HarnessBaseManifestOptions{AllowPlaceholderHarnessBase: true}); err == nil {
		t.Fatal("ResolveHarnessBaseWithOptions accepted an explicit placeholder base")
	}
}

func TestLoadAcceptsInternalConfiguredHarnessBase(t *testing.T) {
	internalRepo := "registry.internal.example.com:5000/team/harness-base"
	internalBase := internalRepo + "@sha256:" + testHarnessDigest
	recipe := strings.Replace(validRecipe("workbench"), testHarnessBase(), internalBase, 1)
	pin := strings.Replace(validPin("workbench", recipe), testHarnessBase(), internalBase, 1)
	pin = strings.Replace(pin, testRuntimeImage(),
		"registry.internal.example.com:5000/team/runtimes/workbench@sha256:"+testRuntimeDigest, 1)
	root := writeTree(t, runtimeFiles(recipe, pin))
	tree, err := Load(root, LoadOptions{
		HarnessBase:       internalBase,
		AllowedRegistries: []string{"registry.internal.example.com:5000/team"},
	})
	if err != nil {
		t.Fatalf("Load() with internal harness base error: %v", err)
	}
	bundle, ok := tree.Runtimes.Bundles["workbench"]
	if !ok || bundle.Base != internalBase {
		t.Fatalf("runtime bundle = %+v, want base %s", bundle, internalBase)
	}
}

func TestLoadRejectsOldHarnessReferenceAfterSameDigestSwitchAndAcceptsUpdated(t *testing.T) {
	oldRepo := "ghcr.io/agentarchdev/agentarch/harness-base"
	newRepo := "registry.internal.example.com:5000/team/harness-base"
	sameDigest := "sha256:" + testHarnessDigest
	oldBase := oldRepo + "@" + sameDigest
	newBase := newRepo + "@" + sameDigest
	oldRecipe := strings.Replace(validRecipe("workbench"), testHarnessBase(), oldBase, 1)
	oldPin := strings.Replace(validPin("workbench", oldRecipe), testHarnessBase(), oldBase, 1)
	opts := LoadOptions{
		HarnessBase:       newBase,
		AllowedRegistries: []string{"ghcr.io", "registry.internal.example.com:5000/team"},
	}
	if _, err := Load(writeTree(t, runtimeFiles(oldRecipe, oldPin)), opts); err == nil || !strings.Contains(err.Error(), "must be the platform harness base") {
		t.Fatalf("Load() with old repository same digest = %v, want harness base mismatch", err)
	}
	updatedRecipe := strings.Replace(validRecipe("workbench"), testHarnessBase(), newBase, 1)
	updatedPin := strings.Replace(validPin("workbench", updatedRecipe), testHarnessBase(), newBase, 1)
	tree, err := Load(writeTree(t, runtimeFiles(updatedRecipe, updatedPin)), opts)
	if err != nil {
		t.Fatalf("Load() with updated repository = %v", err)
	}
	if bundle := tree.Runtimes.Bundles["workbench"]; bundle.Base != newBase {
		t.Fatalf("bundle base = %q, want %q", bundle.Base, newBase)
	}
}

func TestShippedGoHelmRecipeValidatesAgainstManifest(t *testing.T) {
	manifest, err := LoadHarnessBaseManifest("../../runtimes/harness-base.yaml")
	if err != nil {
		t.Fatalf("LoadHarnessBaseManifest() error: %v", err)
	}
	if IsPlaceholderHarnessBase(manifest.Reference()) {
		t.Fatalf("shipped manifest = %q, want a published non-placeholder digest", manifest.Reference())
	}
	recipe, digest, err := LoadRecipe("../../runtimes/recipes/go-helm.yaml", RecipeValidationOptions{
		HarnessBase:  manifest.Reference(),
		ExpectedName: "go-helm",
	})
	if err != nil {
		t.Fatalf("shipped go-helm recipe invalid: %v", err)
	}
	if recipe.Name != "go-helm" || !strings.HasPrefix(digest, "sha256:") {
		t.Fatalf("recipe = %+v digest %q", recipe, digest)
	}
	if len(recipe.DefaultsCommands().GateCommands) == 0 || len(recipe.DefaultsCommands().VerifyCommands) == 0 {
		t.Fatalf("go-helm recipe has no default commands: %+v", recipe.Defaults)
	}
}
