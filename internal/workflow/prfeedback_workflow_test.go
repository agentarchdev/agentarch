package workflow

import (
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/sandbox"
	"go.temporal.io/sdk/testsuite"
)

func followUpInput(originalRunID string) Input {
	in := codingInput()
	in.ApprovalTimeout = 0
	in.PRUpdate = true
	in.Branch = runs.RunBranchPrefix + originalRunID
	in.CardKey = "card-ws-1-7-PVTI_123"
	in.ClaimID = "card-ws-1-7-PVTI_123"
	in.FencingToken = 5
	in.PRFeedback = &runs.PRFeedback{
		Source:            runs.FeedbackSourceCheckRun,
		Repository:        "agentarchdev/agentarch",
		PullRequestNumber: 9,
		HeadSHA:           strings.Repeat("a", 40),
		Branch:            in.Branch,
		OriginalRunID:     originalRunID,
		CheckName:         "verify",
		CheckConclusion:   "failure",
	}
	return in
}

func followUpEnv(t *testing.T, states ...sandbox.RunState) (*testEnv, *captureDecisions, *captureStops, *workflowCardClaims) {
	t.Helper()
	env := newTestEnv(t, states...)
	decisions := &captureDecisions{}
	stops := &captureStops{}
	claims := &workflowCardClaims{}
	env.activities.Cards = &fakeCardReader{card: Card{Title: "Fix the verifier", Body: "The verifier failed."}}
	env.activities.GitTokens = &fakeGitTokens{token: "ghs_test"}
	env.activities.Decisions = decisions
	env.activities.PRStops = stops
	env.activities.CardClaims = claims
	withHandoff(env, nil)
	return env, decisions, stops, claims
}

func stopEntries(entries []ledger.Entry) []ledger.Entry {
	var stops []ledger.Entry
	for _, entry := range entries {
		if entry.Kind == "pr_fix_stopped" {
			stops = append(stops, entry)
		}
	}
	return stops
}

func TestFollowUpWorkflowNoChangeRecordsStopAndKeepsTerminalStatus(t *testing.T) {
	env, decisions, stops, _ := followUpEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: strings.Join([]string{
		"agentarch-run: markers-begin nochange",
		"agentarch-run: branch agentarch/run-run-original",
		"agentarch-run: base-commit 0123456789abcdef0123456789abcdef01234567",
		"agentarch-run: head-commit 0123456789abcdef0123456789abcdef01234567",
		"agentarch-run: stopped no_change",
		"agentarch-run: result no changes were needed",
		"agentarch-run: markers-end nochange",
	}, "\n")}}

	view, err := env.executeInput(t, followUpInput("run-original"), nil)
	if err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	if view.Run.Status != runs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded; error %v", view.Run.Status, view.Run.Error)
	}
	if view.Run.Error != nil {
		t.Fatalf("run error = %v, want none for an accepted no_change stop", *view.Run.Error)
	}
	entries := stopEntries(decisions.entries)
	if len(entries) != 1 {
		t.Fatalf("stop entries = %d, want 1; all entries %+v", len(entries), decisions.entries)
	}
	outcome := entries[0].Outcome.(map[string]any)
	if outcome["stop_reason"] != "no_change" {
		t.Fatalf("stop_reason = %#v, want no_change", outcome["stop_reason"])
	}
	if len(stops.cardBodies) != 1 || len(stops.prBodies) != 1 {
		t.Fatalf("stop comments card=%d pr=%d, want one each", len(stops.cardBodies), len(stops.prBodies))
	}
	if !strings.Contains(stops.cardBodies[0], "made no changes") {
		t.Fatalf("card stop body = %q", stops.cardBodies[0])
	}
}

