package cardworkflow

import (
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/factory"
)

// reworkInput is a card with two agent columns that fail into each other (the
// gate's development and blocked) plus a plain agent column a person can move
// the card back to, which is a rejection.
func reworkInput() Input {
	in := gateInput()
	in.Squad.Stages = append(in.Squad.Stages, factory.SquadStage{
		Column: "later", Action: factory.SquadActionAgent, Role: "writer", Priority: 40,
	})
	in.Columns["later"] = Column{OptionID: "OPT_later", Stage: in.Squad.Stages[len(in.Squad.Stages)-1]}
	return in
}

// A run that fails moves the card on its stage's failure edge, and that move is
// a rework: the card runs the new stage under attempt 2, so its run key does
// not collide with the run it replaced.
func TestAFailedRunSendsTheCardBackForRework(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)

	state := runQueryCard(t, reworkInput(), []CardEvent{
		gateEvent("d1", "intake", "development", "pm", "User"),
		gateEvent("d2", "development", "blocked", "pm", "User"),
	}, acts)

	if state.Attempt != 2 {
		t.Fatalf("attempt = %d, want the failure to start attempt 2", state.Attempt)
	}
	if len(state.Reworks) != 1 {
		t.Fatalf("reworks = %+v, want one", state.Reworks)
	}
	record := state.Reworks[0]
	if record.Trigger != TriggerFailure || record.From != "development" || record.To != "blocked" {
		t.Fatalf("rework = %+v, want a failure from development to blocked", record)
	}
	if want := state.Runs["development/1"]; record.RunID != want || want == "" {
		t.Fatalf("rework run = %q, want the failed run %q", record.RunID, want)
	}
	if creator.count() != 2 {
		t.Fatalf("started %d runs, want the first stage and its rework", creator.count())
	}
	keys := creator.idempotencyKeys()
	if !strings.HasSuffix(keys[1], "/blocked/2") {
		t.Fatalf("rework key = %q, want the attempt in the stage scope", keys[1])
	}
	if state.Runs["blocked/2"] == "" {
		t.Fatalf("runs = %+v, want the rework's run under blocked/2", state.Runs)
	}
	if !card.has("rework:blocked/2") {
		t.Fatalf("markers = %v, want the rework comment", card.markers)
	}
}

// A person moving the card back to a stage this attempt already ran is a
// rejection: the same stage runs again under the next attempt.
func TestARejectionStartsANewAttemptUnderANewKey(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)

	state := runQueryCard(t, reworkInput(), []CardEvent{
		gateEvent("d1", "intake", "later", "pm", "User"),
		gateEvent("d2", "later", "development", "pm", "User"),
		gateEvent("d3", "development", "later", "reviewer", "User"),
	}, acts)

	if state.Attempt != 2 {
		t.Fatalf("attempt = %d, want the rejection to start attempt 2", state.Attempt)
	}
	if len(state.Reworks) != 1 {
		t.Fatalf("reworks = %+v, want one", state.Reworks)
	}
	if record := state.Reworks[0]; record.Trigger != TriggerRejection || record.By != "reviewer" {
		t.Fatalf("rework = %+v, want reviewer's rejection", record)
	}
	if creator.count() != 3 {
		t.Fatalf("started %d runs, want one per stage and the rework", creator.count())
	}
	if state.Runs["later/2"] == "" {
		t.Fatalf("runs = %+v, want the rejected stage's second attempt", state.Runs)
	}
	if state.Runs["later/1"] == "" || state.Runs["development/1"] == "" {
		t.Fatalf("runs = %+v, want the replaced runs kept", state.Runs)
	}
}

