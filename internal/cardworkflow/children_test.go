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
	// loseAddResponse adds the item and then reports the response lost.
	loseAddResponse bool
	// addFails fails every add with a definite error.
	addFails bool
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
	if b.addFails {
		return board.ItemRef{}, errors.New("board: add failed")
	}
	for i := range b.issues {
		if b.issues[i].ID != issue.ID {
			continue
		}
		b.issues[i].Item = "PVTI_" + issue.ID
		item := board.ItemRef{Board: parent.Board, Item: b.issues[i].Item}
		if b.loseAddResponse {
			b.loseAddResponse = false
			return board.ItemRef{}, fmt.Errorf("%w: add response lost", board.ErrUnconfirmed)
		}
		return item, nil
	}
	return board.ItemRef{}, board.ErrItemAbsent
}

func (b *childBoard) LinkParent(_ context.Context, _ board.ItemRef, child board.IssueRef) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.linked[child.ID] = true
	return nil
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

// childrenInput is a leader card with room for two children and a budget that
// covers two reservations of ten cents.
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
func childActivities(t *testing.T, card board.Board, runs_ *fakeRuns, decision string) (*Activities, *fakeCreator, *childBoard) {
	t.Helper()
	acts := leaderActivities(t, card, &leaderKeys{spend: 0.01}, decision)
	acts.Runs = runs_
	creator, _ := acts.Creator.(*fakeCreator)
	board_, _ := card.(*childBoard)
	return acts, creator, board_
}

// A lost create response must not create a second card: the retry searches for
// the marker, finds the issue the first attempt made, and reuses it.
func TestChildrenStageCreatesOneCardPerKeyAcrossALostResponse(t *testing.T) {
	card := newChildBoard()
	card.loseCreateResponse = true
	runs_ := &fakeRuns{}
	decision := planJSON(t,
		leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1},
		leaderturn.Task{Key: "review", Title: "Review it", Role: "reviewer", BudgetUSD: 0.1},
	)
	acts, creator, board_ := childActivities(t, card, runs_, decision)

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

// A child whose run the platform can no longer find keeps its reservation until
// the reclaim window, and then returns it. The card stays readable either way.
func TestChildrenStageReclaimsADeadChildsReservation(t *testing.T) {
	// A slower poll keeps the whole window inside one execution: a card hands
	// off after a hundred events, and ticks count as events.
	previous := childPollInterval
	childPollInterval = 30 * time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	runs_ := &fakeRuns{} // every run is unknown
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, _, _ := childActivities(t, card, runs_, decision)

	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		ReclaimWindow+time.Minute, ReclaimWindow+2*time.Minute)

	if len(state.Children) != 1 {
		t.Fatalf("children = %+v, want one", state.Children)
	}
	child := state.Children[0]
	if child.Status != ChildReleased || !child.Released || child.ReservedUSD != 0 {
		t.Fatalf("child = %+v, want its reservation returned after the window", child)
	}
	if !strings.Contains(child.Note, "reclaim") {
		t.Fatalf("note = %q, want it to name the reclaim window", child.Note)
	}
	if reserved := reservedUSD(state); reserved != 0 {
		t.Fatalf("reserved = %v, want nothing held after the reclaim", reserved)
	}
	if runs_.pollCount() == 0 {
		t.Fatal("no run status was read, so the reclaim was not driven by the timer")
	}
}

// A reservation younger than the reclaim window is not returned, even when the
// status read fails: a read failure is not a dead child.
func TestChildrenStageKeepsAReservationInsideTheWindow(t *testing.T) {
	card := newChildBoard()
	runs_ := &fakeRuns{err: errors.New("temporal: unavailable")}
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, _, _ := childActivities(t, card, runs_, decision)

	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		time.Minute, 2*time.Minute)

	child := state.Children[0]
	if child.Status != ChildRunning || child.Released {
		t.Fatalf("child = %+v, want its reservation held inside the window", child)
	}
	if child.ReservedUSD != 0.1 {
		t.Fatalf("reserved = %v, want 0.1", child.ReservedUSD)
	}
}

// Two children reserve at once, and the card's commitments stay under the cap
// while both are live. A third reservation that would cross the cap is refused:
// that arithmetic is covered by TestReserveRefusesOverTheCap, because a plan
// that over-commits the card is refused whole before a child starts.
func TestChildrenStageHoldsTwoReservationsUnderTheCap(t *testing.T) {
	card := newChildBoard()
	runs_ := &fakeRuns{}
	decision := planJSON(t,
		leaderturn.Task{Key: "one", Title: "One", Role: "writer", BudgetUSD: 0.1},
		leaderturn.Task{Key: "two", Title: "Two", Role: "writer", BudgetUSD: 0.1},
	)
	acts, creator, _ := childActivities(t, card, runs_, decision)

	// A cap of 0.25 covers two ten-cent reservations while the leader's turn
	// has already been paid for out of the same cap.
	in := childrenInput(4, 0.25)
	state := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		20*time.Second, 25*time.Second)

	if got := liveChildren(state); got != 2 {
		t.Fatalf("live children = %d, want 2 under a $0.25 cap; records %+v", got, state.Children)
	}
	if reserved := reservedUSD(state); reserved != 0.2 {
		t.Fatalf("reserved = %v, want both ten-cent reservations", reserved)
	}
	if committed := reservedUSD(state) + state.LeaderSpendUSD; committed > cardCap(in) {
		t.Fatalf("committed = %v, over the cap %v", committed, cardCap(in))
	}
	if remaining := remainingUSD(state, in); remaining < 0 || remaining > 0.05 {
		t.Fatalf("remaining = %v, want the cap respected with both children live", remaining)
	}
	if got := creator.count(); got != 2 {
		t.Fatalf("runs started = %d, want 2", got)
	}
	if got := len(card.linkedIDs()); got != 2 {
		t.Fatalf("linked = %d, want both children under the parent", got)
	}
}

