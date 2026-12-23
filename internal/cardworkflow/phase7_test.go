package cardworkflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type verifyBoard struct {
	*cardBoard
}

func (b *verifyBoard) ResolveColumns(_ context.Context, _ board.ItemRef, names []string) (map[string]string, error) {
	ids := make(map[string]string, len(names))
	for _, name := range names {
		ids[name] = "option-" + name
	}
	return ids, nil
}

func verifyInput() Input {
	in := testInput()
	in.Squad.Members = append(in.Squad.Members, factory.SquadMember{Role: "verifier", Agent: "verifier"})
	stages := []factory.SquadStage{
		{Column: "development", Action: factory.SquadActionAgent, Role: "writer", OnSuccess: "verify", OnFailure: "blocked", Priority: 20},
		{Column: "verify", Action: factory.SquadActionVerify, Role: "verifier", OnSuccess: "review", OnFailure: "development", Priority: 15},
		{Column: "review", Action: factory.SquadActionHuman, Approvers: []string{"alice"}, Priority: 10},
		{Column: "blocked", Action: factory.SquadActionNone, Priority: 30},
		{Column: "done", Action: factory.SquadActionNone},
	}
	in.Squad.Stages = stages
	in.Columns = map[string]Column{
		"development": {OptionID: "OPT_dev", Stage: stages[0]},
		"verify":      {OptionID: "OPT_verify", Stage: stages[1]},
		"review":      {OptionID: "OPT_review", Stage: stages[2]},
		"blocked":     {OptionID: "OPT_blocked", Stage: stages[3]},
		"done":        {OptionID: "OPT_done", Stage: stages[4]},
	}
	return in
}

func TestVerifyStagePinsTargetAndDestinations(t *testing.T) {
	in := verifyInput()
	card := newCardBoard()
	creator := &fakeCreator{}
	runID := "run-" + in.Card.Key() + "/development"
	projection := &fakeRuns{statuses: map[string]runs.Run{
		runID: {
			ID: runID, Status: runs.StatusSucceeded, CreatedAt: time.Now().UTC(),
			Model: "implementer-model",
			Definition: runs.AgentConfig{
				Name: "coder", Kind: factory.KindCoding, Image: "implementer-image",
			},
			PullRequest: &runs.PullRequest{
				URL: "https://github.com/agentarchdev/agentarch/pull/42", Number: 42,
				BaseCommit: "b9880a6f97a51840d6abb0168eea31af35c0dc84",
				HeadCommit: "abcdef0123456789abcdef0123456789abcdef01",
			},
		},
	}}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(&verifyBoard{card}), Runs: projection,
	}
	state := runQueryCard(t, in, []CardEvent{
		event("d1", "development"),
		{DeliveryID: "d2", Kind: EventColumnChanged, From: "development", To: "verify", Actor: "alice", OccurredAt: time.Now().UTC()},
	}, acts)
	if creator.count() != 2 {
		t.Fatalf("started %d runs, want development and verify; states=%+v", creator.count(), state.Runs)
	}
	req := creator.requests[1]
	if req.Agent != "verifier" || req.Stage != "verify" || req.Role != "verifier" {
		t.Fatalf("verify request = %+v, want the verifier role and agent", req)
	}
	if req.TargetRunID != runID ||
		req.TargetCommit != "abcdef0123456789abcdef0123456789abcdef01" ||
		req.TargetPullRequest == nil || req.TargetPullRequest.URL != "https://github.com/agentarchdev/agentarch/pull/42" ||
		req.TargetPullRequest.Number != 42 ||
		req.TargetPullRequest.BaseCommit != "b9880a6f97a51840d6abb0168eea31af35c0dc84" {
		t.Fatalf("verify targets = %s / %s / %+v", req.TargetRunID, req.TargetCommit, req.TargetPullRequest)
	}
	if req.SuccessColumn != "review" || req.FailureColumn != "development" {
		t.Fatalf("verify destinations = success %q failure %q", req.SuccessColumn, req.FailureColumn)
	}
	if state.Runs["verify"] == "" {
		t.Fatalf("state runs = %+v, want verify run recorded", state.Runs)
	}
}

func TestVerifyStageRefusesMissingHeadCommitWithoutStarting(t *testing.T) {
	in := verifyInput()
	card := newCardBoard()
	creator := &fakeCreator{}
	runID := "run-" + in.Card.Key() + "/development"
	projection := &fakeRuns{statuses: map[string]runs.Run{
		runID: {
			ID: runID, Status: runs.StatusSucceeded, CreatedAt: time.Now().UTC(),
			Definition: runs.AgentConfig{Name: "coder", Kind: factory.KindCoding},
			PullRequest: &runs.PullRequest{
				URL: "https://github.com/agentarchdev/agentarch/pull/42", Number: 42,
			},
		},
	}}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(&verifyBoard{card}), Runs: projection,
	}
	state := runQueryCard(t, in, []CardEvent{
		event("d1", "development"),
		{DeliveryID: "d2", Kind: EventColumnChanged, From: "development", To: "verify", Actor: "alice", OccurredAt: time.Now().UTC()},
	}, acts)
	if creator.count() != 1 {
		t.Fatalf("started %d runs, want only the development run", creator.count())
	}
	if _, started := state.Runs["verify"]; started {
		t.Fatalf("state runs = %+v, want no verify run", state.Runs)
	}
	posted := card.posted()
	if len(posted) != 2 || !strings.Contains(posted[0], "will work on this card") ||
		!strings.Contains(posted[1], "no head commit to verify") {
		t.Fatalf("comments = %v, want the start notice and head-commit refusal", posted)
	}
	if !strings.Contains(posted[1], "verify-refused:verify:1") {
		t.Fatalf("refusal = %q, want its fenced marker", posted[1])
	}
}

