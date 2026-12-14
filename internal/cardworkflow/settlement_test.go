package cardworkflow

import (
	"errors"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/converter"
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

// An unset settlement value is unambiguous: it means the card was recorded
// before the change. Only a card the starter began asks the version question.
func TestAnUnsetSettlementMeansPreSlice(t *testing.T) {
	if settlementPatched(&CardState{}) {
		t.Fatal("settlementPatched(unset) = true, want the pre-slice settlement")
	}
	if settlementPatched(&CardState{ChildSettlement: 2}) {
		t.Fatal("settlementPatched(2) = true, want only 1 to mean charge-on-finish")
	}
	if !settlementPatched(&CardState{ChildSettlement: 1}) {
		t.Fatal("settlementPatched(1) = false, want charge-on-finish")
	}
}

// A real handoff carries a state that says nothing about settlement. The next
// execution must read that absence as the pre-slice rules: asking GetVersion
// again on its empty history would answer with the new maximum and switch a
// pre-slice card's rules mid-life.
//
// The two executions here are real: the first ends with the SDK's
// ContinueAsNewError and the second starts from the payload it produced, not
// from a state the test rebuilt.
func TestAHandoffWithoutTheSettlementFieldKeepsThePreSliceRules(t *testing.T) {
	previousPoll := childPollInterval
	childPollInterval = 30 * time.Minute
	t.Cleanup(func() { childPollInterval = previousPoll })

	now := time.Now()
	in := childrenInput(4, 1)
	state := newState(in)
	state.Plan = &leaderturn.Plan{Tasks: []leaderturn.Task{
		{Key: "impl", Title: "Implement it", Role: "writer"},
		{Key: "docs", Title: "Document it", Role: "writer"},
	}}
	state.Children = []ChildRecord{
		// A running child whose run cannot be read: the pre-slice branch holds
		// it for a person, the new one would hold it too.
		{
			Key: "impl", Status: ChildRunning, RunID: "run-legacy",
			ReservedUSD: 0.1, ReservedAt: now.Add(-4 * time.Hour),
		},
		// A waiting child that holds budget without a run: the pre-slice branch
		// never looks at it, the new one releases it. This is the record that
		// tells the two rules apart.
		{Key: "docs", Status: ChildWaiting, ReservedUSD: 0.2, ReservedAt: now.Add(-4 * time.Hour)},
	}
	// The tick that crosses the trigger hands off, carrying this state.
	state.Events = ContinueAsNewTrigger - 1
	in.State = &state

	projection := &fakeRuns{err: errors.New("temporal: unavailable")}
	acts, _, _ := childActivities(t, newChildBoard(), projection, "")
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetTestTimeout(time.Minute)
	env.RegisterWorkflow(CardWorkflow)
	env.RegisterActivity(acts)
	env.ExecuteWorkflow(CardWorkflow, in)

	var handoff *workflow.ContinueAsNewError
	if err := env.GetWorkflowError(); !errors.As(err, &handoff) {
		t.Fatalf("CardWorkflow() = %v, want a handoff", err)
	}
	if handoff.Input == nil || len(handoff.Input.Payloads) != 1 {
		t.Fatalf("handoff input = %+v, want the one card input", handoff.Input)
	}
	if carried := string(handoff.Input.Payloads[0].GetData()); strings.Contains(carried, "child_settlement") {
		t.Fatalf("the carried state wrote a settlement decision: %s", carried)
	}
	var carriedIn Input
	if err := converter.GetDefaultDataConverter().FromPayloads(handoff.Input, &carriedIn); err != nil {
		t.Fatalf("decode the carried input: %v", err)
	}

	// The fresh execution: its history has no marker, so asking GetVersion here
	// would answer with the new maximum. Counting the calls proves it does not
	// ask at all.
	asked := 0
	previous := getVersion
	getVersion = func(_ workflow.Context, _ string, _, maxSupported workflow.Version) workflow.Version {
		asked++
		return maxSupported
	}
	t.Cleanup(func() { getVersion = previous })

	polledBefore := projection.pollCount()
	queried := runQueryCardUntil(t, carriedIn, nil, acts, time.Hour, time.Hour+time.Minute)

	// The fresh execution settles on its own poll timer, with no new board
	// event: a test that never polled would pass every assertion below.
	if projection.pollCount() == polledBefore {
		t.Fatal("the fresh execution never polled its child, so nothing was settled")
	}
	if asked != 0 {
		t.Fatalf("GetVersion asked %d times on a handoff, want the carried answer used", asked)
	}
	if queried.ChildSettlement != 0 {
		t.Fatalf("child_settlement = %d, want the absence read as pre-slice", queried.ChildSettlement)
	}
	if docs := childByKey(queried, "docs"); docs == nil || docs.Released || docs.ReservedUSD != 0.2 {
		t.Fatalf("waiting child = %+v, want the pre-slice branch to leave it alone", docs)
	}
	if impl := childByKey(queried, "impl"); impl == nil || impl.Released {
		t.Fatalf("running child = %+v, want it held, not released", impl)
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

	in, projection, _, acts := runCardFor(t, runs.StatusRunning)
	state := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		25*time.Hour, 26*time.Hour)

	// Every six hours the card wakes and asks again, so a day-long hold is four
	// polls. Without this a card that never woke would pass the assertions below.
	if got := projection.pollCount(); got < 4 {
		t.Fatalf("polls = %d, want the card to have woken and polled four times", got)
	}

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

// An unknown start keeps its money across the polls between attempts. The hold
// is marked unresolved from the first unanswered attempt, so settlement cannot
// read the waiting record as an ended child and hand the money to the next one
// while the run the start may have created is alive.
func TestAnUnreadableStartNeverReturnsItsReservedMoney(t *testing.T) {
	previous := childPollInterval
	childPollInterval = 5 * time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, &fakeRuns{}, decision)
	// Every create fails and the key cannot be read: two polls sit between the
	// first attempt and the second.
	creator.fail = 1_000
	creator.replayErr = errors.New("runcreate: the store is unavailable")

	in := childrenInput(4, 1)
	var samples []ChildRecord
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		20*time.Second, 25*time.Second,
		func(env *testsuite.TestWorkflowEnvironment) {
			for _, at := range []time.Duration{8 * time.Second, 14 * time.Second, 20 * time.Second} {
				env.RegisterDelayedCallback(func() {
					var state CardState
					value, err := env.QueryWorkflow(QueryCard)
					if err == nil {
						err = value.Get(&state)
					}
					if err != nil {
						t.Errorf("query at the hold: %v", err)
						return
					}
					if child := childByKey(state, "impl"); child != nil {
						samples = append(samples, *child)
					}
				}, at)
			}
		})

	if len(samples) < 3 {
		t.Fatalf("samples = %d, want the record read at every poll", len(samples))
	}
	for i, sample := range samples {
		if sample.ReservedUSD != 0.1 || sample.Released {
			t.Fatalf("poll %d: child = %+v, want the reservation held through every poll", i, sample)
		}
		if !sample.Unresolved {
			t.Fatalf("poll %d: child = %+v, want the unknown start marked for a person", i, sample)
		}
	}
	if creator.replays == 0 {
		t.Fatal("the card never asked the key, so the hold was not earned")
	}
	child := childByKey(queried, "impl")
	if child == nil || child.ReservedUSD != 0.1 || child.Released {
		t.Fatalf("child = %+v, want the money still committed after the polls", child)
	}
}

