package runcreate

import (
	"context"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runs"
)

func verifySnapshot() factory.Snapshot {
	snapshot := testSnapshot(factory.KindVerify)
	agent := snapshot.Agents["coder"]
	agent.Checks = []string{"make verify", "go test ./..."}
	snapshot.Agents["coder"] = agent
	snapshot.Compute = &factory.Compute{Mode: factory.ComputeModeEphemeral}
	snapshot.Settings.Board = &factory.BoardSettings{
		Provider: "github", ProjectNumber: "1", SuccessColumn: "Done", FailureColumn: "Blocked",
	}
	snapshot.Squad = &factory.Squad{
		Leader:  "coder",
		Members: []factory.SquadMember{{Role: "verifier", Agent: "coder"}},
		Stages: []factory.SquadStage{
			{Column: "verify", Action: factory.SquadActionVerify, Role: "verifier", OnSuccess: "review", OnFailure: "development"},
			{Column: "review", Action: factory.SquadActionHuman, Approvers: []string{"alice"}},
		},
	}
	return snapshot
}

func TestVerifyRunPinsTargetsComputeAndSuccessColumn(t *testing.T) {
	snapshot := verifySnapshot()
	store := runs.NewMemoryStore()
	rm := newFakeRunMeta()
	starter := &fakeStarter{}
	svc := newService(store, &fakeKeys{}, starter, snapshot)
	svc.deps.RunMeta = rm
	targetPR := &runs.PullRequest{
		URL: "https://github.com/agentarchdev/agentarch/pull/42", Number: 42,
		Branch: "agent/run-1", BaseCommit: "base", HeadCommit: "abc123",
	}
	result, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", Stage: "verify", Role: "verifier",
		TargetRunID: "run-1", TargetCommit: "abc123", TargetPullRequest: targetPR,
		SuccessColumn: "Pinned Review",
		ClaimID:       "card-1", Attempt: 2, Parent: "card-1",
	}, "k-verify", "h-verify")
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	run := result.Creation.Run
	if run.Compute != factory.ComputeModeEphemeral || run.Definition.Compute != factory.ComputeModeEphemeral {
		t.Fatalf("compute = %q / %q, want ephemeral", run.Compute, run.Definition.Compute)
	}
	if run.TargetRunID != "run-1" || run.TargetCommit != "abc123" ||
		run.TargetPullRequest == nil || run.TargetPullRequest.URL != targetPR.URL ||
		run.TargetPullRequest.Number != 42 || run.TargetPullRequest.BaseCommit != "base" {
		t.Fatalf("targets = %q %q %+v", run.TargetRunID, run.TargetCommit, run.TargetPullRequest)
	}
	if run.Definition.Kind != factory.KindVerify || !run.Definition.Verify() {
		t.Fatalf("definition kind = %q", run.Definition.Kind)
	}
	if got := run.Definition.Checks; len(got) != 2 || got[0] != "make verify" || got[1] != "go test ./..." {
		t.Fatalf("definition checks = %v, want the pinned bundle checks", got)
	}
	start := starter.starts[0]
	if got := start.Run.Definition.Checks; len(got) != 2 || got[0] != "make verify" {
		t.Fatalf("start run definition checks = %v, want the pinned bundle checks", got)
	}
	if start.Board == nil || start.Board.SuccessColumn != "Pinned Review" || start.Board.FailureColumn != "development" {
		t.Fatalf("board = %+v, want pinned success and stage failure", start.Board)
	}
	if start.Run.Compute != factory.ComputeModeEphemeral {
		t.Fatalf("start run compute = %q", start.Run.Compute)
	}
	record, ok := rm.get(run.ID)
	if !ok {
		t.Fatal("verify run wrote no metadata record")
	}
	if record.Compute != factory.ComputeModeEphemeral || record.TargetRunID != "run-1" || record.TargetCommit != "abc123" ||
		record.TargetPullRequest == nil || record.TargetPullRequest.URL != targetPR.URL || record.TargetPullRequest.HeadCommit != "abc123" {
		t.Fatalf("metadata = %+v", record)
	}
	if len(run.Lessons) != 0 || len(run.Definition.Lessons) != 0 {
		t.Fatalf("verify run selected lessons: %+v", run.Definition.Lessons)
	}
}

