package leaderturn

import (
	"strings"
	"testing"
)

func testPolicy() Policy {
	return Policy{
		Roster:  []Role{{Role: "writer", Agent: "coder"}, {Role: "reviewer", Agent: "reviewer"}},
		Columns: map[string]bool{"intake": true, "development": true, "review": true},
		Limits:  Limits{MaxChildren: 4, MaxDepth: 2, BudgetUSD: 1},
		Budget:  Budget{CapUSD: 1, RemainingUSD: 0.5},
	}
}

func validDecision() Decision {
	return Decision{
		Kind:   KindPlan,
		Reason: "the card asks for one change",
		Plan: &Plan{
			Summary: "one task, one reviewer",
			Tasks: []Task{
				{Key: "build", Title: "Build it", Role: "writer", Stage: "development",
					Acceptance: "the test passes", BudgetUSD: 0.2},
				{Key: "check", Title: "Check it", Role: "reviewer", DependsOn: []string{"build"}},
			},
		},
	}
}

func TestValidateAcceptsAPlan(t *testing.T) {
	plan, findings := Validate(validDecision(), testPolicy())
	if len(findings) != 0 {
		t.Fatalf("Validate() findings = %v, want none", findings)
	}
	if len(plan.Tasks) != 2 {
		t.Fatalf("plan tasks = %d, want 2", len(plan.Tasks))
	}
	// Depth comes from the graph, not from the model: "check" depends on
	// "build", so it sits one level down.
	if plan.Tasks[0].Key != "build" || plan.Tasks[0].Depth != 1 {
		t.Fatalf("first task = %+v, want build at depth 1", plan.Tasks[0])
	}
	if plan.Tasks[1].Key != "check" || plan.Tasks[1].Depth != 2 {
		t.Fatalf("second task = %+v, want check at depth 2", plan.Tasks[1])
	}
	for _, task := range plan.Tasks {
		if task.Status != StatusPlanned {
			t.Fatalf("task %q status = %q, want %q", task.Key, task.Status, StatusPlanned)
		}
	}
}

// The four invalid decisions the slice is judged on. Each is refused whole,
// with a finding a person can read, and nothing is applied.
func TestValidateRefusesAnUnknownRole(t *testing.T) {
	decision := validDecision()
	decision.Plan.Tasks[0].Role = "tester"
	plan, findings := Validate(decision, testPolicy())
	if len(findings) == 0 {
		t.Fatal("Validate() accepted a task naming a role the squad does not declare")
	}
	if !strings.Contains(strings.Join(findings, " "), "tester") {
		t.Fatalf("findings = %v, want one naming the role", findings)
	}
	if len(plan.Tasks) != 0 {
		t.Fatalf("plan = %+v, want nothing applied", plan)
	}
}

func TestValidateRefusesOverFanOut(t *testing.T) {
	decision := Decision{Kind: KindPlan, Plan: &Plan{}}
	for i := 0; i < 5; i++ {
		decision.Plan.Tasks = append(decision.Plan.Tasks, Task{
			Key: "task-" + string(rune('a'+i)), Title: "work", Role: "writer",
		})
	}
	_, findings := Validate(decision, testPolicy())
	if len(findings) == 0 {
		t.Fatal("Validate() accepted five tasks under a fan-out cap of four")
	}
	if !strings.Contains(strings.Join(findings, " "), "fan-out") {
		t.Fatalf("findings = %v, want one naming the fan-out cap", findings)
	}
}

func TestValidateRefusesOverDepth(t *testing.T) {
	decision := Decision{Kind: KindPlan, Plan: &Plan{Tasks: []Task{
		{Key: "a", Title: "a", Role: "writer"},
		{Key: "b", Title: "b", Role: "writer", DependsOn: []string{"a"}},
		{Key: "c", Title: "c", Role: "writer", DependsOn: []string{"b"}},
	}}}
	_, findings := Validate(decision, testPolicy())
	if len(findings) == 0 {
		t.Fatal("Validate() accepted a chain of depth three under a depth cap of two")
	}
	if !strings.Contains(strings.Join(findings, " "), "depth") {
		t.Fatalf("findings = %v, want one naming the depth cap", findings)
	}
}

