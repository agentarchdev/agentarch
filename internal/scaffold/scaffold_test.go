package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/factory"
)

var (
	testScaffoldHarnessBase = "ghcr.io/agentarchdev/agentarch/harness-base@sha256:" + strings.Repeat("a", 64)
	testPlaceholderBase     = "ghcr.io/agentarchdev/agentarch/harness-base@sha256:" + strings.Repeat("0", 64)
)

// The embedded templates are copies of the canonical starter and catalogue.
// This test fails if either copy drifts, so the published binary scaffolds the
// same tree the repository validates in CI.
func TestTemplatesMatchCanonicalSources(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	assertSameBytes(t, "templates/catalog.yaml", filepath.Join(root, "factory", "catalog.yaml"))

	for _, rel := range []string{
		"factory.yaml",
		"squad.yaml",
		"members.yaml",
		"agents/implementation.yaml",
		"agents/verifier.yaml",
	} {
		assertSameBytes(t,
			filepath.Join("templates", "workspace", filepath.FromSlash(rel)),
			filepath.Join(root, "examples", "workspace", filepath.FromSlash(rel)))
	}
}

func assertSameBytes(t *testing.T, embeddedPath, diskPath string) {
	t.Helper()
	embedded, err := templates.ReadFile(filepath.ToSlash(embeddedPath))
	if err != nil {
		t.Fatalf("read embedded %s: %v", embeddedPath, err)
	}
	disk, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatalf("read %s: %v", diskPath, err)
	}
	if string(embedded) != string(disk) {
		t.Fatalf("%s differs from %s; update internal/scaffold/templates", embeddedPath, diskPath)
	}
}

func TestRenderProducesAValidTree(t *testing.T) {
	plan, err := Render(Options{Dir: t.TempDir(), Workspace: "team-alpha"})
	if err != nil {
		t.Fatalf("Render() unexpected error: %v", err)
	}
	files := map[string]string{}
	for _, file := range plan.Files {
		files[file.Path] = string(file.Data)
	}
	for _, want := range []string{
		"catalog.yaml",
		"team-alpha/factory.yaml",
		"team-alpha/squad.yaml",
		"team-alpha/members.yaml",
		"team-alpha/agents/implementation.yaml",
		"team-alpha/agents/verifier.yaml",
		".github/CODEOWNERS",
		".github/workflows/factory.yml",
	} {
		if _, ok := files[want]; !ok {
			t.Fatalf("rendered tree is missing %s; files: %v", want, mapKeys(files))
		}
	}
	if strings.Contains(files[".github/CODEOWNERS"], "{{WORKSPACE}}") {
		t.Fatal("CODEOWNERS still carries the workspace placeholder")
	}
	if !strings.Contains(files[".github/CODEOWNERS"], "/team-alpha/ @replace-with-team") {
		t.Fatalf("CODEOWNERS = %q, want the workspace rule", files[".github/CODEOWNERS"])
	}
	workflow := files[".github/workflows/factory.yml"]
	for _, want := range []string{
		"uses: agentarchdev/agentarch/.github/workflows/factory-validate.yml@main",
		"validator-image: " + DefaultValidatorImage,
		"source-path: .",
	} {
		if !strings.Contains(workflow, want) {
			t.Fatalf("workflow = %q, want %q", workflow, want)
		}
	}
	if err := Validate(plan.Files, factory.LoadOptions{}); err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}
	if len(plan.Replacements) == 0 || len(plan.NextSteps) == 0 {
		t.Fatal("Render() should list replacements and next steps")
	}
	joined := strings.Join(plan.Replacements, "\n")
	for _, want := range []string{"board.project_number", "members.yaml", "squad.yaml", "CODEOWNERS", "factory.yml"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("replacements = %q, want %q named", joined, want)
		}
	}
}

