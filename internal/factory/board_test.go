package factory

import (
	"errors"
	"strings"
	"testing"
)

func workspaceFiles(extra map[string]string) map[string]string {
	files := baseFiles()
	for name, content := range extra {
		files[name] = content
	}
	return files
}

// boardError loads a tree with the supplied factory.yaml and returns the
// finding whose field matches.
func boardError(t *testing.T, settings string) (*FieldError, string) {
	t.Helper()
	root := writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": settings}))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() succeeded, want an error")
	}
	findings := flattenErrors(t, err)
	for _, finding := range findings {
		var fieldErr *FieldError
		if errors.As(finding, &fieldErr) {
			return fieldErr, err.Error()
		}
	}
	t.Fatalf("no FieldError in %v", err)
	return nil, ""
}

func TestLoadBoardSettings(t *testing.T) {
	const valid = `runtime: stub-shell
model: deepseek-chat
board:
  provider: github
  project_number: "7"
  success_column: Review
  failure_column: Blocked
`
	root := writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": valid}))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	board := tree.Workspaces[0].Settings.Board
	if board == nil {
		t.Fatal("board settings were not loaded")
	}
	if board.Provider != "github" || board.ProjectNumber != "7" ||
		board.SuccessColumn != "Review" || board.FailureColumn != "Blocked" {
		t.Fatalf("board = %+v, want the declared block", board)
	}
}

func TestLoadBoardSettingsRejectsAnUnknownKey(t *testing.T) {
	board, message := boardError(t, `runtime: stub-shell
model: deepseek-chat
board:
  provider: github
  project_number: "7"
  sucess_column: Review
  failure_column: Blocked
`)
	if board.Field != "board.sucess_column" {
		t.Fatalf("field = %q, want board.sucess_column", board.Field)
	}
	if board.Problem != "field sucess_column not found in type factory.boardSettings" {
		t.Fatalf("problem = %q, want yaml's type message", board.Problem)
	}
	if !strings.Contains(message, `field "board.sucess_column"`) {
		t.Fatalf("message = %q, want the full field path", message)
	}
}

func TestLoadBoardSettingsRejectsAnUnquotedProjectNumber(t *testing.T) {
	board, message := boardError(t, `runtime: stub-shell
model: deepseek-chat
board:
  provider: github
  project_number: 7
  success_column: Review
  failure_column: Blocked
`)
	if board.Field != "board.project_number" {
		t.Fatalf("field = %q, want board.project_number", board.Field)
	}
	if !strings.Contains(board.Problem, "quote") {
		t.Fatalf("problem = %q, want a message telling the team to quote it", board.Problem)
	}
	if !strings.Contains(message, `"7"`) {
		t.Fatalf("message = %q, want the quoted example", message)
	}
}

func TestLoadBoardSettingsValidation(t *testing.T) {
	const prefix = "runtime: stub-shell\nmodel: deepseek-chat\nboard:\n"
	tests := []struct {
		name      string
		block     string
		wantField string
		wantText  string
	}{
		{
			name: "wrong provider",
			block: `  provider: linear
  project_number: "7"
  success_column: Review
  failure_column: Blocked
`,
			wantField: "board.provider",
			wantText:  `must be "github", got "linear"`,
		},
		{
			name: "equal columns",
			block: `  provider: github
  project_number: "7"
  success_column: Review
  failure_column: Review
`,
			wantField: "board.failure_column",
			wantText:  `must differ from success_column "Review"`,
		},
		{
			name: "missing provider",
			block: `  project_number: "7"
  success_column: Review
  failure_column: Blocked
`,
			wantField: "board.provider",
			wantText:  "is required",
		},
		{
			name: "missing project number",
			block: `  provider: github
  success_column: Review
  failure_column: Blocked
`,
			wantField: "board.project_number",
			wantText:  "is required",
		},
		{
			name: "missing success column",
			block: `  provider: github
  project_number: "7"
  failure_column: Blocked
`,
			wantField: "board.success_column",
			wantText:  "is required",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			board, _ := boardError(t, prefix+tt.block)
			if board.Field != tt.wantField {
				t.Fatalf("field = %q, want %q", board.Field, tt.wantField)
			}
			if !strings.Contains(board.Problem, tt.wantText) {
				t.Fatalf("problem = %q, want %q", board.Problem, tt.wantText)
			}
		})
	}
}

