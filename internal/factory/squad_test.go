package factory

import (
	"context"
	"errors"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"
)

const validSquad = `leader: coder
members:
  - role: writer
    agent: coder
stages:
  - column: intake
    action: leader
    priority: 10
  - column: development
    action: agent
    role: writer
    priority: 20
  - column: qa
    action: agent
    role: writer
    priority: 20
    on_failure: development
  - column: review
    action: human
    approvers:
      - alice
    priority: 20
  - column: done
    action: none
    priority: 30
limits:
  max_concurrency: 2
  max_children: 4
  max_depth: 1
  budget_usd: 5
  human_timeout_seconds: 3600
`

func squadFiles(squad string) map[string]string {
	files := baseFiles()
	files["ws/squad.yaml"] = squad
	return files
}

func TestLoadSquadResolves(t *testing.T) {
	root := writeTree(t, squadFiles(validSquad))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	squad := tree.Workspaces[0].Squad
	if squad == nil {
		t.Fatal("workspace has no squad")
	}
	if squad.Leader != "coder" {
		t.Fatalf("leader = %q, want coder", squad.Leader)
	}
	if len(squad.Members) != 1 || squad.Members[0] != (SquadMember{Role: "writer", Agent: "coder"}) {
		t.Fatalf("members = %+v, want writer -> coder", squad.Members)
	}
	if len(squad.Stages) != 5 {
		t.Fatalf("stages = %+v, want five", squad.Stages)
	}
	// Stages sort by column then priority, so two loaders of the same file
	// produce one digest regardless of the order a person wrote.
	columns := make([]string, 0, len(squad.Stages))
	for _, stage := range squad.Stages {
		columns = append(columns, stage.Column)
	}
	want := []string{"development", "done", "intake", "qa", "review"}
	if strings.Join(columns, ",") != strings.Join(want, ",") {
		t.Fatalf("stage order = %v, want %v", columns, want)
	}
	qa := squad.Stages[3]
	if qa.OnFailure != "development" {
		t.Fatalf("qa.on_failure = %q, want development", qa.OnFailure)
	}
	review := squad.Stages[4]
	if review.Action != SquadActionHuman || len(review.Approvers) != 1 || review.Approvers[0] != "alice" {
		t.Fatalf("review stage = %+v, want a human stage for alice", review)
	}
	if squad.Limits.MaxDepth != 1 || squad.Limits.BudgetUSD != 5 {
		t.Fatalf("limits = %+v, want the file's values", squad.Limits)
	}
	// Children are opt-in: a squad that says nothing keeps them off.
	if squad.ChildrenEnabled() {
		t.Fatalf("children = %+v, want them off when the file does not ask", squad.Children)
	}
}

// children.enabled is the switch that lets a leader plan become cards and runs.
func TestLoadSquadChildrenAreOptIn(t *testing.T) {
	withChildren := validSquad + "children:\n  enabled: true\n"
	root := writeTree(t, squadFiles(withChildren))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if !tree.Workspaces[0].Squad.ChildrenEnabled() {
		t.Fatal("ChildrenEnabled() = false, want true for a squad that asks")
	}
	// An explicit false is the same as saying nothing, and adds nothing to the
	// snapshot's JSON, so a published digest does not move for it.
	explicit := validSquad + "children:\n  enabled: false\n"
	root = writeTree(t, squadFiles(explicit))
	tree, err = Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if tree.Workspaces[0].Squad.Children != nil {
		t.Fatalf("children = %+v, want nil when the file disables them", tree.Workspaces[0].Squad.Children)
	}
}