func TestVerifyRunUsesStageSuccessAndWorkspaceFailureWithoutPins(t *testing.T) {
	svc := newService(runs.NewMemoryStore(), &fakeKeys{}, &fakeStarter{}, verifySnapshot())
	resolved, err := svc.resolveAgent(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", Stage: "verify", Role: "verifier",
		TargetRunID: "run-1", TargetCommit: "abc123",
		TargetPullRequest: &runs.PullRequest{URL: "https://example.test/pr/1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	board := resolved.boardConfigPinned("verify", "", "")
	if board.SuccessColumn != "review" || board.FailureColumn != "development" {
		t.Fatalf("board = %+v, want stage on_success and on_failure", board)
	}
}

func TestVerifyRunRefusesMissingTargetsBeforeAnySideEffect(t *testing.T) {
	pr := &runs.PullRequest{URL: "https://example.test/pr/1"}
	cases := []struct {
		name string
		req  Request
		want string
	}{
		{"missing target run", Request{WorkspaceID: "ws", Agent: "coder", TargetCommit: "abc", TargetPullRequest: pr}, "target run id"},
		{"missing target commit", Request{WorkspaceID: "ws", Agent: "coder", TargetRunID: "run-1", TargetPullRequest: pr}, "target commit"},
		{"missing target pull request", Request{WorkspaceID: "ws", Agent: "coder", TargetRunID: "run-1", TargetCommit: "abc"}, "target pull request"},
		{"missing pull request url", Request{WorkspaceID: "ws", Agent: "coder", TargetRunID: "run-1", TargetCommit: "abc", TargetPullRequest: &runs.PullRequest{}}, "target pull request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFaultStore()
			keys := &fakeKeys{}
			starter := &fakeStarter{}
			svc := newService(store, keys, starter, verifySnapshot())
			_, err := svc.Create(context.Background(), tc.req, "k-"+tc.name, "h")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Create() error = %v, want %q", err, tc.want)
			}
			var failure *Failure
			if ok := errorAs(err, &failure); !ok || !failure.Refused {
				t.Fatalf("failure = %+v, want refused", err)
			}
			if keys.generated != 0 || len(starter.starts) != 0 {
				t.Fatalf("side effects: keys=%d starts=%d", keys.generated, len(starter.starts))
			}
		})
	}
}

func TestVerifyRunRequiresRepository(t *testing.T) {
	svc := newService(runs.NewMemoryStore(), &fakeKeys{}, &fakeStarter{}, verifySnapshot())
	svc.deps.Repositories = nil
	_, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", TargetRunID: "run-1", TargetCommit: "abc",
		TargetPullRequest: &runs.PullRequest{URL: "https://example.test/pr/1"},
	}, "k-repo", "h")
	if err == nil || !strings.Contains(err.Error(), "verify bundle but has no repository") {
		t.Fatalf("error = %v, want missing repository refusal", err)
	}
}

func errorAs(err error, target **Failure) bool {
	failure, ok := err.(*Failure)
	if ok {
		*target = failure
	}
	return ok
}

func TestSpecialistStageVerifyRunAllowsNoTargetRun(t *testing.T) {
	svc := newService(runs.NewMemoryStore(), &fakeKeys{}, &fakeStarter{}, verifySnapshot())
	_, err := svc.resolveAgent(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", Stage: "specialist/security-review",
		Repository: "owner/repo", TargetCommit: "abc123",
		TargetPullRequest: &runs.PullRequest{URL: "https://example.test/pr/1", Number: 1},
	})
	if err != nil && strings.Contains(err.Error(), "target run id") {
		t.Fatalf("specialist stage still requires a target run id: %v", err)
	}
}