func TestFollowUpWorkflowSucceededWithoutPRRecordsFailedStopAndError(t *testing.T) {
	env, decisions, stops, _ := followUpEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	// A marker outside a valid frame is untrusted: an unframed harness line
	// cannot turn a run with no pull request into an accepted stop.
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: "agentarch-run: markers-begin n\nagentarch-run: stopped no_change\nagentarch-run: markers-end wrong\n"}}

	view, err := env.executeInput(t, followUpInput("run-original"), nil)
	if err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	if view.Run.Status != runs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded (the stop records the failure)", view.Run.Status)
	}
	if view.Run.Error == nil || !strings.Contains(*view.Run.Error, "without a pull request or a no-change stop") {
		t.Fatalf("run error = %v, want the failed follow-up detail", view.Run.Error)
	}
	entries := stopEntries(decisions.entries)
	if len(entries) != 1 {
		t.Fatalf("stop entries = %d, want 1", len(entries))
	}
	outcome := entries[0].Outcome.(map[string]any)
	if outcome["stop_reason"] != "failed" {
		t.Fatalf("stop_reason = %#v, want failed", outcome["stop_reason"])
	}
	if len(stops.cardBodies) != 1 || len(stops.prBodies) != 1 {
		t.Fatalf("stop comments card=%d pr=%d, want one each", len(stops.cardBodies), len(stops.prBodies))
	}
}

func TestFollowUpWorkflowCanceledRecordsCanceledStop(t *testing.T) {
	env, decisions, stops, _ := followUpEnv(t, sandbox.RunPending, sandbox.RunRunning)
	env.activities.Logs = &fakeLogs{}

	view, err := env.executeInput(t, followUpInput("run-original"), func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			env.CancelWorkflow()
		}, 20*time.Millisecond)
	})
	if err != nil && !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("workflow error: %v", err)
	}
	if view.Run.Status != runs.StatusCanceled {
		t.Fatalf("status = %q, want canceled", view.Run.Status)
	}
	entries := stopEntries(decisions.entries)
	if len(entries) != 1 {
		t.Fatalf("stop entries = %d, want 1; entries %+v", len(entries), decisions.entries)
	}
	outcome := entries[0].Outcome.(map[string]any)
	if outcome["stop_reason"] != "canceled" {
		t.Fatalf("stop_reason = %#v, want canceled", outcome["stop_reason"])
	}
	if len(stops.cardBodies) != 1 || len(stops.prBodies) != 1 {
		t.Fatalf("stop comments card=%d pr=%d, want one each", len(stops.cardBodies), len(stops.prBodies))
	}
}

func TestFollowUpWorkflowSucceededWithPRLinksBranchAndOriginalRun(t *testing.T) {
	env, decisions, stops, claims := followUpEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: strings.Join([]string{
		"agentarch-run: markers-begin success",
		"agentarch-run: branch agentarch/run-run-original",
		"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/9",
		"agentarch-run: base-commit 0123456789abcdef0123456789abcdef01234567",
		"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
		"agentarch-run: result fixed the failing check",
		"agentarch-run: markers-end success",
	}, "\n")}}

	view, err := env.executeInput(t, followUpInput("run-original"), nil)
	if err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	if view.Run.Status != runs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded; error %v", view.Run.Status, view.Run.Error)
	}
	if view.Run.PullRequest == nil || view.Run.PullRequest.Number != 9 {
		t.Fatalf("run pull request = %+v, want PR 9", view.Run.PullRequest)
	}
	if len(stopEntries(decisions.entries)) != 0 || len(stops.cardBodies) != 0 || len(stops.prBodies) != 0 {
		t.Fatalf("stop recorded for a successful push: entries=%+v stops=%+v", decisions.entries, stops)
	}
	if len(claims.links) != 1 {
		t.Fatalf("pull request links = %+v, want 1", claims.links)
	}
	link := claims.links[0]
	if link.RunID != testRunID || link.Repo != "agentarchdev/agentarch" || link.Number != 9 ||
		link.Branch != "agentarch/run-run-original" || link.OriginalRunID != "run-original" ||
		!link.FollowUp || link.HeadCommit != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("link = %+v, want the follow-up identity preserved", link)
	}
}