func TestLoadSquadRejections(t *testing.T) {
	replace := func(old, new string) string {
		return strings.Replace(validSquad, old, new, 1)
	}
	tests := []struct {
		name      string
		squad     string
		wantField string
		wantText  []string
	}{
		{
			name:      "missing leader",
			squad:     replace("leader: coder\n", ""),
			wantField: "leader",
			wantText:  []string{"is required"},
		},
		{
			name:      "leader is not an agent",
			squad:     replace("leader: coder", "leader: ghost"),
			wantField: "leader",
			wantText:  []string{"ghost", "not defined"},
		},
		{
			name:      "member names an unknown agent",
			squad:     replace("agent: coder", "agent: ghost"),
			wantField: "members[0].agent",
			wantText:  []string{"ghost"},
		},
		{
			name: "member role declared twice",
			squad: replace(`  - role: writer
    agent: coder`, `  - role: writer
    agent: coder
  - role: writer
    agent: coder`),
			wantField: "members[1].role",
			wantText:  []string{"twice"},
		},
		{
			name: "agent stage without a role",
			squad: replace(`  - column: development
    action: agent
    role: writer`, `  - column: development
    action: agent`),
			wantField: "stages[1].role",
			wantText:  []string{"required"},
		},
		{
			name: "agent stage with an undeclared role",
			squad: replace(`  - column: development
    action: agent
    role: writer`, `  - column: development
    action: agent
    role: ghost`),
			wantField: "stages[1].role",
			wantText:  []string{"ghost"},
		},
		{
			name:      "unknown action",
			squad:     replace("action: leader", "action: deploy"),
			wantField: "stages[0].action",
			wantText:  []string{"deploy"},
		},
		{
			name: "same column at the same priority",
			squad: replace(`  - column: done`, `  - column: development
    action: none
    priority: 20
  - column: done`),
			wantField: "stages[4].priority",
			wantText:  []string{"already has a stage"},
		},
		{
			name:      "on_failure names no configured column",
			squad:     replace("on_failure: development", "on_failure: staging"),
			wantField: "stages[2].on_failure",
			wantText:  []string{"staging"},
		},
		{
			name: "on_failure cycle",
			squad: replace(`  - column: development
    action: agent
    role: writer
    priority: 20`, `  - column: development
    action: agent
    role: writer
    priority: 20
    on_failure: qa`),
			wantField: "stages.on_failure",
			wantText:  []string{"cycle"},
		},
		{
			name: "on_failure names its own column",
			squad: replace(`  - column: development
    action: agent
    role: writer
    priority: 20`, `  - column: development
    action: agent
    role: writer
    priority: 20
    on_failure: development`),
			wantField: "stages[1].on_failure",
			wantText:  []string{"own column"},
		},
		{
			name:      "on_failure names a human stage",
			squad:     replace("on_failure: development", "on_failure: review"),
			wantField: "stages[2].on_failure",
			wantText:  []string{"does not start work"},
		},
		{
			name:      "on_failure on a human stage",
			squad:     replace("    approvers:\n      - alice\n", "    approvers:\n      - alice\n    on_failure: development\n"),
			wantField: "stages[3].on_failure",
			wantText:  []string{"only for an agent or leader stage"},
		},
		{
			name:      "negative limit",
			squad:     replace("max_depth: 1", "max_depth: -1"),
			wantField: "limits.max_depth",
			wantText:  []string{"positive"},
		},
		{
			name:      "attempt cap past the ceiling",
			squad:     validSquad + "  max_attempts: 9\n",
			wantField: "limits.max_attempts",
			wantText:  []string{"at most 8"},
		},
		{
			name:      "negative attempt cap",
			squad:     validSquad + "  max_attempts: -1\n",
			wantField: "limits.max_attempts",
			wantText:  []string{"zero or positive"},
		},
		{
			name:      "unknown key",
			squad:     validSquad + "squad: true\n",
			wantField: "squad",
			wantText:  []string{"not found"},
		},
		{
			name:      "no stages",
			squad:     "leader: coder\n",
			wantField: "stages",
			wantText:  []string{"no stages"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := writeTree(t, squadFiles(tt.squad))
			_, err := Load(root, LoadOptions{})
			if err == nil {
				t.Fatal("Load() succeeded, want an error")
			}
			var matched *FieldError
			for _, finding := range flattenErrors(t, err) {
				var fieldErr *FieldError
				if errors.As(finding, &fieldErr) &&
					strings.HasSuffix(fieldErr.File, "ws/squad.yaml") &&
					fieldErr.Field == tt.wantField {
					matched = fieldErr
					break
				}
			}
			if matched == nil {
				t.Fatalf("no finding for field %q in:\n%v", tt.wantField, err)
			}
			for _, want := range tt.wantText {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error does not mention %q:\n%v", want, err)
				}
			}
		})
	}
}

// The rework cap is defaulted and ceilinged, so a squad that says nothing and a
// squad that asks for too much are both bounded.
func TestMaxAttemptsDefaultAndCeiling(t *testing.T) {
	cases := []struct {
		declared int
		want     int
	}{
		{declared: 0, want: MaxAttemptsDefault},
		{declared: 1, want: 1},
		{declared: 5, want: 5},
		{declared: MaxAttemptsCeiling, want: MaxAttemptsCeiling},
		{declared: MaxAttemptsCeiling + 1, want: MaxAttemptsCeiling},
	}
	for _, test := range cases {
		if got := (SquadLimits{MaxAttempts: test.declared}).AttemptCap(); got != test.want {
			t.Fatalf("AttemptCap(%d) = %d, want %d", test.declared, got, test.want)
		}
	}
	if MaxAttemptsDefault > MaxAttemptsCeiling {
		t.Fatalf("default %d is above the ceiling %d", MaxAttemptsDefault, MaxAttemptsCeiling)
	}
}

