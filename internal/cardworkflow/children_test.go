package cardworkflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/testsuite"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// childBoard is a board that can create child issues, on top of the card
// board's move and comment. It keeps what was created so a test can count the
// issues the platform asked for.
type childBoard struct {
	*cardBoard
	mu      sync.Mutex
	issues  []fakeIssue
	linked  map[string]bool
	next    int
	creates int
	// loseCreateResponse creates the issue and then reports the response lost,
	// which is the case the marker exists for.
	loseCreateResponse bool
	// attachFails is how many add-item calls fail before one succeeds.
	attachFails int
	// linkFails is how many link calls fail before one succeeds.
	linkFails int
	// loseAddResponse adds the item and then reports the add lost, so a test
	// can drive the one case the item record cannot cover.
	loseAddResponse int
	// adds counts add-item calls, so a test can prove an issue already on the
	// project was not added a second time.
	adds int
}

type fakeIssue struct {
	ID    string
	Title string
	Body  string
	Item  string
}

func newChildBoard() *childBoard {
	return &childBoard{cardBoard: newCardBoard(), linked: map[string]bool{}}
}

func (b *childBoard) FindChild(_ context.Context, _ board.ItemRef, marker string) (board.Child, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, issue := range b.issues {
		if !carriesLine(issue.Body, marker) {
			continue
		}
		child := board.Child{
			Issue: board.IssueRef{ID: issue.ID, URL: "https://example.invalid/" + issue.ID},
		}
		if issue.Item != "" {
			child.Item = board.ItemRef{Board: "7", Item: issue.Item}
			child.OnProject = true
		}
		return child, true, nil
	}
	return board.Child{}, false, nil
}

func (b *childBoard) CreateIssue(_ context.Context, _ board.ItemRef, draft board.IssueDraft) (board.IssueRef, error) {
	b.mu.Lock()
	b.next++
	b.creates++
	issue := fakeIssue{ID: fmt.Sprintf("I_%d", b.next), Title: draft.Title, Body: draft.Body}
	b.issues = append(b.issues, issue)
	lose := b.loseCreateResponse
	b.loseCreateResponse = false
	b.mu.Unlock()
	if lose {
		// The issue exists; the caller could not tell.
		return board.IssueRef{}, fmt.Errorf("%w: create response lost", board.ErrUnconfirmed)
	}
	return board.IssueRef{ID: issue.ID, URL: "https://example.invalid/" + issue.ID}, nil
}

func (b *childBoard) AddItemToProject(_ context.Context, parent board.ItemRef, issue board.IssueRef) (board.ItemRef, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.adds++
	if b.attachFails > 0 {
		b.attachFails--
		return board.ItemRef{}, errors.New("board: add failed")
	}
	for i := range b.issues {
		if b.issues[i].ID != issue.ID {
			continue
		}
		b.issues[i].Item = "PVTI_" + issue.ID
		if b.loseAddResponse > 0 {
			// The item exists; the caller could not tell.
			b.loseAddResponse--
			return board.ItemRef{}, fmt.Errorf("%w: add response lost", board.ErrUnconfirmed)
		}
		return board.ItemRef{Board: parent.Board, Item: b.issues[i].Item}, nil
	}
	return board.ItemRef{}, board.ErrItemAbsent
}

func (b *childBoard) LinkParent(_ context.Context, _ board.ItemRef, child board.IssueRef) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.linkFails > 0 {
		b.linkFails--
		return errors.New("board: link failed")
	}
	b.linked[child.ID] = true
	return nil
}

// addCount is how many add-item calls the board saw.
func (b *childBoard) addCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.adds
}

// seedIssue puts an issue on the board as if an earlier attempt had created
// it, so a test can drive the adoption path.
func (b *childBoard) seedIssue(issue fakeIssue) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.issues = append(b.issues, issue)
}

func (b *childBoard) issueCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.issues)
}

func (b *childBoard) linkedIDs() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.linked))
	for id := range b.linked {
		out = append(out, id)
	}
	return out
}

func carriesLine(body, marker string) bool {
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == marker {
			return true
		}
	}
	return false
}

// fakeRuns answers a child run's status from a map a test controls.
type fakeRuns struct {
	mu       sync.Mutex
	statuses map[string]runs.Run
	polls    int
	err      error
}

