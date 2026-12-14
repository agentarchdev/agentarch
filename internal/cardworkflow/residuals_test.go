package cardworkflow

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/runcreate"
)

// These tests pin the four residuals the re-review at f05fb45 reproduced, plus
// the reservation rule for a run start that failed after it may have created a
// run. Each one fails without the fix it names.

// A charged child is money the card already spent. Trimming the ledger must
// never drop such a record, whatever the current plan names.
func TestTrimChildrenKeepsEveryChargedRecord(t *testing.T) {
	children := []ChildRecord{
		{Key: "old-1", Status: ChildSucceeded, Released: true, SpentUSD: 0.4},
		{Key: "old-2", Status: ChildFailed, Released: true, SpentUSD: 0.4},
		{Key: "old-3", Status: ChildReleased, Released: true, SpentUSD: 0.4},
		{Key: "unspent-1", Status: ChildFailed, Released: true},
		{Key: "unspent-2", Status: ChildBlocked, Released: true},
	}
	plan := &leaderturn.Plan{Tasks: []leaderturn.Task{{Key: "new"}}}

	before := chargedUSD(CardState{Children: children})
	trimmed := trimChildren(children, 1, plan)
	after := chargedUSD(CardState{Children: trimmed})

	if math.Abs(before-after) > 1e-9 {
		t.Fatalf("charged after trim = %v, want %v: a charge is never given back", after, before)
	}
	if len(trimmed) != 3 {
		t.Fatalf("kept %d records, want the three charged ones: %+v", len(trimmed), trimmed)
	}
	for _, child := range trimmed {
		if child.SpentUSD == 0 {
			t.Fatalf("kept %+v, want only charged records once the unspent ones can go", child)
		}
	}
}

// The leader turn's own budget is what its key is minted from, so it must
// subtract committed children, not just leader spend.
func TestLeaderBudgetSubtractsCommittedChildren(t *testing.T) {
	in := childrenInput(4, 0.25)
	state := newState(in)
	now := time.Now()
	state.LeaderSpendUSD = 0.01
	// A finished child holds its reservation as spend.
	if _, reserved := reserve(&state, "impl", 0.2, in, now); !reserved {
		t.Fatal("reserve() refused a reservation the cap covers")
	}
	charge(&state, "impl", ChildSucceeded, "the child's run succeeded", 0.2, now)

	budget := leaderBudget(state, in)
	if math.Abs(budget.RemainingUSD-0.04) > 1e-9 {
		t.Fatalf("leader remaining = %v, want 0.04: the charged child is not available", budget.RemainingUSD)
	}
	if math.Abs(budget.CapUSD-cardCap(in)) > 1e-9 {
		t.Fatalf("leader cap = %v, want the card cap %v", budget.CapUSD, cardCap(in))
	}
	if math.Abs(budget.SpentUSD-0.01) > 1e-9 {
		t.Fatalf("leader spent = %v, want the leader's own spend only", budget.SpentUSD)
	}

	// A card that has committed more than its cap never shows a negative
	// remainder to the turn.
	state.LeaderSpendUSD = 0.5
	if over := leaderBudget(state, in); over.RemainingUSD != 0 {
		t.Fatalf("remaining = %v, want 0 for an over-committed card", over.RemainingUSD)
	}
}

// An issue the marker search finds already on the project is not added again.
func TestChildrenStageAdoptsAnIssueAlreadyOnTheProject(t *testing.T) {
	card := newChildBoard()
	card.seedIssue(fakeIssue{
		ID:    "I_seeded",
		Title: "Implement it",
		Body:  ChildMarker("card-ws-7-PVTI_1", 1, "impl"),
		Item:  "PVTI_I_seeded",
	})
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, board_ := childActivities(t, card, &fakeRuns{}, decision)

	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		20*time.Second, 25*time.Second)

	child := childByKey(state, "impl")
	if child == nil || child.Status != ChildRunning {
		t.Fatalf("child = %+v, want the seeded issue adopted and its run started", child)
	}
	if child.Issue != "I_seeded" || child.Item != "PVTI_I_seeded" {
		t.Fatalf("child = %+v, want the seeded issue and item", child)
	}
	if got := board_.addCount(); got != 0 {
		t.Fatalf("add-item calls = %d, want none: the issue was already on the project", got)
	}
	if got := board_.issueCount(); got != 1 {
		t.Fatalf("issues = %d, want the seeded one only", got)
	}
	if got := len(board_.linkedIDs()); got != 1 {
		t.Fatalf("linked = %d, want the adopted child linked once", got)
	}
	if got := creator.count(); got != 1 {
		t.Fatalf("runs = %d, want one", got)
	}
}

