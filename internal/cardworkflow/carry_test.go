package cardworkflow

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// A ContinueAsNew handoff carries the card: the claim, the plan, the turn
// counter and the pins all come forward, and only the per-execution event
// counter restarts.
func TestCarryKeepsTheCardAndResetsTheEventCounter(t *testing.T) {
	in := leaderInput()
	state := newState(in)
	state.Stage = "intake"
	state.Plan = &leaderturn.Plan{ID: "card-ws-7-PVTI_1/plan/v1", Version: 1}
	state.PlanVersion = 1
	state.TurnCount = 2
	state.LeaderSpendUSD = 0.0042
	state.Events = ContinueAsNewTrigger
	state.LeaderTurns["intake"] = 1
	state.Options["development"] = "OPT_dev"
	state.Seen = []string{"d1", "d2"}

	next := carryInput(in, state)
	if next.State == nil {
		t.Fatal("carryInput() left no state to carry")
	}
	if next.State.ClaimID != state.ClaimID || next.State.Card != state.Card {
		t.Fatalf("carried card = %+v, want the same claim", next.State)
	}
	if next.State.Plan == nil || next.State.Plan.Version != 1 || next.State.PlanVersion != 1 {
		t.Fatalf("carried plan = %+v (v%d), want the plan forward", next.State.Plan, next.State.PlanVersion)
	}
	if next.State.TurnCount != 2 || next.State.LeaderSpendUSD != 0.0042 {
		t.Fatalf("carried counters = %+v, want the turn count and spend forward", next.State)
	}
	if next.State.Events != 0 {
		t.Fatalf("carried events = %d, want the per-execution counter reset", next.State.Events)
	}
	if next.State.LeaderTurns["intake"] != 1 || next.State.Options["development"] != "OPT_dev" {
		t.Fatal("carried state lost its stage pins")
	}
	if len(next.State.Seen) != 2 {
		t.Fatalf("carried seen = %v, want the recent deliveries forward", next.State.Seen)
	}
	// The pinned policy travels with the input, so the new execution is the
	// same card under the same squad and the same leader.
	if next.Leader.Model != in.Leader.Model || next.Squad.Leader != in.Squad.Leader {
		t.Fatalf("carried input = %+v, want the pinned leader and squad", next)
	}
}

// A handoff is where a card recorded before the gate existed acquires it: the
// answer is written into the state, not asked of GetVersion, because a fresh
// execution's history is empty and would answer for the new execution rather
// than for the card.
func TestCarryGatesACardRecordedBeforeTheGate(t *testing.T) {
	in := leaderInput()
	state := newState(in)
	state.GatePatch = 0

	next := carryInput(in, state)
	if next.State == nil || next.State.GatePatch != 1 {
		t.Fatalf("carried gate bit = %+v, want the card gated from this execution", next.State)
	}
	// The rest of the carried state is untouched by the migration.
	if next.State.ClaimID != state.ClaimID || next.State.Stage != state.Stage {
		t.Fatalf("carried state = %+v, want the same card", next.State)
	}
}

// The resumed execution builds its state from what it carried, not from a fresh
// card, and initialises the maps an older generation may not have had.
func TestNewStateCarriesTheLedger(t *testing.T) {
	in := leaderInput()
	carried := CardState{
		Card:        in.Card,
		ClaimID:     in.Card.Key(),
		PlanVersion: 3,
		TurnCount:   4,
		Events:      7,
	}
	in.State = &carried

	state := newState(in)
	if state.PlanVersion != 3 || state.TurnCount != 4 {
		t.Fatalf("state = %+v, want the carried counters", state)
	}
	// Events is only reset by carryInput; newState reads what it is given.
	if state.Events != 7 {
		t.Fatalf("events = %d, want the carried counter", state.Events)
	}
	if state.Runs == nil || state.Options == nil || state.LeaderTurns == nil {
		t.Fatalf("state = %+v, want its maps initialised", state)
	}
	if state.ClaimID != in.Card.Key() {
		t.Fatalf("claim = %q, want the card key", state.ClaimID)
	}
}

// A leader stage whose model fails records the failed turn and its spend, and
// leaves the card with no plan rather than failing the workflow.
func TestLeaderStageRecordsAFailedTurn(t *testing.T) {
	card := newCardBoard()
	keys := &leaderKeys{spend: 0.0007}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream refused"}}`))
	}))
	defer server.Close()
	model, err := leaderturn.NewModel(leaderturn.ModelConfig{BaseURL: server.URL + "/v1", Client: server.Client()})
	if err != nil {
		t.Fatalf("NewModel() unexpected error: %v", err)
	}
	resolver := func(context.Context, string) (board.Board, error) { return card, nil }
	acts := &Activities{
		Creator:    &fakeCreator{},
		Deliveries: &fakeRecorder{},
		Boards:     BoardFor(resolver),
		Turns: &leaderturn.Turn{
			Model: model, Keys: keys, Boards: leaderturn.BoardFor(resolver),
		},
	}

	state := runQueryCard(t, leaderInput(), []CardEvent{event("d1", "intake")}, acts)

	if state.Plan != nil || state.PlanVersion != 0 {
		t.Fatalf("plan = %+v, want nothing applied after a failed turn", state.Plan)
	}
	if posted := card.posted(); len(posted) != 0 {
		t.Fatalf("posted %d comments after a failed turn, want none", len(posted))
	}
	if len(state.Turns) != 1 || state.Turns[0].Outcome != TurnFailed {
		t.Fatalf("turns = %+v, want one failed turn", state.Turns)
	}
	if !state.Turns[0].SpendKnown || state.LeaderSpendUSD != 0.0007 {
		t.Fatalf("spend = %v (turn %+v), want the failed call's cost recorded",
			state.LeaderSpendUSD, state.Turns[0])
	}
}

// A handoff starts an execution with live children and no board event. The poll
// has to be armed from the carried state, or a card would hold a reservation
// for a run that finished and never settle it.
func TestCarryArmsThePollWithLiveChildren(t *testing.T) {
	card := newChildBoard()
	projection := &fakeRuns{}
	in := childrenInput(4, 1)
	claim := in.Card.Key()
	runID := "run-" + claimStageKey(claim, "child-impl")
	projection.set(runID, runs.StatusSucceeded)

	in.State = &CardState{
		Card:        in.Card,
		ClaimID:     claim,
		Stage:       "development",
		PlanVersion: 1,
		Plan: &leaderturn.Plan{Version: 1, Tasks: []leaderturn.Task{
			{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1},
		}},
		Children: []ChildRecord{{
			Key: "impl", Status: ChildRunning, RunID: runID,
			ReservedUSD: 0.1, ReservedAt: time.Now(),
		}},
	}
	acts := leaderActivities(t, card, &leaderKeys{spend: 0}, validPlanJSON())
	acts.Runs = projection

	// No delivery at all: the poll interval is 15s, so settling the child on
	// the first tick is the only thing that can have happened by 20s.
	state := runQueryCardUntil(t, in, nil, acts, 20*time.Second, 25*time.Second)

	child := childByKey(state, "impl")
	if child == nil || child.Status != ChildSucceeded {
		t.Fatalf("child = %+v, want the carried child settled by the entry poll", child)
	}
	if child.SpentUSD != 0.1 || child.ReservedUSD != 0 {
		t.Fatalf("child = %+v, want its budget charged and the reservation returned", child)
	}
}
