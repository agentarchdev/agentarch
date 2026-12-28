package factory

import (
	"context"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"
)

const validWorkflow = `name: security-review
description: Security review of the linked pull request head.
agents:
  - verifier
limits:
  timeout_seconds: 900
  budget_usd: 0.50
outputs:
  card_comment: true
  pr_comment: true
  gate_evidence: true
`

func workflowFiles(name, content string) map[string]string {
	files := checksFiles("")
	files["ws/workflows/"+name] = content
	return files
}

func TestLoadWorkflowResolvesAndPinsInSnapshot(t *testing.T) {
	root := writeTree(t, workflowFiles("security-review.yaml", validWorkflow))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	workflow, ok := tree.Workspaces[0].Workflows["security-review"]
	if !ok {
		t.Fatalf("workflows = %+v, want security-review", tree.Workspaces[0].Workflows)
	}
	if len(workflow.Agents) != 1 || workflow.Agents[0] != "verifier" {
		t.Fatalf("agents = %v, want verifier", workflow.Agents)
	}
	if workflow.Limits.TimeoutSeconds != 900 || workflow.Limits.BudgetUSD != 0.50 {
		t.Fatalf("limits = %+v, want 900s/$0.50", workflow.Limits)
	}
	if !workflow.Outputs.CardComment || !workflow.Outputs.PRComment || !workflow.Outputs.GateEvidence {
		t.Fatalf("outputs = %+v, want all enabled", workflow.Outputs)
	}

	snapshot, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	if snapshot.Workflows["security-review"].Name != "security-review" {
		t.Fatalf("snapshot workflows = %+v, want the definition", snapshot.Workflows)
	}
	data, err := snapshot.data()
	if err != nil {
		t.Fatalf("data() unexpected error: %v", err)
	}
	if !strings.Contains(data[DataWorkflows], `"security-review"`) {
		t.Fatalf("data[%s] = %q, want the workflow", DataWorkflows, data[DataWorkflows])
	}

	// Publishing and reading back keeps the definitions and the version.
	client := fake.NewSimpleClientset()
	syncer := Syncer{Client: client, Namespace: testNamespace}
	if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}
	reader := Reader{Client: client, Namespace: testNamespace}
	current, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatalf("Current() unexpected error: %v", err)
	}
	if current.Version != snapshot.Version {
		t.Fatalf("read version = %q, want %q", current.Version, snapshot.Version)
	}
	read, ok := current.Workflows["security-review"]
	if !ok || len(read.Agents) != 1 || read.Agents[0] != "verifier" {
		t.Fatalf("read workflows = %+v, want security-review -> verifier", current.Workflows)
	}
	if read.Limits.TimeoutSeconds != 900 || read.Limits.BudgetUSD != 0.50 {
		t.Fatalf("read limits = %+v, want the published values", read.Limits)
	}
}