func (f *fakeRuns) Get(_ context.Context, id string) (runs.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.polls++
	if f.err != nil {
		return runs.Run{}, f.err
	}
	run, ok := f.statuses[id]
	if !ok {
		return runs.Run{}, runs.ErrNotFound
	}
	return run, nil
}

func (f *fakeRuns) set(id string, status runs.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statuses == nil {
		f.statuses = map[string]runs.Run{}
	}
	f.statuses[id] = runs.Run{ID: id, Status: status}
}

func (f *fakeRuns) pollCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.polls
}

// planJSON is a plan with the given tasks.
func planJSON(t *testing.T, tasks ...leaderturn.Task) string {
	t.Helper()
	decision := leaderturn.Decision{
		Kind:   leaderturn.KindPlan,
		Reason: "two pieces of work",
		Plan:   &leaderturn.Plan{Summary: "split the work", Tasks: tasks},
	}
	return encode(t, decision)
}

func encode(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return string(encoded)
}

// childrenInput is a leader card with room for children and a budget.
func childrenInput(maxChildren int, budget float64) Input {
	in := leaderInput()
	in.Squad.Limits = factory.SquadLimits{MaxChildren: maxChildren, MaxDepth: 3, BudgetUSD: budget}
	in.Squad.Members = []factory.SquadMember{
		{Role: "writer", Agent: "coder"},
		{Role: "reviewer", Agent: "reviewer"},
	}
	return in
}

// childActivities wires a card whose board can create children and whose run
// projection the test controls.
func childActivities(t *testing.T, card board.Board, projection *fakeRuns, decision string) (*Activities, *fakeCreator, *childBoard) {
	t.Helper()
	acts := leaderActivities(t, card, &leaderKeys{spend: 0.01}, decision)
	acts.Runs = projection
	creator, _ := acts.Creator.(*fakeCreator)
	board_, _ := card.(*childBoard)
	return acts, creator, board_
}

// A lost create response must not create a second card: the retry searches for
// the marker, finds the issue the first attempt made, and reuses it.
func TestChildrenStageCreatesOneCardPerKeyAcrossALostResponse(t *testing.T) {
	card := newChildBoard()
	card.loseCreateResponse = true
	projection := &fakeRuns{}
	decision := planJSON(t,
		leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1},
		leaderturn.Task{Key: "review", Title: "Review it", Role: "reviewer", BudgetUSD: 0.1},
	)
	acts, creator, board_ := childActivities(t, card, projection, decision)

	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		20*time.Second, 25*time.Second)

	if got := board_.issueCount(); got != 2 {
		t.Fatalf("issues = %d, want one per task; a lost response must reuse, not create", got)
	}
	if len(state.Children) != 2 {
		t.Fatalf("children = %+v, want two records", state.Children)
	}
	for _, child := range state.Children {
		if child.Item == "" || child.Issue == "" {
			t.Fatalf("child %q = %+v, want a card", child.Key, child)
		}
		if child.Status != ChildRunning {
			t.Fatalf("child %q status = %q, want running", child.Key, child.Status)
		}
		if child.ReservedUSD != 0.1 {
			t.Fatalf("child %q reserved = %v, want 0.1", child.Key, child.ReservedUSD)
		}
	}
	if got := len(board_.linkedIDs()); got != 2 {
		t.Fatalf("linked = %d, want both children linked under the parent", got)
	}
	if got := creator.count(); got != 2 {
		t.Fatalf("runs started = %d, want one per child", got)
	}
	for _, key := range creator.idempotencyKeys() {
		if !strings.Contains(key, "child-") {
			t.Fatalf("idempotency key = %q, want the task in it", key)
		}
	}
}

