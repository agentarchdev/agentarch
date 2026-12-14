package factory

import (
	"errors"
	"strings"
	"testing"
)

// A file the workspace shape does not allow is now an error. A typo'd name
// used to be ignored, which looked like a working configuration.
func TestLoadRejectsAnUnknownWorkspaceFile(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/factory.yml": "runtime: stub-shell\nmodel: deepseek-chat\n",
	}))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() succeeded, want an unknown-file error")
	}
	if !strings.Contains(err.Error(), "factory.yml") ||
		!strings.Contains(err.Error(), "is not a workspace file") ||
		!strings.Contains(err.Error(), "lessons/") {
		t.Fatalf("error = %v, want the stray file named and the allowed shape listed", err)
	}
}

func TestLoadRejectsANonYAMLAgentFile(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/agents/notes.txt": "scratch\n",
	}))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() succeeded, want a non-YAML error")
	}
	if !strings.Contains(err.Error(), "must be a YAML file") {
		t.Fatalf("error = %v, want the file-type error", err)
	}
}

func TestLoadRejectsAnAgentSubdirectory(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/agents/nested/coder.yaml": validAgent,
	}))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() succeeded, want a directory error")
	}
	// The top-level agent file is gone, so the workspace reports both the
	// nested directory and the empty agents/ listing.
	var nested *FieldError
	for _, candidate := range flattenErrors(t, err) {
		var fieldErr *FieldError
		if errors.As(candidate, &fieldErr) && strings.HasSuffix(fieldErr.File, "nested") {
			nested = fieldErr
		}
	}
	if nested == nil || !strings.Contains(nested.Problem, "found a directory") {
		t.Fatalf("error = %v, want the nested directory named", err)
	}
}
