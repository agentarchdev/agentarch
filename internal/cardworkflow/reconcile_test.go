package cardworkflow

import (
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/principal"
)

func reconcileCardEvent(deliveryID, runID, status, stage string, attempt int) CardEvent {
	return CardEvent{
		DeliveryID: deliveryID,
		Kind:       EventReconcile,
		Event:      "reconcile",
		Action:     "run_terminal",
		OccurredAt: time.Now().UTC(),
		Principal:  principal.System("card-reconciler"),
		Reconcile: &ReconcileFacts{
			RunID: runID, Status: status, Stage: stage, Attempt: attempt,
		},
	}
}

func reconcileInput() Input {
	in := testInput()
	in.SuccessColumn = "done"
	in.Columns["blocked"] = Column{Stage: factory.SquadStage{Column: "blocked", Action: factory.SquadActionNone}}
	dev := in.Columns["development"]
	dev.Stage.OnFailure = "blocked"
	in.Columns["development"] = dev
	in.State = &CardState{
		Card:        in.Card,
		ClaimID:     in.Card.Key(),
		Stage:       "development",
		Attempt:     1,
		Runs:        map[string]string{"development": "run-1"},
		ReworkPatch: 1,
	}
	return in
}

func TestReconcileEventAppliesMissedSuccessMove(t *testing.T) {
	board := &fakeBoard{}
	creator := &fakeCreator{}
	acts := &Activities{Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board)}
	state := runQueryCard(t, reconcileInput(), []CardEvent{
		reconcileCardEvent("reconcile:run-1:succeeded", "run-1", "succeeded", "development", 1),
	}, acts)
	if state.Stage != "done" {
		t.Fatalf("state.Stage = %q, want done after reconciled success", state.Stage)
	}
	if creator.count() != 0 {
		t.Fatalf("reconcile started %d runs, want none for a none-action column", creator.count())
	}
	if board.count() != 0 {
		t.Fatalf("reconcile posted %d comments, want none for a plain success move", board.count())
	}
}

func TestReconcileEventAppliesFailureRework(t *testing.T) {
	board := &fakeBoard{}
	creator := &fakeCreator{}
	acts := &Activities{Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board)}
	state := runQueryCard(t, reconcileInput(), []CardEvent{
		reconcileCardEvent("reconcile:run-1:failed", "run-1", "failed", "development", 1),
	}, acts)
	if state.Stage != "blocked" || state.Attempt != 2 {
		t.Fatalf("state stage/attempt = %q/%d, want blocked/2 after reconciled failure rework", state.Stage, state.Attempt)
	}
	if board.count() != 1 {
		t.Fatalf("reconcile posted %d comments, want the one rework comment", board.count())
	}
}

func TestReconcileEventIgnoresStaleRunAndRecordsNoOp(t *testing.T) {
	board := &fakeBoard{}
	creator := &fakeCreator{}
	recorder := &fakeRecorder{}
	acts := &Activities{Creator: creator, Deliveries: recorder, Boards: boardFor(board)}
	state := runQueryCard(t, reconcileInput(), []CardEvent{
		reconcileCardEvent("reconcile:other:succeeded", "other", "succeeded", "development", 1),
	}, acts)
	if state.Stage != "development" || state.Attempt != 1 {
		t.Fatalf("state stage/attempt = %q/%d, want unchanged development/1", state.Stage, state.Attempt)
	}
	if creator.count() != 0 || board.count() != 0 {
		t.Fatalf("stale reconcile started %d runs and %d comments, want none", creator.count(), board.count())
	}
	if recorder.count() != 1 {
		t.Fatalf("durable delivery records = %d, want the stale reconcile recorded once", recorder.count())
	}
}