// A finished child keeps its budget charged, so a card cannot spend its cap
// once per child. Two children that finish with $0.10 each leave nothing for a
// second plan, and that plan is refused before anything starts.
func TestASecondPlanIsRefusedAfterChildrenSpendTheCap(t *testing.T) {
	card := newChildBoard()
	projection := &fakeRuns{}
	first := planJSON(t,
		leaderturn.Task{Key: "one", Title: "One", Role: "writer", BudgetUSD: 0.1},
		leaderturn.Task{Key: "two", Title: "Two", Role: "writer", BudgetUSD: 0.1},
	)
	second := planJSON(t, leaderturn.Task{Key: "three", Title: "Three", Role: "writer", BudgetUSD: 0.1})

	in := childrenInput(4, 0.25)
	// A second leader column gives the card a second turn, which is how a plan
	// arrives after children have already spent part of the cap.
	in.Columns["intake2"] = Column{
		OptionID: "OPT_intake2",
		Stage:    factory.SquadStage{Column: "intake2", Action: factory.SquadActionLeader},
	}
	acts := leaderActivitiesQueue(t, card, &leaderKeys{spend: 0.01}, "", first, second)
	acts.Runs = projection
	creator, _ := acts.Creator.(*fakeCreator)
	claim := in.Card.Key()

	state := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake"), event("d2", "intake2")}, acts,
		40*time.Second, 45*time.Second, func(env *testsuite.TestWorkflowEnvironment) {
			for _, key := range []string{"one", "two"} {
				runID := "run-" + claimStageKey(claim, "child-"+key)
				env.RegisterDelayedCallback(func() {
					projection.set(runID, runs.StatusSucceeded)
				}, 5*time.Second)
			}
		})

	for _, key := range []string{"one", "two"} {
		child := childByKey(state, key)
		if child == nil || child.Status != ChildSucceeded || child.SpentUSD != 0.1 {
			t.Fatalf("child %q = %+v, want it finished with $0.10 charged", key, child)
		}
	}
	if charged := chargedUSD(state); charged != 0.2 {
		t.Fatalf("charged = %v, want the two finished children's budgets", charged)
	}
	// The second turn was refused whole: the plan it asked for would have
	// committed money the finished children already spent.
	if state.PlanVersion != 1 || state.Plan == nil || len(state.Plan.Tasks) != 2 {
		t.Fatalf("plan v%d = %+v, want the first plan kept", state.PlanVersion, state.Plan)
	}
	if len(state.Turns) != 2 || state.Turns[1].Outcome != TurnRefused {
		t.Fatalf("turns = %+v, want the second turn refused", state.Turns)
	}
	if !strings.Contains(state.Turns[1].Reason, "0.25") && !strings.Contains(state.Turns[1].Reason, "left") {
		t.Fatalf("refusal reason = %q, want it to name the money", state.Turns[1].Reason)
	}
	if third := childByKey(state, "three"); third != nil {
		t.Fatalf("third = %+v, want no record for a plan that was refused", third)
	}
	if got := creator.count(); got != 2 {
		t.Fatalf("runs started = %d, want only the two the cap paid for", got)
	}
	if committed := committedUSD(state) + state.LeaderSpendUSD; committed > cardCap(in) {
		t.Fatalf("committed = %v, over the cap %v", committed, cardCap(in))
	}
}

// Two children reserve at once and the card's commitments stay under the cap.
func TestChildrenStageHoldsTwoReservationsUnderTheCap(t *testing.T) {
	card := newChildBoard()
	projection := &fakeRuns{}
	decision := planJSON(t,
		leaderturn.Task{Key: "one", Title: "One", Role: "writer", BudgetUSD: 0.1},
		leaderturn.Task{Key: "two", Title: "Two", Role: "writer", BudgetUSD: 0.1},
	)
	acts, creator, _ := childActivities(t, card, projection, decision)

	in := childrenInput(4, 0.25)
	state := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		20*time.Second, 25*time.Second)

	if got := liveChildren(state); got != 2 {
		t.Fatalf("live children = %d, want 2 under a $0.25 cap; records %+v", got, state.Children)
	}
	if reserved := reservedUSD(state); reserved != 0.2 {
		t.Fatalf("reserved = %v, want both ten-cent reservations", reserved)
	}
	if committed := committedUSD(state) + state.LeaderSpendUSD; committed > cardCap(in) {
		t.Fatalf("committed = %v, over the cap %v", committed, cardCap(in))
	}
	if got := creator.count(); got != 2 {
		t.Fatalf("runs started = %d, want 2", got)
	}
	if got := len(card.linkedIDs()); got != 2 {
		t.Fatalf("linked = %d, want both children under the parent", got)
	}
}