// A tree with no workflows keeps the digest it had before workflows existed.
func TestWorkflowAbsenceKeepsSnapshotDigest(t *testing.T) {
	root := writeTree(t, checksFiles(""))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	plain, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatal(err)
	}
	if plain.Workflows != nil {
		t.Fatalf("workflows = %+v, want nil when absent", plain.Workflows)
	}
	without, err := plain.data()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := without[DataWorkflows]; exists {
		t.Fatalf("snapshot carries %q with no workflows", DataWorkflows)
	}

	// Adding, then changing, a definition changes the version; reloading the
	// same tree gives the same version.
	withRoot := writeTree(t, workflowFiles("security-review.yaml", validWorkflow))
	withTree, err := Load(withRoot, LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	first, err := BuildSnapshot(withTree.Workspaces[0])
	if err != nil {
		t.Fatal(err)
	}
	if first.Version == plain.Version {
		t.Fatal("adding a workflow did not change the snapshot digest")
	}
	againTree, err := Load(writeTree(t, workflowFiles("security-review.yaml", validWorkflow)), LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	again, err := BuildSnapshot(againTree.Workspaces[0])
	if err != nil {
		t.Fatal(err)
	}
	if first.Version != again.Version {
		t.Fatalf("same workflow tree gave two digests: %q vs %q", first.Version, again.Version)
	}
	changed := strings.Replace(validWorkflow, "timeout_seconds: 900", "timeout_seconds: 1800", 1)
	changedTree, err := Load(writeTree(t, workflowFiles("security-review.yaml", changed)), LoadOptions{})
	if err != nil {
		t.Fatalf("Load(changed) unexpected error: %v", err)
	}
	second, err := BuildSnapshot(changedTree.Workspaces[0])
	if err != nil {
		t.Fatal(err)
	}
	if first.Version == second.Version {
		t.Fatal("changing a workflow did not change the snapshot digest")
	}
}

func TestWorkflowValidationFindings(t *testing.T) {
	tests := []struct {
		name  string
		file  string
		yaml  string
		field string
		want  string
	}{
		{
			name:  "unknown key",
			file:  "security-review.yaml",
			yaml:  validWorkflow + "extra: true\n",
			field: "extra",
			want:  "not found",
		},
		{
			name:  "name must match file",
			file:  "security-review.yaml",
			yaml:  strings.Replace(validWorkflow, "name: security-review", "name: other-workflow", 1),
			field: "name",
			want:  "must match the file name",
		},
		{
			name:  "missing name",
			file:  "security-review.yaml",
			yaml:  strings.Replace(validWorkflow, "name: security-review\n", "", 1),
			field: "name",
			want:  "is required",
		},
		{
			name:  "no agents",
			file:  "security-review.yaml",
			yaml:  strings.Replace(validWorkflow, "agents:\n  - verifier\n", "agents: []\n", 1),
			field: "agents",
			want:  "at least one verify agent",
		},
		{
			name:  "unknown agent",
			file:  "security-review.yaml",
			yaml:  strings.Replace(validWorkflow, "  - verifier", "  - ghost", 1),
			field: "agents[0]",
			want:  "unknown agent",
		},
		{
			name:  "coding agent refused",
			file:  "security-review.yaml",
			yaml:  strings.Replace(validWorkflow, "  - verifier", "  - coder", 1),
			field: "agents[0]",
			want:  "read-only and binds a verify agent",
		},
		{
			name:  "duplicate agent",
			file:  "security-review.yaml",
			yaml:  strings.Replace(validWorkflow, "  - verifier", "  - verifier\n  - verifier", 1),
			field: "agents[1]",
			want:  "repeats agent",
		},
		{
			name:  "too many agents",
			file:  "security-review.yaml",
			yaml:  strings.Replace(validWorkflow, "  - verifier", "  - a\n  - b\n  - c\n  - d\n  - e", 1),
			field: "agents",
			want:  "at most 4",
		},
		{
			name:  "zero timeout",
			file:  "security-review.yaml",
			yaml:  strings.Replace(validWorkflow, "timeout_seconds: 900", "timeout_seconds: 0", 1),
			field: "limits.timeout_seconds",
			want:  "positive",
		},
		{
			name:  "timeout over platform ceiling",
			file:  "security-review.yaml",
			yaml:  strings.Replace(validWorkflow, "timeout_seconds: 900", "timeout_seconds: 86401", 1),
			field: "limits.timeout_seconds",
			want:  "platform ceiling",
		},
		{
			name:  "non-positive budget",
			file:  "security-review.yaml",
			yaml:  strings.Replace(validWorkflow, "budget_usd: 0.50", "budget_usd: 0", 1),
			field: "limits.budget_usd",
			want:  "positive dollar amount",
		},
		{
			name:  "budget over platform ceiling",
			file:  "security-review.yaml",
			yaml:  strings.Replace(validWorkflow, "budget_usd: 0.50", "budget_usd: 51", 1),
			field: "limits.budget_usd",
			want:  "platform ceiling",
		},
		{
			name: "no outputs",
			file: "security-review.yaml",
			yaml: strings.Replace(validWorkflow,
				"  card_comment: true\n  pr_comment: true\n  gate_evidence: true\n",
				"  card_comment: false\n", 1),
			field: "outputs",
			want:  "at least one of",
		},
		{
			name: "description too long",
			file: "security-review.yaml",
			yaml: strings.Replace(validWorkflow,
				"description: Security review of the linked pull request head.",
				"description: "+strings.Repeat("x", MaxWorkflowDescriptionBytes+1), 1),
			field: "description",
			want:  "at most",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := writeTree(t, workflowFiles(tc.file, tc.yaml))
			_, err := Load(root, LoadOptions{})
			if err == nil {
				t.Fatal("Load() succeeded, want a validation error")
			}
			finding := findFieldError(t, err, "ws/workflows/"+tc.file, tc.field)
			if finding == nil {
				t.Fatalf("error = %v, want a finding for %s field %q", err, tc.file, tc.field)
			}
			if !strings.Contains(finding.Problem, tc.want) {
				t.Fatalf("finding = %+v, want problem containing %q", finding, tc.want)
			}
		})
	}
}

