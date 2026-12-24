package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/sandbox"
	"go.temporal.io/sdk/testsuite"
)

func codingInput() Input {
	in := testInputWithRef()
	in.Definition = runs.AgentConfig{Name: "coder", Kind: "coding", Model: "deepseek-flash"}
	in.ApprovalTimeout = time.Hour
	in.Repository = "agentarchdev/agentarch"
	return in
}

type fakeGitTokens struct {
	token     string
	readToken string
	err       error
	got       [2]string
	readGot   [2]string
	tokens    int
	readOnly  int
}

func (f *fakeGitTokens) Token(_ context.Context, workspace, repository string) (string, error) {
	f.got = [2]string{workspace, repository}
	f.tokens++
	return f.token, f.err
}

func (f *fakeGitTokens) ReadOnlyToken(_ context.Context, workspace, repository string) (string, error) {
	f.readGot = [2]string{workspace, repository}
	f.readOnly++
	if f.readToken == "" {
		return f.token, f.err
	}
	return f.readToken, f.err
}

func (f *fakeGitTokens) RefreshToken(_ context.Context, workspace, repository string, readOnly bool) (string, error) {
	f.got = [2]string{workspace, repository}
	if readOnly {
		f.readOnly++
		if f.readToken == "" {
			return f.token, f.err
		}
		return f.readToken, f.err
	}
	f.tokens++
	return "ghs_refreshed", f.err
}

func TestActivitiesRefreshGitTokenForLiveRepositoryRun(t *testing.T) {
	env := newTestEnv(t)
	tokens := &fakeGitTokens{token: "ghs_test"}
	env.activities.GitTokens = tokens
	run, err := env.store.Get(context.Background(), testRunID)
	if err != nil {
		t.Fatalf("get seeded run: %v", err)
	}
	run.Repository = "agentarchdev/agentarch"
	run.Definition = runs.AgentConfig{Name: "coder", Kind: "coding"}
	if err := env.store.Update(context.Background(), run); err != nil {
		t.Fatalf("update seeded run: %v", err)
	}
	if err := env.activities.refreshGitTokenOnce(context.Background(), sandbox.RunRef{Name: "run-" + testRunID}); err != nil {
		t.Fatalf("refreshGitTokenOnce() error = %v", err)
	}
	env.runtime.mu.Lock()
	defer env.runtime.mu.Unlock()
	if len(env.runtime.refreshedToken) != 1 || env.runtime.refreshedToken[0] != "ghs_refreshed" {
		t.Fatalf("refreshed tokens = %v, want ghs_refreshed", env.runtime.refreshedToken)
	}
}

// A coding run reads the card after approval and before the Sandbox. The card
// text is the run's task, not a hidden prompt.
func TestRunWorkflowReadsTheCardIntoTheRun(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	env.activities.Cards = &fakeCardReader{card: Card{
		Title: "Fix the parser",
		Body:  "The parser drops the last line.",
		URL:   "https://github.com/orgs/agentarchdev/projects/1",
	}}
	tokens := &fakeGitTokens{token: "ghs_test"}
	env.activities.GitTokens = tokens
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: strings.Join([]string{
		"agentarch-run: branch agentarch/run-" + testRunID,
		"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/9",
		"agentarch-run: result opened",
	}, "\n")}}
	withHandoff(env, nil)

	view, err := env.executeInput(t, codingInput(), func(env *testsuite.TestWorkflowEnvironment) {
		signalApproval(env, ApprovalSignal{Decision: runs.ApprovalApprove})
	})
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded; error %v", view.Run.Status, view.Run.Error)
	}

	creates := env.runtime.createRequests()
	if len(creates) != 1 {
		t.Fatalf("runtime Create calls = %d, want 1", len(creates))
	}
	if creates[0].Task != "The parser drops the last line." || creates[0].CardTitle != "Fix the parser" {
		t.Fatalf("RunRequest task = %q title = %q, want the card text", creates[0].Task, creates[0].CardTitle)
	}
	if creates[0].CardURL != "https://github.com/orgs/agentarchdev/projects/1" {
		t.Fatalf("RunRequest card URL = %q, want the card", creates[0].CardURL)
	}
	if creates[0].GitToken != "ghs_test" {
		t.Fatalf("RunRequest git token = %q, want the minted token", creates[0].GitToken)
	}
	if creates[0].Repository != "agentarchdev/agentarch" {
		t.Fatalf("RunRequest repository = %q, want the pinned repository", creates[0].Repository)
	}
	if tokens.got != [2]string{"ws-1", "agentarchdev/agentarch"} {
		t.Fatalf("token request = %v, want the workspace and repository", tokens.got)
	}

	if view.Run.PullRequest == nil || view.Run.PullRequest.URL != "https://github.com/agentarchdev/agentarch/pull/9" {
		t.Fatalf("run pull request = %+v, want the artifact marker", view.Run.PullRequest)
	}
	if view.Run.PullRequest.Number != 9 {
		t.Fatalf("pull request number = %d, want 9", view.Run.PullRequest.Number)
	}
}

