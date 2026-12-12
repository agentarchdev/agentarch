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
    image: busybox@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662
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
  Reply with exactly: agentarch-run-ok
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

// The control plane refuses a malformed limit at startup. CI must not pass
// with a silently defaulted value that disagrees with the platform.
func TestRunValidateRejectsInvalidPolicyEnv(t *testing.T) {
	t.Setenv("POLICY_MAX_TIMEOUT_SECONDS", "not-a-number")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"validate", "--source", validTree(t)}, &stdout, &stderr); code == 0 {
		t.Fatal("run(validate) = 0, want the invalid environment rejected")
	}
	if !strings.Contains(stderr.String(), "POLICY_MAX_TIMEOUT_SECONDS") {
		t.Fatalf("stderr = %q, want the variable named", stderr.String())
	}
}

func TestRunValidateRejectsMalformedRegistryEnv(t *testing.T) {
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", "ghcr.io,,quay.io")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"validate", "--source", validTree(t)}, &stdout, &stderr); code == 0 {
		t.Fatal("run(validate) = 0, want the malformed list rejected")
	}
	if !strings.Contains(stderr.String(), "ALLOWED_IMAGE_REGISTRIES") {
		t.Fatalf("stderr = %q, want the variable named", stderr.String())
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

func TestRunBoardViewDryRunPrintsTheOperations(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"board-view",
		"--project", "1",
		"--name", "AgentArch status view",
		"--layout", "board",
		"--filter", "label:demo",
		"--dry-run",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run(board-view --dry-run) = %d, want 0; stderr %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"no GitHub request sent",
		`project #1 and a view named "AgentArch status view"`,
		"lookup query:",
		"createProjectV2View",
		"updateProjectV2View",
		`filter "label:demo"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout = %q, want %q", out, want)
		}
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want no error", stderr.String())
	}
}

func TestRunBoardViewRequiresProjectNameAndLayout(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "no project",
			args: []string{"board-view", "--name", "View", "--dry-run"},
			want: "--project is required",
		},
		{
			name: "no name",
			args: []string{"board-view", "--project", "1", "--dry-run"},
			want: "--name is required",
		},
		{
			name: "unknown layout",
			args: []string{"board-view", "--project", "1", "--name", "View", "--layout", "timeline", "--dry-run"},
			want: "unknown view layout",
		},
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

func TestRunBoardViewNamesTheEmptyTokenEnvironment(t *testing.T) {
	t.Setenv("AGENTARCH_TEST_EMPTY_TOKEN", "")
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"board-view",
		"--project", "1",
		"--name", "View",
		"--token-env", "AGENTARCH_TEST_EMPTY_TOKEN",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run(board-view) = %d, want 1; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), `token environment variable "AGENTARCH_TEST_EMPTY_TOKEN" is empty`) {
		t.Fatalf("stderr = %q, want the environment variable named", stderr.String())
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
	if !strings.Contains(stdout.String(), "agentarch-factory-ws ") {
		t.Fatalf("stdout = %q, want the listed workspace published", stdout.String())
	}
	if strings.Contains(stdout.String(), "agentarch-factory-other") {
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
		"would write configmap/agentarch-factory-ws-",
		"(version ",
		"would write configmap/agentarch-factory-ws ",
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
	if !strings.Contains(stdout.String(), "would write configmap/agentarch-factory-ws ") {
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
	if strings.Contains(stdout.String(), "agentarch-factory-typo") {
		t.Fatalf("stdout = %q, want nothing for the missing workspace", stdout.String())
	}
}

func TestRunSyncPrintsRepositoryAtCommit(t *testing.T) {
	const commit = "1111111111111111111111111111111111111111"
	root := writeTree(t, map[string]string{
		".git/config":          "[remote \"origin\"]\n\turl = https://github.com/acme/config.git\n",
		".git/HEAD":            "ref: refs/heads/main\n",
		".git/refs/heads/main": commit + "\n",
		"catalog.yaml":         testCatalog,
		"ws/factory.yaml":      testSettings,
		"ws/agents/coder.yaml": testAgent,
	})
	var stdout, stderr bytes.Buffer
	if code := run([]string{"sync", "--source", root, "--workspaces", "ws", "--dry-run"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(sync --dry-run) = %d, want 0; stderr %s", code, stderr.String())
	}
	want := "source https://github.com/acme/config.git@" + commit
	if !strings.Contains(stdout.String(), want) {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
}

func TestRunSyncSaysWhenProvenanceIsUnknown(t *testing.T) {
	root := validTree(t)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"sync", "--source", root, "--workspaces", "ws", "--dry-run"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(sync --dry-run) = %d, want 0; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "source unknown@unknown (no git checkout at "+root+"; snapshots record no commit)") {
		t.Fatalf("stdout = %q, want the unknown-provenance notice", stdout.String())
	}
}