// A start that fails for a reason a retry can fix leaves the task waiting, and
// the next poll starts it. The card and item an earlier attempt made are kept.
func TestChildrenStageRetriesAFailedStart(t *testing.T) {
	previous := childPollInterval
	childPollInterval = time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	// The activity retries internally before the workflow sees a failure, so
	// the fake fails exactly one invocation's worth of attempts.
	card.attachFails = activityRetries
	projection := &fakeRuns{}
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, board_ := childActivities(t, card, projection, decision)

	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		40*time.Second, 45*time.Second)

	child := childByKey(state, "impl")
	if child == nil || child.Status != ChildRunning {
		t.Fatalf("child = %+v, want it started after one retry", child)
	}
	if child.Attempts != 1 {
		t.Fatalf("attempts = %d, want the failed start counted once", child.Attempts)
	}
	if got := board_.issueCount(); got != 1 {
		t.Fatalf("issues = %d, want the card reused across the retry, not created twice", got)
	}
	if got := creator.count(); got != 1 {
		t.Fatalf("runs = %d, want exactly one", got)
	}
}

// A task that keeps failing to start stops at the cap and says so.
func TestChildrenStageBlocksAfterMaxStartAttempts(t *testing.T) {
	previous := childPollInterval
	childPollInterval = time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	// The activity retries internally before the workflow sees a failure, so
	// the fake fails exactly one invocation's worth of attempts.
	card.attachFails = 1_000
	projection := &fakeRuns{}
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, projection, decision)

	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		120*time.Second, 125*time.Second)

	child := childByKey(state, "impl")
	if child == nil || child.Status != ChildBlocked {
		t.Fatalf("child = %+v, want it blocked at the attempt cap", child)
	}
	if child.Attempts != MaxChildStartAttempts {
		t.Fatalf("attempts = %d, want %d", child.Attempts, MaxChildStartAttempts)
	}
	if !strings.Contains(child.Note, "stopped trying") || !strings.Contains(child.Note, "add failed") {
		t.Fatalf("note = %q, want the attempts and the last failure", child.Note)
	}
	if got := creator.count(); got != 0 {
		t.Fatalf("runs = %d, want none", got)
	}
	if child.ReservedUSD != 0 || !child.Released {
		t.Fatalf("child = %+v, want its reservation returned", child)
	}
}

// A child whose run the platform cannot read keeps its reservation until the
// run must have ended, and is charged when it is reclaimed.
func TestChildrenStageReclaimsADeadChildsReservation(t *testing.T) {
	previous := childPollInterval
	childPollInterval = time.Minute
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	projection := &fakeRuns{} // every run is unknown
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, _, _ := childActivities(t, card, projection, decision)

	// The fake run reports a zero execution window, so the deadline is the
	// startup allowance and the reclaim is due after the grace period.
	at := runStartupAllowance + reclaimGrace + time.Minute
	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		at, at+time.Minute)

	child := childByKey(state, "impl")
	if child == nil || child.Status != ChildReleased || !child.Released {
		t.Fatalf("child = %+v, want it reclaimed after its deadline", child)
	}
	if child.ReservedUSD != 0 {
		t.Fatalf("reserved = %v, want nothing held", child.ReservedUSD)
	}
	if child.SpentUSD != 0.1 {
		t.Fatalf("charged = %v, want the reservation charged, since the card cannot prove it unspent", child.SpentUSD)
	}
	if !strings.Contains(child.Note, "charged") {
		t.Fatalf("note = %q, want it to say the budget stays charged", child.Note)
	}
	if projection.pollCount() == 0 {
		t.Fatal("no run status was read, so the reclaim was not driven by the timer")
	}
}

// A read failure inside the run's window is not a dead child.
func TestChildrenStageKeepsAReservationInsideTheWindow(t *testing.T) {
	card := newChildBoard()
	projection := &fakeRuns{err: errors.New("temporal: unavailable")}
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, _, _ := childActivities(t, card, projection, decision)

	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		time.Minute, 2*time.Minute)

	child := childByKey(state, "impl")
	if child.Status != ChildRunning || child.Released {
		t.Fatalf("child = %+v, want its reservation held inside the run's window", child)
	}
	if child.ReservedUSD != 0.1 {
		t.Fatalf("reserved = %v, want 0.1", child.ReservedUSD)
	}
}

