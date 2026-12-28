package specialistworkflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/runcreate"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

type fakeCreator struct {
	requests   []runcreate.Request
	result     runcreate.Result
	failure    *runcreate.Failure
	err        error
	uniqueRuns bool
}

func (f *fakeCreator) Create(_ context.Context, req runcreate.Request, _ string, _ string) (runcreate.Result, error) {
	f.requests = append(f.requests, req)
	if f.err != nil {
		return runcreate.Result{}, f.err
	}
	if f.failure != nil {
		return runcreate.Result{}, f.failure
	}
	out := f.result
	if f.uniqueRuns {
		out.Creation.Run.ID = out.Creation.Run.ID + "-" + req.Agent
	}
	return out, nil
}

type fakePRCommenter struct {
	calls  int
	body   string
	marker string
	repo   string
	number int
	err    error
}

func (f *fakePRCommenter) Comment(_ context.Context, _, repository string, number int, body, marker string) error {
	f.calls++
	f.repo, f.number, f.body, f.marker = repository, number, body, marker
	return f.err
}

type fakeDecisions struct {
	entries []ledger.Entry
	err     error
}

func (f *fakeDecisions) Append(_ context.Context, entry ledger.Entry) (ledger.AppendResult, error) {
	f.entries = append(f.entries, entry)
	if f.err != nil {
		return ledger.AppendResult{}, f.err
	}
	return ledger.AppendResult{Entry: entry}, nil
}

type fakeNotifier struct {
	calls int
	card  string
	event cardworkflow.CardEvent
	err   error
}

func (f *fakeNotifier) NotifySpecialistResult(_ context.Context, cardKey string, event cardworkflow.CardEvent) error {
	f.calls++
	f.card, f.event = cardKey, event
	return f.err
}

func analysisInput() Input {
	return Input{
		Workspace:       "ws",
		Card:            cardworkflow.CardRef{Workspace: "ws", Project: "1", Item: "item-1"},
		Workflow:        "security-review",
		WorkflowVersion: "version-1",
		Trigger:         factory.WorkflowTriggerColumn,
		TriggerKey:      "review/1",
		Column:          "review",
		Attempt:         1,
		TargetRunID:     "run-impl",
		TargetCommit:    "abcdef",
		TargetPullRequest: &runs.PullRequest{
			URL: "https://github.com/Owner/Repo/pull/7", Number: 7, HeadCommit: "abcdef",
			Branch: "agentarch/run-run-impl",
		},
		Definition: factory.Workflow{
			Name:   "security-review",
			Agents: []string{"verifier"},
			Limits: factory.WorkflowLimits{TimeoutSeconds: 900, BudgetUSD: 0.5},
			Outputs: factory.WorkflowOutputs{
				CardComment: true, PRComment: true, GateEvidence: true,
			},
		},
	}
}

func TestRunAnalysisPassUsesCreatorAndVerification(t *testing.T) {
	raw := json.RawMessage(`{"rubric":"v1","review":"looks fine","findings":[],"checked_and_fine":["checked"],"not_sure":[],"truncated":false}`)
	creator := &fakeCreator{result: runcreate.Result{Creation: runs.Creation{Run: runs.Run{
		ID: "run-analysis", Status: runs.StatusSucceeded,
		Verification: &runs.VerificationResult{Result: "pass", Findings: raw},
	}}}}
	acts := &Activities{Creator: creator}
	out, err := acts.RunAnalysis(context.Background(), AnalysisRequest{Input: analysisInput(), Agent: "verifier"})
	if err != nil {
		t.Fatalf("RunAnalysis() unexpected error: %v", err)
	}
	if out.Step.Result != specialist.ResultPass || out.Step.RunID != "run-analysis" {
		t.Fatalf("step = %+v, want pass from run-analysis", out.Step)
	}
	if len(creator.requests) != 1 {
		t.Fatalf("creator requests = %d, want 1", len(creator.requests))
	}
	req := creator.requests[0]
	if req.WorkspaceID != "ws" || req.Agent != "verifier" || req.Repository != "owner/repo" ||
		req.TargetRunID != "run-impl" || req.TargetCommit != "abcdef" || req.TargetPullRequest == nil ||
		req.ExternalRef != nil {
		t.Fatalf("request = %+v, want standalone verify target with parsed repository", req)
	}
	if req.BudgetUSD == nil || *req.BudgetUSD != 0.5 || req.TimeoutSeconds == nil || *req.TimeoutSeconds != 900 {
		t.Fatalf("request limits = %v/%v, want 0.5/900", req.BudgetUSD, req.TimeoutSeconds)
	}
}