// A board change versions the workspace: a column edit is a new snapshot.
func TestBoardChangeMovesTheDigest(t *testing.T) {
	settings := func(column string) string {
		return "runtime: stub-shell\nmodel: deepseek-chat\nboard:\n" +
			"  provider: github\n  project_number: \"7\"\n" +
			"  success_column: " + column + "\n  failure_column: Blocked\n"
	}
	digest := func(settings string) string {
		root := writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": settings}))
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
	if digest(settings("Review")) == digest(settings("Done")) {
		t.Fatal("changing a board column did not change the digest")
	}
}

// The workspace the platform ships has a pinned digest, so an accidental
// change to the tree or to the snapshot payload shows up here. A deliberate
// change to the fixture updates the value with its reason.
func TestShippedAcceptanceWorkspaceKeepsItsDigest(t *testing.T) {
	tree, err := Load("../../factory", LoadOptions{})
	if err != nil {
		t.Fatalf("Load(../../factory) unexpected error: %v", err)
	}
	var workspace Workspace
	for _, candidate := range tree.Workspaces {
		if candidate.Name == "ws-acceptance" {
			workspace = candidate
		}
	}
	if workspace.Name != "ws-acceptance" {
		t.Fatal("the shipped tree has no ws-acceptance workspace")
	}
	snapshot, err := BuildSnapshot(workspace)
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	// The pin moves only with a deliberate change: the catalogue image was
	// digest-pinned, the AgentArch rename changed the instruction text, the
	// deepseek-flash switch changed the catalogue and model, and the acceptance
	// fixture gained its board mapping and run policy. An accidental edit to
	// the tree or to the snapshot payload must fail this test.
	const want = "073ce02436de057365a3a98e88d2bcedba7edd3487334cae6e98bcd7ebedae06"
	if snapshot.Version != want {
		t.Fatalf("ws-acceptance digest = %s, want %s (the untouched tree must not move)", snapshot.Version, want)
	}
}

func TestBoardPullColumnsRequireNonHumanStages(t *testing.T) {
	valid := `runtime: stub-shell
model: deepseek-chat
board:
  provider: github
  project_number: "7"
  success_column: Review
  failure_column: Blocked
  pull:
    columns: [Todo]
`
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/factory.yaml": valid,
		"ws/squad.yaml": `leader: coder
members:
  - role: writer
    agent: coder
stages:
  - column: Todo
    action: agent
    role: writer
  - column: Review
    action: human
    approvers: [alice]
`,
	}))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if pull := tree.Workspaces[0].Settings.Board.Pull; pull == nil || len(pull.Columns) != 1 || pull.Columns[0] != "Todo" {
		t.Fatalf("pull settings = %+v", pull)
	}

	human := `runtime: stub-shell
model: deepseek-chat
board:
  provider: github
  project_number: "7"
  success_column: Review
  failure_column: Blocked
  pull:
    columns: [Review]
`
	squad := `leader: coder
members:
  - role: writer
    agent: coder
stages:
  - column: Todo
    action: agent
    role: writer
  - column: Review
    action: human
    approvers: [alice]
`
	root = writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": human, "ws/squad.yaml": squad}))
	_, err = Load(root, LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "board.pull.columns[0]") ||
		!strings.Contains(err.Error(), "human stage") {
		t.Fatalf("human pull column error = %v, want refusal naming the human stage", err)
	}

	unknown := `runtime: stub-shell
model: deepseek-chat
board:
  provider: github
  project_number: "7"
  success_column: Review
  failure_column: Blocked
  pull:
    columns: [Missing]
`
	root = writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": unknown, "ws/squad.yaml": squad}))
	_, err = Load(root, LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "has no stage") {
		t.Fatalf("unknown pull column error = %v, want a missing-stage finding", err)
	}

}