func TestVerifyStageRefusesWithoutPullRequest(t *testing.T) {
	in := verifyInput()
	card := newCardBoard()
	creator := &fakeCreator{}
	runID := "run-" + in.Card.Key() + "/development"
	projection := &fakeRuns{statuses: map[string]runs.Run{
		runID: {
			ID: runID, Status: runs.StatusSucceeded, CreatedAt: time.Now().UTC(),
			Definition: runs.AgentConfig{Name: "coder", Kind: factory.KindCoding},
		},
	}}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(&verifyBoard{card}), Runs: projection,
	}
	runQueryCard(t, in, []CardEvent{
		event("d1", "development"),
		{DeliveryID: "d2", Kind: EventColumnChanged, From: "development", To: "verify", Actor: "alice", OccurredAt: time.Now().UTC()},
	}, acts)
	if creator.count() != 1 {
		t.Fatalf("started %d runs, want only development", creator.count())
	}
	posted := card.posted()
	if len(posted) != 2 || !strings.Contains(posted[0], "will work on this card") ||
		!strings.Contains(posted[1], "no linked pull request") {
		t.Fatalf("comments = %v, want the start notice and pull-request refusal", posted)
	}
}

func TestResolveVerificationTargetSkipsVerifyRunsAndPicksLatest(t *testing.T) {
	now := time.Now().UTC()
	projection := &fakeRuns{statuses: map[string]runs.Run{
		"run-old": {ID: "run-old", CreatedAt: now.Add(-time.Hour), PullRequest: &runs.PullRequest{URL: "u", HeadCommit: "old"}},
		"run-new": {ID: "run-new", CreatedAt: now, PullRequest: &runs.PullRequest{URL: "u", HeadCommit: "new"}},
		"run-verify": {
			ID: "run-verify", CreatedAt: now.Add(time.Minute),
			Definition:  runs.AgentConfig{Kind: factory.KindVerify},
			PullRequest: &runs.PullRequest{URL: "v", HeadCommit: "verify"},
		},
	}}
	acts := &Activities{Runs: projection}
	target, err := acts.ResolveVerificationTarget(t.Context(), VerificationTargetRequest{
		Card:   CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"},
		RunIDs: []string{"run-old", "run-verify", "run-new"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !target.Found || target.RunID != "run-new" || target.TargetCommit != "new" {
		t.Fatalf("target = %+v, want latest implementing run", target)
	}
}

// A later implementing run with no linked PR is not the verification target:
// the latest coding run that produced a pull request and head commit is.
func TestResolveVerificationTargetSkipsLaterRunsWithoutCompletePR(t *testing.T) {
	now := time.Now().UTC()
	projection := &fakeRuns{statuses: map[string]runs.Run{
		"run-coding": {
			ID: "run-coding", CreatedAt: now.Add(-2 * time.Hour),
			Definition:  runs.AgentConfig{Kind: factory.KindCoding},
			PullRequest: &runs.PullRequest{URL: "https://github.com/o/r/pull/1", HeadCommit: "coding-commit"},
		},
		"run-plan": {
			ID: "run-plan", CreatedAt: now.Add(-time.Hour),
			Definition: runs.AgentConfig{Name: "planner", Kind: "agent"},
		},
		"run-review-agent": {
			ID: "run-review-agent", CreatedAt: now,
			Definition: runs.AgentConfig{Name: "reviewer", Kind: "agent"},
			PullRequest: &runs.PullRequest{URL: "https://github.com/o/r/pull/2",
				HeadCommit: "missing-head"},
		},
	}}
	// The newest linked run has a PR URL but no head commit, and the newest
	// implementing run has no PR at all. The older complete coding run wins.
	projection.statuses["run-review-agent"] = runs.Run{
		ID: "run-review-agent", CreatedAt: now,
		Definition:  runs.AgentConfig{Name: "reviewer", Kind: "agent"},
		PullRequest: &runs.PullRequest{URL: "https://github.com/o/r/pull/2"},
	}
	acts := &Activities{Runs: projection}
	target, err := acts.ResolveVerificationTarget(t.Context(), VerificationTargetRequest{
		RunIDs: []string{"run-plan", "run-coding", "run-review-agent"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !target.Found || target.RunID != "run-coding" || target.TargetCommit != "coding-commit" {
		t.Fatalf("target = %+v, want the latest complete implementing run", target)
	}
}

// With no complete target, a newer implementing run with no linked PR does not
// hide an older linked pull request missing its head commit.
func TestResolveVerificationTargetReportsMissingHeadOverMissingPR(t *testing.T) {
	now := time.Now().UTC()
	projection := &fakeRuns{statuses: map[string]runs.Run{
		"run-linked": {
			ID: "run-linked", CreatedAt: now.Add(-time.Hour),
			Definition:  runs.AgentConfig{Kind: factory.KindCoding},
			PullRequest: &runs.PullRequest{URL: "https://github.com/o/r/pull/1"},
		},
		"run-plan": {
			ID: "run-plan", CreatedAt: now,
			Definition: runs.AgentConfig{Name: "planner", Kind: "agent"},
		},
	}}
	acts := &Activities{Runs: projection}
	target, err := acts.ResolveVerificationTarget(t.Context(), VerificationTargetRequest{
		RunIDs: []string{"run-linked", "run-plan"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if target.Found || !target.MissingHead || target.RunID != "run-linked" {
		t.Fatalf("target = %+v, want missing head on the linked run", target)
	}
}