// A link that fails must not lose the item the attach step learned: the retry
// would otherwise add the same issue to the project a second time.
func TestChildrenStageKeepsTheItemWhenTheLinkFails(t *testing.T) {
	previous := childPollInterval
	childPollInterval = time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	// The activity retries internally before the workflow sees a failure, so
	// the fake fails exactly one invocation's worth of attempts.
	card.linkFails = activityRetries
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, board_ := childActivities(t, card, &fakeRuns{}, decision)

	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		40*time.Second, 45*time.Second)

	child := childByKey(state, "impl")
	if child == nil || child.Status != ChildRunning {
		t.Fatalf("child = %+v, want it started after one link retry", child)
	}
	if got := board_.addCount(); got != 1 {
		t.Fatalf("add-item calls = %d, want one: the retry reused the recorded item", got)
	}
	if got := board_.issueCount(); got != 1 {
		t.Fatalf("issues = %d, want one", got)
	}
	if got := len(board_.linkedIDs()); got != 1 {
		t.Fatalf("linked = %d, want the child linked on the retry", got)
	}
	if got := creator.count(); got != 1 {
		t.Fatalf("runs = %d, want one", got)
	}
}

// An add whose response was lost leaves the issue on the project with no item
// recorded. The search before the add must find it, so the retry never adds the
// same issue a second time.
func TestChildrenStageSearchesBeforeAddingAfterALostAddResponse(t *testing.T) {
	previous := childPollInterval
	childPollInterval = time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	// The item is added on every internal activity attempt and the response is
	// reported lost, so the workflow sees one failed attach.
	card.loseAddResponse = activityRetries
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, board_ := childActivities(t, card, &fakeRuns{}, decision)

	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		40*time.Second, 45*time.Second)

	child := childByKey(state, "impl")
	if child == nil || child.Status != ChildRunning {
		t.Fatalf("child = %+v, want it started after one lost add response", child)
	}
	if child.Item != "PVTI_I_1" {
		t.Fatalf("item = %q, want the item the search found", child.Item)
	}
	// The first attempt added the item and lost the response. The activity's
	// own retry then searched, found the item on the project, and added
	// nothing: exactly one add for one issue.
	if got := board_.addCount(); got != 1 {
		t.Fatalf("add-item calls = %d, want 1: a retry must search, not add again", got)
	}
	if got := board_.issueCount(); got != 1 {
		t.Fatalf("issues = %d, want one", got)
	}
	if got := creator.count(); got != 1 {
		t.Fatalf("runs = %d, want one", got)
	}
}

// A start that keeps failing with no run to look for never charges the card:
// the retries end, the child is blocked with the last failure, and the money
// goes back so a later child can use it.
func TestChildrenStageReleasesAFailedRunStartAtTheCap(t *testing.T) {
	previous := childPollInterval
	childPollInterval = time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, &fakeRuns{}, decision)
	// A failure that carries no run: the create refused or never reached the
	// store, so nothing exists to settle.
	creator.fail = 1_000

	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		150*time.Second, 155*time.Second)

	child := childByKey(state, "impl")
	if child == nil || child.Status != ChildBlocked {
		t.Fatalf("child = %+v, want it blocked after the start attempts ran out", child)
	}
	if child.Attempts != MaxChildStartAttempts {
		t.Fatalf("attempts = %d, want %d", child.Attempts, MaxChildStartAttempts)
	}
	if !child.Released || child.ReservedUSD != 0 {
		t.Fatalf("child = %+v, want the reservation ended", child)
	}
	if child.SpentUSD != 0 {
		t.Fatalf("charged = %v, want nothing: no run exists to have spent it", child.SpentUSD)
	}
	if committed := committedUSD(state); committed != 0 {
		t.Fatalf("committed = %v, want 0: a start that left no run must not burn the card's budget", committed)
	}
	if got := creator.count(); got < MaxChildStartAttempts {
		t.Fatalf("create attempts = %d, want at least the %d the card retries", got, MaxChildStartAttempts)
	}
}

