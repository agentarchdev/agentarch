package factory

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// catalogImage is the catalogue's digest-pinned acceptance image. The loader
// refuses a tag: the snapshot's digest must describe exactly what runs.
const catalogImage = "busybox@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"

const validCatalog = `bundles:
  stub-shell:
    image: ` + catalogImage + `
    default_model: deepseek-chat
    models:
      - deepseek-chat
    skills:
      - go-testing
    env:
      - name: AGENTARCH_RUNNER
        value: stub-shell
models:
  deepseek-chat:
    provider: deepseek
`

const validSettings = "runtime: stub-shell\nmodel: deepseek-chat\n"

const validAgent = `agent: coder
runtime: stub-shell
skills:
  - go-testing
instructions: |
  Reply with exactly: agentarch-run-ok
`

func baseFiles() map[string]string {
	return map[string]string{
		"catalog.yaml":         validCatalog,
		"ws/factory.yaml":      validSettings,
		"ws/agents/coder.yaml": validAgent,
	}
}

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", path, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", path, err)
		}
	}
	return root
}

func TestLoadFixtures(t *testing.T) {
	withCatalogModel := func(files map[string]string) map[string]string {
		files["catalog.yaml"] = strings.Replace(validCatalog,
			"models:\n  deepseek-chat:",
			"models:\n  other-model:\n    provider: deepseek\n  deepseek-chat:", 1)
		return files
	}

	tests := []struct {
		name      string
		files     func() map[string]string
		wantNil   bool
		wantFile  string
		wantField string
		wantText  []string
	}{
		{
			name:    "valid tree resolves defaults",
			files:   baseFiles,
			wantNil: true,
		},
		{
			name: "unknown key is an error",
			files: func() map[string]string {
				files := baseFiles()
				files["ws/agents/coder.yaml"] = validAgent + "extra: true\n"
				return files
			},
			wantFile:  "ws/agents/coder.yaml",
			wantField: "extra",
		},
		{
			name: "missing agent name",
			files: func() map[string]string {
				files := baseFiles()
				files["ws/agents/coder.yaml"] = "runtime: stub-shell\ninstructions: |\n  Reply\n"
				return files
			},
			wantFile:  "ws/agents/coder.yaml",
			wantField: "agent",
		},
		{
			name: "missing instructions",
			files: func() map[string]string {
				files := baseFiles()
				files["ws/agents/coder.yaml"] = "agent: coder\nruntime: stub-shell\n"
				return files
			},
			wantFile:  "ws/agents/coder.yaml",
			wantField: "instructions",
		},
		{
			name: "duplicate agent names both files",
			files: func() map[string]string {
				files := baseFiles()
				files["ws/agents/duplicate.yaml"] = validAgent
				return files
			},
			wantFile:  "ws/agents/duplicate.yaml",
			wantField: "agent",
			wantText:  []string{"coder.yaml", "duplicate.yaml", `agent "coder"`},
		},
		{
			name: "unknown runtime bundle",
			files: func() map[string]string {
				files := baseFiles()
				files["ws/agents/coder.yaml"] = strings.Replace(validAgent, "runtime: stub-shell", "runtime: missing-bundle", 1)
				return files
			},
			wantFile:  "ws/agents/coder.yaml",
			wantField: "runtime",
			wantText:  []string{"missing-bundle"},
		},
		{
			name: "unknown model",
			files: func() map[string]string {
				files := baseFiles()
				files["ws/agents/coder.yaml"] = validAgent + "model: gpt-unknown\n"
				return files
			},
			wantFile:  "ws/agents/coder.yaml",
			wantField: "model",
			wantText:  []string{"gpt-unknown"},
		},
		{
			name: "model not allowed by the bundle",
			files: func() map[string]string {
				files := withCatalogModel(baseFiles())
				files["ws/agents/coder.yaml"] = validAgent + "model: other-model\n"
				return files
			},
			wantFile:  "ws/agents/coder.yaml",
			wantField: "model",
			wantText:  []string{"other-model", "not allowed"},
		},
		{
			name: "unknown skill",
			files: func() map[string]string {
				files := baseFiles()
				files["ws/agents/coder.yaml"] = strings.Replace(validAgent,
					"skills:\n  - go-testing", "skills:\n  - missing-skill", 1)
				return files
			},
			wantFile:  "ws/agents/coder.yaml",
			wantField: "skills",
			wantText:  []string{"missing-skill"},
		},
		{
			name: "oversized instructions",
			files: func() map[string]string {
				files := baseFiles()
				files["ws/agents/coder.yaml"] = "agent: coder\nruntime: stub-shell\ninstructions: " +
					strings.Repeat("x", MaxInstructionsBytes+1) + "\n"
				return files
			},
			wantFile:  "ws/agents/coder.yaml",
			wantField: "instructions",
			wantText:  []string{"at most"},
		},
		{
			name: "missing workspace settings",
			files: func() map[string]string {
				files := baseFiles()
				delete(files, "ws/factory.yaml")
				return files
			},
			wantFile: "ws/factory.yaml",
		},
		{
			name: "unknown key in workspace settings",
			files: func() map[string]string {
				files := baseFiles()
				files["ws/factory.yaml"] = validSettings + "extra: true\n"
				return files
			},
			wantFile:  "ws/factory.yaml",
			wantField: "extra",
		},
		{
			name: "invalid workspace folder name",
			files: func() map[string]string {
				return map[string]string{
					"catalog.yaml":             validCatalog,
					"Bad_WS/factory.yaml":      validSettings,
					"Bad_WS/agents/coder.yaml": validAgent,
				}
			},
			wantFile:  "Bad_WS/factory.yaml",
			wantField: "workspace",
		},
		{
			name: "catalogue default model is unknown",
			files: func() map[string]string {
				files := baseFiles()
				files["catalog.yaml"] = strings.Replace(validCatalog,
					"default_model: deepseek-chat", "default_model: missing-model", 1)
				return files
			},
			wantFile:  "catalog.yaml",
			wantField: "bundles.stub-shell.default_model",
			wantText:  []string{"missing-model"},
		},
		{
			name: "catalogue image must be digest-pinned",
			files: func() map[string]string {
				files := baseFiles()
				files["catalog.yaml"] = strings.Replace(validCatalog, catalogImage, "busybox:1.36", 1)
				return files
			},
			wantFile:  "catalog.yaml",
			wantField: "bundles.stub-shell.image",
			wantText:  []string{"must be pinned by digest", "busybox:1.36"},
		},
		{
			name: "missing agents directory",
			files: func() map[string]string {
				files := baseFiles()
				delete(files, "ws/agents/coder.yaml")
				return files
			},
			wantFile: "ws/agents",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := writeTree(t, tt.files())
			tree, err := Load(root, LoadOptions{})
			if tt.wantNil {
				if err != nil {
					t.Fatalf("Load() unexpected error: %v", err)
				}
				if len(tree.Workspaces) != 1 || len(tree.Workspaces[0].Agents) != 1 {
					t.Fatalf("tree = %+v, want one workspace with one agent", tree)
				}
				agent := tree.Workspaces[0].Agents[0]
				if agent.Name != "coder" || agent.Runtime != "stub-shell" ||
					agent.Model != "deepseek-chat" || agent.Bundle.Image != catalogImage {
					t.Fatalf("agent = %+v, want resolved stub-shell defaults", agent)
				}
				return
			}
			if err == nil {
				t.Fatal("Load() succeeded, want an error")
			}
			findings := flattenErrors(t, err)
			var matched *FieldError
			for _, finding := range findings {
				var fieldErr *FieldError
				if errors.As(finding, &fieldErr) && strings.HasSuffix(fieldErr.File, tt.wantFile) {
					if fieldErr.Field == tt.wantField {
						matched = fieldErr
						break
					}
				}
			}
			if matched == nil {
				t.Fatalf("no finding for file suffix %q and field %q in:\n%v", tt.wantFile, tt.wantField, err)
			}
			for _, want := range tt.wantText {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error does not mention %q:\n%v", want, err)
				}
			}
		})
	}
}