func TestIntakeSettingsRequireNonHumanStages(t *testing.T) {
	squad := `leader: coder
members:
  - role: writer
    agent: coder
stages:
  - column: Todo
    action: agent
    role: writer
  - column: Review
    action: human
    approvers: [alice]
`
	valid := `runtime: stub-shell
model: deepseek-chat
intake:
  issues:
    labels: [agentarch]
    stage: Todo
  signal:
    stage: Todo
  revert:
    stage: Todo
`
	root := writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": valid, "ws/squad.yaml": squad}))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	intake := tree.Workspaces[0].Settings.Intake
	if intake == nil || intake.Issues == nil || intake.Issues.Stage != "Todo" ||
		intake.Signal == nil || intake.Signal.Stage != "Todo" ||
		intake.Revert == nil || intake.Revert.Stage != "Todo" {
		t.Fatalf("intake = %+v, want all stages", intake)
	}

	human := `runtime: stub-shell
model: deepseek-chat
intake:
  signal:
    stage: Review
`
	root = writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": human, "ws/squad.yaml": squad}))
	_, err = Load(root, LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "intake.signal.stage") ||
		!strings.Contains(err.Error(), "human stage") {
		t.Fatalf("human intake stage error = %v, want refusal", err)
	}

	missingLabel := `runtime: stub-shell
model: deepseek-chat
intake:
  issues:
    labels: []
    stage: Todo
`
	root = writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": missingLabel, "ws/squad.yaml": squad}))
	_, err = Load(root, LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "intake.issues.labels") {
		t.Fatalf("missing labels error = %v, want labels finding", err)
	}
}

func TestGateRoutingAndEscalationValidation(t *testing.T) {
	prefix := `runtime: stub-shell
model: deepseek-chat
`
	squad := func(extra string) string {
		return `leader: coder
members:
  - role: writer
    agent: coder
stages:
  - column: Todo
    action: agent
    role: writer
  - column: Review
    action: human
    approvers: [alice]
` + extra
	}
	valid := prefix + `board:
  provider: github
  project_number: "7"
  success_column: Review
  failure_column: Blocked
`
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/factory.yaml": valid,
		"ws/squad.yaml": squad(`    reviewers: codeowners
    reviewer_paths: ["src/**"]
    escalation: [ops]
limits:
  human_timeout_seconds: 60
  human_escalation_seconds: 120
`),
	}))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	s := tree.Workspaces[0].Squad
	var review SquadStage
	for _, stage := range s.Stages {
		if stage.Column == "Review" {
			review = stage
		}
	}
	if s.Limits.HumanEscalationSeconds != 120 || review.Reviewers != "codeowners" || len(review.Escalation) != 1 {
		t.Fatalf("squad = %+v", s)
	}

	badEscalation := squad(`limits:
  human_timeout_seconds: 120
  human_escalation_seconds: 60
`)
	root = writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": valid, "ws/squad.yaml": badEscalation}))
	if _, err := Load(root, LoadOptions{}); err == nil || !strings.Contains(err.Error(), "human_escalation_seconds") {
		t.Fatalf("bad escalation error = %v, want finding", err)
	}

	badReviewer := squad(`    reviewers: bots
`)
	root = writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": valid, "ws/squad.yaml": badReviewer}))
	if _, err := Load(root, LoadOptions{}); err == nil || !strings.Contains(err.Error(), "reviewers") {
		t.Fatalf("bad reviewer source error = %v, want finding", err)
	}

	badPaths := squad(`    reviewer_paths: ["src/**"]
`)
	root = writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": valid, "ws/squad.yaml": badPaths}))
	if _, err := Load(root, LoadOptions{}); err == nil || !strings.Contains(err.Error(), "reviewer_paths") {
		t.Fatalf("reviewer paths without codeowners error = %v, want finding", err)
	}
}
