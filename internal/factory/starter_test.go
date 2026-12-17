package factory

import (
	"path/filepath"
	"testing"
)

// The starter workspace in examples/workspace is copyable onboarding config.
// The loader proves its shapes; this test pins the safety properties a team
// relies on so an edit cannot silently remove the verify cap, a budget bound,
// the approval-off default, or the retry route through Verify.
func TestStarterWorkspaceIsSafeAndComplete(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", "examples"))
	if err != nil {
		t.Fatalf("resolve examples path: %v", err)
	}
	catalog, err := filepath.Abs(filepath.Join("..", "..", "factory", "catalog.yaml"))
	if err != nil {
		t.Fatalf("resolve catalog path: %v", err)
	}
	tree, err := Load(root, LoadOptions{CatalogPath: catalog})
	if err != nil {
		t.Fatalf("Load(examples) unexpected error: %v", err)
	}
	if len(tree.Workspaces) != 1 {
		t.Fatalf("workspaces = %d, want the single starter workspace", len(tree.Workspaces))
	}
	workspace := tree.Workspaces[0]
	if workspace.Name != "workspace" {
		t.Fatalf("workspace name = %q, want %q for the examples/workspace folder", workspace.Name, "workspace")
	}

	settings := workspace.Settings
	if settings.Runtime != "coding" || settings.Model != "deepseek-flash" {
		t.Fatalf("defaults = %q/%q, want coding/deepseek-flash", settings.Runtime, settings.Model)
	}
	if settings.Board == nil {
		t.Fatal("starter workspace has no board mapping; onboarding needs the shape")
	}
	if settings.Board.Provider != "github" || settings.Board.ProjectNumber == "" ||
		settings.Board.SuccessColumn != "Review" || settings.Board.FailureColumn != "Blocked" {
		t.Fatalf("board = %+v, want github with a quoted project number and Review/Blocked columns", settings.Board)
	}
	policy := settings.Policy
	if policy == nil || policy.Timeout == nil || policy.BudgetUSD == nil || policy.Approval == nil {
		t.Fatalf("policy = %+v, want timeout, budget and approval blocks", policy)
	}
	if policy.Timeout.DefaultSeconds == nil || *policy.Timeout.DefaultSeconds != 900 ||
		policy.Timeout.MaxSeconds == nil || *policy.Timeout.MaxSeconds != 1200 {
		t.Fatalf("policy timeout = %+v, want 900/1200 within the verify cap", policy.Timeout)
	}
	if policy.BudgetUSD.Default == nil || *policy.BudgetUSD.Default != 5 ||
		policy.BudgetUSD.Max == nil || *policy.BudgetUSD.Max != 20 {
		t.Fatalf("policy budget = %+v, want 5/20", policy.BudgetUSD)
	}
	if policy.Approval.Required == nil || *policy.Approval.Required {
		t.Fatalf("policy approval = %+v, want required: false so onboarding cannot deadlock", policy.Approval)
	}
	if policy.Approval.TimeoutSeconds != nil {
		t.Fatalf("policy approval timeout = %d, want none while approval is off", *policy.Approval.TimeoutSeconds)
	}

	agents := make(map[string]Agent, len(workspace.Agents))
	for _, agent := range workspace.Agents {
		agents[agent.Name] = agent
	}
	if len(agents) != 2 {
		t.Fatalf("agents = %v, want implementation and verifier", agents)
	}
	if agent, ok := agents["implementation"]; !ok || !agent.Coding() {
		t.Fatalf("implementation agent = %+v, want a coding bundle agent", agent)
	}
	if agent, ok := agents["verifier"]; !ok || !agent.Verify() {
		t.Fatalf("verifier agent = %+v, want a verify bundle agent", agent)
	}

	squad := workspace.Squad
	if squad == nil {
		t.Fatal("starter workspace has no squad.yaml; onboarding needs the routing")
	}
	if squad.Limits.MaxAttempts != 3 {
		t.Fatalf("max_attempts = %d, want 3", squad.Limits.MaxAttempts)
	}
	stages := make(map[string]SquadStage, len(squad.Stages))
	for _, stage := range squad.Stages {
		stages[stage.Column] = stage
	}
	for _, want := range []struct {
		column, action, role, onSuccess, onFailure string
	}{
		{"Todo", SquadActionAgent, "implementation", "Verify", "Blocked"},
		{"Verify", SquadActionVerify, "verifier", "Review", ""},
		{"Blocked", SquadActionAgent, "implementation", "Verify", ""},
		{"Review", SquadActionHuman, "", "", ""},
	} {
		stage, ok := stages[want.column]
		if !ok {
			t.Fatalf("squad has no stage %q", want.column)
		}
		if stage.Action != want.action || stage.Role != want.role ||
			stage.OnSuccess != want.onSuccess || stage.OnFailure != want.onFailure {
			t.Fatalf("stage %q = %+v, want action %q role %q success %q failure %q",
				want.column, stage, want.action, want.role, want.onSuccess, want.onFailure)
		}
	}
	review := stages["Review"]
	if len(review.Approvers) != 1 || review.Approvers[0] != "replace-with-reviewer" {
		t.Fatalf("Review approvers = %v, want the placeholder reviewer login", review.Approvers)
	}
	reviewerInMembers := false
	if workspace.Members != nil {
		for _, member := range workspace.Members.Members {
			if contains(member.GitHubLogins, review.Approvers[0]) {
				reviewerInMembers = true
			}
		}
	}
	if !reviewerInMembers {
		t.Fatal("the Review approver placeholder is not a login in members.yaml")
	}
}
