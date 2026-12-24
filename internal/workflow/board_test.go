package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/board/githubapp"
	"github.com/agentarchdev/agentarch/internal/boardconfig"
	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/sandbox"
)

// executeWith runs the workflow with a specific input. execute in
// workflow_test.go always uses testInput.
func (e *testEnv) executeWith(t *testing.T, in Input, setup func(*testsuite.TestWorkflowEnvironment)) (runs.View, error) {
	t.Helper()

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(RunWorkflow)
	env.RegisterActivity(e.activities)
	if setup != nil {
		setup(env)
	}
	env.ExecuteWorkflow(RunWorkflow, in)

	workflowErr := env.GetWorkflowError()
	var view runs.View
	resultErr := env.GetWorkflowResult(&view)
	if resultErr != nil {
		return runs.View{}, errors.Join(workflowErr, resultErr)
	}
	return view, workflowErr
}

// fakeHandoff records what the workflow asked for and what had already
// happened when it asked.
type fakeHandoff struct {
	mu      sync.Mutex
	keys    *fakeKeys
	calls   []handoff.Request
	revokes []int
	err     error
	outcome handoff.Outcome
}

func (f *fakeHandoff) Handoff(_ context.Context, req handoff.Request) (handoff.Outcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	if f.keys != nil {
		f.revokes = append(f.revokes, len(f.keys.deletedKeys()))
	}
	if f.err != nil {
		return f.outcome, f.err
	}
	return handoff.Outcome{Column: "Review", Moved: true, Commented: true}, nil
}

func (f *fakeHandoff) requests() []handoff.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]handoff.Request(nil), f.calls...)
}

func testInputWithRef() Input {
	in := testInput()
	in.ExternalRef = &runs.ExternalRef{Provider: "github", Board: "7", Item: "PVTI_123"}
	return in
}

// withHandoff installs a fake on the environment and returns it.
func withHandoff(env *testEnv, err error) *fakeHandoff {
	fake := &fakeHandoff{keys: env.keys, err: err}
	env.activities.Handoff = fake
	return fake
}

// The board mapping is pinned into the workflow input at create, so the
// handoff reads it from history rather than a snapshot that may have changed.
func TestHandoffCarriesThePinnedBoardMapping(t *testing.T) {
	env := newTestEnv(t, sandbox.RunSucceeded)
	fake := withHandoff(env, nil)

	in := testInputWithRef()
	in.Board = &runs.BoardConfig{
		Provider:      "github",
		ProjectNumber: "7",
		SuccessColumn: "Review",
		FailureColumn: "Blocked",
	}
	if _, err := env.executeWith(t, in, nil); err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	calls := fake.requests()
	if len(calls) != 1 {
		t.Fatalf("handoff calls = %d, want 1", len(calls))
	}
	if calls[0].Mapping == nil {
		t.Fatal("handoff request has no pinned mapping")
	}
	want := handoff.Mapping{ProjectNumber: "7", SuccessColumn: "Review", FailureColumn: "Blocked"}
	if *calls[0].Mapping != want {
		t.Fatalf("mapping = %+v, want %+v", *calls[0].Mapping, want)
	}
}

// A run without a pinned mapping uses the deprecated ConfigMap fallback.
func TestHandoffWithoutAPinnedMappingFallsBack(t *testing.T) {
	env := newTestEnv(t, sandbox.RunSucceeded)
	fake := withHandoff(env, nil)

	if _, err := env.executeWith(t, testInputWithRef(), nil); err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	calls := fake.requests()
	if len(calls) != 1 {
		t.Fatalf("handoff calls = %d, want 1", len(calls))
	}
	if calls[0].Mapping != nil {
		t.Fatalf("mapping = %+v, want nil so the handoff falls back", calls[0].Mapping)
	}
}

// The workspace's human stage columns are pinned into the workflow input at
// create, and every run carries them to its handoff, whatever created it: a
// public create names no stage and a child run carries its parent's stage, yet
// neither may move a card out of a human column.
func TestHandoffCarriesTheHumanColumnsForEveryRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Input)
	}{
		{"a public create", func(in *Input) {}},
		{"a child run", func(in *Input) {
			in.Stage = "In Progress"
			in.Parent = "card-ws-1-7-PVTI_1"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, sandbox.RunSucceeded)
			fake := withHandoff(env, nil)

			in := testInputWithRef()
			in.HumanColumns = []string{"Review", "Sign-off"}
			tc.edit(&in)
			if _, err := env.executeWith(t, in, nil); err != nil {
				t.Fatalf("workflow error = %v", err)
			}
			calls := fake.requests()
			if len(calls) != 1 {
				t.Fatalf("handoff calls = %d, want 1", len(calls))
			}
			got := calls[0]
			if len(got.HumanColumns) != 2 || got.HumanColumns[0] != "Review" || got.HumanColumns[1] != "Sign-off" {
				t.Fatalf("human columns = %v, want the workspace's human stage columns", got.HumanColumns)
			}
			if got.StartedColumn != "" {
				t.Fatalf("started column = %q, want none: %s carries no started column", got.StartedColumn, tc.name)
			}
		})
	}
}

