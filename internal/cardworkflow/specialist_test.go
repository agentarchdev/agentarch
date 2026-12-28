package cardworkflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/checkstatus"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

type fakeSpecialistStarter struct {
	calls int
	reqs  []SpecialistStartRequest
	err   error
}

func (f *fakeSpecialistStarter) StartSpecialist(_ context.Context, req SpecialistStartRequest) (string, error) {
	f.calls++
	f.reqs = append(f.reqs, req)
	if f.err != nil {
		return "", f.err
	}
	return "wf-specialist", nil
}

func specialistPatchesState(stage string, runs map[string]string) *CardState {
	return &CardState{
		ChildSettlement:     1,
		GatePatch:           1,
		ReworkPatch:         1,
		ClaimPatch:          1,
		PRFeedbackPatch:     1,
		StartCommentPatch:   1,
		GateEvidencePatch:   1,
		LeaderSpendPatch:    1,
		GateRoutingPatch:    1,
		GateTimerClaimPatch: 1,
		SpecialistPatch:     1,
		Stage:               stage,
		Attempt:             1,
		Runs:                runs,
		SpecialistTriggers:  map[string]string{},
	}
}

func storeSpecialistRecord(t *testing.T, card CardRef, status string, head string) (specialist.Store, specialist.Record) {
	t.Helper()
	store := specialist.NewMemoryStore()
	record := specialist.Record{
		Workspace: "ws", Workflow: "security-review", WorkflowVersion: "v1",
		Trigger: specialist.TriggerColumn, TriggerKey: "done", CardKey: card.Key(),
		Repository: "agentarchdev/agentarch", PullRequestNumber: 7, HeadSHA: head,
		Result: specialist.Result{Rubric: specialist.RubricVersion, Steps: []specialist.Step{{
			Agent: "verifier", RunID: "run-analysis", Result: status,
			Review: "result", CheckedAndFine: []string{"checked"},
		}}},
	}
	if status == "fail" {
		record.Result.Steps[0].Findings = []specialist.Finding{{File: "a.go", Line: 1, Message: "issue"}}
	}
	put, err := store.Put(context.Background(), record)
	if err != nil {
		t.Fatalf("store.Put() unexpected error: %v", err)
	}
	return store, put.Record
}

func TestAdvisorySpecialistTriggerStartsOnceAndPostsCardResult(t *testing.T) {
	card := newGateBoard()
	starter := &fakeSpecialistStarter{}
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{}, Boards: boardFor(card),
		Runs: staticRunProjection{run: runs.Run{
			Repository: "agentarchdev/agentarch",
			PullRequest: &runs.PullRequest{
				URL: "https://github.com/agentarchdev/agentarch/pull/7", Number: 7,
				HeadCommit: "abcdef0123456789", Branch: "agentarch/run-run-dev",
			},
		}},
		SpecialistStarter: starter,
	}
	in := gateInput()
	in.PolicyVersion = "v1"
	in.Workflows = map[string]factory.Workflow{
		"security-review": {
			Name: "security-review", Agents: []string{"verifier"},
			Outputs: factory.WorkflowOutputs{CardComment: true},
			Triggers: []factory.WorkflowTrigger{{
				On: factory.WorkflowTriggerColumn, Column: "done", Mode: factory.WorkflowTriggerModeAdvisory,
			}},
		},
	}
	store, record := storeSpecialistRecord(t, in.Card, "pass", "abcdef0123456789")
	acts.Specialists = store
	in.State = specialistPatchesState("development", map[string]string{"development": "run-dev"})

	events := []CardEvent{
		gateEvent("d1", "development", "done", "alice", "User"),
		{
			DeliveryID: "specialist-result:" + record.ID,
			Kind:       EventSpecialistResult,
			Event:      "specialist_result",
			Action:     record.Status,
			OccurredAt: time.Now().UTC(),
			Specialist: &SpecialistEvent{
				ResultID: record.ID, Workflow: record.Workflow,
				WorkflowVersion: record.WorkflowVersion, Status: record.Status,
				Trigger: record.Trigger, TriggerKey: record.TriggerKey,
			},
		},
	}
	state := runQueryCard(t, in, events, acts)
	if starter.calls != 1 {
		t.Fatalf("specialist starter calls = %d, want exactly one", starter.calls)
	}
	req := starter.reqs[0]
	if req.Definition.Name != "security-review" || req.Card.Key() != in.Card.Key() ||
		req.TriggerKey != "done" || req.TargetRunID != "run-dev" ||
		req.TargetCommit != "abcdef0123456789" || req.TargetPullRequest == nil {
		t.Fatalf("start request = %+v", req)
	}
	if got := state.SpecialistTriggers["done|security-review"]; !strings.HasPrefix(got, "started:") {
		t.Fatalf("specialist triggers = %+v, want started record", state.SpecialistTriggers)
	}
	body := strings.Join(card.bodies(), "\n")
	if !strings.Contains(body, "security-review") || !strings.Contains(body, "Specialist workflow") {
		t.Fatalf("card comments = %q, want specialist result comment", body)
	}
	if !strings.Contains(body, "<!-- specialist-result:"+record.ID+" -->") {
		t.Fatalf("card comment lacks marker:\n%s", body)
	}
}