func TestWorkflowColumnTriggerRequiresSquadColumn(t *testing.T) {
	withTrigger := validWorkflow + "triggers:\n  - on: column\n    column: review\n"
	files := workflowFiles("security-review.yaml", withTrigger)
	files["ws/squad.yaml"] = validSquad
	tree, err := Load(writeTree(t, files), LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	triggers := tree.Workspaces[0].Workflows["security-review"].Triggers
	if len(triggers) != 1 || triggers[0].On != WorkflowTriggerColumn ||
		triggers[0].Column != "review" || triggers[0].Mode != WorkflowTriggerModeAdvisory {
		t.Fatalf("triggers = %+v, want advisory review trigger", triggers)
	}
	withoutMode := validWorkflow + "triggers:\n  - on: column\n    column: review\n    mode: advisory\n"
	if _, err := Load(writeTree(t, workflowFiles("security-review.yaml", withoutMode)), LoadOptions{}); err == nil ||
		!strings.Contains(err.Error(), "not a configured squad stage") {
		t.Fatalf("error = %v, want squad column error without a squad", err)
	}

	tests := []struct {
		name  string
		yaml  string
		field string
		want  string
	}{
		{
			name:  "unknown column",
			yaml:  validWorkflow + "triggers:\n  - on: column\n    column: nope\n",
			field: "triggers[0].column",
			want:  "not a configured squad stage",
		},
		{
			name:  "wrong event",
			yaml:  validWorkflow + "triggers:\n  - on: webhook\n    column: review\n",
			field: "triggers[0].on",
			want:  "must be",
		},
		{
			name:  "wrong mode",
			yaml:  validWorkflow + "triggers:\n  - on: column\n    column: review\n    mode: blocking\n",
			field: "triggers[0].mode",
			want:  "must be \"advisory\"",
		},
		{
			name:  "duplicate column",
			yaml:  validWorkflow + "triggers:\n  - on: column\n    column: review\n  - on: column\n    column: review\n",
			field: "triggers[1].column",
			want:  "repeats column",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			files := workflowFiles("security-review.yaml", tc.yaml)
			files["ws/squad.yaml"] = validSquad
			_, err := Load(writeTree(t, files), LoadOptions{})
			finding := findFieldError(t, err, "ws/workflows/security-review.yaml", tc.field)
			if finding == nil || !strings.Contains(finding.Problem, tc.want) {
				t.Fatalf("error = %v, want field %q containing %q", err, tc.field, tc.want)
			}
		})
	}
}

func TestLoadRejectsDuplicateWorkflowDefinitionAndNonYAML(t *testing.T) {
	files := workflowFiles("security-review.yaml", validWorkflow)
	// .yaml and .yml share a base name, so both match the workflow name and
	// the second is a duplicate.
	files["ws/workflows/security-review.yml"] = validWorkflow
	root := writeTree(t, files)
	if _, err := Load(root, LoadOptions{}); err == nil || !strings.Contains(err.Error(), "is also defined in") {
		t.Fatalf("error = %v, want duplicate workflow name error", err)
	}

	root = writeTree(t, workflowFiles("notes.txt", "scratch\n"))
	_, err := Load(root, LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "must be a YAML workflow file") {
		t.Fatalf("error = %v, want non-YAML workflow error", err)
	}

	root = writeTree(t, workflowFiles("nested/security-review.yaml", validWorkflow))
	_, err = Load(root, LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "found a directory") {
		t.Fatalf("error = %v, want directory error", err)
	}
}