// A start that lost its answer and then succeeded is a child like any other:
// the flag the first failure set must clear when the start answers, or the card
// skips the record forever and its finished run is never charged.
func TestAFailedStartThatLaterSucceedsIsCharged(t *testing.T) {
	previous := childPollInterval
	childPollInterval = 5 * time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	projection := &fakeRuns{}
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, projection, decision)
	in := childrenInput(4, 1)

	// One full StartRun invocation fails: its five activity attempts each find
	// a create that does not answer and a key that cannot be read.
	creator.fail = activityRetries
	creator.replayErr = errors.New("runcreate: the store is unavailable")
	// The run the retry creates has already ended by the time the card reads it.
	projection.set(helperRun(in, "impl"), runs.StatusSucceeded)

	var sawHold bool
	var samples []ChildRecord
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		40*time.Second, 45*time.Second,
		func(env *testsuite.TestWorkflowEnvironment) {
			// The first invocation spends the activity's whole retry budget on
			// failed creates before the card holds, so the hold sits between the
			// first poll and the retry that succeeds.
			for second := 6; second <= 14; second++ {
				env.RegisterDelayedCallback(func() {
					var state CardState
					value, err := env.QueryWorkflow(QueryCard)
					if err == nil {
						err = value.Get(&state)
					}
					if err != nil {
						t.Errorf("query during the hold: %v", err)
						return
					}
					child := childByKey(state, "impl")
					if child == nil {
						return
					}
					samples = append(samples, *child)
					if child.Unresolved && child.ReservedUSD == 0.1 {
						sawHold = true
					}
				}, time.Duration(second)*time.Second)
			}
		})

	if !sawHold {
		t.Fatalf("the failed start never held, so the recovery was not exercised: %+v", samples)
	}
	child := childByKey(queried, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if child.SpentUSD != 0.1 {
		t.Fatalf("charged = %v, want the $0.10 reservation", child.SpentUSD)
	}
	if child.ReservedUSD != 0 || !child.Released {
		t.Fatalf("child = %+v, want the reservation settled", child)
	}
	if child.Unresolved {
		t.Fatalf("child = %+v, want the flag cleared once the start answered", child)
	}
	if child.Status != ChildSucceeded {
		t.Fatalf("status = %q, want succeeded", child.Status)
	}
	if !strings.Contains(child.Note, "is charged") {
		t.Fatalf("note = %q, want the charge recorded", child.Note)
	}
}