// Each of these is a squad an author can write and the loader must refuse, with
// the file and field it names.
func TestSquadRefusesOnFailureToANonWorkingStage(t *testing.T) {
	// A gate has no run to fail, so an edge into it parks the card with nothing
	// to pick it up.
	squad := strings.Replace(validSquad, "on_failure: development", "on_failure: review", 1)
	root := writeTree(t, squadFiles(squad))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() accepted an on_failure edge into a human stage")
	}
	if !strings.Contains(err.Error(), "stages[2].on_failure") || !strings.Contains(err.Error(), "does not start work") {
		t.Fatalf("error does not name the edge into a non-working stage:\n%v", err)
	}
}

func TestSquadRefusesOnFailureOnAHumanStage(t *testing.T) {
	squad := strings.Replace(validSquad,
		"    approvers:\n      - alice\n",
		"    approvers:\n      - alice\n    on_failure: development\n", 1)
	root := writeTree(t, squadFiles(squad))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() accepted an on_failure on a human stage")
	}
	if !strings.Contains(err.Error(), "stages[3].on_failure") ||
		!strings.Contains(err.Error(), "only for an agent or leader stage") {
		t.Fatalf("error does not name the gate's edge:\n%v", err)
	}
}

func TestSquadRefusesASelfFailureEdge(t *testing.T) {
	squad := strings.Replace(validSquad, `  - column: qa
    action: agent
    role: writer
    priority: 20
    on_failure: development`, `  - column: qa
    action: agent
    role: writer
    priority: 20
    on_failure: qa`, 1)
	root := writeTree(t, squadFiles(squad))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() accepted a stage that fails into its own column")
	}
	if !strings.Contains(err.Error(), "stages[2].on_failure") || !strings.Contains(err.Error(), "own column") {
		t.Fatalf("error does not name the self edge:\n%v", err)
	}
}

// A column name is part of every per-attempt key, so a name that contains the
// separator is refused when the file is published rather than misread when the
// card reworks.
func TestSquadRefusesAColumnWithTheAttemptSeparator(t *testing.T) {
	squad := strings.Replace(validSquad, `  - column: qa
    action: agent
    role: writer
    priority: 20
    on_failure: development`, `  - column: qa/2
    action: agent
    role: writer
    priority: 20
    on_failure: development`, 1)
	root := writeTree(t, squadFiles(squad))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() accepted a column that contains the attempt separator")
	}
	if !strings.Contains(err.Error(), "stages[2].column") ||
		!strings.Contains(err.Error(), "must not contain") {
		t.Fatalf("error does not name the column and the rule:\n%v", err)
	}
}

// The same approver twice is one approver: the file said the same thing twice.
func TestSquadRefusesAnApproverRepeatedWithoutCase(t *testing.T) {
	squad := strings.Replace(validSquad,
		"    approvers:\n      - alice\n",
		"    approvers:\n      - alice\n      - Alice\n", 1)
	root := writeTree(t, squadFiles(squad))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() accepted the same approver twice")
	}
	if !strings.Contains(err.Error(), "approvers[1]") ||
		!strings.Contains(err.Error(), "repeats") {
		t.Fatalf("error does not name the repeated approver:\n%v", err)
	}
}

// A list of names that differ is kept as it is, in the order the file gave.
func TestSquadKeepsDistinctApprovers(t *testing.T) {
	squad := strings.Replace(validSquad,
		"    approvers:\n      - alice\n",
		"    approvers:\n      - alice\n      - bob\n", 1)
	root := writeTree(t, squadFiles(squad))
	loaded, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() refused two distinct approvers: %v", err)
	}
	if len(loaded.Workspaces) != 1 {
		t.Fatalf("workspaces = %d, want the fixture's one", len(loaded.Workspaces))
	}
	var approvers []string
	for _, stage := range loaded.Workspaces[0].Squad.Stages {
		if stage.Column == "review" {
			approvers = stage.Approvers
		}
	}
	if len(approvers) != 2 || approvers[0] != "alice" || approvers[1] != "bob" {
		t.Fatalf("approvers = %v, want both names in order", approvers)
	}
}

