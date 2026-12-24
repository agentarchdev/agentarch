package cardworkflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/checkstatus"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type fakePRDiff struct {
	summary string
	digest  string
	err     error
}

func (f *fakePRDiff) DiffSummary(_ context.Context, _, _ string, _ int) (string, string, error) {
	return f.summary, f.digest, f.err
}

type fakeGateChecks struct {
	checks []checkstatus.Check
	err    error
}

func (f *fakeGateChecks) List(_ context.Context, _, _ string) ([]checkstatus.Check, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.checks, nil
}

func TestGateEvidenceRendersVerificationChecksAndDiffAtReviewGate(t *testing.T) {
	card := newGateBoard()
	creator := &fakeCreator{}
	now := time.Now().UTC()
	runID := "run-" + "card-ws-7-PVTI_1/development"
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(card),
		Runs: &fakeRuns{statuses: map[string]runs.Run{
			runID: {
				ID: runID, CreatedAt: now, Repository: "agentarchdev/agentarch",
				Definition: runs.AgentConfig{Name: "coder", Kind: "coding"},
				PullRequest: &runs.PullRequest{
					URL: "https://github.com/agentarchdev/agentarch/pull/7", Number: 7,
					HeadCommit: "abcdef0123456789", Branch: "agentarch/run-run-1",
				},
			},
			"run-verify": {
				ID: "run-verify", CreatedAt: now.Add(time.Minute), Repository: "agentarchdev/agentarch",
				Definition:   runs.AgentConfig{Name: "verifier", Kind: "verify"},
				TargetCommit: "abcdef0123456789",
				Verification: &runs.VerificationResult{
					Result:   "pass",
					Findings: json.RawMessage(`{"issues":[],"review":"diff looks safe"}`),
				},
			},
		}},
		PRReader: &fakePRReader{state: PRState{
			State: "open", HeadSHA: "abcdef0123456789", HeadRef: "agentarch/run-run-1",
			HeadRepo: "agentarchdev/agentarch", BaseRepo: "agentarchdev/agentarch",
			URL: "https://github.com/agentarchdev/agentarch/pull/7",
		}},
		PRDiff: &fakePRDiff{summary: "M internal/loader.go (+4 -1)\n+ add validation", digest: "sha256:diff"},
		Checks: &fakeGateChecks{checks: []checkstatus.Check{
			{Name: "unit", Status: "completed", Conclusion: "success"},
		}},
	}
	in := gateInput()
	in.RequiredChecks = []string{"unit"}
	in.State = &CardState{
		ChildSettlement:   1,
		GatePatch:         1,
		ReworkPatch:       1,
		ClaimPatch:        1,
		GateEvidencePatch: 1,
		Stage:             "development",
		Attempt:           1,
		Runs:              map[string]string{"development": runID, "verify": "run-verify"},
	}
	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "development", "review", "pm", "User"),
	}, acts)
	if state.Gate == nil || state.Gate.Evidence == nil {
		t.Fatalf("gate = %+v, want parked with evidence", state.Gate)
	}
	evidence := state.Gate.Evidence
	if evidence.Verdict != GateVerdictPass || evidence.Verification == nil || evidence.Verification.Result != "pass" ||
		evidence.Checks == nil || !evidence.Checks.Ready || evidence.DiffDigest != "sha256:diff" {
		t.Fatalf("evidence = %+v", evidence)
	}
	body := strings.Join(card.bodies(), "\n")
	for _, want := range []string{
		"Review evidence: PASS", "Evidence route: advance", "Verification: **pass**",
		"Required checks: **ready**", "Diff summary", "add validation", "diff looks safe",
		"move out of this gate is still the approval",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("park comment missing %q:\n%s", want, body)
		}
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs, want none at a human gate", creator.count())
	}
}

func TestGateEvidenceFailsOnVerificationOrChecksAndRecommendsRework(t *testing.T) {
	now := time.Now().UTC()
	runID := "run-dev"
	acts := &Activities{
		Runs: staticRunProjection{run: runs.Run{
			ID: runID, CreatedAt: now, Repository: "agentarchdev/agentarch",
			Definition: runs.AgentConfig{Name: "coder", Kind: "coding"},
			PullRequest: &runs.PullRequest{
				URL: "https://github.com/agentarchdev/agentarch/pull/7", Number: 7,
				HeadCommit: "abcdef0123456789", Branch: "agentarch/run-run-1",
			},
		}},
		PRReader: &fakePRReader{state: PRState{State: "open", HeadSHA: "abcdef0123456789",
			HeadRepo: "agentarchdev/agentarch", BaseRepo: "agentarchdev/agentarch",
			URL: "https://github.com/agentarchdev/agentarch/pull/7"}},
		PRDiff: &fakePRDiff{summary: "M a.go\n+ one", digest: "sha256:d"},
		Checks: &fakeGateChecks{checks: []checkstatus.Check{
			{Name: "unit", Status: "completed", Conclusion: "success"},
			{Name: "lint", Status: "completed", Conclusion: "failure"},
		}},
	}
	evidence, err := acts.CollectGateEvidence(context.Background(), GateEvidenceRequest{
		Card: CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"}, Workspace: "ws",
		RunIDs: []string{runID}, RequiredChecks: []string{"unit", "lint"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Verdict != GateVerdictFail || evidence.Checks == nil || evidence.Checks.Ready ||
		len(evidence.Checks.Failed) != 1 || evidence.Checks.Failed[0] != "lint" {
		t.Fatalf("evidence = %+v, want failed required-check evidence", evidence)
	}
	text := gateEvidenceText(&evidence, []string{"done"}, []string{"development"}, 3)
	if !strings.Contains(text, "Evidence route: rework \"development\"") ||
		!strings.Contains(text, "Required checks: **not ready**") {
		t.Fatalf("evidence text = %q", text)
	}

	verifyFail, err := acts.CollectGateEvidence(context.Background(), GateEvidenceRequest{
		Card: CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"}, Workspace: "ws",
		RunIDs: []string{runID},
	})
	if err == nil && verifyFail.Verdict != GateVerdictUnknown {
		// Without a verify run or required checks the gate has no verdict.
		t.Fatalf("evidence without verify/checks = %+v, want unknown", verifyFail)
	}
}