// A record that is not marked running but names a live run is not an ended
// child: the run is spending, so the reservation must survive the settlement
// pass and the record is marked running so no second run starts for the task.
func TestAWaitingChildWithALiveRunKeepsItsReservation(t *testing.T) {
	previous := childPollInterval
	childPollInterval = 30 * time.Second
	t.Cleanup(func() { childPollInterval = previous })

	in := childrenInput(4, 1)
	projection := &fakeRuns{}
	projection.set("run-live", runs.StatusRunning)
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, newChildBoard(), projection, decision)

	now := time.Now()
	state := newState(in)
	state.Plan = &leaderturn.Plan{Tasks: []leaderturn.Task{{Key: "impl", Title: "Implement it", Role: "writer"}}}
	state.ChildSettlement = 1
	state.Children = []ChildRecord{{
		Key: "impl", Status: ChildWaiting, RunID: "run-live",
		ReservedUSD: 0.1, ReservedAt: now.Add(-time.Hour),
	}}
	in.State = &state

	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		65*time.Second, 70*time.Second)

	child := childByKey(queried, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if child.Released || child.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want the reservation held: the run it names is alive", child)
	}
	if child.Status != ChildRunning {
		t.Fatalf("status = %q, want running, because the run it names is running", child.Status)
	}
	if !strings.Contains(child.Note, "/v1/runs/run-live/cancel") {
		t.Fatalf("note = %q, want the cancel call for the live run", child.Note)
	}
	if got := creator.count(); got != 0 {
		t.Fatalf("runs = %d, want no second run for a task that already names one", got)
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

// A start whose key cannot be read is not evidence of absence: the reservation
// is held while the card retries.
func TestAnUnreadableStartHoldsItsReservation(t *testing.T) {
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
	creator.replayErr = errors.New("runcreate: the store is unavailable")

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		20*time.Second, 25*time.Second)

	child := childByKey(queried, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if child.Released || child.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want the reservation held while the key is unreadable", child)
	}
	if child.Status != ChildWaiting {
		t.Fatalf("status = %q, want it waiting for a retry", child.Status)
	}
	if !strings.Contains(child.Note, "held") || !strings.Contains(child.Note, "idempotency key") {
		t.Fatalf("note = %q, want it to say the reservation is held and name the key", child.Note)
	}
	if creator.replays == 0 {
		t.Fatal("the card never asked the key, so the hold was not earned")
	}
}