func TestLoadWorkspaceAllowList(t *testing.T) {
	files := baseFiles()
	files["other/factory.yaml"] = validSettings
	files["other/agents/other.yaml"] = "agent: other\nruntime: stub-shell\ninstructions: |\n  Reply\n"
	root := writeTree(t, files)

	tree, err := Load(root, LoadOptions{Workspaces: []string{"ws"}})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if len(tree.Workspaces) != 1 || tree.Workspaces[0].Name != "ws" {
		t.Fatalf("workspaces = %+v, want only ws", tree.Workspaces)
	}
}

// A non-nil empty list is the platform's deny-by-default: it publishes
// nothing, and it does not fall back to every folder.
func TestLoadEmptyAllowListPublishesNothing(t *testing.T) {
	root := writeTree(t, baseFiles())

	tree, err := Load(root, LoadOptions{Workspaces: []string{}})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if len(tree.Workspaces) != 0 {
		t.Fatalf("workspaces = %+v, want none for an empty allow-list", tree.Workspaces)
	}
}

// A folder the platform has not listed cannot block publication of the
// workspaces it has listed, even when that folder is invalid.
func TestLoadSkipsAnUnlistedInvalidFolder(t *testing.T) {
	files := baseFiles()
	files["unlisted/factory.yaml"] = "runtime: not-a-bundle\n"
	root := writeTree(t, files)

	tree, err := Load(root, LoadOptions{Workspaces: []string{"ws"}})
	if err != nil {
		t.Fatalf("Load() validated an unlisted folder: %v", err)
	}
	if len(tree.Workspaces) != 1 || tree.Workspaces[0].Name != "ws" {
		t.Fatalf("workspaces = %+v, want only ws", tree.Workspaces)
	}
}

func TestLoadReportsEveryFinding(t *testing.T) {
	files := baseFiles()
	delete(files, "ws/agents/coder.yaml")
	files["ws/agents/one.yaml"] = "agent: one\nruntime: stub-shell\n"
	files["ws/agents/two.yaml"] = "agent: two\nruntime: stub-shell\n"
	root := writeTree(t, files)

	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() succeeded, want an error")
	}
	if got := len(flattenErrors(t, err)); got != 2 {
		t.Fatalf("findings = %d, want 2:\n%v", got, err)
	}
}

func flattenErrors(t *testing.T, err error) []error {
	t.Helper()
	var out []error
	var walk func(error)
	walk = func(current error) {
		if current == nil {
			return
		}
		if joined, ok := current.(interface{ Unwrap() []error }); ok {
			for _, inner := range joined.Unwrap() {
				walk(inner)
			}
			return
		}
		out = append(out, current)
	}
	walk(err)
	return out
}
