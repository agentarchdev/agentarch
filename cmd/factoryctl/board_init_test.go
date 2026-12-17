package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func scaffoldForBoardInit(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "config-repo")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"init", "--dir", dir, "--workspace", "ws"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(init) = %d; stderr %s", code, stderr.String())
	}
	return dir
}

func TestRunBoardInitDryRunPrintsThePlanAndColumns(t *testing.T) {
	dir := scaffoldForBoardInit(t)
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"board-init",
		"--owner", "agentarchdev",
		"--owner-type", "org",
		"--title", "AgentArch board",
		"--source", dir,
		"--workspace", "ws",
		"--dry-run",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run(board-init --dry-run) = %d, want 0; stderr %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"no GitHub request sent",
		`for org "agentarchdev"`,
		`project title "AgentArch board"`,
		"Status options in order: Todo, Verify, Blocked, Review",
		"view \"Board\" layout BOARD_LAYOUT",
		"owner lookup query:",
		"project lookup query:",
		"createProjectV2",
		"createProjectV2Field",
		"updateProjectV2Field",
		"createProjectV2View",
		"updateProjectV2View",
		"next steps:",
		"agentarch-board-ws",
		"board.project_number",
		"control-plane.factory.workspaces",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout = %q, want %q", out, want)
		}
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want no error", stderr.String())
	}
}

func TestRunBoardInitRequiresExplicitOwnerTypeAndTarget(t *testing.T) {
	dir := scaffoldForBoardInit(t)
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "no owner",
			args: []string{"board-init", "--owner-type", "user", "--title", "B", "--source", dir, "--workspace", "ws", "--dry-run"},
			want: "--owner is required",
		},
		{
			name: "no owner type",
			args: []string{"board-init", "--owner", "bolacha", "--title", "B", "--source", dir, "--workspace", "ws", "--dry-run"},
			want: "--owner-type is required",
		},
		{
			name: "bad owner type",
			args: []string{"board-init", "--owner", "bolacha", "--owner-type", "team", "--title", "B", "--source", dir, "--workspace", "ws", "--dry-run"},
			want: "unknown owner type",
		},
		{
			name: "no title or project",
			args: []string{"board-init", "--owner", "bolacha", "--owner-type", "user", "--source", dir, "--workspace", "ws", "--dry-run"},
			want: "--title or --project is required",
		},
		{
			name: "negative project",
			args: []string{"board-init", "--owner", "bolacha", "--owner-type", "user", "--project", "-1", "--source", dir, "--workspace", "ws", "--dry-run"},
			want: "--project must be positive",
		},
		{
			name: "no workspace",
			args: []string{"board-init", "--owner", "bolacha", "--owner-type", "user", "--title", "B", "--source", dir, "--dry-run"},
			want: "--workspace is required",
		},
		{
			name: "bad layout",
			args: []string{"board-init", "--owner", "bolacha", "--owner-type", "user", "--title", "B", "--source", dir, "--workspace", "ws", "--view-layout", "timeline", "--dry-run"},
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

func TestRunBoardInitReportsMissingWorkspaceAndBoard(t *testing.T) {
	dir := scaffoldForBoardInit(t)
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"board-init", "--owner", "bolacha", "--owner-type", "user", "--title", "B",
		"--source", dir, "--workspace", "missing", "--dry-run",
	}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), `workspace "missing" was not found`) {
		t.Fatalf("run(board-init) = %d, stderr = %q; want missing workspace error", code, stderr.String())
	}

	// Remove the board block from the workspace and expect a clear refusal.
	factoryPath := filepath.Join(dir, "ws", "factory.yaml")
	data, err := os.ReadFile(factoryPath)
	if err != nil {
		t.Fatalf("read factory.yaml: %v", err)
	}
	lines := strings.Split(string(data), "\n")
	var kept []string
	skipping := false
	for _, line := range lines {
		if strings.HasPrefix(line, "board:") {
			skipping = true
			continue
		}
		if skipping {
			if strings.HasPrefix(line, "  ") {
				continue
			}
			skipping = false
		}
		kept = append(kept, line)
	}
	if err := os.WriteFile(factoryPath, []byte(strings.Join(kept, "\n")), 0o644); err != nil {
		t.Fatalf("write factory.yaml: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"board-init", "--owner", "bolacha", "--owner-type", "user", "--title", "B",
		"--source", dir, "--workspace", "ws", "--dry-run",
	}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "has no board: block") {
		t.Fatalf("run(board-init) = %d, stderr = %q; want missing board reflection", code, stderr.String())
	}
}