// Past the attempt cap an unreadable start stops without giving the money back:
// a person is told to reconcile it, and the note names the key.
func TestAnUnreadableStartBlocksUnresolvedAtTheCap(t *testing.T) {
	previous := childPollInterval
	childPollInterval = time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, &fakeRuns{}, decision)
	creator.fail = 1_000
	creator.replayErr = errors.New("runcreate: the store is unavailable")

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		100*time.Second, 110*time.Second)

	child := childByKey(queried, "impl")
	if child == nil || child.Status != ChildBlocked {
		t.Fatalf("child = %+v, want it blocked after the attempts ran out", child)
	}
	if child.Released || child.ReservedUSD != 0.1 || child.SpentUSD != 0 {
		t.Fatalf("child = %+v, want the reservation held, not released or charged", child)
	}
	if !child.Unresolved {
		t.Fatalf("child = %+v, want it marked for a person", child)
	}
	startKey := claimStageKey(in.Card.Key(), "child-impl")
	if !strings.Contains(child.Note, "idempotency key "+startKey) {
		t.Fatalf("note = %q, want it to name the key %s", child.Note, startKey)
	}
	if !strings.Contains(child.Note, "a person must reconcile") {
		t.Fatalf("note = %q, want it to ask for a person", child.Note)
	}
	if strings.Contains(child.Note, "/cancel") {
		t.Fatalf("note = %q, want no cancel call for a run whose workflow may not exist", child.Note)
	}
}

// A start that lost its answer adopts the run its key holds rather than
// starting a second one, and says so without promising a cancel call.
func TestAStartThatLostItsAnswerAdoptsItsRun(t *testing.T) {
	previous := childPollInterval
	childPollInterval = 30 * time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, &fakeRuns{}, decision)
	creator.fail = 1_000
	creator.replay = &runs.Creation{Run: runs.Run{ID: "run-adopted"}}

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		20*time.Second, 25*time.Second)

	child := childByKey(queried, "impl")
	if child == nil || child.RunID != "run-adopted" {
		t.Fatalf("child = %+v, want the run the key held", child)
	}
	if child.Status != ChildBlocked || !child.Unresolved {
		t.Fatalf("child = %+v, want it blocked for a person", child)
	}
	if child.Released || child.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want the reservation held against the adopted run", child)
	}
	startKey := claimStageKey(in.Card.Key(), "child-impl")
	for _, want := range []string{"run-adopted", "idempotency key " + startKey, "a person must reconcile"} {
		if !strings.Contains(child.Note, want) {
			t.Fatalf("note = %q, want %q", child.Note, want)
		}
	}
	if strings.Contains(child.Note, "/cancel") {
		t.Fatalf("note = %q, want no cancel call for a run whose workflow may not exist", child.Note)
	}
	if creator.count() != 1 {
		t.Fatalf("creates = %d, want the adopted run to stop the second start", creator.count())
	}
}

// A start that failed with an empty key is a definitive absence: the money goes
// back and the card stops trying at the cap.
func TestAFailedStartWithAnAbsentKeyIsReleasedAtTheCap(t *testing.T) {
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
	if child.Unresolved {
		t.Fatalf("child = %+v, want an absence to need no person", child)
	}
}

