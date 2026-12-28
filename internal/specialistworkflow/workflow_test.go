package specialistworkflow

import (
	"encoding/json"
	"testing"

	"go.temporal.io/sdk/testsuite"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/runcreate"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

func TestSpecialistWorkflowRunsAgentsStoresResultAndNotifiesCard(t *testing.T) {
	raw := json.RawMessage(`{"rubric":"v1","review":"clean","findings":[],"checked_and_fine":["checked"],"not_sure":[],"truncated":false}`)
	store := specialist.NewMemoryStore()
	comments := &fakePRCommenter{}
	decisions := &fakeDecisions{}
	notifier := &fakeNotifier{}
	acts := &Activities{
		Creator: &fakeCreator{uniqueRuns: true, result: runcreate.Result{Creation: runs.Creation{Run: runs.Run{
			ID: "run-analysis", Status: runs.StatusSucceeded,
			Verification: &runs.VerificationResult{Result: "pass", Findings: raw},
		}}}},
		Store:        store,
		PRComments:   comments,
		Decisions:    decisions,
		Cards:        notifier,
		PollInterval: 1,
	}
	in := analysisInput()
	in.Definition.Agents = []string{"verifier", "verifier-2"}

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(SpecialistWorkflow)
	env.RegisterActivity(acts)
	env.ExecuteWorkflow(SpecialistWorkflow, in)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("SpecialistWorkflow() unexpected error: %v", err)
	}
	var outcome Outcome
	if err := env.GetWorkflowResult(&outcome); err != nil {
		t.Fatalf("GetWorkflowResult() unexpected error: %v", err)
	}
	if outcome.Status != specialist.ResultPass || outcome.Steps != 2 || outcome.ResultID == "" {
		t.Fatalf("outcome = %+v", outcome)
	}
	got, err := store.Get(t.Context(), outcome.ResultID)
	if err != nil {
		t.Fatalf("store.Get() unexpected error: %v", err)
	}
	if len(got.Result.Steps) != 2 || got.Status != specialist.ResultPass {
		t.Fatalf("stored record = %+v", got)
	}
	if comments.calls != 1 || comments.marker != "specialist-result:"+outcome.ResultID {
		t.Fatalf("pr comment = %+v", comments)
	}
	if len(decisions.entries) != 1 {
		t.Fatalf("decisions = %d, want 1", len(decisions.entries))
	}
	if notifier.calls != 1 || notifier.card != in.Card.Key() ||
		notifier.event.Kind != cardworkflow.EventSpecialistResult ||
		notifier.event.Specialist == nil || notifier.event.Specialist.ResultID != outcome.ResultID {
		t.Fatalf("notification = %+v", notifier)
	}
}

func TestSpecialistWorkflowCardlessPullRequestRun(t *testing.T) {
	raw := json.RawMessage(`{"rubric":"v1","review":"clean","findings":[],"checked_and_fine":["checked"],"not_sure":[],"truncated":false}`)
	store := specialist.NewMemoryStore()
	comments := &fakePRCommenter{}
	notifier := &fakeNotifier{}
	acts := &Activities{
		Creator: &fakeCreator{result: runcreate.Result{Creation: runs.Creation{Run: runs.Run{
			ID: "run-analysis", Status: runs.StatusSucceeded,
			Verification: &runs.VerificationResult{Result: "pass", Findings: raw},
		}}}},
		Store: store, PRComments: comments, Decisions: &fakeDecisions{}, Cards: notifier,
	}
	in := analysisInput()
	in.Card = cardworkflow.CardRef{}
	in.TargetRunID = ""
	in.Trigger = specialist.TriggerPullRequest
	in.TriggerKey = "owner/repo#7@abcdef:opened"
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(SpecialistWorkflow)
	env.RegisterActivity(acts)
	env.ExecuteWorkflow(SpecialistWorkflow, in)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("SpecialistWorkflow() unexpected error: %v", err)
	}
	var outcome Outcome
	if err := env.GetWorkflowResult(&outcome); err != nil {
		t.Fatalf("GetWorkflowResult(): %v", err)
	}
	if outcome.Status != specialist.ResultPass {
		t.Fatalf("outcome = %+v", outcome)
	}
	rec, err := store.Get(t.Context(), outcome.ResultID)
	if err != nil {
		t.Fatalf("store.Get(): %v", err)
	}
	if rec.CardKey != "" || rec.Repository != "owner/repo" || rec.PullRequestNumber != 7 || rec.Trigger != specialist.TriggerPullRequest {
		t.Fatalf("record = %+v", rec)
	}
	if notifier.calls != 0 {
		t.Fatalf("notifier calls = %d, want none for cardless result", notifier.calls)
	}
	if comments.calls != 1 {
		t.Fatalf("pr comments = %d, want one", comments.calls)
	}
}

func TestSpecialistWorkflowScheduledCommitTarget(t *testing.T) {
	raw := json.RawMessage(`{"rubric":"v1","review":"clean","findings":[],"checked_and_fine":["checked"],"not_sure":[],"truncated":false}`)
	store := specialist.NewMemoryStore()
	comments := &fakePRCommenter{}
	creator := &fakeCreator{result: runcreate.Result{Creation: runs.Creation{Run: runs.Run{
		ID: "run-analysis", Status: runs.StatusSucceeded,
		Verification: &runs.VerificationResult{Result: "pass", Findings: raw},
	}}}}
	acts := &Activities{
		Creator: creator, Store: store, PRComments: comments, Decisions: &fakeDecisions{},
	}
	in := analysisInput()
	in.Card = cardworkflow.CardRef{}
	in.TargetRunID = ""
	in.TargetPullRequest = nil
	in.Repository = "owner/repo"
	in.Trigger = specialist.TriggerSchedule
	in.TriggerKey = "owner/repo@main@1766920000"
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(SpecialistWorkflow)
	env.RegisterActivity(acts)
	env.ExecuteWorkflow(SpecialistWorkflow, in)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("SpecialistWorkflow() unexpected error: %v", err)
	}
	var outcome Outcome
	if err := env.GetWorkflowResult(&outcome); err != nil {
		t.Fatalf("GetWorkflowResult(): %v", err)
	}
	rec, err := store.Get(t.Context(), outcome.ResultID)
	if err != nil {
		t.Fatalf("store.Get(): %v", err)
	}
	if rec.Repository != "owner/repo" || rec.HeadSHA != "abcdef" || rec.PullRequestNumber != 0 ||
		rec.Trigger != specialist.TriggerSchedule {
		t.Fatalf("record = %+v", rec)
	}
	if len(creator.requests) != 1 || creator.requests[0].TargetPullRequest != nil ||
		creator.requests[0].Repository != "owner/repo" {
		t.Fatalf("create request = %+v", creator.requests)
	}
	if comments.calls != 0 {
		t.Fatalf("pr comments = %d, want none for scheduled commit target", comments.calls)
	}
}
