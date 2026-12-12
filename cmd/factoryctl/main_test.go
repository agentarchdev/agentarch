package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testCatalog = `bundles:
  stub-shell:
    image: busybox:1.36
    default_model: deepseek-chat
    models:
      - deepseek-chat
    skills:
      - go-testing
models:
  deepseek-chat:
    provider: deepseek
`
	testSettings = "runtime: stub-shell\nmodel: deepseek-chat\n"
	testAgent    = `agent: coder
runtime: stub-shell
instructions: |
  Reply with exactly: agento-run-ok
`
)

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

func validTree(t *testing.T) string {
	return writeTree(t, map[string]string{
		"catalog.yaml":         testCatalog,
		"ws/factory.yaml":      testSettings,
		"ws/agents/coder.yaml": testAgent,
	})
}

func TestRunValidate(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"validate", "--source", validTree(t)}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(validate) = %d, want 0; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "valid") {
		t.Fatalf("stdout = %q, want a valid summary", stdout.String())
	}
}

func TestRunValidateNamesFileAndField(t *testing.T) {
	root := writeTree(t, map[string]string{
		"catalog.yaml":         testCatalog,
		"ws/factory.yaml":      testSettings,
		"ws/agents/coder.yaml": testAgent + "extra: true\n",
	})
	var stdout, stderr bytes.Buffer
	if code := run([]string{"validate", "--source", root}, &stdout, &stderr); code == 0 {
		t.Fatal("run(validate) = 0, want non-zero")
	}
	if !strings.Contains(stderr.String(), "coder.yaml") || !strings.Contains(stderr.String(), `field "extra"`) {
		t.Fatalf("stderr = %q, want the file and field named", stderr.String())
	}
}

func TestRunSyncWithoutWorkspacesPublishesNothing(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"sync", "--source", validTree(t), "--dry-run"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run(sync --dry-run) = %d, want 0; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "no workspaces listed") {
		t.Fatalf("stdout = %q, want the deny-by-default notice", stdout.String())
	}
	if strings.Contains(stdout.String(), "would write") {
		t.Fatalf("stdout = %q, want nothing written without an allow-list", stdout.String())
	}
}

func TestRunSyncSkipsAnUnlistedWorkspace(t *testing.T) {
	root := writeTree(t, map[string]string{
		"catalog.yaml":            testCatalog,
		"ws/factory.yaml":         testSettings,
		"ws/agents/coder.yaml":    testAgent,
		"other/factory.yaml":      testSettings,
		"other/agents/other.yaml": "agent: other\nruntime: stub-shell\ninstructions: |\n  Reply\n",
	})
	var stdout, stderr bytes.Buffer
	code := run([]string{"sync", "--source", root, "--workspaces", "ws", "--dry-run"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run(sync --dry-run) = %d, want 0; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "agento-factory-ws ") {
		t.Fatalf("stdout = %q, want the listed workspace published", stdout.String())
	}
	if strings.Contains(stdout.String(), "agento-factory-other") {
		t.Fatalf("stdout = %q, want the unlisted workspace skipped", stdout.String())
	}
}

func TestRunSyncDryRun(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"sync", "--source", validTree(t), "--namespace", "control-plane", "--workspaces", "ws", "--dry-run"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run(sync --dry-run) = %d, want 0; stderr %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"would write configmap/agento-factory-ws-",
		"(version ",
		"would write configmap/agento-factory-ws ",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout = %q, want %q", out, want)
		}
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want no notice for a matched allow-list", stderr.String())
	}
}

func TestRunSyncNoticesAnAllowListedWorkspaceWithoutAFolder(t *testing.T) {
	root := validTree(t)
	var stdout, stderr bytes.Buffer
	code := run([]string{"sync", "--source", root, "--workspaces", "ws,typo", "--dry-run"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run(sync --dry-run) = %d, want 0; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "would write configmap/agento-factory-ws ") {
		t.Fatalf("stdout = %q, want the matched workspace published", stdout.String())
	}
	notice := stderr.String()
	for _, want := range []string{
		`allow-listed workspace "typo" has no folder under`,
		root,
		"nothing will be published for it",
	} {
		if !strings.Contains(notice, want) {
			t.Fatalf("stderr = %q, want %q", notice, want)
		}
	}
	if strings.Contains(stdout.String(), "agento-factory-typo") {
		t.Fatalf("stdout = %q, want nothing for the missing workspace", stdout.String())
	}
}