func TestGateEvidenceIncludesSpecialistResults(t *testing.T) {
	now := time.Now().UTC()
	runID := "run-dev"
	in := gateInput()
	in.RequiredChecks = []string{"unit"}
	in.State = specialistPatchesState("development", map[string]string{"development": runID})
	store, record := storeSpecialistRecord(t, in.Card, "pass", "abcdef0123456789")
	acts := &Activities{
		Deliveries: &fakeRecorder{},
		Runs: staticRunProjection{run: runs.Run{
			ID: runID, CreatedAt: now, Repository: "agentarchdev/agentarch",
			Definition: runs.AgentConfig{Name: "coder", Kind: "coding"},
			PullRequest: &runs.PullRequest{
				URL: "https://github.com/agentarchdev/agentarch/pull/7", Number: 7,
				HeadCommit: "abcdef0123456789", Branch: "agentarch/run-run-dev",
			},
		}},
		PRReader: &fakePRReader{state: PRState{
			State: "open", HeadSHA: "abcdef0123456789", HeadRef: "agentarch/run-run-dev",
			HeadRepo: "agentarchdev/agentarch", BaseRepo: "agentarchdev/agentarch",
			URL: "https://github.com/agentarchdev/agentarch/pull/7",
		}},
		PRDiff:      &fakePRDiff{summary: "M a.go (+1 -0)", digest: "sha256:diff"},
		Checks:      &fakeGateChecks{checks: []checkstatus.Check{{Name: "unit", Status: "completed", Conclusion: "success"}}},
		Specialists: store,
	}
	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "development", "review", "alice", "User"),
	}, acts)
	if state.Gate == nil || state.Gate.Evidence == nil {
		t.Fatalf("gate = %+v, want parked with evidence", state.Gate)
	}
	evidence := state.Gate.Evidence
	if len(evidence.Specialists) != 1 || evidence.Specialists[0].Workflow != "security-review" ||
		evidence.Specialists[0].ResultID != record.ID || evidence.Specialists[0].Status != "pass" ||
		evidence.Specialists[0].Stale {
		t.Fatalf("specialists = %+v", evidence.Specialists)
	}
	if evidence.Verdict != GateVerdictPass {
		t.Fatalf("verdict = %q, want pass", evidence.Verdict)
	}
}

func TestGateVerdictFailsOnSpecialistFailureButIgnoresStale(t *testing.T) {
	if got := gateEvidenceVerdict(nil, nil, []GateSpecialistEvidence{{Workflow: "sec", Status: "fail"}}); got != GateVerdictFail {
		t.Fatalf("fail verdict = %q, want fail", got)
	}
	if got := gateEvidenceVerdict(nil, nil, []GateSpecialistEvidence{{Workflow: "sec", Status: "pass"}}); got != GateVerdictPass {
		t.Fatalf("pass verdict = %q, want pass", got)
	}
	if got := gateEvidenceVerdict(nil, nil, []GateSpecialistEvidence{{Workflow: "sec", Status: "fail", Stale: true}}); got != GateVerdictUnknown {
		t.Fatalf("stale verdict = %q, want unknown", got)
	}
}
