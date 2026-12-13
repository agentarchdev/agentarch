package cardworkflow

import (
	"errors"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// withLegacySettlement makes a card take the settlement a history recorded
// before the change takes. The test environment records the marker on a fresh
// execution, so a pre-slice history cannot be produced here; forcing the answer
// GetVersion gives an unmarked history is the same decision a replayer makes.
func withLegacySettlement(t *testing.T) {
	t.Helper()
	previous := getVersion
	getVersion = func(_ workflow.Context, _ string, minSupported, _ workflow.Version) workflow.Version {
		return minSupported
	}
	t.Cleanup(func() { getVersion = previous })
}

// The decision is taken once and carried in the state, because a ContinueAsNew
// starts from an empty history where GetVersion would answer for the fresh
// execution rather than for the card.
func TestTheSettlementDecisionIsCarriedAcrossAHandoff(t *testing.T) {
	if settlementPatched(&CardState{}) {
		t.Fatal("settlementPatched(chosen=0) = true, want the choice made first")
	}
	if settlementPatched(&CardState{ChildSettlement: -1}) {
		t.Fatal("settlementPatched(-1) = true, want the pre-slice settlement")
	}
	if !settlementPatched(&CardState{ChildSettlement: 1}) {
		t.Fatal("settlementPatched(1) = false, want charge-on-finish")
	}
	carried := newState(Input{
		Card:    CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"},
		Columns: map[string]Column{},
		State:   &CardState{ClaimID: "claim", ChildSettlement: 1},
	})
	if carried.ChildSettlement != 1 {
		t.Fatalf("child_settlement = %d, want the handoff to carry it", carried.ChildSettlement)
	}
}

// helperRun is the run id a card gives its first child for the given task.
func helperRun(in Input, key string) string {
	return "run-" + claimStageKey(in.Card.Key(), "child-"+key)
}

// runCardFor is a card whose one child task is running under a run the test
// names, with a status the test controls.
func runCardFor(t *testing.T, status runs.Status) (Input, *fakeRuns, *childBoard, *Activities) {
	t.Helper()
	in := childrenInput(4, 1)
	projection := &fakeRuns{}
	runID := helperRun(in, "impl")
	if status != "" {
		projection.set(runID, status)
	}
	card := newChildBoard()
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, _, _ := childActivities(t, card, projection, decision)
	return in, projection, card, acts
}

// A run that ended is charged its reservation exactly once: the charge is the
// reservation, not a re-measurement of what the run spent, and a released record
// is skipped by every later poll.
func TestATerminalRunChargesOnce(t *testing.T) {
	previous := childPollInterval
	childPollInterval = 10 * time.Second
	t.Cleanup(func() { childPollInterval = previous })

	in, projection, _, acts := runCardFor(t, "")
	state := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		60*time.Second, 65*time.Second, func(env *testsuite.TestWorkflowEnvironment) {
			// The run is live for two polls and ends before the third, so the
			// test sees the hold, the charge, and the polls after it.
			env.RegisterDelayedCallback(func() {
				projection.set(helperRun(in, "impl"), runs.StatusSucceeded)
			}, 25*time.Second)
		})

	child := childByKey(state, "impl")
	if child == nil || child.Status != ChildSucceeded || !child.Released {
		t.Fatalf("child = %+v, want it succeeded and its reservation closed", child)
	}
	if child.SpentUSD != 0.1 {
		t.Fatalf("charged = %v, want the 0.10 reservation charged once", child.SpentUSD)
	}
	if child.ReservedUSD != 0 {
		t.Fatalf("reserved = %v, want nothing held after the charge", child.ReservedUSD)
	}
	if !strings.Contains(child.Note, "ended succeeded") || !strings.Contains(child.Note, "charged") {
		t.Fatalf("note = %q, want it to say the status and that the reservation is charged", child.Note)
	}
	if projection.pollCount() < 3 {
		t.Fatalf("polls = %d, want the card to have polled past the end too, so a second charge would show",
			projection.pollCount())
	}
}