// When one child finishes, its reservation returns and the task behind it
// starts on a later tick.
func TestChildrenStageStartsADependentTaskWhenItsDependencySucceeds(t *testing.T) {
	card := newChildBoard()
	runs_ := &fakeRuns{}
	decision := planJSON(t,
		leaderturn.Task{Key: "one", Title: "One", Role: "writer", BudgetUSD: 0.1},
		leaderturn.Task{Key: "two", Title: "Two", Role: "writer",
			DependsOn: []string{"one"}, BudgetUSD: 0.1},
	)
	acts, creator, board_ := childActivities(t, card, runs_, decision)

	in := childrenInput(4, 1)
	firstRun := "run-" + claimStageKey(in.Card.Key(), "child-one")
	state := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		40*time.Second, 45*time.Second, func(env *testsuite.TestWorkflowEnvironment) {
			// The first child's run succeeds while the card's timer is armed,
			// so the tick after it settles can start the second.
			env.RegisterDelayedCallback(func() {
				runs_.set(firstRun, runs.StatusSucceeded)
			}, 5*time.Second)
		})

	if got := board_.issueCount(); got != 2 {
		t.Fatalf("issues = %d, want both tasks materialized", got)
	}
	if got := creator.count(); got != 2 {
		t.Fatalf("runs = %d, want both tasks started", got)
	}
	one := childByKey(state, "one")
	if one == nil || one.Status != ChildSucceeded || !one.Released {
		t.Fatalf("one = %+v, want a released success", one)
	}
	two := childByKey(state, "two")
	if two == nil || two.Status != ChildRunning || two.ReservedUSD != 0.1 {
		t.Fatalf("two = %+v, want it running under a reservation", two)
	}
	if reserved := reservedUSD(state); reserved != 0.1 {
		t.Fatalf("reserved = %v, want only the second child's reservation", reserved)
	}
	if remaining := remainingUSD(state, in); remaining < cardCap(in)-state.LeaderSpendUSD-0.11 {
		t.Fatalf("remaining = %v, want the first reservation returned", remaining)
	}
}

// A task waiting on a dependency that has not finished does not start, and has
// no card of its own yet.
func TestChildrenStageWaitsForADependencyBeforeItCreatesACard(t *testing.T) {
	card := newChildBoard()
	runs_ := &fakeRuns{}
	decision := planJSON(t,
		leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1},
		leaderturn.Task{Key: "review", Title: "Review it", Role: "reviewer",
			DependsOn: []string{"impl"}, BudgetUSD: 0.1},
	)
	acts, creator, board_ := childActivities(t, card, runs_, decision)

	state := runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		time.Second, 2*time.Second)

	review := childByKey(state, "review")
	if review != nil && review.Status != ChildPlanned {
		t.Fatalf("review = %+v, want it still planned behind its dependency", review)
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
	runs_ := &fakeRuns{}
	decision := planJSON(t,
		leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1},
		leaderturn.Task{Key: "review", Title: "Review it", Role: "reviewer",
			DependsOn: []string{"impl"}, BudgetUSD: 0.1},
	)
	acts, creator, board_ := childActivities(t, card, runs_, decision)

	in := childrenInput(4, 1)
	implRun := "run-" + claimStageKey(in.Card.Key(), "child-impl")
	state := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		40*time.Second, 45*time.Second, func(env *testsuite.TestWorkflowEnvironment) {
			env.RegisterDelayedCallback(func() {
				runs_.set(implRun, runs.StatusFailed)
			}, 5*time.Second)
		})

	impl := childByKey(state, "impl")
	if impl == nil || impl.Status != ChildFailed || !impl.Released {
		t.Fatalf("impl = %+v, want a released failure", impl)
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
	if reserved := reservedUSD(state); reserved > cardCap(in) {
		t.Fatalf("reserved = %v, over the cap %v", reserved, cardCap(in))
	}
	if _, ok := reserve(&state, "one", 0.1, in, now); ok {
		t.Fatal("reserve() accepted a second reservation for the same task")
	}
}

func TestReleaseReturnsCapacity(t *testing.T) {
	in := childrenInput(4, 0.15)
	state := newState(in)
	now := time.Now()

	reserve(&state, "one", 0.1, in, now)
	release(&state, "one", ChildSucceeded, "done", now.Add(time.Minute))

	if reserved := reservedUSD(state); reserved != 0 {
		t.Fatalf("reserved = %v, want 0 after release", reserved)
	}
	if _, ok := reserve(&state, "two", 0.1, in, now.Add(2*time.Minute)); !ok {
		t.Fatal("reserve() refused a reservation after capacity returned")
	}
	child := childByKey(state, "one")
	if !child.Released || child.Status != ChildSucceeded {
		t.Fatalf("child = %+v, want a released succeeded record", child)
	}
}

func TestReclaimDueHonoursTheWindow(t *testing.T) {
	now := time.Now()
	child := ChildRecord{RunID: "run-1", Status: ChildRunning, ReservedAt: now}
	if reclaimDue(child, now.Add(ReclaimWindow-time.Second)) {
		t.Fatal("reclaimDue() = true inside the window")
	}
	if !reclaimDue(child, now.Add(ReclaimWindow)) {
		t.Fatal("reclaimDue() = false at the window")
	}
	released := child
	released.Released = true
	if reclaimDue(released, now.Add(2*ReclaimWindow)) {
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
	runs_ := &fakeRuns{}
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, runs_, decision)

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
	// Two live children sit at the front of the ledger, then enough releases to
	// force a trim.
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