func TestRenderCopiesSuppliedCatalog(t *testing.T) {
	catalog := strings.Replace(templateCatalog(t), "deepseek-flash", "custom-flash", -1)
	path := filepath.Join(t.TempDir(), "catalog.yaml")
	if err := os.WriteFile(path, []byte(catalog), 0o644); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
	plan, err := Render(Options{Dir: t.TempDir(), Workspace: "ws", CatalogPath: path})
	if err != nil {
		t.Fatalf("Render() unexpected error: %v", err)
	}
	for _, file := range plan.Files {
		if file.Path == "catalog.yaml" {
			if string(file.Data) != catalog {
				t.Fatal("supplied catalogue was not copied verbatim")
			}
			return
		}
	}
	t.Fatal("rendered tree is missing catalog.yaml")
}

func TestValidateRejectsAnInvalidSuppliedCatalog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.yaml")
	if err := os.WriteFile(path, []byte("bundles: {}\nmodels: {}\n"), 0o644); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
	plan, err := Render(Options{Dir: t.TempDir(), Workspace: "ws", CatalogPath: path})
	if err != nil {
		t.Fatalf("Render() unexpected error: %v", err)
	}
	if err := Validate(plan.Files, factory.LoadOptions{}); err == nil {
		t.Fatal("Validate() = nil, want an invalid catalogue rejected")
	}
}

func TestRenderRejectsInvalidWorkspaceID(t *testing.T) {
	for _, id := range []string{"Upper", "../escape", "a/b", "-leading", "trailing-"} {
		if _, err := Render(Options{Dir: t.TempDir(), Workspace: id}); err == nil {
			t.Fatalf("Render(workspace %q) error = nil, want a validation error", id)
		}
	}
}

func TestWriteRefusesExistingFilesUnlessForced(t *testing.T) {
	dir := t.TempDir()
	plan, err := Render(Options{Dir: dir, Workspace: "ws"})
	if err != nil {
		t.Fatalf("Render() unexpected error: %v", err)
	}
	if _, err := Write(dir, plan.Files, false); err != nil {
		t.Fatalf("first Write() unexpected error: %v", err)
	}
	if _, err := Write(dir, plan.Files, false); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("second Write() error = %v, want refusal naming existing files", err)
	}

	// --force overwrites the generated files but leaves unrelated files alone.
	unrelated := filepath.Join(dir, "README.md")
	if err := os.WriteFile(unrelated, []byte("keep me"), 0o644); err != nil {
		t.Fatalf("write unrelated file: %v", err)
	}
	if _, err := Write(dir, plan.Files, true); err != nil {
		t.Fatalf("forced Write() unexpected error: %v", err)
	}
	data, err := os.ReadFile(unrelated)
	if err != nil || string(data) != "keep me" {
		t.Fatalf("unrelated file = %q, err %v; want it preserved", data, err)
	}
}

func TestWriteRefusesNonEmptyDirectoryWithoutForce(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	plan, err := Render(Options{Dir: dir, Workspace: "ws"})
	if err != nil {
		t.Fatalf("Render() unexpected error: %v", err)
	}
	if _, err := Write(dir, plan.Files, false); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("Write() error = %v, want a non-empty directory refusal", err)
	}
}

func TestWriteAllowsAGitDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	plan, err := Render(Options{Dir: dir, Workspace: "ws"})
	if err != nil {
		t.Fatalf("Render() unexpected error: %v", err)
	}
	if _, err := Write(dir, plan.Files, false); err != nil {
		t.Fatalf("Write() into a fresh git directory error = %v", err)
	}
}

func TestShippedGoHelmRecipeMatchesTemplate(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	plan, err := Render(Options{Dir: t.TempDir(), Workspace: "ws", Runtime: "go-helm", HarnessBase: testScaffoldHarnessBase})
	if err != nil {
		t.Fatalf("Render() unexpected error: %v", err)
	}
	var rendered string
	for _, file := range plan.Files {
		if file.Path == "runtimes/go-helm.yaml" {
			rendered = string(file.Data)
		}
	}
	if rendered == "" {
		t.Fatal("rendered tree is missing runtimes/go-helm.yaml")
	}
	disk, err := os.ReadFile(filepath.Join(root, "runtimes", "recipes", "go-helm.yaml"))
	if err != nil {
		t.Fatalf("read shipped recipe: %v", err)
	}
	// The shipped recipe carries the published base from the base manifest;
	// rendering uses a test live base and must match apart from that digest.
	manifest, err := factory.LoadHarnessBaseManifest(filepath.Join(root, "runtimes", "harness-base.yaml"))
	if err != nil {
		t.Fatalf("load shipped harness base manifest: %v", err)
	}
	rendered = strings.Replace(rendered, testScaffoldHarnessBase, manifest.Reference(), 1)
	if rendered != string(disk) {
		t.Fatal("runtimes/recipes/go-helm.yaml differs from the scaffold template; keep them in sync")
	}
}