// A child marked running with no run at all is not running: nothing was minted,
// so nothing could have been spent, and the reservation goes back.
func TestAChildWithNoRunIsReleasedWithANote(t *testing.T) {
	now := time.Now()
	in := childrenInput(4, 1)
	state := newState(in)
	state.ChildSettlement = 1
	state.Plan = &leaderturn.Plan{Tasks: []leaderturn.Task{{Key: "impl", Title: "Implement it", Role: "writer"}}}
	state.Children = []ChildRecord{{
		Key: "impl", Status: ChildRunning, ReservedUSD: 0.1, ReservedAt: now.Add(-time.Hour),
	}}
	in.State = &state

	projection := &fakeRuns{}
	acts, _, _ := childActivities(t, newChildBoard(), projection, "")

	queried := runQueryCardUntil(t, in, nil, acts, 20*time.Second, 25*time.Second)

	child := childByKey(queried, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if !child.Released || child.ReservedUSD != 0 {
		t.Fatalf("child = %+v, want the reservation returned", child)
	}
	if child.SpentUSD != 0 {
		t.Fatalf("charged = %v, want nothing charged for a run that never existed", child.SpentUSD)
	}
	if !strings.Contains(child.Note, "no run was ever recorded") {
		t.Fatalf("note = %q, want it to say no run was recorded", child.Note)
	}
	// Nothing was charged, so the note says released: "reclaimed" would claim
	// money was taken.
	if !strings.Contains(child.Note, "released") || strings.Contains(child.Note, "reclaimed") {
		t.Fatalf("note = %q, want it to say the reservation was released, not reclaimed", child.Note)
	}
}

// A run record kept after a start the cluster rejected has no workflow: nothing
// can spend it, and the cancel call would not answer, so the card releases and
// says what is left behind.
func TestAKeptRunWithARejectedStartIsReleased(t *testing.T) {
	card := newChildBoard()
	projection := &fakeRuns{}
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, projection, decision)
	creator.failure = &runcreate.Failure{
		Status:   500,
		Problem:  "could not start the run workflow",
		Outcome:  "start_failed",
		Err:      errors.New("temporal: namespace unavailable"),
		RunID:    "run-orphan",
		Recorded: true,
		Kept:     true,
		// The server refused the start before accepting the execution, so no
		// workflow exists.
		MayHaveStarted: false,
	}

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		10*time.Second, 15*time.Second)

	child := childByKey(queried, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if !child.Released || child.ReservedUSD != 0 {
		t.Fatalf("child = %+v, want the reservation released: no workflow can spend it", child)
	}
	if child.SpentUSD != 0 {
		t.Fatalf("charged = %v, want nothing: the run never started", child.SpentUSD)
	}
	if child.RunID != "run-orphan" {
		t.Fatalf("run = %q, want the record kept for a person to find", child.RunID)
	}
	for _, want := range []string{"never started", "key was not revoked"} {
		if !strings.Contains(child.Note, want) {
			t.Fatalf("note = %q, want it to contain %q", child.Note, want)
		}
	}
	// The cancel call would answer 404 for a run with no workflow, so the note
	// must not name it.
	if strings.Contains(child.Note, "/cancel") {
		t.Fatalf("note = %q, want no cancel call for a run with no workflow", child.Note)
	}
}

// A kept run whose start was never refused may be running: the card holds its
// reservation, names the run and the key, and leaves it to a person. It does not
// hand the money back and does not promise a cancel call the workflow may not
// answer.
func TestAKeptRunWithAnUncertainStartIsHeld(t *testing.T) {
	card := newChildBoard()
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, &fakeRuns{}, decision)
	creator.failure = &runcreate.Failure{
		Status:   500,
		Problem:  "could not start the run workflow",
		Outcome:  "start_failed",
		Err:      errors.New("temporal: start timed out"),
		RunID:    "run-uncertain",
		Recorded: true,
		Kept:     true,
		// The start timed out after the cluster may have accepted it.
		MayHaveStarted: true,
	}

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		10*time.Second, 15*time.Second)

	child := childByKey(queried, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if child.Released || child.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want the reservation held: the run may be spending", child)
	}
	if child.SpentUSD != 0 {
		t.Fatalf("charged = %v, want nothing: the run has not ended", child.SpentUSD)
	}
	if child.Status != ChildBlocked || !child.Unresolved {
		t.Fatalf("child = %+v, want it blocked for a person", child)
	}
	if child.RunID != "run-uncertain" {
		t.Fatalf("run = %q, want the kept run named", child.RunID)
	}
	startKey := claimStageKey(in.Card.Key(), "child-impl")
	for _, want := range []string{"run-uncertain", "idempotency key " + startKey, "a person must reconcile"} {
		if !strings.Contains(child.Note, want) {
			t.Fatalf("note = %q, want it to contain %q", child.Note, want)
		}
	}
	if strings.Contains(child.Note, "/cancel") {
		t.Fatalf("note = %q, want no cancel call for a start nobody confirmed", child.Note)
	}
}

// A refusal that happens before anything is minted never charges the card: the
// retries end, the child is blocked with the reason, and the committed total is
// unchanged.
func TestAPreCreateRefusalIsNeverCharged(t *testing.T) {
	previous := childPollInterval
	childPollInterval = time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	projection := &fakeRuns{}
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, projection, decision)
	creator.failure = &runcreate.Failure{
		Status:  429,
		Problem: `workspace "ws" already has an active coding run`,
		Outcome: "coding_busy",
		Refused: true,
	}

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		20*time.Second, 25*time.Second)

	child := childByKey(queried, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if child.Status != ChildBlocked {
		t.Fatalf("status = %q, want the child blocked after its attempts ran out", child.Status)
	}
	if child.SpentUSD != 0 || chargedUSD(queried) != 0 {
		t.Fatalf("charged = %v, want nothing charged for a run that never existed", child.SpentUSD)
	}
	if reserved := reservedUSD(queried); reserved != 0 {
		t.Fatalf("reserved = %v, want the reservation returned", reserved)
	}
	if !strings.Contains(child.Note, "coding") && !strings.Contains(child.Note, "active") {
		t.Fatalf("note = %q, want the refusal named", child.Note)
	}
}