func TestHandoffRunsAfterRevokeForSuccess(t *testing.T) {
	env := newTestEnv(t, sandbox.RunSucceeded)
	fake := withHandoff(env, nil)

	view, err := env.executeWith(t, testInputWithRef(), nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded", view.Run.Status)
	}

	calls := fake.requests()
	if len(calls) != 1 {
		t.Fatalf("handoff calls = %d, want 1", len(calls))
	}
	got := calls[0]
	if got.Status != "succeeded" {
		t.Fatalf("handoff status = %q, want succeeded", got.Status)
	}
	if got.Ref.Item != "PVTI_123" || got.Ref.Board != "7" || got.WorkspaceID != "ws-1" {
		t.Fatalf("handoff request = %+v, want the run's workspace and card", got)
	}
	// The revoke must win the race with the board: a stalled board call must
	// never keep a key alive.
	if fake.revokes[0] != 1 {
		t.Fatalf("keys revoked before handoff = %d, want 1", fake.revokes[0])
	}
	if view.Run.Error != nil {
		t.Fatalf("run error = %q, want none", *view.Run.Error)
	}
}

func TestCanceledRunStillHandsOff(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning)
	fake := withHandoff(env, nil)

	view, err := env.executeWith(t, testInputWithRef(), func(e *testsuite.TestWorkflowEnvironment) {
		e.RegisterDelayedCallback(func() { e.CancelWorkflow() }, 20*time.Millisecond)
	})
	if err != nil && !temporal.IsCanceledError(err) {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusCanceled {
		t.Fatalf("status = %q, want canceled", view.Run.Status)
	}
	calls := fake.requests()
	if len(calls) != 1 {
		t.Fatalf("handoff calls = %d, want 1 for a canceled run", len(calls))
	}
	if calls[0].Status != "canceled" {
		t.Fatalf("handoff status = %q, want canceled", calls[0].Status)
	}
}