// A run that has not ended keeps its reservation for as long as it exists: a
// day of polling neither releases it nor charges it, and the record names the
// run and the call that settles it.
func TestAHeldChildIsNeverReleasedAndNamesTheCancel(t *testing.T) {
	previous := childPollInterval
	childPollInterval = 6 * time.Hour
	t.Cleanup(func() { childPollInterval = previous })

	in, _, _, acts := runCardFor(t, runs.StatusRunning)
	state := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		25*time.Hour, 26*time.Hour)

	child := childByKey(state, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if child.Released || child.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want the reservation still held after a day", child)
	}
	if child.SpentUSD != 0 {
		t.Fatalf("charged = %v, want nothing charged while the run has not ended", child.SpentUSD)
	}
	for _, want := range []string{"run " + helperRun(in, "impl") + " is running", "/v1/runs/" + helperRun(in, "impl") + "/cancel"} {
		if !strings.Contains(child.Note, want) {
			t.Fatalf("note = %q, want it to contain %q", child.Note, want)
		}
	}
}

// A run the platform cannot read is held, never released on an unknown: the
// note names the run so a person can end it.
func TestAnUnreadableRunHoldsWithTheCancelNote(t *testing.T) {
	previous := childPollInterval
	childPollInterval = 6 * time.Hour
	t.Cleanup(func() { childPollInterval = previous })

	in, projection, _, acts := runCardFor(t, "")
	projection.err = errors.New("temporal: unavailable")
	state := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		25*time.Hour, 26*time.Hour)

	child := childByKey(state, "impl")
	if child == nil || child.Released || child.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want the reservation held rather than released on an unknown", child)
	}
	if child.SpentUSD != 0 {
		t.Fatalf("charged = %v, want nothing charged for a run the card cannot read", child.SpentUSD)
	}
	for _, want := range []string{"could not be read", "/v1/runs/" + helperRun(in, "impl") + "/cancel"} {
		if !strings.Contains(child.Note, want) {
			t.Fatalf("note = %q, want it to contain %q", child.Note, want)
		}
	}
}

// A run waiting for an approval is not an ending either: it holds, and the note
// names the run and the cancel call, which is the only way to settle a wait
// nobody answered.
func TestAWaitingRunHoldsAndNamesTheCancel(t *testing.T) {
	previous := childPollInterval
	childPollInterval = 10 * time.Second
	t.Cleanup(func() { childPollInterval = previous })

	in, _, _, acts := runCardFor(t, runs.StatusWaitingForApproval)
	state := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		25*time.Second, 30*time.Second)

	child := childByKey(state, "impl")
	if child == nil || child.Released || child.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want the reservation held while the gate can still answer", child)
	}
	if !strings.Contains(child.Note, "waiting_for_approval") {
		t.Fatalf("note = %q, want the status named", child.Note)
	}
	if !strings.Contains(child.Note, "/v1/runs/"+helperRun(in, "impl")+"/cancel") {
		t.Fatalf("note = %q, want the cancel call", child.Note)
	}
}

// An unknown start holds the reservation while the card retries: releasing on
// the first poll could hand a live run's money to the next child.
func TestAnUnknownStartHoldsItsReservation(t *testing.T) {
	// One start is five activity attempts under the card's retry policy, so
	// the first answer arrives about fifteen seconds in. The poll is pushed out
	// past that so the query sees the hold, not the next attempt.
	previous := childPollInterval
	childPollInterval = 30 * time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, &fakeRuns{}, decision)
	creator.fail = 1_000

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		20*time.Second, 25*time.Second)

	child := childByKey(queried, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if child.Released || child.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want the reservation held while the start is unknown", child)
	}
	if child.Status != ChildWaiting {
		t.Fatalf("status = %q, want it waiting for a retry", child.Status)
	}
	if !strings.Contains(child.Note, "held while the card retries") {
		t.Fatalf("note = %q, want it to say the reservation is held", child.Note)
	}
}

// Past the attempt cap an unknown start stops: the child is blocked, the
// reservation is released, and the note says a run may still exist.
func TestAnUnknownStartBlocksReleasedAtTheCap(t *testing.T) {
	previous := childPollInterval
	childPollInterval = time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, &fakeRuns{}, decision)
	creator.fail = 1_000

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		100*time.Second, 110*time.Second)

	child := childByKey(queried, "impl")
	if child == nil || child.Status != ChildBlocked {
		t.Fatalf("child = %+v, want it blocked after the attempts ran out", child)
	}
	if !child.Released || child.ReservedUSD != 0 || child.SpentUSD != 0 {
		t.Fatalf("child = %+v, want the reservation released and nothing charged", child)
	}
	if !strings.Contains(child.Note, "a run may exist") {
		t.Fatalf("note = %q, want it to warn that a run may exist", child.Note)
	}
}