func TestRenderRuntimeRecipeAndPinBindsBothAgents(t *testing.T) {
	image := "ghcr.io/agentarchdev/agentarch/runtimes/rust-tools@sha256:" + strings.Repeat("a", 64)
	plan, err := Render(Options{
		Dir:               t.TempDir(),
		Workspace:         "team-alpha",
		Runtime:           "rust-tools",
		RuntimeImage:      image,
		HarnessBase:       testScaffoldHarnessBase,
		AllowedRegistries: []string{"ghcr.io"},
	})
	if err != nil {
		t.Fatalf("Render() unexpected error: %v", err)
	}
	files := map[string]string{}
	for _, file := range plan.Files {
		files[file.Path] = string(file.Data)
	}
	recipe := files["runtimes/rust-tools.yaml"]
	for _, want := range []string{"name: rust-tools", "base: " + testScaffoldHarnessBase, "make test", "egress_hosts: []"} {
		if !strings.Contains(recipe, want) {
			t.Fatalf("recipe = %q, want %q", recipe, want)
		}
	}
	pin := files["runtimes/pins/rust-tools.yaml"]
	for _, want := range []string{
		"runtime: rust-tools",
		"recipe: runtimes/rust-tools.yaml",
		"recipe_digest: " + factory.RecipeDigest([]byte(recipe)),
		"base: " + testScaffoldHarnessBase,
		"image: " + image,
		"signature: unsigned",
	} {
		if !strings.Contains(pin, want) {
			t.Fatalf("pin = %q, want %q", pin, want)
		}
	}
	workflow := files[".github/workflows/factory.yml"]
	for _, want := range []string{
		"runtime-harness-base: " + testScaffoldHarnessBase,
		"validator-image: source",
		"validator-ref: main",
		"allowed-registries: ghcr.io",
	} {
		if !strings.Contains(workflow, want) {
			t.Fatalf("workflow = %q, want %q", workflow, want)
		}
	}
	if got := files["team-alpha/factory.yaml"]; !strings.Contains(got, "runtime: rust-tools\n") {
		t.Fatalf("factory.yaml = %q, want runtime selection", got)
	}
	impl := files["team-alpha/agents/implementation.yaml"]
	if !strings.Contains(impl, "runtime: rust-tools\nkind: coding\n") {
		t.Fatalf("implementation agent = %q", impl)
	}
	verifier := files["team-alpha/agents/verifier.yaml"]
	if !strings.Contains(verifier, "runtime: rust-tools\nkind: verify\n") {
		t.Fatalf("verifier agent = %q", verifier)
	}
	if err := Validate(plan.Files, factory.LoadOptions{AllowedRegistries: []string{"ghcr.io"}, HarnessBase: testScaffoldHarnessBase}); err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}
	joined := strings.Join(plan.Replacements, "\n")
	if !strings.Contains(joined, "runtime recipe") || !strings.Contains(joined, "runtime pin") {
		t.Fatalf("replacements = %q, want runtime guidance", joined)
	}
	if !strings.Contains(joined, "validator-image: source") {
		t.Fatalf("replacements = %q, want source validator guidance", joined)
	}
	if len(plan.NextSteps) == 0 || !strings.Contains(strings.Join(plan.NextSteps, "\n"), "validate-recipe") {
		t.Fatalf("next steps = %v, want recipe validation guidance", plan.NextSteps)
	}
}