// When one child finishes, its reservation returns and the task behind it
// starts on a later tick.
func TestChildrenStageStartsADependentTaskWhenItsDependencySucceeds(t *testing.T) {
	card := newChildBoard()
	projection := &fakeRuns{}
	decision := planJSON(t,
		leaderturn.Task{Key: "one", Title: "One", Role: "writer", BudgetUSD: 0.1},
		leaderturn.Task{Key: "two", Title: "Two", Role: "writer",
			DependsOn: []string{"one"}, BudgetUSD: 0.1},
	)
	acts, creator, board_ := childActivities(t, card, projection, decision)

	in := childrenInput(4, 1)
	firstRun := "run-" + claimStageKey(in.Card.Key(), "child-one")
	state := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		40*time.Second, 45*time.Second, func(env *testsuite.TestWorkflowEnvironment) {
			env.RegisterDelayedCallback(func() {
				projection.set(firstRun, runs.StatusSucceeded)
			}, 5*time.Second)
		})

	if got := board_.issueCount(); got != 2 {
		t.Fatalf("issues = %d, want both tasks materialized", got)
	}
	if got := creator.count(); got != 2 {
		t.Fatalf("runs = %d, want both tasks started", got)
	}
	one := childByKey(state, "one")
	if one == nil || one.Status != ChildSucceeded || !one.Released || one.SpentUSD != 0.1 {
		t.Fatalf("one = %+v, want a charged success", one)
	}
	two := childByKey(state, "two")
	if two == nil || two.Status != ChildRunning || two.ReservedUSD != 0.1 {
		t.Fatalf("two = %+v, want it running under a reservation", two)
	}
}

// A task waiting on a dependency that has not finished does not start, and has
// no card of its own yet.
func TestChildrenStageWaitsForADependencyBeforeItCreatesACard(t *testing.T) {
	card := newChildBoard()
	projection := &fakeRuns{}
	decision := planJSON(t,
		leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1},
		leaderturn.Task{Key: "review", Title: "Review it", Role: "reviewer",
			DependsOn: []string{"impl"}, BudgetUSD: 0.1},
	)
	acts, creator, board_ := childActivities(t, card, projection, decision)

	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		time.Second, 2*time.Second)

	review := childByKey(state, "review")
	if review != nil && review.terminal() {
		t.Fatalf("review = %+v, want it still waiting for its dependency", review)
	}
	if got := board_.issueCount(); got != 1 {
		t.Fatalf("issues = %d, want only the ready task", got)
	}
	if got := creator.count(); got != 1 {
		t.Fatalf("runs = %d, want only the ready task", got)
	}
}

// A dependency that ends without succeeding blocks the task behind it: the card
// records it and creates no card for work that cannot start.
func TestChildrenStageBlocksADependentTaskWhenItsDependencyFails(t *testing.T) {
	card := newChildBoard()
	projection := &fakeRuns{}
	decision := planJSON(t,
		leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1},
		leaderturn.Task{Key: "review", Title: "Review it", Role: "reviewer",
			DependsOn: []string{"impl"}, BudgetUSD: 0.1},
	)
	acts, creator, board_ := childActivities(t, card, projection, decision)

	in := childrenInput(4, 1)
	implRun := "run-" + claimStageKey(in.Card.Key(), "child-impl")
	state := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		40*time.Second, 45*time.Second, func(env *testsuite.TestWorkflowEnvironment) {
			env.RegisterDelayedCallback(func() {
				projection.set(implRun, runs.StatusFailed)
			}, 5*time.Second)
		})

	impl := childByKey(state, "impl")
	if impl == nil || impl.Status != ChildFailed || !impl.Released || impl.SpentUSD != 0.1 {
		t.Fatalf("impl = %+v, want a charged failure", impl)
	}
	review := childByKey(state, "review")
	if review == nil || review.Status != ChildBlocked {
		t.Fatalf("review = %+v, want it blocked", review)
	}
	if got := board_.issueCount(); got != 1 {
		t.Fatalf("issues = %d, want no card for a blocked task", got)
	}
	if got := creator.count(); got != 1 {
		t.Fatalf("runs = %d, want no run for a blocked task", got)
	}
}