func TestRunBoardInitNamesTheEmptyTokenEnvironment(t *testing.T) {
	dir := scaffoldForBoardInit(t)
	t.Setenv("AGENTARCH_TEST_EMPTY_BOARD_TOKEN", "")
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"board-init", "--owner", "bolacha", "--owner-type", "user", "--title", "B",
		"--source", dir, "--workspace", "ws", "--token-env", "AGENTARCH_TEST_EMPTY_BOARD_TOKEN",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run(board-init) = %d, want 1; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), `token environment variable "AGENTARCH_TEST_EMPTY_BOARD_TOKEN" is empty`) {
		t.Fatalf("stderr = %q, want the environment variable named", stderr.String())
	}
}

// A workspace without squad.yaml still has the workspace success and failure
// columns, in that deterministic order.
func TestRunBoardInitWithoutSquadUsesSuccessThenFailure(t *testing.T) {
	dir := scaffoldForBoardInit(t)
	if err := os.Remove(filepath.Join(dir, "ws", "squad.yaml")); err != nil {
		t.Fatalf("remove squad.yaml: %v", err)
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"board-init", "--owner", "bolacha", "--owner-type", "user", "--title", "B",
		"--source", dir, "--workspace", "ws", "--dry-run",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run(board-init --dry-run) = %d; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Status options in order: Review, Blocked") {
		t.Fatalf("stdout = %q, want success then failure columns", stdout.String())
	}
}

// GitHub's default Status option is "In Progress", and the loader accepts
// spaces in stage and board columns. A validated tree using one must dry-run
// and provision without a column-name rejection.
func TestRunBoardInitAcceptsStatusColumnWithSpaces(t *testing.T) {
	dir := scaffoldForBoardInit(t)
	factoryPath := filepath.Join(dir, "ws", "factory.yaml")
	factoryYAML, err := os.ReadFile(factoryPath)
	if err != nil {
		t.Fatalf("read factory.yaml: %v", err)
	}
	updatedFactory := strings.Replace(string(factoryYAML), "success_column: Review", "success_column: In Progress", 1)
	if updatedFactory == string(factoryYAML) {
		t.Fatal("factory.yaml did not contain the expected success_column placeholder")
	}
	if err := os.WriteFile(factoryPath, []byte(updatedFactory), 0o644); err != nil {
		t.Fatalf("write factory.yaml: %v", err)
	}
	squadPath := filepath.Join(dir, "ws", "squad.yaml")
	squadYAML, err := os.ReadFile(squadPath)
	if err != nil {
		t.Fatalf("read squad.yaml: %v", err)
	}
	updatedSquad := strings.Replace(string(squadYAML), "- column: Review", "- column: In Progress", 1)
	updatedSquad = strings.Replace(updatedSquad, "on_success: Review", "on_success: In Progress", 1)
	if updatedSquad == string(squadYAML) {
		t.Fatal("squad.yaml did not contain the expected Review stage")
	}
	if err := os.WriteFile(squadPath, []byte(updatedSquad), 0o644); err != nil {
		t.Fatalf("write squad.yaml: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if code := run([]string{"validate", "--source", dir}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(validate) on space-column tree = %d; stderr %s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code := run([]string{
		"board-init", "--owner", "bolacha", "--owner-type", "user", "--title", "B",
		"--source", dir, "--workspace", "ws", "--dry-run",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run(board-init --dry-run) = %d, want 0; stderr %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Status options in order: Todo, Verify, Blocked, In Progress") {
		t.Fatalf("stdout = %q, want the space-containing column in order", stdout.String())
	}
}