// The cap refuses before any side effect: the run that asked for the rework has
// already been paid for, and nothing new starts.
func TestTheAttemptCapStopsTheReworkBeforeAnyRun(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := reworkInput()
	in.Squad.Limits.MaxAttempts = 2

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "intake", "later", "pm", "User"),
		gateEvent("d2", "later", "development", "pm", "User"),
		gateEvent("d3", "development", "later", "reviewer", "User"),
		gateEvent("d4", "later", "development", "pm", "User"),
		gateEvent("d5", "development", "later", "reviewer", "User"),
	}, acts)

	if state.ReworkStop == nil {
		t.Fatalf("rework stop = nil, want the cap recorded at attempt %d", state.Attempt)
	}
	stop := state.ReworkStop
	if stop.Attempt != 2 || stop.Cap != 2 || stop.Stage != "later" {
		t.Fatalf("rework stop = %+v, want attempt 2 of a cap of 2 at later", *stop)
	}
	if state.Attempt != 2 {
		t.Fatalf("attempt = %d, want the cap to leave the attempt alone", state.Attempt)
	}
	if len(state.Reworks) != 1 {
		t.Fatalf("reworks = %+v, want the one accepted before the cap", state.Reworks)
	}
	// later/1, development/1, the accepted rework later/2, and the advance
	// development/2 it led to. The move that would have started a third
	// attempt started nothing.
	if creator.count() != 4 {
		t.Fatalf("started %d runs, want the rework refused before a fifth", creator.count())
	}
	if !card.has("rework-stop:2") {
		t.Fatalf("markers = %v, want the one stop comment", card.markers)
	}
	comments := 0
	for _, marker := range card.markers {
		if strings.HasPrefix(marker, "rework-stop:") {
			comments++
		}
	}
	if comments != 1 {
		t.Fatalf("posted %d stop comments, want one", comments)
	}
}

// A card that stopped stays stopped: another delivery the card would otherwise
// rework starts nothing and says nothing new.
func TestAStoppedCardDoesNotReworkAgain(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := reworkInput()
	in.Squad.Limits.MaxAttempts = 1

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "intake", "development", "pm", "User"),
		gateEvent("d2", "development", "blocked", "pm", "User"),
		gateEvent("d3", "blocked", "development", "pm", "User"),
	}, acts)

	if state.ReworkStop == nil {
		t.Fatalf("rework stop = nil, want a cap of 1 to stop the first rework")
	}
	if creator.count() != 1 {
		t.Fatalf("started %d runs, want only the first stage", creator.count())
	}
	if currentAttempt(state) != 1 || state.Stage != "blocked" {
		// A refused rework leaves the recorded attempt alone: the card never
		// entered a second round, so its runs keep the first attempt's keys.
		t.Fatalf("attempt = %d stage = %q, want the card left where the board moved it",
			currentAttempt(state), state.Stage)
	}
}

// Attempt keys: a record written before this slice has the bare column key and
// must read as the first attempt, while a reworked card writes the numbered
// form. Nothing is rewritten, so an old card and a new one read the same way.
func TestABareKeyReadsAsTheFirstAttempt(t *testing.T) {
	runs := map[string]string{"development": "run-legacy"}
	if got, ok := attemptValue(runs, "development", 1); !ok || got != "run-legacy" {
		t.Fatalf("attemptValue(bare, 1) = %q, %v, want the legacy run", got, ok)
	}
	if got, ok := attemptValue(runs, "development", 2); ok || got != "" {
		t.Fatalf("attemptValue(bare, 2) = %q, %v, want no second attempt", got, ok)
	}
	turns := map[string]int{"intake": 0}
	if got, ok := attemptCount(turns, "intake", 1); !ok || got != 0 {
		t.Fatalf("attemptCount(bare, 1) = %d, %v, want the legacy turn", got, ok)
	}
	if got, ok := attemptCount(turns, "intake", 2); ok {
		t.Fatalf("attemptCount(bare, 2) = %d, want no second attempt", got)
	}

	// The first attempt of a new card writes the bare key, so a key minted
	// before this slice replays the run it minted instead of starting a second.
	if got := stageScope("development", 1); got != "development" {
		t.Fatalf("stageScope(development, 1) = %q, want the bare stage", got)
	}
	if got := stageScope("development", 2); got != "development/2" {
		t.Fatalf("stageScope(development, 2) = %q, want the numbered stage", got)
	}
	if got := AttemptKey("development", 0); got != "development/1" {
		t.Fatalf("AttemptKey(development, 0) = %q, want the first attempt", got)
	}

	// A child record written before this slice carries no attempt, and the plan
	// task it belongs to must still find it.
	state := CardState{Children: []ChildRecord{{Key: "impl", Status: ChildSucceeded}}}
	if child := childByKey(state, "impl"); child == nil {
		t.Fatal("childByKey() = nil, want the legacy child to read as attempt 1")
	}
}