func TestValidateRefusesOverBudget(t *testing.T) {
	decision := validDecision()
	decision.Plan.Tasks[0].BudgetUSD = 0.9
	_, findings := Validate(decision, testPolicy())
	if len(findings) == 0 {
		t.Fatal("Validate() accepted $0.90 of tasks with $0.50 left on the card")
	}
	if !strings.Contains(strings.Join(findings, " "), "over the") {
		t.Fatalf("findings = %v, want one naming the card's remaining budget", findings)
	}
}

// A dependency the plan does not contain, and a cycle, are both refused: the
// plan is the graph the next slice materializes.
func TestValidateRefusesADependencyOutsideThePlan(t *testing.T) {
	decision := validDecision()
	decision.Plan.Tasks[1].DependsOn = []string{"ghost"}
	_, findings := Validate(decision, testPolicy())
	if len(findings) == 0 || !strings.Contains(strings.Join(findings, " "), "ghost") {
		t.Fatalf("findings = %v, want one naming the missing dependency", findings)
	}
}

func TestValidateRefusesACycle(t *testing.T) {
	decision := Decision{Kind: KindPlan, Plan: &Plan{Tasks: []Task{
		{Key: "a", Title: "a", Role: "writer", DependsOn: []string{"b"}},
		{Key: "b", Title: "b", Role: "writer", DependsOn: []string{"a"}},
	}}}
	_, findings := Validate(decision, testPolicy())
	if len(findings) == 0 || !strings.Contains(strings.Join(findings, " "), "cycle") {
		t.Fatalf("findings = %v, want one naming the cycle", findings)
	}
}

func TestValidateRefusesAnUnconfiguredStage(t *testing.T) {
	decision := validDecision()
	decision.Plan.Tasks[1].Stage = "shipped"
	_, findings := Validate(decision, testPolicy())
	if len(findings) == 0 || !strings.Contains(strings.Join(findings, " "), "shipped") {
		t.Fatalf("findings = %v, want one naming the stage", findings)
	}
}

func TestValidateRefusesADuplicateTaskKey(t *testing.T) {
	decision := validDecision()
	decision.Plan.Tasks[1].Key = "build"
	_, findings := Validate(decision, testPolicy())
	if len(findings) == 0 || !strings.Contains(strings.Join(findings, " "), "twice") {
		t.Fatalf("findings = %v, want one naming the duplicate key", findings)
	}
}

// A kind this slice cannot act on is refused rather than half-applied: the
// slices that carry assignments and questions out add their own kinds.
func TestValidateRefusesAnUnknownKind(t *testing.T) {
	decision := validDecision()
	decision.Kind = "assign"
	plan, findings := Validate(decision, testPolicy())
	if len(findings) == 0 || !strings.Contains(strings.Join(findings, " "), "assign") {
		t.Fatalf("findings = %v, want one naming the kind", findings)
	}
	if len(plan.Tasks) != 0 {
		t.Fatalf("plan = %+v, want nothing applied", plan)
	}
}

func TestValidateNoopAppliesNothing(t *testing.T) {
	plan, findings := Validate(Decision{Kind: KindNoop, Reason: "nothing to do"}, testPolicy())
	if len(findings) != 0 {
		t.Fatalf("Validate() findings = %v, want none for a noop", findings)
	}
	if len(plan.Tasks) != 0 {
		t.Fatalf("plan = %+v, want nothing applied", plan)
	}
}

// The mirror comment is the plan a person reads, and it carries the marker the
// adapter uses to refuse a second copy of the same version.
func TestRenderPlanCarriesTheVersionMarker(t *testing.T) {
	plan, findings := Validate(validDecision(), testPolicy())
	if len(findings) != 0 {
		t.Fatalf("Validate() findings = %v", findings)
	}
	plan.Version = 3
	body := RenderPlan(plan, "card-ws-7-PVTI_1", Spend{
		Model: "deepseek-flash", USD: 0.0031, Known: true, KeyAlias: "leader-card-ws-7-PVTI_1-t1",
	})
	marker := Marker("card-ws-7-PVTI_1", 3)
	if !strings.Contains(body, marker) {
		t.Fatalf("comment does not contain its marker %q:\n%s", marker, body)
	}
	for _, want := range []string{
		"Plan v3", "Build it", "writer", "| 2 | Check it | reviewer | 2 |",
		"the test passes", "spend $0.00310", "key leader-card-ws-7-PVTI_1-t1",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("comment is missing %q:\n%s", want, body)
		}
	}
}