func TestUnconfirmedHandoffIsAppendedToTheRunError(t *testing.T) {
	env := newTestEnv(t, sandbox.RunFailed)
	// The pod failed without exhausting the budget, so the run already carries
	// an error before the handoff runs.
	fake := withHandoff(env, fmt.Errorf("handoff: move card: %w", board.ErrUnconfirmed))

	view, err := env.executeWith(t, testInputWithRef(), nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	if len(fake.requests()) == 0 {
		t.Fatal("handoff was never attempted")
	}
	if view.Run.Error == nil {
		t.Fatal("run error is nil, want the pod failure plus the board doubt")
	}
	message := *view.Run.Error
	if !strings.Contains(message, "agent pod exited unsuccessfully") {
		t.Fatalf("run error = %q, want the original failure preserved", message)
	}
	if !strings.Contains(message, "board_move_unconfirmed:") {
		t.Fatalf("run error = %q, want the unconfirmed marker", message)
	}
}

func TestRunWithoutReferenceSkipsTheBoard(t *testing.T) {
	env := newTestEnv(t, sandbox.RunSucceeded)
	fake := withHandoff(env, nil)

	if _, err := env.executeWith(t, testInput(), nil); err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if calls := fake.requests(); len(calls) != 0 {
		t.Fatalf("handoff calls = %d, want 0 without an external reference", len(calls))
	}
}

// errorRunner returns a fixed error from every handoff.
type errorRunner struct{ err error }

func (r errorRunner) Handoff(context.Context, handoff.Request) (handoff.Outcome, error) {
	return handoff.Outcome{}, r.err
}

// A permanent failure ends the activity at once: retrying a missing Secret or
// a board that already answered would only delay the run's own record.
func TestHandoffBoardMarksPermanentFailuresNonRetryable(t *testing.T) {
	permanent := fmt.Errorf("%w: %w", handoff.ErrPermanent, board.ErrUnconfirmed)
	activities := &Activities{Handoff: errorRunner{err: permanent}}

	_, err := activities.HandoffBoard(context.Background(), HandoffRequest{})
	if err == nil {
		t.Fatal("activity succeeded, want an error")
	}
	var applicationErr *temporal.ApplicationError
	if !errors.As(err, &applicationErr) {
		t.Fatalf("error = %v, want a Temporal application error", err)
	}
	if !applicationErr.NonRetryable() {
		t.Fatalf("error = %v, want a non-retryable application error", err)
	}
}

// outcomeRunner returns a fixed outcome from the handoff.
type outcomeRunner struct{ outcome handoff.Outcome }

func (r outcomeRunner) Handoff(context.Context, handoff.Request) (handoff.Outcome, error) {
	return r.outcome, nil
}

// A handoff that kept a person's move has to say so on the way out: the
// workflow log reports what the activity returned, and a caller that only saw
// Moved=false could not tell "already in the target column" from "a person
// moved the card and the run left it alone".
func TestHandoffBoardReportsTheCardItKept(t *testing.T) {
	activities := &Activities{Handoff: outcomeRunner{outcome: handoff.Outcome{
		Column: "Review", Commented: true, Kept: true, Found: "Blocked",
	}}}

	got, err := activities.HandoffBoard(context.Background(), HandoffRequest{})
	if err != nil {
		t.Fatalf("activity error = %v", err)
	}
	if !got.Kept || got.Found != "Blocked" {
		t.Fatalf("outcome = %+v, want the kept handoff and the column it found", got)
	}
	if got.Moved || !got.Commented || got.Column != "Review" {
		t.Fatalf("outcome = %+v, want the comment and no move", got)
	}
}

// A transient failure is left retryable, so the workflow's bounded policy can
// try again.
func TestHandoffBoardLeavesTransientFailuresRetryable(t *testing.T) {
	activities := &Activities{Handoff: errorRunner{err: errors.New("dial tcp: connection reset")}}

	_, err := activities.HandoffBoard(context.Background(), HandoffRequest{})
	if err == nil {
		t.Fatal("activity succeeded, want an error")
	}
	var applicationErr *temporal.ApplicationError
	if errors.As(err, &applicationErr) {
		t.Fatalf("error = %v, want a plain error the retry policy applies to", err)
	}
}

// The run's error field carries the reason, not Temporal's wrapper. The suffix
// Temporal adds names the error type and retryability, which tells a person
// reading a run nothing.
func TestHandoffReasonDropsTheTemporalWrapper(t *testing.T) {
	wrapped := temporal.NewNonRetryableApplicationError("board: mutation could not be confirmed", "BoardHandoffPermanent", nil)
	if got := handoffReason(wrapped); got != "board: mutation could not be confirmed" {
		t.Fatalf("reason = %q, want the application error's message", got)
	}
	plain := errors.New("fake failure")
	if got := handoffReason(plain); got != "fake failure" {
		t.Fatalf("reason = %q, want the plain error", got)
	}
}

// handoffCredentials is the Secret half a pinned mapping needs, with a static
// token, which is the credential a gate-owning token workspace has.
type handoffCredentials struct{}

func (handoffCredentials) Credentials(context.Context, string) (boardconfig.Credentials, error) {
	return boardconfig.Credentials{Token: "gho_test"}, nil
}

type handoffTokens struct{}

func (handoffTokens) Token(context.Context, githubapp.Credentials) (string, error) {
	return "gho_test", nil
}

// handoffBoard stands in for the board the card already sits on: it reports the
// card in whatever column and records every move and comment it is sent.
type handoffBoard struct {
	mu       sync.Mutex
	item     board.Item
	moves    []string
	comments []string
}

func (b *handoffBoard) Read(context.Context, board.ItemRef) (board.Item, error) {
	return b.item, nil
}

func (b *handoffBoard) Move(_ context.Context, _ board.ItemRef, column string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.moves = append(b.moves, column)
	return nil
}

func (b *handoffBoard) Comment(_ context.Context, _ board.ItemRef, body, _ string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.comments = append(b.comments, body)
	return nil
}

func (b *handoffBoard) movesMade() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.moves...)
}

func (b *handoffBoard) commentsPosted() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.comments...)
}

// withRealHandoff wires the real handoff service into the activity, the way the
// control plane does, so a test runs the workflow, the activity and the handoff
// together.
func withRealHandoff(env *testEnv, b *handoffBoard) {
	env.activities.Handoff = &handoff.Service{
		Secrets:  handoffCredentials{},
		Tokens:   handoffTokens{},
		NewBoard: func(boardconfig.Workspace, string) board.Board { return b },
	}
}

