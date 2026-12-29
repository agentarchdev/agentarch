package cardworkflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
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
	return storeSpecialistRecordKey(t, card, status, head, "done")
}

func storeSpecialistRecordKey(t *testing.T, card CardRef, status, head, triggerKey string) (specialist.Store, specialist.Record) {
	t.Helper()
	store := specialist.NewMemoryStore()
	record := specialist.Record{
		Workspace: "ws", Workflow: "security-review", WorkflowVersion: "v1",
		Trigger: specialist.TriggerColumn, TriggerKey: triggerKey, CardKey: card.Key(),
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
	if _, err := store.Put(context.Background(), specialist.Record{
		Workspace: "ws", Workflow: "qa-review", WorkflowVersion: "v1",
		Trigger: specialist.TriggerPullRequest, TriggerKey: "owner/repo#7@abcdef0123456789:opened",
		Repository: "agentarchdev/agentarch", PullRequestNumber: 7, HeadSHA: "abcdef0123456789",
		Result: specialist.Result{Rubric: specialist.RubricVersion, Steps: []specialist.Step{{
			Agent: "verifier-2", RunID: "run-analysis-2", Result: specialist.ResultPass,
			CheckedAndFine: []string{"checked"},
		}}},
	}); err != nil {
		t.Fatal(err)
	}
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
	if len(evidence.Specialists) != 2 || evidence.Specialists[0].Workflow != "security-review" ||
		evidence.Specialists[0].ResultID != record.ID || evidence.Specialists[0].Status != "pass" ||
		evidence.Specialists[0].Stale || evidence.Specialists[1].Workflow != "qa-review" {
		t.Fatalf("specialists = %+v, want card-owned and cardless results", evidence.Specialists)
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

type stageBoard struct {
	*gateBoard
	column string
}

func (b *stageBoard) Read(context.Context, board.ItemRef) (board.Item, error) {
	return board.Item{Column: b.column}, nil
}

func (b *stageBoard) Move(ctx context.Context, ref board.ItemRef, column string) error {
	b.column = column
	return b.gateBoard.Move(ctx, ref, column)
}

func blockingWorkflowInput() Input {
	in := gateInput()
	stages := []factory.SquadStage{
		{Column: "development", Action: factory.SquadActionAgent, Role: "writer", Priority: 20, OnFailure: "blocked"},
		{Column: "security", Action: factory.SquadActionWorkflow, Workflow: "security-review", Priority: 22, OnSuccess: "done", OnFailure: "blocked"},
		{Column: "review", Action: factory.SquadActionHuman, Approvers: []string{"alice"}, Priority: 30},
		{Column: "blocked", Action: factory.SquadActionNone, Priority: 40},
		{Column: "done", Action: factory.SquadActionNone, Priority: 50},
	}
	in.Squad.Stages = stages
	in.Columns = map[string]Column{}
	for _, stage := range stages {
		in.Columns[stage.Column] = Column{OptionID: "option-" + stage.Column, Stage: stage}
	}
	in.PolicyVersion = "v1"
	in.Workflows = map[string]factory.Workflow{
		"security-review": {
			Name: "security-review", Agents: []string{"verifier"},
			Outputs: factory.WorkflowOutputs{CardComment: false, GateEvidence: true},
		},
	}
	return in
}

func TestBlockingWorkflowStageRoutesOnPass(t *testing.T) {
	board := &stageBoard{gateBoard: newGateBoard(), column: "security"}
	starter := &fakeSpecialistStarter{}
	store, record := storeSpecialistRecordKey(t, CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"}, "pass", "abcdef0123456789", "stage:security")
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Runs: staticRunProjection{run: runs.Run{
			Repository: "agentarchdev/agentarch",
			PullRequest: &runs.PullRequest{
				URL: "https://github.com/agentarchdev/agentarch/pull/7", Number: 7,
				HeadCommit: "abcdef0123456789", Branch: "agentarch/run-run-dev",
			},
		}},
		SpecialistStarter: starter, Specialists: store,
	}
	in := blockingWorkflowInput()
	in.State = specialistPatchesState("development", map[string]string{"development": "run-dev"})
	events := []CardEvent{
		gateEvent("d1", "development", "security", "alice", "User"),
		{
			DeliveryID: "specialist-result:" + record.ID,
			Kind:       EventSpecialistResult, Event: "specialist_result", Action: record.Status,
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
		t.Fatalf("starter calls = %d, want 1", starter.calls)
	}
	req := starter.reqs[0]
	if req.Definition.Name != "security-review" || req.TriggerKey != "stage:security" ||
		req.Column != "security" || req.TargetRunID != "run-dev" {
		t.Fatalf("start request = %+v", req)
	}
	if state.Stage != "done" {
		t.Fatalf("stage = %q, want done after pass", state.Stage)
	}
	if state.SpecialistStages["security"] != "pass" || state.SpecialistPending != nil {
		t.Fatalf("specialist state = %+v / %+v", state.SpecialistStages, state.SpecialistPending)
	}
	if moved := board.moved(); len(moved) != 1 || moved[0] != "done" {
		t.Fatalf("moves = %v, want [done]", moved)
	}
	body := strings.Join(board.bodies(), "\n")
	if !strings.Contains(body, "Specialist stage") || !strings.Contains(body, "Card moved") {
		t.Fatalf("stage comment = %q", body)
	}
}

func TestBlockingWorkflowStageFailsIntoFailureAndBumpsAttempt(t *testing.T) {
	board := &stageBoard{gateBoard: newGateBoard(), column: "security"}
	starter := &fakeSpecialistStarter{}
	store, record := storeSpecialistRecordKey(t, CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"}, "fail", "abcdef0123456789", "stage:security")
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Runs: staticRunProjection{run: runs.Run{
			Repository: "agentarchdev/agentarch",
			PullRequest: &runs.PullRequest{
				URL: "https://github.com/agentarchdev/agentarch/pull/7", Number: 7,
				HeadCommit: "abcdef0123456789", Branch: "agentarch/run-run-dev",
			},
		}},
		SpecialistStarter: starter, Specialists: store,
	}
	in := blockingWorkflowInput()
	in.State = specialistPatchesState("development", map[string]string{"development": "run-dev"})
	events := []CardEvent{
		gateEvent("d1", "development", "security", "alice", "User"),
		{
			DeliveryID: "specialist-result:" + record.ID,
			Kind:       EventSpecialistResult, Event: "specialist_result", Action: record.Status,
			OccurredAt: time.Now().UTC(),
			Specialist: &SpecialistEvent{
				ResultID: record.ID, Workflow: record.Workflow,
				WorkflowVersion: record.WorkflowVersion, Status: record.Status,
				Trigger: record.Trigger, TriggerKey: record.TriggerKey,
			},
		},
	}
	state := runQueryCard(t, in, events, acts)
	if state.Stage != "blocked" || state.Attempt != 2 {
		t.Fatalf("stage/attempt = %q/%d, want blocked/2", state.Stage, state.Attempt)
	}
	if moved := board.moved(); len(moved) != 1 || moved[0] != "blocked" {
		t.Fatalf("moves = %v, want [blocked]", moved)
	}
	if state.SpecialistStages["security"] != "fail" {
		t.Fatalf("specialist stages = %+v", state.SpecialistStages)
	}
}

func TestBlockingWorkflowStageJoinsMultipleWorkflows(t *testing.T) {
	board := &stageBoard{gateBoard: newGateBoard(), column: "security"}
	starter := &fakeSpecialistStarter{}
	store := specialist.NewMemoryStore()
	card := CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"}
	first := specialist.Record{
		Workspace: "ws", Workflow: "security-review", WorkflowVersion: "v1",
		Trigger: specialist.TriggerColumn, TriggerKey: "stage:security", CardKey: card.Key(),
		Repository: "agentarchdev/agentarch", PullRequestNumber: 7, HeadSHA: "abcdef0123456789",
		Result: specialist.Result{Rubric: specialist.RubricVersion, Steps: []specialist.Step{{
			Agent: "verifier", RunID: "run-1", Result: specialist.ResultPass, CheckedAndFine: []string{"checked"},
		}}},
	}
	second := first
	second.Workflow, second.TriggerKey = "qa-review", "stage:security"
	second.Result.Steps[0].RunID = "run-2"
	putFirst, err := store.Put(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	putSecond, err := store.Put(context.Background(), second)
	if err != nil {
		t.Fatal(err)
	}
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Runs: staticRunProjection{run: runs.Run{
			Repository: "agentarchdev/agentarch",
			PullRequest: &runs.PullRequest{
				URL: "https://github.com/agentarchdev/agentarch/pull/7", Number: 7,
				HeadCommit: "abcdef0123456789", Branch: "agentarch/run-run-dev",
			},
		}},
		SpecialistStarter: starter, Specialists: store,
	}
	in := blockingWorkflowInput()
	in.Workflows["qa-review"] = factory.Workflow{
		Name: "qa-review", Agents: []string{"verifier-2"},
		Outputs: factory.WorkflowOutputs{GateEvidence: true},
	}
	for column, col := range in.Columns {
		if col.Stage.Column == "security" {
			col.Stage.Workflow = ""
			col.Stage.Workflows = []string{"security-review", "qa-review"}
			in.Columns[column] = col
		}
	}
	in.State = specialistPatchesState("development", map[string]string{"development": "run-dev"})
	resultEvent := func(rec specialist.Record) CardEvent {
		return CardEvent{
			DeliveryID: "specialist-result:" + rec.ID,
			Kind:       EventSpecialistResult, Event: "specialist_result", Action: rec.Status,
			OccurredAt: time.Now().UTC(),
			Specialist: &SpecialistEvent{
				ResultID: rec.ID, Workflow: rec.Workflow, WorkflowVersion: rec.WorkflowVersion,
				Status: rec.Status, Trigger: rec.Trigger, TriggerKey: rec.TriggerKey,
			},
		}
	}
	// Feed only the first result; the card must still be waiting.
	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "development", "security", "alice", "User"),
		resultEvent(putFirst.Record),
	}, acts)
	if state.Stage != "security" || state.SpecialistPending == nil {
		t.Fatalf("mid-join state = stage %q pending %+v, want waiting at security", state.Stage, state.SpecialistPending)
	}
	if _, ok := state.SpecialistPending.Results["security-review"]; !ok {
		t.Fatalf("pending results = %+v, want security-review", state.SpecialistPending.Results)
	}
	if _, ok := state.SpecialistPending.Results[putSecond.Record.Workflow]; ok {
		t.Fatalf("pending results = %+v, should not include qa-review yet", state.SpecialistPending.Results)
	}
}

func TestBlockingWorkflowStageKeepsCardWhenPersonMovedIt(t *testing.T) {
	board := &stageBoard{gateBoard: newGateBoard(), column: "review"}
	starter := &fakeSpecialistStarter{}
	store, record := storeSpecialistRecordKey(t, CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"}, "pass", "abcdef0123456789", "stage:security")
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Runs: staticRunProjection{run: runs.Run{
			Repository: "agentarchdev/agentarch",
			PullRequest: &runs.PullRequest{
				URL: "https://github.com/agentarchdev/agentarch/pull/7", Number: 7,
				HeadCommit: "abcdef0123456789", Branch: "agentarch/run-run-dev",
			},
		}},
		SpecialistStarter: starter, Specialists: store,
	}
	in := blockingWorkflowInput()
	in.State = specialistPatchesState("development", map[string]string{"development": "run-dev"})
	events := []CardEvent{
		gateEvent("d1", "development", "security", "alice", "User"),
		{
			DeliveryID: "specialist-result:" + record.ID,
			Kind:       EventSpecialistResult, Event: "specialist_result", Action: record.Status,
			OccurredAt: time.Now().UTC(),
			Specialist: &SpecialistEvent{
				ResultID: record.ID, Workflow: record.Workflow,
				WorkflowVersion: record.WorkflowVersion, Status: record.Status,
				Trigger: record.Trigger, TriggerKey: record.TriggerKey,
			},
		},
	}
	state := runQueryCard(t, in, events, acts)
	if len(board.moved()) != 0 {
		t.Fatalf("moves = %v, want none when the person already moved the card", board.moved())
	}
	if state.SpecialistStages["security"] != "kept:pass" {
		t.Fatalf("specialist stages = %+v, want kept:pass", state.SpecialistStages)
	}
}