func TestWorkflowStageValidation(t *testing.T) {
	valid := strings.Replace(validSquad, "  - column: done\n    action: none\n    priority: 30\n",
		"  - column: security\n    action: workflow\n    workflow: security-review\n    priority: 22\n    on_success: review\n    on_failure: development\n"+
			"  - column: audit\n    action: workflow\n    workflows: [security-review]\n    priority: 24\n"+
			"  - column: done\n    action: none\n    priority: 30\n", 1)
	if valid == validSquad {
		t.Fatal("failed to build workflow squad fixture")
	}
	files := workflowFiles("security-review.yaml", validWorkflow)
	files["ws/squad.yaml"] = valid
	tree, err := Load(writeTree(t, files), LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	var security, audit *SquadStage
	for i := range tree.Workspaces[0].Squad.Stages {
		stage := &tree.Workspaces[0].Squad.Stages[i]
		switch stage.Column {
		case "security":
			security = stage
		case "audit":
			audit = stage
		}
	}
	if security == nil || security.Action != SquadActionWorkflow || security.Workflow != "security-review" ||
		len(security.Workflows) != 0 || security.OnSuccess != "review" || security.OnFailure != "development" {
		t.Fatalf("security stage = %+v", security)
	}
	if audit == nil || len(audit.Workflows) != 1 || audit.Workflows[0] != "security-review" {
		t.Fatalf("audit stage = %+v", audit)
	}

	base := "  - column: security\n    action: workflow\n"
	replaceDone := func(stage string) string {
		return strings.Replace(validSquad, "  - column: done\n    action: none\n    priority: 30\n", stage, 1)
	}
	cases := []struct {
		name  string
		stage string
		field string
		want  string
	}{
		{
			name:  "missing workflow name",
			stage: "  - column: security\n    action: workflow\n    priority: 22\n",
			field: "stages[4].workflow",
			want:  "is required for a workflow stage",
		},
		{
			name:  "unknown workflow name",
			stage: base + "    workflow: ghost\n    priority: 22\n",
			field: "stages[4].workflow",
			want:  "is not defined",
		},
		{
			name:  "role refused on workflow stage",
			stage: base + "    workflow: security-review\n    role: writer\n    priority: 22\n",
			field: "stages[4].role",
			want:  "takes no role",
		},
		{
			name:  "both single and list",
			stage: base + "    workflow: security-review\n    workflows: [security-review]\n    priority: 22\n",
			field: "stages[4].workflows",
			want:  "either workflow or workflows, not both",
		},
		{
			name:  "duplicate workflow in list",
			stage: base + "    workflows: [security-review, security-review]\n    priority: 22\n",
			field: "stages[4].workflows[1]",
			want:  "repeats workflow",
		},
		{
			name:  "workflow on non-workflow stage",
			stage: "  - column: done\n    action: none\n    workflow: security-review\n    priority: 30\n",
			field: "stages[4].workflow",
			want:  "is only for a workflow stage",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := workflowFiles("security-review.yaml", validWorkflow)
			files["ws/squad.yaml"] = replaceDone(tc.stage)
			_, err := Load(writeTree(t, files), LoadOptions{})
			finding := findFieldError(t, err, "ws/squad.yaml", tc.field)
			if finding == nil || !strings.Contains(finding.Problem, tc.want) {
				t.Fatalf("error = %v, want field %q containing %q", err, tc.field, tc.want)
			}
		})
	}
}