func TestReserveRefusesOverTheCap(t *testing.T) {
	in := childrenInput(4, 0.25)
	state := newState(in)
	now := time.Now()

	if _, ok := reserve(&state, "one", 0.1, in, now); !ok {
		t.Fatal("reserve() refused the first reservation inside the cap")
	}
	if _, ok := reserve(&state, "two", 0.1, in, now); !ok {
		t.Fatal("reserve() refused a second reservation that fits the cap")
	}
	if live := liveChildren(state); live != 2 {
		t.Fatalf("live children = %d, want two reservations held at once", live)
	}
	if _, ok := reserve(&state, "three", 0.06, in, now); ok {
		t.Fatal("reserve() accepted a third reservation over the cap")
	}
	if reserved := reservedUSD(state); reserved != 0.2 {
		t.Fatalf("reserved = %v, want only the accepted reservations", reserved)
	}
	if _, ok := reserve(&state, "one", 0.1, in, now); ok {
		t.Fatal("reserve() accepted a second reservation for the same task")
	}
}

// A charge is not a release: what a child finished with stays committed, so the
// card cannot spend it again.
func TestChargeKeepsTheCap(t *testing.T) {
	in := childrenInput(4, 0.25)
	state := newState(in)
	now := time.Now()

	reserve(&state, "one", 0.1, in, now)
	charge(&state, "one", ChildSucceeded, "done", 0.1, now.Add(time.Minute))

	if reserved := reservedUSD(state); reserved != 0 {
		t.Fatalf("reserved = %v, want nothing held after the charge", reserved)
	}
	if charged := chargedUSD(state); charged != 0.1 {
		t.Fatalf("charged = %v, want the child's budget kept", charged)
	}
	if _, ok := reserve(&state, "two", 0.2, in, now.Add(2*time.Minute)); ok {
		t.Fatal("reserve() accepted a reservation that the charged child already spent")
	}
	if _, ok := reserve(&state, "two", 0.1, in, now.Add(2*time.Minute)); !ok {
		t.Fatal("reserve() refused a reservation the remainder covers")
	}
}

// A release returns a reservation the card never used.
func TestReleaseReturnsUnusedCapacity(t *testing.T) {
	in := childrenInput(4, 0.15)
	state := newState(in)
	now := time.Now()

	reserve(&state, "one", 0.1, in, now)
	release(&state, "one", ChildFailed, "the run never started", now.Add(time.Minute))

	if reserved := reservedUSD(state); reserved != 0 {
		t.Fatalf("reserved = %v, want 0 after release", reserved)
	}
	if charged := chargedUSD(state); charged != 0 {
		t.Fatalf("charged = %v, want nothing charged for a run that never started", charged)
	}
	if _, ok := reserve(&state, "two", 0.1, in, now.Add(2*time.Minute)); !ok {
		t.Fatal("reserve() refused a reservation after capacity returned")
	}
}

func TestReclaimDueHonoursTheRunDeadline(t *testing.T) {
	now := time.Now()
	in := childrenInput(4, 0.15)
	child := ChildRecord{RunID: "run-1", Status: ChildRunning, ReservedAt: now, ReservedUSD: 0.1,
		Deadline: now.Add(40 * time.Minute)}

	if reclaimDue(child, in, now.Add(45*time.Minute)) {
		t.Fatal("reclaimDue() = true inside the run's own window")
	}
	if !reclaimDue(child, in, now.Add(40*time.Minute+reclaimGrace)) {
		t.Fatal("reclaimDue() = false past the run's window and the grace period")
	}
	// A record carried from an older execution has no window of its own. The
	// card bounds it with the platform ceiling: the longest window a run may
	// be given plus the startup allowance, so it is never held forever.
	legacy := ChildRecord{RunID: "run-2", Status: ChildRunning, ReservedAt: now, ReservedUSD: 0.1}
	if reclaimDue(legacy, in, now.Add(reclaimCeiling(in))) {
		t.Fatal("reclaimDue() = true inside the platform ceiling")
	}
	if !reclaimDue(legacy, in, now.Add(reclaimCeiling(in)+reclaimGrace)) {
		t.Fatal("reclaimDue() = false past the platform ceiling and the grace period")
	}
	released := child
	released.Released = true
	if reclaimDue(released, in, now.Add(72*time.Hour)) {
		t.Fatal("reclaimDue() = true for a released reservation")
	}
}