// A run with no started column - a public create, or a child run - whose card
// sits at a human stage column leaves the card there. The move it would
// otherwise make is the one a gate reads as an approval on a token workspace,
// because the platform's own delivery arrives from the token's account. This is
// that probe run through the workflow, the activity and the handoff.
func TestARunWithNoStartedColumnLeavesACardAtAHumanColumnAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state sandbox.RunState
		edit  func(*Input)
	}{
		{"a public create that fails", sandbox.RunFailed, func(*Input) {}},
		{"a public create that succeeds", sandbox.RunSucceeded, func(*Input) {}},
		{"a child run that succeeds", sandbox.RunSucceeded, func(in *Input) {
			in.Stage = "In Progress"
			in.Parent = "card-ws-1-7-PVTI_1"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, tc.state)
			card := &handoffBoard{item: board.Item{
				Ref:    board.ItemRef{Board: "7", Item: "PVTI_123"},
				Column: "Review",
			}}
			withRealHandoff(env, card)

			in := testInputWithRef()
			in.Board = &runs.BoardConfig{
				Provider: "github", ProjectNumber: "7", SuccessColumn: "Done", FailureColumn: "Blocked",
			}
			in.HumanColumns = []string{"Review"}
			tc.edit(&in)

			view, err := env.executeWith(t, in, nil)
			if err != nil {
				t.Fatalf("workflow error = %v", err)
			}
			if view.Run.Error != nil && strings.Contains(*view.Run.Error, "board_move_unconfirmed") {
				t.Fatalf("run error = %q, want the handoff to succeed", *view.Run.Error)
			}
			if moves := card.movesMade(); len(moves) != 0 {
				t.Fatalf("moves = %v, want no move out of the human column", moves)
			}
			comments := card.commentsPosted()
			if len(comments) != 1 {
				t.Fatalf("comments = %d, want the run to report once", len(comments))
			}
			if !strings.Contains(comments[0], "a human stage") || !strings.Contains(comments[0], "moved nothing") {
				t.Fatalf("comment does not say the card sits at a human stage:\n%s", comments[0])
			}
		})
	}
}

// The handoff activity receives the run's deterministic terminal time so a
// retried handoff writes the same decision digest.
func TestHandoffRequestCarriesDeterministicOccurredAt(t *testing.T) {
	in := testInput()
	at := time.Date(2026, 12, 13, 15, 10, 0, 0, time.UTC)
	run := runs.Run{ID: testRunID, Status: runs.StatusSucceeded, CreatedAt: at.Add(-time.Minute), UpdatedAt: at}
	req := handoffRequest(in, run, nil)
	if !req.OccurredAt.Equal(at) {
		t.Fatalf("HandoffRequest.OccurredAt = %s, want %s", req.OccurredAt, at)
	}
	if got := req.toHandoff().OccurredAt; !got.Equal(at) {
		t.Fatalf("handoff.Request.OccurredAt = %s, want %s", got, at)
	}
}

func TestHandoffRequestCarriesRequiredChecksAndTargetPullRequest(t *testing.T) {
	in := testInput()
	in.RequiredChecks = []string{"unit", "lint"}
	in.Repository = "owner/repo"
	in.TargetPullRequest = &runs.PullRequest{
		URL:        "https://github.com/owner/repo/pull/7",
		Number:     7,
		HeadCommit: "abcdef",
	}
	req := handoffRequest(in, runs.Run{ID: testRunID, Status: runs.StatusSucceeded}, nil)
	if strings.Join(req.RequiredChecks, ",") != "unit,lint" || req.Repository != "owner/repo" {
		t.Fatalf("HandoffRequest checks/repository = %v %q", req.RequiredChecks, req.Repository)
	}
	if req.TargetPullRequest == nil || req.TargetPullRequest.Number != 7 || req.TargetPullRequest.HeadCommit != "abcdef" {
		t.Fatalf("HandoffRequest.TargetPullRequest = %+v", req.TargetPullRequest)
	}
	handoffReq := req.toHandoff()
	if strings.Join(handoffReq.RequiredChecks, ",") != "unit,lint" ||
		handoffReq.TargetPullRequest == nil || handoffReq.TargetPullRequest.URL == "" {
		t.Fatalf("handoff.Request checks/target = %v %+v", handoffReq.RequiredChecks, handoffReq.TargetPullRequest)
	}
}

func TestInputFromRequestCarriesRequiredChecks(t *testing.T) {
	in := InputFromRequest(runs.StartRequest{RequiredChecks: []string{"unit"}})
	if strings.Join(in.RequiredChecks, ",") != "unit" {
		t.Fatalf("Input.RequiredChecks = %v, want unit", in.RequiredChecks)
	}
}