func TestWorkflowPullRequestTriggersValidate(t *testing.T) {
	yaml := validWorkflow + "triggers:\n  - on: pull_request\n    actions: [opened, synchronize]\n"
	files := workflowFiles("security-review.yaml", yaml)
	tree, err := Load(writeTree(t, files), LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	wf := tree.Workspaces[0].Workflows["security-review"]
	if !wf.TriggersPullRequest("opened") || !wf.TriggersPullRequest("SYNCHRONIZE") || wf.TriggersPullRequest("closed") {
		t.Fatalf("triggers = %+v, want opened/synchronize only", wf.Triggers)
	}
	defaults := validWorkflow + "triggers:\n  - on: pull_request\n"
	files = workflowFiles("security-review.yaml", defaults)
	tree, err = Load(writeTree(t, files), LoadOptions{})
	if err != nil {
		t.Fatalf("Load(default actions) unexpected error: %v", err)
	}
	wf = tree.Workspaces[0].Workflows["security-review"]
	if !wf.TriggersPullRequest("opened") || !wf.TriggersPullRequest("synchronize") || wf.TriggersPullRequest("reopened") {
		t.Fatalf("default triggers = %+v, want opened/synchronize", wf.Triggers)
	}

	cases := []struct {
		name  string
		yaml  string
		field string
		want  string
	}{
		{"column on pr trigger", validWorkflow + "triggers:\n  - on: pull_request\n    column: review\n", "triggers[0].column", "only for a column trigger"},
		{"actions on column trigger", validWorkflow + "triggers:\n  - on: column\n    column: review\n    actions: [opened]\n", "triggers[0].actions", "only for a pull_request trigger"},
		{"unknown action", validWorkflow + "triggers:\n  - on: pull_request\n    actions: [closed]\n", "triggers[0].actions[0]", "unknown pull_request action"},
		{"duplicate action", validWorkflow + "triggers:\n  - on: pull_request\n    actions: [opened, opened]\n", "triggers[0].actions[1]", "repeats pull_request action"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := workflowFiles("security-review.yaml", tc.yaml)
			files["ws/squad.yaml"] = validSquad
			_, err := Load(writeTree(t, files), LoadOptions{})
			finding := findFieldError(t, err, "ws/workflows/security-review.yaml", tc.field)
			if finding == nil || !strings.Contains(finding.Problem, tc.want) {
				t.Fatalf("error = %v, want field %q containing %q", err, tc.field, tc.want)
			}
		})
	}
}

func TestWorkflowManualTriggerValidates(t *testing.T) {
	files := workflowFiles("security-review.yaml", validWorkflow+"triggers:\n  - on: manual\n")
	tree, err := Load(writeTree(t, files), LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if !tree.Workspaces[0].Workflows["security-review"].TriggersManually() {
		t.Fatal("workflow manual trigger not recognized")
	}
	bad := workflowFiles("security-review.yaml", validWorkflow+"triggers:\n  - on: manual\n    column: review\n")
	files = bad
	files["ws/squad.yaml"] = validSquad
	_, err = Load(writeTree(t, files), LoadOptions{})
	finding := findFieldError(t, err, "ws/workflows/security-review.yaml", "triggers[0].column")
	if finding == nil || !strings.Contains(finding.Problem, "only for a column trigger") {
		t.Fatalf("error = %v, want column rejection", err)
	}
}

func TestWorkflowScheduleTriggerValidates(t *testing.T) {
	yaml := validWorkflow + "triggers:\n  - on: schedule\n    every: 24h\n    repository: Owner/Repo\n"
	files := workflowFiles("security-review.yaml", yaml)
	tree, err := Load(writeTree(t, files), LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	wf := tree.Workspaces[0].Workflows["security-review"]
	triggers := wf.ScheduleTriggers()
	if len(triggers) != 1 || triggers[0].Every != "24h" || triggers[0].Repository != "Owner/Repo" || triggers[0].Ref != "main" {
		t.Fatalf("schedule triggers = %+v", triggers)
	}
	for _, bad := range []string{
		validWorkflow + "triggers:\n  - on: schedule\n    repository: Owner/Repo\n",
		validWorkflow + "triggers:\n  - on: schedule\n    every: 30m\n    repository: Owner/Repo\n",
		validWorkflow + "triggers:\n  - on: schedule\n    every: 24h\n    repository: nope\n",
	} {
		files := workflowFiles("security-review.yaml", bad)
		if _, err := Load(writeTree(t, files), LoadOptions{}); err == nil {
			t.Fatalf("Load() accepted invalid schedule trigger: %s", bad)
		}
	}
}

func TestWorkflowRequestReworkOutputValidates(t *testing.T) {
	yaml := strings.Replace(validWorkflow,
		"  card_comment: true\n  pr_comment: true\n  gate_evidence: true\n",
		"  request_rework: true\n", 1)
	root := writeTree(t, workflowFiles("security-review.yaml", yaml))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if !tree.Workspaces[0].Workflows["security-review"].Outputs.RequestRework {
		t.Fatal("request_rework output not resolved")
	}
}