func TestChildMarkerNamesTheParentAndTask(t *testing.T) {
	marker := ChildMarker("card-ws-7-PVTI_1", "impl")
	if marker != "Child-Key: card-ws-7-PVTI_1/impl" {
		t.Fatalf("marker = %q", marker)
	}
}

// A board that cannot create issues leaves the task in state with a note,
// instead of failing the card.
func TestChildrenStageRecordsABoardWithoutIssueSupport(t *testing.T) {
	card := newCardBoard() // a board with no IssueWriter
	projection := &fakeRuns{}
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, projection, decision)

	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		20*time.Second, 25*time.Second)

	child := childByKey(state, "impl")
	if child == nil || child.Status != ChildBlocked {
		t.Fatalf("child = %+v, want it blocked with a note", child)
	}
	if !strings.Contains(child.Note, "cannot create issues") {
		t.Fatalf("note = %q, want it to name the board", child.Note)
	}
	if got := creator.count(); got != 0 {
		t.Fatalf("runs = %d, want none without a card", got)
	}
}

// The ledger is bounded, but a record that still holds capacity is never the
// one dropped: losing it would lose the reservation it holds.
func TestChildLedgerKeepsLiveReservations(t *testing.T) {
	now := time.Now()
	state := newState(childrenInput(4, 10))
	for i := 0; i < MaxChildRecords; i++ {
		key := fmt.Sprintf("task-%d", i)
		setChild(&state, key, now, func(record *ChildRecord) {
			record.Status = ChildSucceeded
			record.Released = true
		})
	}
	live := make([]string, 0, 2)
	for i := 0; i < 2; i++ {
		key := fmt.Sprintf("live-%d", i)
		live = append(live, key)
		if _, ok := reserve(&state, key, 0.1, childrenInput(4, 10), now); !ok {
			t.Fatalf("reserve(%q) refused", key)
		}
		setChild(&state, key, now, func(record *ChildRecord) {
			record.Status = ChildRunning
			record.RunID = "run-" + key
		})
	}
	for i := 0; i < 2; i++ {
		setChild(&state, fmt.Sprintf("later-%d", i), now, func(record *ChildRecord) {
			record.Status = ChildSucceeded
			record.Released = true
		})
	}

	if len(state.Children) > MaxChildRecords {
		t.Fatalf("ledger = %d records, want at most %d", len(state.Children), MaxChildRecords)
	}
	for _, key := range live {
		child := childByKey(state, key)
		if child == nil || child.Released || child.ReservedUSD != 0.1 {
			t.Fatalf("live child %q = %+v, want its reservation kept", key, child)
		}
	}
	if reserved := reservedUSD(state); reserved != 0.2 {
		t.Fatalf("reserved = %v, want both live reservations", reserved)
	}
}

// Trimming keeps a released record the current plan still needs as a
// dependency, so a dependent task is never left waiting for a record that is
// gone.
func TestTrimKeepsADependencyThePlanNeeds(t *testing.T) {
	plan := &leaderturn.Plan{Tasks: []leaderturn.Task{
		{Key: "build", DependsOn: []string{"design"}},
	}}
	now := time.Now()
	children := make([]ChildRecord, 0, MaxChildRecords+2)
	children = append(children, ChildRecord{Key: "design", Status: ChildSucceeded,
		Released: true, UpdatedAt: now})
	for i := 0; i < MaxChildRecords+1; i++ {
		children = append(children, ChildRecord{
			Key: fmt.Sprintf("old-%d", i), Status: ChildSucceeded, Released: true, UpdatedAt: now,
		})
	}

	trimmed := trimChildren(children, MaxChildRecords, plan)
	if len(trimmed) != MaxChildRecords {
		t.Fatalf("trimmed = %d records, want %d", len(trimmed), MaxChildRecords)
	}
	found := false
	for _, child := range trimmed {
		if child.Key == "design" {
			found = true
		}
	}
	if !found {
		t.Fatal("trimming dropped the dependency the plan still needs")
	}
}
