package workflow

import (
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/sandbox"
	"go.temporal.io/sdk/testsuite"

	"go.temporal.io/sdk/temporal"
)

// signalApproval delivers a decision after a short delay, the way a caller
// answering the endpoint would.
func signalApproval(env *testsuite.TestWorkflowEnvironment, signal ApprovalSignal) {
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(runs.ApprovalSignalName, signal)
	}, 10*time.Millisecond)
}

func TestInputPinsTimeoutAndConfigSource(t *testing.T) {
	source := &runs.ConfigSource{
		Repository: "https://github.com/acme/agentarch-config.git",
		Commit:     "0123456789abcdef0123456789abcdef01234567",
	}
	in := InputFromRequest(runs.StartRequest{
		Run: runs.Run{
			ID: testRunID, WorkspaceID: "ws-1", ProjectID: "proj-1", SpecID: "spec-1",
			Agent: "coder", Model: "deepseek-chat", TimeoutSeconds: 300,
			ConfigSource: source,
		},
		Namespace:       "control-plane",
		Timeout:         5 * time.Minute,
		ApprovalTimeout: time.Hour,
	})

	if in.TimeoutSeconds != 300 || in.ApprovalTimeout != time.Hour {
		t.Fatalf("input timeout/approval = %d/%v, want 300/1h", in.TimeoutSeconds, in.ApprovalTimeout)
	}
	if in.ConfigSource == nil || *in.ConfigSource != *source {
		t.Fatalf("input config source = %+v, want %+v", in.ConfigSource, source)
	}
	view := in.run()
	if view.TimeoutSeconds != 300 || view.ConfigSource == nil || *view.ConfigSource != *source {
		t.Fatalf("workflow state = %+v, want the pinned timeout and source", view)
	}
}

// An approval lets the run continue through the ordinary lifecycle.
func TestRunWorkflowApprovalApprove(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	handoff := withHandoff(env, nil)
	in := testInputWithRef()
	in.ApprovalTimeout = time.Hour

	view, err := env.executeInput(t, in, func(env *testsuite.TestWorkflowEnvironment) {
		signalApproval(env, ApprovalSignal{Decision: runs.ApprovalApprove})
	})
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded", view.Run.Status)
	}
	assertHistory(t, view.StatusHistory,
		runs.StatusPending, runs.StatusWaitingForApproval, runs.StatusRunning, runs.StatusSucceeded)
	assertOneRevoke(t, env)
	if creates := env.runtime.createRequests(); len(creates) != 1 {
		t.Fatalf("runtime Create calls = %d, want the approved run created once", len(creates))
	}
	if calls := handoff.requests(); len(calls) != 1 || calls[0].Status != "succeeded" {
		t.Fatalf("handoff calls = %+v, want one succeeded landing", calls)
	}
	if got := handoff.revokes; len(got) != 1 || got[0] != 1 {
		t.Fatalf("handoff saw %v revoked keys, want the key gone before the handoff", got)
	}
}

// A verified approver carried by the approval signal is recorded on the run
// by stable subject and in the decision ledger actor fields. A mismatched
// display login in the signal cannot override the subject.
func TestRunWorkflowApprovalRecordsVerifiedApprover(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	withHandoff(env, nil)
	decisions := &workflowDecisions{}
	env.activities.Decisions = decisions
	in := testInputWithRef()
	in.ApprovalTimeout = time.Hour
	approver := principal.Authenticated("subject-42", "alice", "alice@example.test", "Alice Example")

	view, err := env.executeInput(t, in, func(env *testsuite.TestWorkflowEnvironment) {
		signalApproval(env, ApprovalSignal{
			Decision:   runs.ApprovalApprove,
			ApprovedBy: "alice",
			Approver:   approver,
		})
	})
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded", view.Run.Status)
	}
	if view.Run.ApprovedBy != "subject-42" {
		t.Fatalf("approved_by = %q, want stable subject subject-42", view.Run.ApprovedBy)
	}
	var approval *ledger.Entry
	for i := range decisions.entries {
		if decisions.entries[i].Kind == "approval_recorded" {
			approval = &decisions.entries[i]
			break
		}
	}
	if approval == nil {
		t.Fatalf("ledger entries = %+v, want approval_recorded", decisions.entries)
	}
	if approval.ID != "run:"+testRunID+":approval" || approval.RunID != testRunID {
		t.Fatalf("approval entry id/run = %q/%q", approval.ID, approval.RunID)
	}
	if approval.ActorKind != principal.KindUser || approval.ActorID != "subject-42" ||
		approval.ActorLogin != "alice" || approval.ActorType != principal.ActorUser ||
		approval.ActorResolution != principal.ResolutionOIDC {
		t.Fatalf("approval entry actor = %+v, want the verified approver", approval)
	}
	if outcome, ok := approval.Outcome.(map[string]any); !ok || outcome["decision"] != "approve" {
		t.Fatalf("approval entry outcome = %+v, want decision approve", approval.Outcome)
	}
}

