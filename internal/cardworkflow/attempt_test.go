package cardworkflow

import (
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/leaderturn"
)

// A leader stage that runs a second time is a second round of work: its plan
// tasks get children of their own, and attempt 1's children are neither
// adopted nor overwritten.
func TestAReenteredLeaderPlanGetsItsOwnChildren(t *testing.T) {
	card := newChildBoard()
	projection := &fakeRuns{}
	decision := planJSON(t, leaderturn.Task{
		Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1,
	})
	acts, _, board := childActivities(t, card, projection, decision)

	// A person sends the work back: intake -> done -> intake. The leader turn
	// already ran this attempt, so the second move into intake is a rejection,
	// and attempt 2 plans again.
	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{
		gateEvent("d1", "intake", "intake", "pm", "User"),
		gateEvent("d2", "intake", "done", "pm", "User"),
		gateEvent("d3", "done", "intake", "reviewer", "User"),
	}, acts, 6*time.Second, 8*time.Second)

	if state.Attempt != 2 {
		t.Fatalf("attempt = %d, want the rejection to start attempt 2", state.Attempt)
	}
	if len(state.Reworks) != 1 || state.Reworks[0].Trigger != TriggerRejection {
		t.Fatalf("reworks = %+v, want one rejection", state.Reworks)
	}

	issues := card.issues
	if len(issues) != 2 {
		t.Fatalf("created %d child issues, want one per attempt", len(issues))
	}
	claim := state.ClaimID
	first := ChildMarker(claim, 1, "impl")
	second := ChildMarker(claim, 2, "impl")
	if !strings.Contains(issues[0].Body, first) {
		t.Fatalf("first issue does not carry %q:\n%s", first, issues[0].Body)
	}
	if !strings.Contains(issues[1].Body, second) {
		t.Fatalf("second issue does not carry %q:\n%s", second, issues[1].Body)
	}
	if first == second {
		t.Fatalf("both attempts share the marker %q", first)
	}
	if board.creates != 2 {
		t.Fatalf("created %d issues, want two", board.creates)
	}

	// The ledger keeps both rounds, and the current one is attempt 2's.
	var attempts []int
	for _, child := range state.Children {
		if child.Key == "impl" {
			attempts = append(attempts, childAttempt(child))
		}
	}
	if len(attempts) != 2 || attempts[1] != 2 {
		t.Fatalf("child attempts = %v, want attempt 1's record kept and attempt 2's added", attempts)
	}
	if current := childByKey(state, "impl"); current == nil || childAttempt(*current) != 2 {
		t.Fatalf("childByKey(impl) = %+v, want attempt 2's child", current)
	}
}

// A handoff carries the attempt and the gate with the rest of the card: a card
// parked on attempt 2 must come back as attempt 2 and still parked, or the new
// execution would start the first attempt's work again.
func TestCarryKeepsTheAttempt(t *testing.T) {
	in := gateInput()
	state := newState(in)
	state.Attempt = 2
	state.Stage = "review"
	state.Gate = &GateState{Column: "review", Attempt: 2, Since: time.Now().UTC()}
	state.Approvals = []Approval{{Column: "review", Attempt: 1, By: "alice"}}
	state.Reworks = []ReworkRecord{{Attempt: 2, From: "development", To: "blocked", Trigger: TriggerFailure}}
	state.ReworkStop = &ReworkStop{Attempt: 2, Cap: 2, Stage: "blocked", Trigger: TriggerRejection}

	next := carryInput(in, state)
	if next.State == nil {
		t.Fatal("carryInput() left no state to carry")
	}
	if next.State.Attempt != 2 {
		t.Fatalf("carried attempt = %d, want 2", next.State.Attempt)
	}
	if next.State.Gate == nil || next.State.Gate.Column != "review" || next.State.Gate.Attempt != 2 {
		t.Fatalf("carried gate = %+v, want the park on attempt 2", next.State.Gate)
	}
	if len(next.State.Reworks) != 1 || next.State.Reworks[0].Trigger != TriggerFailure {
		t.Fatalf("carried reworks = %+v, want the round kept", next.State.Reworks)
	}
	if next.State.ReworkStop == nil || next.State.ReworkStop.Cap != 2 {
		t.Fatalf("carried stop = %+v, want the cap kept", next.State.ReworkStop)
	}
	if len(next.State.Approvals) != 1 {
		t.Fatalf("carried approvals = %+v, want the decision kept", next.State.Approvals)
	}
}