// A card recorded before the change keeps the settlement it recorded: a record
// with a past deadline is reclaimed and charged, and one with no window is
// held, which is what that branch did.
func TestAPreSliceCardKeepsItsSettlement(t *testing.T) {
	withLegacySettlement(t)
	previous := childPollInterval
	childPollInterval = 30 * time.Minute
	t.Cleanup(func() { childPollInterval = previous })

	now := time.Now()
	in := childrenInput(4, 1)
	state := newState(in)
	state.Plan = &leaderturn.Plan{Tasks: []leaderturn.Task{
		{Key: "impl", Title: "Implement it", Role: "writer"},
		{Key: "audit", Title: "Audit it", Role: "writer"},
	}}
	state.Children = []ChildRecord{
		{
			Key: "impl", Status: ChildRunning, RunID: "run-legacy",
			ReservedUSD: 0.1, ReservedAt: now.Add(-4 * time.Hour),
			Deadline: now.Add(-2 * time.Hour),
		},
		{
			Key: "audit", Status: ChildRunning, RunID: "run-unreadable",
			ReservedUSD: 0.1, ReservedAt: now.Add(-48 * time.Hour),
		},
	}
	in.State = &state

	projection := &fakeRuns{err: errors.New("temporal: unavailable")}
	acts, _, _ := childActivities(t, newChildBoard(), projection, "")

	queried := runQueryCardUntil(t, in, nil, acts, 40*time.Minute, 50*time.Minute)

	charged := childByKey(queried, "impl")
	if charged == nil || !charged.Released || charged.SpentUSD != 0.1 {
		t.Fatalf("child = %+v, want the pre-slice reclaim: charged past the recorded deadline", charged)
	}
	held := childByKey(queried, "audit")
	if held == nil || held.Released || held.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want the pre-slice hold: no window meant no reclaim", held)
	}
	if !strings.Contains(held.Note, "stays committed until a person settles it") {
		t.Fatalf("note = %q, want the pre-slice wording", held.Note)
	}
}

// A card recorded before the change holds its start failure as an application
// error payload, not as a classified outcome. A replay reaches that event with
// no activity to run, so the card must still read the payload it recorded.
func TestAPreSliceCardReadsTheStartFailureItRecorded(t *testing.T) {
	withLegacySettlement(t)
	card := newChildBoard()
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, &fakeRuns{}, decision)
	creator.err = temporal.NewApplicationErrorWithCause(
		"could not start the run workflow",
		StartFailureType,
		errors.New("temporal: namespace unavailable"),
		StartFailureDetails{MayExist: true, RunID: "run-old", Reason: "could not start the run workflow"},
	)

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		10*time.Second, 15*time.Second)

	child := childByKey(queried, "impl")
	if child == nil || child.Status != ChildRunning || child.RunID != "run-old" {
		t.Fatalf("child = %+v, want it running on the run the recorded failure named", child)
	}
	if child.Released || child.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want its budget committed until that run is settled", child)
	}
}

// Children are off unless a workspace asks for them: a plan stays in the state
// and writes nothing to the tracker.
func TestChildrenDisabledWritesNothing(t *testing.T) {
	card := newChildBoard()
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, board_ := childActivities(t, card, &fakeRuns{}, decision)

	in := childrenInput(4, 1)
	in.Squad.Children = nil
	state := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		10*time.Second, 15*time.Second)

	if got := board_.issueCount(); got != 0 {
		t.Fatalf("issues = %d, want none: children are off", got)
	}
	if got := board_.addCount(); got != 0 {
		t.Fatalf("project items = %d, want none: children are off", got)
	}
	if got := creator.count(); got != 0 {
		t.Fatalf("runs = %d, want none: children are off", got)
	}
	if len(state.Children) != 0 {
		t.Fatalf("children = %+v, want an empty ledger", state.Children)
	}
	if state.Plan == nil || len(state.Plan.Tasks) != 1 {
		t.Fatalf("plan = %+v, want the plan kept in state", state.Plan)
	}
}
