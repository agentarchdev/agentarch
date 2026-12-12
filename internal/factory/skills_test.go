package factory

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func agentWithSkills(skills ...string) string {
	var block strings.Builder
	for _, skill := range skills {
		block.WriteString("  - " + skill + "\n")
	}
	return "agent: coder\nruntime: stub-shell\nskills:\n" + block.String() +
		"instructions: |\n  Reply with exactly: agentarch-run-ok\n"
}

func fieldFinding(t *testing.T, err error, field string) *FieldError {
	t.Helper()
	for _, candidate := range flattenErrors(t, err) {
		var fieldErr *FieldError
		if errors.As(candidate, &fieldErr) && fieldErr.Field == field {
			return fieldErr
		}
	}
	return nil
}

func TestLoadWorkspaceSkill(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/agents/coder.yaml":                     agentWithSkills("go-testing-ws"),
		"ws/skills/go-testing-ws/SKILL.md":         "Run the workspace's tests.\n",
		"ws/skills/go-testing-ws/scripts/check.sh": "echo ok\n",
	}))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	skill, ok := tree.Workspaces[0].Skills["go-testing-ws"]
	if !ok {
		t.Fatal("workspace skill was not loaded")
	}
	if skill.Files["SKILL.md"] == nil || skill.Files["scripts/check.sh"] == nil {
		t.Fatalf("skill files = %v, want both files at slash paths", skill.Files)
	}
	if skill.Digest == "" {
		t.Fatal("skill has no content digest")
	}

	snapshot, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	if snapshot.SkillDigests["go-testing-ws"] != skill.Digest {
		t.Fatalf("snapshot digests = %v, want the skill's", snapshot.SkillDigests)
	}
	if snapshot.SkillsConfigMap != SkillsConfigMapName("ws", snapshot.Version) {
		t.Fatalf("skills ConfigMap = %q, want the derived name", snapshot.SkillsConfigMap)
	}
	if snapshot.SkillFiles["go-testing-ws"]["SKILL.md"] == nil {
		t.Fatal("snapshot does not carry the skill content to publish")
	}
}

func TestLoadSkillErrors(t *testing.T) {
	tests := []struct {
		name     string
		files    map[string]string
		wantFile string
		wantText string
	}{
		{
			name: "missing SKILL.md",
			files: map[string]string{
				"ws/skills/go-testing-ws/README.md": "not a skill\n",
			},
			wantFile: "ws/skills/go-testing-ws",
			wantText: "contains no SKILL.md",
		},
		{
			name: "shadowing a bundle skill",
			files: map[string]string{
				"ws/skills/go-testing/SKILL.md": "duplicate\n",
			},
			wantFile: "ws/skills/go-testing",
			wantText: `skill "go-testing" is also provided by runtime bundle "stub-shell"; rename one`,
		},
		{
			name: "unknown skill names the bundle and workspace",
			files: map[string]string{
				"ws/agents/coder.yaml": agentWithSkills("go-testng"),
			},
			wantFile: "ws/agents/coder.yaml",
			wantText: `unknown skill "go-testng" for runtime bundle "stub-shell" and workspace "ws"`,
		},
		{
			name: "a file where a skill directory belongs",
			files: map[string]string{
				"ws/skills/readme.md": "hello\n",
			},
			wantFile: "ws/skills/readme.md",
			wantText: "must be a directory named after the skill",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := writeTree(t, workspaceFiles(tt.files))
			_, err := Load(root, LoadOptions{})
			if err == nil {
				t.Fatal("Load() succeeded, want an error")
			}
			if !strings.Contains(err.Error(), filepath.FromSlash(tt.wantFile)) {
				t.Fatalf("error = %v, want the file %q", err, tt.wantFile)
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("error = %v, want %q", err, tt.wantText)
			}
		})
	}
}

func TestLoadSkillRejectsASymlink(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/skills/go-testing-ws/SKILL.md": "Run the tests.\n",
	}))
	skillDir := filepath.Join(root, "ws", "skills", "go-testing-ws")
	if err := os.Symlink("SKILL.md", filepath.Join(skillDir, "check.sh")); err != nil {
		t.Fatalf("Symlink() unexpected error: %v", err)
	}
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() succeeded, want a symlink error")
	}
	if !strings.Contains(err.Error(), `only regular files are allowed, found symlink "check.sh"`) {
		t.Fatalf("error = %v, want the symlink named", err)
	}
}

func TestLoadSkillRejectsBinaryContent(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/skills/go-testing-ws/SKILL.md": "Run the tests.\n",
	}))
	skillDir := filepath.Join(root, "ws", "skills", "go-testing-ws")
	if err := os.WriteFile(filepath.Join(skillDir, "logo.png"), []byte{0xff, 0xfe, 0x00}, 0o644); err != nil {
		t.Fatalf("WriteFile() unexpected error: %v", err)
	}
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() succeeded, want a UTF-8 error")
	}
	for _, want := range []string{`"logo.png" is not UTF-8 text`, "binaries belong in the runtime image"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want %q", err, want)
		}
	}
}

func TestLoadSkillSizeBounds(t *testing.T) {
	t.Run("one skill", func(t *testing.T) {
		root := writeTree(t, workspaceFiles(map[string]string{
			"ws/skills/go-testing-ws/SKILL.md": strings.Repeat("x", 300*1024),
		}))
		_, err := Load(root, LoadOptions{})
		if err == nil {
			t.Fatal("Load() succeeded, want a size error")
		}
		if !strings.Contains(err.Error(), "skill content is 300 KiB, at most 256 KiB") {
			t.Fatalf("error = %v, want the byte count", err)
		}
	})

	t.Run("one workspace", func(t *testing.T) {
		files := map[string]string{}
		for _, name := range []string{"a", "b", "c", "d"} {
			files["ws/skills/"+name+"/SKILL.md"] = strings.Repeat("x", 200*1024)
		}
		root := writeTree(t, workspaceFiles(files))
		_, err := Load(root, LoadOptions{})
		if err == nil {
			t.Fatal("Load() succeeded, want a workspace size error")
		}
		if !strings.Contains(err.Error(), "workspace skill content is 800 KiB, at most 768 KiB") {
			t.Fatalf("error = %v, want the workspace bound", err)
		}
	})
}

func TestSkillContentChangeMovesTheDigest(t *testing.T) {
	digest := func(content string) string {
		root := writeTree(t, workspaceFiles(map[string]string{
			"ws/agents/coder.yaml":             agentWithSkills("go-testing-ws"),
			"ws/skills/go-testing-ws/SKILL.md": content,
		}))
		tree, err := Load(root, LoadOptions{})
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		snapshot, err := BuildSnapshot(tree.Workspaces[0])
		if err != nil {
			t.Fatalf("BuildSnapshot() unexpected error: %v", err)
		}
		return snapshot.Version
	}
	if digest("one\n") == digest("two\n") {
		t.Fatal("editing skill content did not change the digest")
	}
}