// Two versions render two distinct markers, so a later plan is not mistaken for
// the one already on the card.
func TestMarkersDifferByVersion(t *testing.T) {
	if Marker("c", 1) == Marker("c", 2) {
		t.Fatal("two plan versions render the same marker")
	}
	if !strings.Contains(Marker("c", 7), "/v7") {
		t.Fatalf("marker %q does not name its version", Marker("c", 7))
	}
}

// A plan task that names a stage the squad hands to a leader or a person would
// start an agent run for work the squad routes elsewhere, so it is refused at
// validation: the earliest point a person can still read why.
func TestValidateRefusesATaskStageThatIsNotAnAgentsStage(t *testing.T) {
	for _, action := range []string{"leader", "human"} {
		t.Run(action, func(t *testing.T) {
			decision := validDecision()
			decision.Plan.Tasks[0].Stage = "triage"
			policy := testPolicy()
			policy.Columns["triage"] = true
			policy.Actions = map[string]string{"triage": action, "development": "agent"}

			plan, findings := Validate(decision, policy)
			if len(findings) != 1 {
				t.Fatalf("Validate() findings = %v, want exactly one", findings)
			}
			if len(plan.Tasks) != 0 {
				t.Fatalf("plan = %+v, want none applied", plan)
			}
			if !strings.Contains(findings[0], action) {
				t.Fatalf("finding = %q, want it to name %q", findings[0], action)
			}
		})
	}
}

// A task key becomes a child card's marker, a workflow id fragment and a label,
// so it is held to the same alphabet a delivery's key is.
func TestValidateRefusesAnUnsafeTaskKey(t *testing.T) {
	for _, key := range []string{"a/b", "build it", "-lead", "emoji-✨"} {
		t.Run(key, func(t *testing.T) {
			decision := validDecision()
			decision.Plan.Tasks[0].Key = key

			plan, findings := Validate(decision, testPolicy())
			if len(findings) == 0 {
				t.Fatalf("Validate(%q) findings = none, want a refusal", key)
			}
			if len(plan.Tasks) != 0 {
				t.Fatalf("plan = %+v, want none applied", plan)
			}
		})
	}
}

// A task that names no budget still spends money, so the plan is summed with
// the same default the workflow reserves: a plan of five such tasks does not
// fit a cap that only four of them would.
func TestValidateSumsTheDefaultBudgetForTasksThatNameNone(t *testing.T) {
	decision := validDecision()
	decision.Plan.Tasks = nil
	for _, key := range []string{"a", "b", "c", "d", "e"} {
		decision.Plan.Tasks = append(decision.Plan.Tasks, Task{Key: key, Title: key, Role: "writer"})
	}
	policy := testPolicy()
	policy.Limits.MaxChildren = 5
	policy.Limits.BudgetUSD = 0.45
	policy.Budget = Budget{CapUSD: 1, RemainingUSD: 0.45}

	plan, findings := Validate(decision, policy)
	if len(findings) != 1 || !strings.Contains(findings[0], "$0.50") {
		t.Fatalf("Validate() findings = %v, want one refusal naming the $0.50 sum", findings)
	}
	if len(plan.Tasks) != 0 {
		t.Fatalf("plan = %+v, want none applied", plan)
	}

	// Five default budgets fit exactly, so the same plan is accepted when the
	// cap covers them: the sum counts the defaults rather than skipping them.
	policy.Limits.BudgetUSD = 5 * TaskBudgetDefaultUSD
	policy.Budget = Budget{CapUSD: 1, RemainingUSD: 5 * TaskBudgetDefaultUSD}
	plan, findings = Validate(decision, policy)
	if len(findings) != 0 || len(plan.Tasks) != 5 {
		t.Fatalf("Validate() findings = %v, want the plan accepted at %v", findings, policy.Limits.BudgetUSD)
	}
}
