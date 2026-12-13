package cardworkflow

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/runcreate"
	"github.com/agentarchdev/agentarch/internal/runs"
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
		Body:  ChildMarker("card-ws-7-PVTI_1", "impl"),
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

// A record carried from before deadlines were stored learns its window from
// the run it reads, so a later reclaim is bounded by that run's own life.
func TestLegacyChildLearnsItsWindowFromTheRun(t *testing.T) {
	now := time.Now()
	in := childrenInput(4, 1)
	state := newState(in)
	state.Plan = &leaderturn.Plan{Tasks: []leaderturn.Task{{Key: "impl", Title: "Implement it", Role: "writer"}}}
	state.Children = []ChildRecord{{
		Key: "impl", Status: ChildRunning, RunID: "run-legacy",
		ReservedUSD: 0.1, ReservedAt: now.Add(-time.Hour),
	}}
	in.State = &state

	projection := &fakeRuns{
		statuses: map[string]runs.Run{
			"run-legacy": {ID: "run-legacy", Status: runs.StatusRunning, TimeoutSeconds: 2400},
		},
	}
	decision := ""
	acts, _, _ := childActivities(t, newChildBoard(), projection, decision)

	queried := runQueryCardUntil(t, in, nil, acts, 20*time.Second, 25*time.Second)

	child := childByKey(queried, "impl")
	if child == nil || child.Deadline.IsZero() {
		t.Fatalf("child = %+v, want the deadline learned from its run", child)
	}
	want := child.ReservedAt.Add(2400*time.Second + runStartupAllowance)
	if !child.Deadline.Equal(want) {
		t.Fatalf("deadline = %v, want %v (the run's own window plus startup)", child.Deadline, want)
	}
	if child.Released {
		t.Fatal("a running child inside its window was ended")
	}
}

// A record with no window whose run cannot be read keeps its budget while a
// run could still be alive: the ceiling is the longest a run may last, so
// reclaiming before it would let a second child commit money a live run spends.
func TestUnreadableLegacyChildHoldsUntilTheCeiling(t *testing.T) {
	previous := childPollInterval
	childPollInterval = 30 * time.Minute
	t.Cleanup(func() { childPollInterval = previous })

	now := time.Now()
	in := childrenInput(4, 1)
	state := newState(in)
	state.Plan = &leaderturn.Plan{Tasks: []leaderturn.Task{{Key: "impl", Title: "Implement it", Role: "writer"}}}
	state.Children = []ChildRecord{{
		Key: "impl", Status: ChildRunning, RunID: "run-legacy",
		ReservedUSD: 0.1, ReservedAt: now.Add(-time.Hour),
	}}
	in.State = &state

	projection := &fakeRuns{err: errors.New("temporal: unavailable")}
	acts, _, _ := childActivities(t, newChildBoard(), projection, "")

	queried := runQueryCardUntil(t, in, nil, acts, 2*time.Hour, 2*time.Hour+time.Minute)

	child := childByKey(queried, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if child.Released || child.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want the reservation held: the run may still be alive", child)
	}
	if child.Status != ChildRunning {
		t.Fatalf("status = %q, want the child still running", child.Status)
	}
	if projection.pollCount() == 0 {
		t.Fatal("no run status was read, so the hold was not driven by the timer")
	}
}

// Past the ceiling the run is provably over, whatever its status says, so the
// reservation stops holding a slot and the note says which task, which run and
// why.
func TestUnreadableLegacyChildIsReclaimedAtTheCeiling(t *testing.T) {
	previous := childPollInterval
	childPollInterval = 10 * time.Minute
	t.Cleanup(func() { childPollInterval = previous })

	now := time.Now()
	in := childrenInput(4, 1)
	state := newState(in)
	state.Plan = &leaderturn.Plan{Tasks: []leaderturn.Task{{Key: "impl", Title: "Implement it", Role: "writer"}}}
	state.Children = []ChildRecord{{
		Key: "impl", Status: ChildRunning, RunID: "run-legacy",
		ReservedUSD: 0.1, ReservedAt: now.Add(-48 * time.Hour),
	}}
	in.State = &state

	projection := &fakeRuns{err: errors.New("temporal: unavailable")}
	acts, _, _ := childActivities(t, newChildBoard(), projection, "")

	queried := runQueryCardUntil(t, in, nil, acts, 40*time.Minute, 50*time.Minute)

	child := childByKey(queried, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if !child.Released || child.ReservedUSD != 0 {
		t.Fatalf("child = %+v, want the reservation reclaimed past the ceiling", child)
	}
	if child.SpentUSD != 0.1 || chargedUSD(queried) != 0.1 {
		t.Fatalf("committed = %v, want the reclaimed reservation still committed", chargedUSD(queried))
	}
	for _, want := range []string{"reclaimed", `"impl"`, "run-legacy", "provably over"} {
		if !strings.Contains(child.Note, want) {
			t.Fatalf("note = %q, want it to contain %q", child.Note, want)
		}
	}
}

// A child marked running with no run at all is not running: nothing was minted,
// so nothing could have been spent, and the reservation goes back.
func TestAChildWithNoRunIsReleasedWithANote(t *testing.T) {
	now := time.Now()
	in := childrenInput(4, 1)
	state := newState(in)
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

// A start that fails after a run may have been created keeps the reservation
// and records the run, so settlement finishes it instead of orphaning it.
func TestAStartFailureWithARunIsSettledNotOrphaned(t *testing.T) {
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
	}

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		10*time.Second, 15*time.Second)

	child := childByKey(queried, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if child.Status != ChildRunning || child.Released {
		t.Fatalf("child = %+v, want it running so settlement can finish it", child)
	}
	if child.RunID != "run-orphan" {
		t.Fatalf("run = %q, want the run the failed create may have made", child.RunID)
	}
	if child.Deadline.IsZero() {
		t.Fatal("deadline is zero: a record adopted after a failed start must be bounded")
	}
	if child.SpentUSD != 0 {
		t.Fatalf("charged = %v, want nothing charged before the run is settled", child.SpentUSD)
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