func TestRenderRuntimeRecipeWithoutPinLeavesCatalogueBinding(t *testing.T) {
	plan, err := Render(Options{Dir: t.TempDir(), Workspace: "ws", Runtime: "go-helm", HarnessBase: testScaffoldHarnessBase})
	if err != nil {
		t.Fatalf("Render() unexpected error: %v", err)
	}
	files := map[string]string{}
	for _, file := range plan.Files {
		files[file.Path] = string(file.Data)
	}
	if _, ok := files["runtimes/pins/go-helm.yaml"]; ok {
		t.Fatal("recipe-only render must not emit a pin")
	}
	if !strings.Contains(files["ws/factory.yaml"], "runtime: coding\n") {
		t.Fatalf("factory.yaml = %q, want catalogue runtime until a pin exists", files["ws/factory.yaml"])
	}
	if strings.Contains(files["ws/agents/implementation.yaml"], "kind:") {
		t.Fatalf("implementation agent = %q, should not declare a config runtime kind without a pin", files["ws/agents/implementation.yaml"])
	}
	workflow := files[".github/workflows/factory.yml"]
	for _, want := range []string{
		"runtime-harness-base: " + testScaffoldHarnessBase,
		"validator-image: source",
		"validator-ref: main",
	} {
		if !strings.Contains(workflow, want) {
			t.Fatalf("workflow = %q, want %q", workflow, want)
		}
	}
	if err := Validate(plan.Files, factory.LoadOptions{HarnessBase: testScaffoldHarnessBase}); err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}
	if strings.Contains(workflow, "allowed-registries:") {
		t.Fatalf("workflow = %q, recipe-only render must not need allowed-registries", workflow)
	}
	joined := strings.Join(plan.Replacements, "\n")
	if !strings.Contains(joined, "not selected until a matching pin exists") {
		t.Fatalf("replacements = %q, want pin-needed guidance", joined)
	}
}

func TestRenderRuntimeRequiresPublishedHarnessBase(t *testing.T) {
	for name, base := range map[string]string{
		"missing":          "",
		"zero placeholder": "ghcr.io/agentarchdev/agentarch/harness-base@sha256:" + strings.Repeat("0", 64),
		"f placeholder":    "ghcr.io/agentarchdev/agentarch/harness-base@sha256:" + strings.Repeat("f", 64),
		"other repo":       "ghcr.io/other/harness-base@sha256:" + strings.Repeat("a", 64),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Render(Options{Dir: t.TempDir(), Workspace: "ws", Runtime: "go-helm", HarnessBase: base})
			if err == nil {
				t.Fatal("Render() = nil, want a harness base error")
			}
			if name == "missing" && !strings.Contains(err.Error(), "--harness-base") {
				t.Fatalf("error = %v, want --harness-base guidance", err)
			}
			if name != "missing" && !strings.Contains(err.Error(), "placeholder") && !strings.Contains(err.Error(), "platform harness base") {
				t.Fatalf("error = %v, want configured harness base guidance", err)
			}
		})
	}
}

func TestRenderRuntimeRejectsInvalidImageOrName(t *testing.T) {
	if _, err := Render(Options{Dir: t.TempDir(), Workspace: "ws", RuntimeImage: "ghcr.io/x/y@sha256:" + strings.Repeat("a", 64)}); err == nil {
		t.Fatal("Render() = nil, want runtime image without runtime rejected")
	}
	if _, err := Render(Options{Dir: t.TempDir(), Workspace: "ws", Runtime: "../escape"}); err == nil {
		t.Fatal("Render() = nil, want invalid runtime name rejected")
	}
	plan, err := Render(Options{
		Dir:               t.TempDir(),
		Workspace:         "ws",
		Runtime:           "tools",
		RuntimeImage:      "ghcr.io/agentarchdev/agentarch/runtimes/tools:latest",
		HarnessBase:       testScaffoldHarnessBase,
		AllowedRegistries: []string{"ghcr.io"},
	})
	if err != nil {
		t.Fatalf("Render() unexpected error: %v", err)
	}
	if err := Validate(plan.Files, factory.LoadOptions{AllowedRegistries: []string{"ghcr.io"}, HarnessBase: testScaffoldHarnessBase}); err == nil {
		t.Fatal("Validate() = nil, want mutable runtime image pin rejected")
	}
}

func templateCatalog(t *testing.T) string {
	t.Helper()
	data, err := templates.ReadFile("templates/catalog.yaml")
	if err != nil {
		t.Fatalf("read embedded catalog: %v", err)
	}
	return string(data)
}

func mapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}