// Whatever ends a child must give its capacity back: after a settlement pass, a
// record that is no longer running holds no reservation. A record a person is on
// the hook for is the one exception, because its money may belong to a live run.
func TestNoEndedChildHoldsCapacityAfterSettlement(t *testing.T) {
	previous := childPollInterval
	childPollInterval = 30 * time.Second
	t.Cleanup(func() { childPollInterval = previous })

	in := childrenInput(4, 1)
	projection := &fakeRuns{}
	projection.set(helperRun(in, "impl"), runs.StatusSucceeded)
	decision := planJSON(t,
		leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1},
		leaderturn.Task{Key: "docs", Title: "Document it", Role: "writer", BudgetUSD: 0.2},
		leaderturn.Task{Key: "tests", Title: "Test it", Role: "writer", BudgetUSD: 0.3},
		leaderturn.Task{Key: "audit", Title: "Audit it", Role: "reviewer", BudgetUSD: 0.4},
	)
	acts, _, _ := childActivities(t, newChildBoard(), projection, decision)

	now := time.Now()
	state := newState(in)
	state.Plan = &leaderturn.Plan{Tasks: []leaderturn.Task{
		{Key: "impl", Title: "Implement it", Role: "writer"},
		{Key: "docs", Title: "Document it", Role: "writer"},
	}}
	state.ChildSettlement = 1
	state.Children = []ChildRecord{
		{Key: "impl", Status: ChildRunning, RunID: helperRun(in, "impl"), ReservedUSD: 0.1, ReservedAt: now.Add(-time.Minute)},
		// A blocked child still holding its reservation is the case that never
		// ended: whatever blocked it must have released the money.
		{Key: "docs", Status: ChildBlocked, ReservedUSD: 0.2, ReservedAt: now.Add(-time.Minute)},
		// A waiting child with no run never had anything that could spend it.
		{Key: "tests", Status: ChildWaiting, ReservedUSD: 0.3, ReservedAt: now.Add(-time.Minute)},
		// A start a person must reconcile keeps its money held on purpose.
		{
			Key: "audit", Status: ChildBlocked, ReservedUSD: 0.4, ReservedAt: now.Add(-time.Minute),
			Unresolved: true,
		},
	}
	in.State = &state

	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		65*time.Second, 70*time.Second)

	for _, child := range queried.Children {
		if child.Status == ChildRunning || child.Unresolved {
			continue
		}
		if child.ReservedUSD != 0 {
			t.Fatalf("child %s is %s and still holds $%.2f, want settled capacity",
				child.Key, child.Status, child.ReservedUSD)
		}
	}
	impl := childByKey(queried, "impl")
	if impl == nil || impl.SpentUSD != 0.1 || impl.Status != ChildSucceeded {
		t.Fatalf("impl = %+v, want the ended run charged once", impl)
	}
	docs := childByKey(queried, "docs")
	if docs == nil || !docs.Released || !strings.Contains(docs.Note, "released") {
		t.Fatalf("docs = %+v, want the stale block released with a note", docs)
	}
	if audit := childByKey(queried, "audit"); audit == nil || audit.Released || audit.ReservedUSD != 0.4 {
		t.Fatalf("audit = %+v, want the unresolved record left for a person", audit)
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

// Children are off unless a workspace asks for them: creation writes nothing to
// the tracker. The plan is a leader-stage record, so its comment still appears.
func TestChildrenDisabledCreatesNothingAndStillMirrorsThePlan(t *testing.T) {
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
	// The plan comment is the leader stage's, not the children stage's: a card
	// with children off still tells the board what it plans to do.
	posted := board_.posted()
	if len(posted) != 1 {
		t.Fatalf("comments = %d, want the one plan mirror", len(posted))
	}
	if !strings.Contains(posted[0], "Implement it") {
		t.Fatalf("plan comment = %q, want the planned task in it", posted[0])
	}
}