// No repository credential means no pod: a coding run that cannot push must
// not spend money on a harness.
func TestRunWorkflowGitTokenFailureEndsBeforeTheSandbox(t *testing.T) {
	env := newTestEnv(t)
	env.activities.Cards = &fakeCardReader{card: Card{Body: "do the work"}}
	env.activities.GitTokens = &fakeGitTokens{err: errors.New("git access is not configured: Secret control-plane/agentarch-git-ws-1: not found")}
	withHandoff(env, nil)

	view, err := env.executeInput(t, codingInput(), func(env *testsuite.TestWorkflowEnvironment) {
		signalApproval(env, ApprovalSignal{Decision: runs.ApprovalApprove})
	})
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	if view.Run.Error == nil || !strings.Contains(*view.Run.Error, "git access is not configured") {
		t.Fatalf("run error = %q, want the credential failure", *view.Run.Error)
	}
	if creates := env.runtime.createRequests(); len(creates) != 0 {
		t.Fatalf("runtime Create calls = %d, want none", len(creates))
	}
}

// An unreadable card fails the run before a pod exists: no spend, no branch.
func TestRunWorkflowCardFailureEndsBeforeTheSandbox(t *testing.T) {
	env := newTestEnv(t)
	env.activities.Cards = &fakeCardReader{err: errors.New("Secret control-plane/agentarch-github-ws-1: not found")}
	fake := withHandoff(env, nil)

	view, err := env.executeInput(t, codingInput(), func(env *testsuite.TestWorkflowEnvironment) {
		signalApproval(env, ApprovalSignal{Decision: runs.ApprovalApprove})
	})
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	if view.Run.Error == nil || !strings.Contains(*view.Run.Error, "read card PVTI_123") {
		t.Fatalf("run error = %v, want the card failure", view.Run.Error)
	}
	if creates := env.runtime.createRequests(); len(creates) != 0 {
		t.Fatalf("runtime Create calls = %d, want none", len(creates))
	}
	calls := fake.requests()
	if len(calls) != 1 || calls[0].Status != "failed" || calls[0].PullRequest != nil {
		t.Fatalf("handoff calls = %+v, want one failed landing without a pull request", calls)
	}
}

// The card is only read after approval. A rejected coding run must not touch
// the board.
func TestRunWorkflowRejectedCodingRunDoesNotReadTheCard(t *testing.T) {
	env := newTestEnv(t)
	reader := &fakeCardReader{card: Card{Body: "should not be read"}}
	env.activities.Cards = reader
	withHandoff(env, nil)

	view, err := env.executeInput(t, codingInput(), func(env *testsuite.TestWorkflowEnvironment) {
		signalApproval(env, ApprovalSignal{Decision: runs.ApprovalReject})
	})
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusCanceled {
		t.Fatalf("status = %q, want canceled", view.Run.Status)
	}
	if reader.got.Item != "" {
		t.Fatalf("card reader called with %+v, want no read before approval", reader.got)
	}
}

// The card reader result must not become workflow history beyond the text the
// run needs; the activity is called with plain identifiers only.
func TestReadCardActivityUsesWorkflowSafePayload(t *testing.T) {
	reader := &fakeCardReader{card: Card{Body: "body"}}
	activities := &Activities{Cards: reader}
	if _, err := activities.ReadCard(context.Background(), CardRequest{
		WorkspaceID: "ws-1", Provider: "github", Board: "7", Item: "PVTI_1",
	}); err != nil {
		t.Fatalf("ReadCard() unexpected error: %v", err)
	}
}

func TestCodingRunCarriesReworkFeedbackToThePod(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	env.activities.GitTokens = &fakeGitTokens{token: "ghs_test"}
	env.activities.Cards = &fakeCardReader{card: Card{Title: "Fix it", Body: "Card body"}}
	withHandoff(env, nil)
	in := codingInput()
	in.ApprovalTimeout = 0
	in.CardTitle = "Fix it"
	in.CardBody = "Card body"
	in.Feedback = "Reviewer feedback: the nil branch panics"
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: strings.Join([]string{
		"agentarch-run: markers-begin ok",
		"agentarch-run: branch agentarch/run-run-1",
		"agentarch-run: head-commit 0123456789abcdef0123456789abcdef01234567",
		"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/9",
		"agentarch-run: result implemented",
		"agentarch-run: markers-end ok",
	}, "\n")}}
	if _, err := env.executeInput(t, in, nil); err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	creates := env.runtime.createRequests()
	if len(creates) != 1 || !strings.Contains(creates[0].Feedback, "the nil branch panics") {
		t.Fatalf("sandbox feedback = %+v, want the rework feedback", creates)
	}
}

func TestCodingRunPinsGateFixAttemptsIntoRuntimeRequest(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	env.activities.Cards = &fakeCardReader{card: Card{Title: "Fix", Body: "Do it"}}
	env.activities.GitTokens = &fakeGitTokens{token: "ghs_test"}
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: strings.Join([]string{
		"agentarch-run: branch agentarch/run-" + testRunID,
		"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/9",
		"agentarch-run: result opened",
	}, "\n")}}
	withHandoff(env, nil)
	in := codingInput()
	in.Definition.GateCommands = []string{"true"}
	in.Definition.GateFixAttempts = 4
	_, err := env.executeInput(t, in, func(env *testsuite.TestWorkflowEnvironment) {
		signalApproval(env, ApprovalSignal{Decision: runs.ApprovalApprove})
	})
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	creates := env.runtime.createRequests()
	if len(creates) != 1 || creates[0].GateFixAttempts != 4 {
		t.Fatalf("runtime create requests = %+v, want GateFixAttempts=4", creates)
	}
}