func TestSquadRefusesApproversOnANonHumanStage(t *testing.T) {
	squad := strings.Replace(validSquad, `  - column: development
    action: agent
    role: writer
    priority: 20`, `  - column: development
    action: agent
    role: writer
    priority: 20
    approvers:
      - alice`, 1)
	root := writeTree(t, squadFiles(squad))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() accepted an approvers list on an agent stage")
	}
	if !strings.Contains(err.Error(), "stages[1].approvers") ||
		!strings.Contains(err.Error(), "only for a human stage") {
		t.Fatalf("error does not name the ignored approvers list:\n%v", err)
	}
}

// A squad may lower the cap, and the loaded value is what the card reads.
func TestALowerAttemptCapResolves(t *testing.T) {
	root := writeTree(t, squadFiles(validSquad+"  max_attempts: 2\n"))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	squad := tree.Workspaces[0].Squad
	if squad == nil || squad.Limits.MaxAttempts != 2 {
		t.Fatalf("limits = %+v, want max_attempts 2", squad.Limits)
	}
	if got := squad.Limits.AttemptCap(); got != 2 {
		t.Fatalf("AttemptCap() = %d, want the declared 2", got)
	}
}

// A squad is part of the configuration version: adding one, or editing one,
// must reach the next card. Two workspaces with byte-identical squad content
// still version separately, because the digest covers the workspace name.
func TestSquadSeparatesVersions(t *testing.T) {
	without, err := BuildSnapshot(Workspace{Name: "ws", Settings: Settings{Runtime: "stub-shell", Model: "deepseek-chat"}})
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	squad := &Squad{
		Leader:  "coder",
		Members: []SquadMember{{Role: "writer", Agent: "coder"}},
		Stages:  []SquadStage{{Column: "intake", Action: SquadActionLeader, Priority: 10}},
	}
	with, err := BuildSnapshot(Workspace{
		Name:     "ws",
		Settings: Settings{Runtime: "stub-shell", Model: "deepseek-chat"},
		Squad:    squad,
	})
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	if without.Version == with.Version {
		t.Fatal("a workspace with a squad has the same version as one without it")
	}

	// Same content, different workspace name: still two versions, so two
	// workspaces with identical squads cannot be confused for one another.
	other, err := BuildSnapshot(Workspace{
		Name:     "ws-other",
		Settings: Settings{Runtime: "stub-shell", Model: "deepseek-chat"},
		Squad:    squad,
	})
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	if other.Version == with.Version {
		t.Fatal("two workspaces with identical squad content share a version")
	}

	// Editing the squad alone is a new version.
	edited := *squad
	edited.Stages = []SquadStage{{Column: "intake", Action: SquadActionNone, Priority: 10}}
	changed, err := BuildSnapshot(Workspace{
		Name:     "ws",
		Settings: Settings{Runtime: "stub-shell", Model: "deepseek-chat"},
		Squad:    &edited,
	})
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	if changed.Version == with.Version {
		t.Fatal("editing the squad left the version unchanged")
	}
}

// The squad travels in the snapshot ConfigMap, so a reader can act on the
// version a card pinned without a second lookup.
func TestReaderCurrentReadsSquad(t *testing.T) {
	client := fake.NewSimpleClientset()
	tree, err := Load(writeTree(t, squadFiles(validSquad)), LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	syncer := Syncer{Client: client, Namespace: testNamespace}
	if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}

	reader := Reader{Client: client, Namespace: testNamespace}
	snapshot, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatalf("Current() unexpected error: %v", err)
	}
	if snapshot.Squad == nil {
		t.Fatal("snapshot has no squad")
	}
	if snapshot.Squad.Leader != "coder" || len(snapshot.Squad.Stages) != 5 {
		t.Fatalf("squad = %+v, want the published policy", snapshot.Squad)
	}
	if snapshot.Squad.Stages[3].OnFailure != "development" {
		t.Fatalf("qa.on_failure = %q, want development", snapshot.Squad.Stages[3].OnFailure)
	}
}

// A snapshot written before squads existed carries no squad key. It must read
// back as a workspace with no column action instead of failing every create.
func TestReaderCurrentWithoutSquad(t *testing.T) {
	client := fake.NewSimpleClientset()
	tree := loadedTree(t)
	syncer := Syncer{Client: client, Namespace: testNamespace}
	if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}
	reader := Reader{Client: client, Namespace: testNamespace}
	snapshot, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatalf("Current() unexpected error: %v", err)
	}
	if snapshot.Squad != nil {
		t.Fatalf("squad = %+v, want nil", snapshot.Squad)
	}
}