// A rejection ends the run canceled before any Sandbox exists, and the
// deferred revoke and handoff still run.
func TestRunWorkflowApprovalReject(t *testing.T) {
	env := newTestEnv(t, sandbox.RunSucceeded)
	handoff := withHandoff(env, nil)
	in := testInputWithRef()
	in.ApprovalTimeout = time.Hour

	view, err := env.executeInput(t, in, func(env *testsuite.TestWorkflowEnvironment) {
		signalApproval(env, ApprovalSignal{
			Decision: runs.ApprovalReject,
			Reason:   "budget too high",
		})
	})
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusCanceled {
		t.Fatalf("status = %q, want canceled", view.Run.Status)
	}
	if view.Run.Error == nil || *view.Run.Error != "rejected by an approver: budget too high" {
		t.Fatalf("run error = %v, want the rejection reason", view.Run.Error)
	}
	assertHistory(t, view.StatusHistory,
		runs.StatusPending, runs.StatusWaitingForApproval, runs.StatusCanceled)
	assertOneRevoke(t, env)
	if creates := env.runtime.createRequests(); len(creates) != 0 {
		t.Fatalf("runtime Create calls = %d, want none before approval", len(creates))
	}

	// The card still lands: a rejected run is a finished run.
	calls := handoff.requests()
	if len(calls) != 1 || calls[0].Status != "canceled" {
		t.Fatalf("handoff calls = %+v, want one canceled landing", calls)
	}
	if got := handoff.revokes; len(got) != 1 || got[0] != 1 {
		t.Fatalf("handoff saw %v revoked keys, want the key gone before the handoff", got)
	}
}

// No decision expires the key window and ends the run canceled with the
// window named. The revoke and handoff still run.
func TestRunWorkflowApprovalTimeout(t *testing.T) {
	env := newTestEnv(t, sandbox.RunSucceeded)
	handoff := withHandoff(env, nil)
	in := testInputWithRef()
	in.ApprovalTimeout = 50 * time.Millisecond

	view, err := env.executeInput(t, in, nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusCanceled {
		t.Fatalf("status = %q, want canceled", view.Run.Status)
	}
	if view.Run.Error == nil || *view.Run.Error != "approval timed out after 50ms" {
		t.Fatalf("run error = %v, want the expired window named", view.Run.Error)
	}
	assertHistory(t, view.StatusHistory,
		runs.StatusPending, runs.StatusWaitingForApproval, runs.StatusCanceled)
	assertOneRevoke(t, env)
	if creates := env.runtime.createRequests(); len(creates) != 0 {
		t.Fatalf("runtime Create calls = %d, want none without approval", len(creates))
	}
	if calls := handoff.requests(); len(calls) != 1 || calls[0].Status != "canceled" {
		t.Fatalf("handoff calls = %+v, want one canceled landing", calls)
	}
}

// A signal that names no known decision is ignored: it must not approve a run
// by falling through the switch, and the window keeps running.
func TestRunWorkflowApprovalIgnoresUnknownDecision(t *testing.T) {
	env := newTestEnv(t, sandbox.RunSucceeded)
	in := testInput()
	in.ApprovalTimeout = time.Hour

	view, err := env.executeInput(t, in, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			env.SignalWorkflow(runs.ApprovalSignalName, ApprovalSignal{Decision: "maybe"})
		}, 5*time.Millisecond)
		signalApproval(env, ApprovalSignal{Decision: runs.ApprovalApprove})
	})
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusSucceeded {
		t.Fatalf("status = %q, want the real approval to have applied", view.Run.Status)
	}
	assertHistory(t, view.StatusHistory,
		runs.StatusPending, runs.StatusWaitingForApproval, runs.StatusRunning, runs.StatusSucceeded)
}

// Cancelling a run that waits for approval still ends it canceled, with no
// Sandbox and the ordinary deferred cleanup.
func TestRunWorkflowCancelWhileWaitingForApproval(t *testing.T) {
	env := newTestEnv(t, sandbox.RunSucceeded)
	in := testInput()
	in.ApprovalTimeout = time.Hour

	view, err := env.executeInput(t, in, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			env.CancelWorkflow()
		}, 10*time.Millisecond)
	})
	if err != nil && !temporal.IsCanceledError(err) {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusCanceled {
		t.Fatalf("status = %q, want canceled", view.Run.Status)
	}
	assertHistory(t, view.StatusHistory,
		runs.StatusPending, runs.StatusWaitingForApproval, runs.StatusCanceled)
	assertOneRevoke(t, env)
	if creates := env.runtime.createRequests(); len(creates) != 0 {
		t.Fatalf("runtime Create calls = %d, want none", len(creates))
	}
}