func TestRunAnalysisRefusalAndNonSuccessAreFailedSteps(t *testing.T) {
	acts := &Activities{Creator: &fakeCreator{failure: &runcreate.Failure{
		Status: 422, Problem: "repository is not allow-listed",
	}}}
	out, err := acts.RunAnalysis(context.Background(), AnalysisRequest{Input: analysisInput(), Agent: "verifier"})
	if err != nil {
		t.Fatalf("RunAnalysis(refused) unexpected error: %v", err)
	}
	if out.Step.Result != specialist.ResultFail || out.Step.RunID != "create-refused" ||
		!strings.Contains(out.Step.Review, "repository is not allow-listed") {
		t.Fatalf("refused step = %+v", out.Step)
	}

	raw := json.RawMessage(`{"rubric":"v1","review":"passed","findings":[],"checked_and_fine":["checked"]}`)
	acts = &Activities{Creator: &fakeCreator{result: runcreate.Result{Creation: runs.Creation{Run: runs.Run{
		ID: "run-failed", Status: runs.StatusFailed,
		Verification: &runs.VerificationResult{Result: "pass", Findings: raw},
	}}}}}
	out, err = acts.RunAnalysis(context.Background(), AnalysisRequest{Input: analysisInput(), Agent: "verifier"})
	if err != nil {
		t.Fatalf("RunAnalysis(failed run) unexpected error: %v", err)
	}
	if out.Step.Result != specialist.ResultFail || !strings.Contains(out.Step.Review, "status failed") {
		t.Fatalf("failed-run step = %+v, want fail closed", out.Step)
	}
}

func TestPublishResultStoresCommentsAndSignals(t *testing.T) {
	store := specialist.NewMemoryStore()
	comments := &fakePRCommenter{}
	decisions := &fakeDecisions{}
	acts := &Activities{
		Store: store, PRComments: comments, Decisions: decisions,
		Now: func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) },
	}
	result := specialist.Result{Rubric: specialist.RubricVersion, Steps: []specialist.Step{{
		Agent: "verifier", RunID: "run-analysis", Result: specialist.ResultPass,
		Review: "clean", CheckedAndFine: []string{"checked"},
	}}}
	out, err := acts.PublishResult(context.Background(), PublishRequest{Input: analysisInput(), Result: result})
	if err != nil {
		t.Fatalf("PublishResult() unexpected error: %v", err)
	}
	if out.Record.ID == "" || out.Record.Status != specialist.ResultPass || !out.PRCommented {
		t.Fatalf("outcome = %+v", out)
	}
	if out.Record.Repository != "owner/repo" || out.Record.PullRequestNumber != 7 || out.Record.HeadSHA != "abcdef" ||
		out.Record.Branch != "agentarch/run-run-impl" || out.Record.OriginalRunID != "run-impl" {
		t.Fatalf("record linkage = %+v", out.Record)
	}
	if comments.calls != 1 || comments.repo != "owner/repo" || comments.number != 7 ||
		!strings.Contains(comments.body, "security-review") || !strings.Contains(comments.marker, out.Record.ID) {
		t.Fatalf("pr comment = %+v", comments)
	}
	if len(decisions.entries) != 1 {
		t.Fatalf("decisions = %+v, want one", decisions.entries)
	}
	entry := decisions.entries[0]
	if entry.ID != "specialist_stored:"+out.Record.ID || entry.Kind != "specialist_result" ||
		entry.CardKey != analysisInput().Card.Key() {
		t.Fatalf("decision entry = %+v", entry)
	}

	// A retry with the same content is idempotent in the store.
	again, err := acts.PublishResult(context.Background(), PublishRequest{Input: analysisInput(), Result: result})
	if err != nil {
		t.Fatalf("PublishResult(retry) unexpected error: %v", err)
	}
	if again.Record.ID != out.Record.ID || !again.Record.CreatedAt.Equal(out.Record.CreatedAt) {
		t.Fatalf("retry record = %+v, want same id and timestamp", again.Record)
	}

	// A PR comment failure is returned after the result is stored.
	comments.err = errors.New("github unavailable")
	_, err = acts.PublishResult(context.Background(), PublishRequest{Input: analysisInput(), Result: result})
	if err == nil {
		t.Fatal("PublishResult() succeeded, want comment error")
	}
}

func TestNotifyCard(t *testing.T) {
	notifier := &fakeNotifier{}
	acts := &Activities{Cards: notifier}
	event := cardworkflow.CardEvent{Kind: cardworkflow.EventSpecialistResult, DeliveryID: "specialist-result:spec-1"}
	if err := acts.NotifyCard(context.Background(), NotifyRequest{CardKey: "ws/1/item-1", Event: event}); err != nil {
		t.Fatalf("NotifyCard() unexpected error: %v", err)
	}
	if notifier.calls != 1 || notifier.card != "ws/1/item-1" || notifier.event.DeliveryID != event.DeliveryID {
		t.Fatalf("notifier = %+v", notifier)
	}
}

func TestStarterWorkflowIDIsDeterministic(t *testing.T) {
	in := analysisInput()
	first := WorkflowID(in)
	second := WorkflowID(in)
	if first == "" || first != second {
		t.Fatalf("workflow ids = %q/%q, want deterministic", first, second)
	}
	in.TriggerKey = "review/2"
	if WorkflowID(in) == first {
		t.Fatal("different trigger key produced the same workflow id")
	}
}