// Child markers carry the attempt from the second on, and the first keeps the
// shape every installed card already has.
func TestChildMarkersCarryTheAttempt(t *testing.T) {
	if got := ChildMarker("card-ws-7-PVTI_1", 0, "impl"); got != MarkerPrefix+"card-ws-7-PVTI_1/impl" {
		t.Fatalf("marker for attempt 0 = %q, want the legacy shape", got)
	}
	if got := ChildMarker("card-ws-7-PVTI_1", 1, "impl"); got != MarkerPrefix+"card-ws-7-PVTI_1/impl" {
		t.Fatalf("marker for attempt 1 = %q, want the legacy shape", got)
	}
	if got := ChildMarker("card-ws-7-PVTI_1", 2, "impl"); got != MarkerPrefix+"card-ws-7-PVTI_1/2/impl" {
		t.Fatalf("marker for attempt 2 = %q, want the attempt after the claim", got)
	}
}

// A card recorded before attempts keeps its bare run key and starts the next
// attempt under a numbered one, so the recorded run is neither replayed nor
// overwritten.
func TestACardRecordedBeforeAttemptsStartsTheNewAttemptUnderANewKey(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := reworkInput()
	in.State = &CardState{
		// The patch answers travel with the state, so this card has them: it is
		// a card created after the change whose run keys predate attempts.
		ChildSettlement: 1,
		GatePatch:       1,
		ReworkPatch:     1,
		ClaimID:         "card-ws-7-PVTI_1",
		Stage:           "development",
		Runs:            map[string]string{"development": "run-legacy"},
		Options:         map[string]string{"development": "option-development"},
	}

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "development", "blocked", "pm", "User"),
	}, acts)

	if got := state.Runs["development"]; got != "run-legacy" {
		t.Fatalf("legacy run = %q, want it kept", got)
	}
	if state.Attempt != 2 {
		t.Fatalf("attempt = %d, want the failure edge to start attempt 2", state.Attempt)
	}
	if got := state.Runs["blocked/2"]; got == "" {
		t.Fatalf("runs = %+v, want the rework under blocked/2", state.Runs)
	}
	if creator.count() != 1 {
		t.Fatalf("started %d runs, want one for the rework only", creator.count())
	}
	if keys := creator.idempotencyKeys(); !strings.HasSuffix(keys[0], "/blocked/2") {
		t.Fatalf("rework key = %q, want the numbered scope", keys[0])
	}
}

// A pre-slice card has no rework: the move its stage fails into is an ordinary
// advance, and no attempt is recorded.
func TestACardRecordedBeforeTheReworkAdvances(t *testing.T) {
	withLegacyPatches(t)
	card := newGateBoard()
	acts, creator := gateActivities(card)

	state := runQueryCard(t, reworkInput(), []CardEvent{
		gateEvent("d1", "intake", "development", "pm", "User"),
		gateEvent("d2", "development", "blocked", "pm", "User"),
	}, acts)

	if state.Attempt != 0 {
		t.Fatalf("attempt = %d, want no attempt for a card recorded before it", state.Attempt)
	}
	if len(state.Reworks) != 0 || state.ReworkStop != nil {
		t.Fatalf("reworks = %+v stop = %+v, want the pre-slice path", state.Reworks, state.ReworkStop)
	}
	if creator.count() != 2 {
		t.Fatalf("started %d runs, want one per stage", creator.count())
	}
	// The bare key is what the pre-slice card would have written, and the
	// numbered first-attempt key reads it back.
	if state.Runs["blocked"] == "" {
		if state.Runs["blocked/1"] == "" {
			t.Fatalf("runs = %+v, want the second stage's run", state.Runs)
		}
	}
}
