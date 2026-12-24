package cardworkflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/delivery"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runcreate"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type fakeRecorder struct {
	mu    sync.Mutex
	seen  map[string]bool
	calls []string
}

func (f *fakeRecorder) Record(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	f.calls = append(f.calls, id)
	if f.seen[id] {
		return false, nil
	}
	f.seen[id] = true
	return true, nil
}

func (f *fakeRecorder) RecordIntake(_ context.Context, intake delivery.Intake) (bool, error) {
	return f.Record(context.Background(), intake.DeliveryID)
}

func (f *fakeRecorder) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeRecorder) Handled(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seen[id], nil
}

// alreadyRecorded answers every delivery as a duplicate, which is what a
// redelivery sees after the workflow closed and forgot the id.
type alreadyRecorded struct{ calls int }

func (f *alreadyRecorded) Record(context.Context, string) (bool, error) {
	f.calls++
	return false, nil
}

func (f *alreadyRecorded) RecordIntake(context.Context, delivery.Intake) (bool, error) {
	f.calls++
	return false, nil
}

func (f *alreadyRecorded) Handled(context.Context, string) (bool, error) {
	return true, nil
}

type fakeCreator struct {
	mu       sync.Mutex
	requests []runcreate.Request
	keys     []string
	// fail is how many creates fail before one succeeds. A create that fails
	// is the case a reservation must not be handed back on blindly: the run
	// service may have minted a key and started a run before the error.
	fail int
	// failure, when set, is what a create returns: the run service's own
	// account of what it wrote, kept or refused.
	failure *runcreate.Failure
	// err, when set, is returned as-is: a card recorded before the patch holds
	// an application error in its history rather than a classified outcome.
	err error
	// replay is what the idempotency key holds, when a test needs a start that
	// lost its answer to adopt a run. Nil means the key is empty.
	replay *runs.Creation
	// replayErr makes the key unreadable, which is not evidence of absence.
	replayErr error
	replays   int
}

func (f *fakeCreator) Create(_ context.Context, req runcreate.Request, idempotencyKey, _ string) (runcreate.Result, error) {
	if f.err != nil {
		return runcreate.Result{}, f.err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	f.keys = append(f.keys, idempotencyKey)
	if f.failure != nil {
		return runcreate.Result{}, f.failure
	}
	if f.fail > 0 {
		f.fail--
		return runcreate.Result{}, errors.New("runcreate: start failed")
	}
	return runcreate.Result{
		Creation: runs.Creation{Run: runs.Run{ID: "run-" + idempotencyKey}},
		Outcome:  "created",
	}, nil
}

func (f *fakeCreator) Replay(_ context.Context, _ string, _ string) (runs.Creation, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replays++
	if f.replayErr != nil {
		return runs.Creation{}, false, f.replayErr
	}
	if f.replay == nil {
		return runs.Creation{}, false, nil
	}
	return *f.replay, true, nil
}

func (f *fakeCreator) idempotencyKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.keys...)
}

func (f *fakeCreator) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

type fakeBoard struct {
	mu             sync.Mutex
	comments       []string
	bodies         []string
	seen           map[string]bool
	dedupeComments bool
	resolved       []string
	contentID      string
	cardRepo       string
	moves          []string
}

func (f *fakeBoard) Read(context.Context, board.ItemRef) (board.Item, error) {
	return board.Item{ContentID: f.contentID}, nil
}

func (f *fakeBoard) ReadCard(context.Context, board.ItemRef) (board.Card, error) {
	return board.Card{Title: "Card", Body: "Body", Repository: f.cardRepo}, nil
}

func (f *fakeBoard) Move(_ context.Context, _ board.ItemRef, column string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moves = append(f.moves, column)
	return nil
}

func (f *fakeBoard) moved() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.moves...)
}

func (f *fakeBoard) ResolveColumns(_ context.Context, _ board.ItemRef, names []string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolved = append(f.resolved, names...)
	ids := make(map[string]string, len(names))
	for _, name := range names {
		ids[name] = "option-" + name
	}
	return ids, nil
}

func (f *fakeBoard) resolvedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.resolved)
}

// Comment records the marker and confirms it the way the real adapter does: a
// body that does not carry the marker is ErrUnconfirmed.
func (f *fakeBoard) Comment(_ context.Context, _ board.ItemRef, body, marker string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dedupeComments {
		if f.seen == nil {
			f.seen = map[string]bool{}
		}
		if f.seen[marker] {
			return nil
		}
		f.seen[marker] = true
	}
	f.comments = append(f.comments, marker)
	f.bodies = append(f.bodies, body)
	if !strings.Contains(body, marker) {
		return fmt.Errorf("%w: comment marker %q was not found after posting", board.ErrUnconfirmed, marker)
	}
	return nil
}

func (f *fakeBoard) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.comments)
}

func testInput() Input {
	return Input{
		Card:          CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"},
		PolicyVersion: "v1",
		Squad: factory.Squad{
			Leader:  "lead",
			Members: []factory.SquadMember{{Role: "writer", Agent: "coder"}},
			Stages: []factory.SquadStage{
				{Column: "development", Action: factory.SquadActionAgent, Role: "writer", Priority: 20},
			},
		},
		Columns: map[string]Column{
			"development": {
				OptionID: "OPT_dev",
				Stage:    factory.SquadStage{Column: "development", Action: factory.SquadActionAgent, Role: "writer"},
			},
			"done": {
				OptionID: "OPT_done",
				Stage:    factory.SquadStage{Column: "done", Action: factory.SquadActionNone},
			},
		},
	}
}

// run feeds events to the workflow and stops it once they are delivered. The
// workflow is long-lived by design, so a test cancels it instead of waiting
// for a return.
func run(t *testing.T, in Input, events []CardEvent, acts *Activities) error {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(CardWorkflow)
	env.RegisterActivity(acts)
	env.RegisterDelayedCallback(func() {
		for _, event := range events {
			env.SignalWorkflow(SignalCardEvent, event)
		}
	}, time.Second)
	env.RegisterDelayedCallback(func() {
		env.CancelWorkflow()
	}, 2*time.Second)
	env.ExecuteWorkflow(CardWorkflow, in)

	err := env.GetWorkflowError()
	var canceled *temporal.CanceledError
	if err == nil || errors.As(err, &canceled) {
		return nil
	}
	return err
}

func event(deliveryID, column string) CardEvent {
	return CardEvent{
		DeliveryID: deliveryID,
		Kind:       EventColumnChanged,
		From:       "intake",
		To:         column,
		Actor:      "alice",
		OccurredAt: time.Now().UTC(),
	}
}

// The board answers option ids once per card, on the first event that starts a
// run. A later event reads what the state already pinned.
func TestColumnsArePinnedOncePerCard(t *testing.T) {
	board := &fakeBoard{}
	creator := &fakeCreator{}
	acts := &Activities{Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board)}
	in := testInput()
	events := []CardEvent{event("d1", "development"), event("d2", "done")}
	if err := run(t, in, events, acts); err != nil {
		t.Fatalf("CardWorkflow() unexpected error: %v", err)
	}
	if board.resolvedCount() != len(in.Columns) {
		t.Fatalf("resolved %d columns, want %d", board.resolvedCount(), len(in.Columns))
	}
}

func TestPinStoresTheResolvedIDs(t *testing.T) {
	in := testInput()
	state := newState(in)
	if pinned(state, in) {
		t.Fatal("pinned() on a fresh state: want false")
	}
	pin(&state, map[string]string{"development": "OPT_dev", "done": "OPT_done"})
	if !pinned(state, in) {
		t.Fatal("pinned() after pin(): want true")
	}
	if state.Options["development"] != "OPT_dev" || state.Options["done"] != "OPT_done" {
		t.Fatalf("options = %+v, want the resolved ids", state.Options)
	}
}

func TestOneEventStartsOneRun(t *testing.T) {
	creator := &fakeCreator{}
	acts := &Activities{Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(&fakeBoard{})}
	if err := run(t, testInput(), []CardEvent{event("d1", "development")}, acts); err != nil {
		t.Fatalf("CardWorkflow() unexpected error: %v", err)
	}
	if creator.count() != 1 {
		t.Fatalf("started %d runs, want one", creator.count())
	}
	req := creator.requests[0]
	if req.WorkspaceID != "ws" || req.Agent != "coder" || req.Role != "writer" ||
		req.Stage != "development" {
		t.Fatalf("request = %+v, want the squad's writer role for development", req)
	}
	if req.ClaimID == "" || req.ClaimID != testInput().Card.Key() {
		t.Fatalf("claim id = %q, want the card key", req.ClaimID)
	}
	if req.ExternalRef == nil || req.ExternalRef.Board != "7" || req.ExternalRef.Item != "PVTI_1" {
		t.Fatalf("external ref = %+v, want the card", req.ExternalRef)
	}
	if key := creator.keys[0]; key != req.ClaimID+"/development" {
		t.Fatalf("idempotency key = %q, want claim/stage", key)
	}
}

func TestStartCommentAnnouncesAgentAndRepository(t *testing.T) {
	creator := &fakeCreator{}
	board := &fakeBoard{cardRepo: "repocompanion/site"}
	acts := &Activities{Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board)}
	if err := run(t, testInput(), []CardEvent{event("d1", "development")}, acts); err != nil {
		t.Fatalf("CardWorkflow() unexpected error: %v", err)
	}
	if len(board.bodies) != 1 {
		t.Fatalf("card comments = %d, want one start comment", len(board.bodies))
	}
	body := board.bodies[0]
	for _, want := range []string{
		"Agent `coder` will work on this card.",
		"- Stage: `development`",
		"- Repository: `repocompanion/site`",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("start comment = %q, want %q", body, want)
		}
	}
}

func TestCardRepositoryIsPassedToRunCreate(t *testing.T) {
	creator := &fakeCreator{}
	board := &fakeBoard{cardRepo: "repocompanion/site"}
	acts := &Activities{Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board)}
	if err := run(t, testInput(), []CardEvent{event("d1", "development")}, acts); err != nil {
		t.Fatalf("CardWorkflow() unexpected error: %v", err)
	}
	if creator.count() != 1 || creator.requests[0].Repository != "repocompanion/site" {
		t.Fatalf("create requests = %+v, want the card repository", creator.requests)
	}
}

// The same delivery twice is one event: the workflow answers the duplicate
// from its own bounded list before the record is even asked.
func TestDuplicateDeliveryIsOneRun(t *testing.T) {
	creator := &fakeCreator{}
	recorder := &fakeRecorder{}
	acts := &Activities{Creator: creator, Deliveries: recorder, Boards: boardFor(&fakeBoard{})}
	events := []CardEvent{event("d1", "development"), event("d1", "development")}
	if err := run(t, testInput(), events, acts); err != nil {
		t.Fatalf("CardWorkflow() unexpected error: %v", err)
	}
	if creator.count() != 1 {
		t.Fatalf("started %d runs for one delivery, want one", creator.count())
	}
	if recorder.count() != 1 {
		t.Fatalf("recorded %d deliveries, want one", recorder.count())
	}
}

// A redelivery after the workflow closed is caught by the durable record, not
// by the workflow's memory. This is the case the two guards fail on in
// opposite directions.
func TestRedeliveryAfterTheWorkflowForgotStartsNothing(t *testing.T) {
	creator := &fakeCreator{}
	recorder := &alreadyRecorded{}
	acts := &Activities{Creator: creator, Deliveries: recorder, Boards: boardFor(&fakeBoard{})}
	if err := run(t, testInput(), []CardEvent{event("d1", "development")}, acts); err != nil {
		t.Fatalf("CardWorkflow() unexpected error: %v", err)
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs for an already recorded delivery, want none", creator.count())
	}
	if recorder.calls != 1 {
		t.Fatalf("recorded %d deliveries, want one", recorder.calls)
	}
}

// One stage starts one run, however many moves arrive for it.
func TestOneStageStartsOneRun(t *testing.T) {
	creator := &fakeCreator{}
	acts := &Activities{Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(&fakeBoard{})}
	events := []CardEvent{event("d1", "development"), event("d2", "development")}
	if err := run(t, testInput(), events, acts); err != nil {
		t.Fatalf("CardWorkflow() unexpected error: %v", err)
	}
	if creator.count() != 1 {
		t.Fatalf("started %d runs for one stage, want one", creator.count())
	}
}

// An unconfigured column starts nothing and says so once.
func TestUnconfiguredColumnCommentsOnce(t *testing.T) {
	creator := &fakeCreator{}
	mirror := &fakeBoard{}
	acts := &Activities{Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(mirror)}
	events := []CardEvent{event("d1", "nowhere"), event("d2", "nowhere")}
	if err := run(t, testInput(), events, acts); err != nil {
		t.Fatalf("CardWorkflow() unexpected error: %v", err)
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs for an unconfigured column, want none", creator.count())
	}
	// The marker makes the second comment a duplicate on the board itself.
	if mirror.count() != 2 {
		t.Fatalf("commented %d times, want one per move (the board dedupes the marker)", mirror.count())
	}
	if mirror.comments[0] != mirror.comments[1] {
		t.Fatalf("markers = %v, want the same marker so the board dedupes", mirror.comments)
	}
}

// A "none" column does nothing at all.
func TestNoneStageDoesNothing(t *testing.T) {
	creator := &fakeCreator{}
	mirror := &fakeBoard{}
	acts := &Activities{Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(mirror)}
	if err := run(t, testInput(), []CardEvent{event("d1", "done")}, acts); err != nil {
		t.Fatalf("CardWorkflow() unexpected error: %v", err)
	}
	if creator.count() != 0 || mirror.count() != 0 {
		t.Fatalf("runs=%d comments=%d, want no work for a none stage", creator.count(), mirror.count())
	}
}

func TestClaimKeyIsDeterministic(t *testing.T) {
	first := CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"}
	second := CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"}
	other := CardRef{Workspace: "ws", Project: "7", Item: "PVTI_2"}
	if first.Key() != second.Key() {
		t.Fatal("the same card produced two claim ids")
	}
	if first.Key() == other.Key() {
		t.Fatal("two cards share a claim id")
	}
	if want := "card-ws-7-PVTI_1"; first.Key() != want {
		t.Fatalf("key = %q, want %q", first.Key(), want)
	}
}

// boardFor returns a resolver for one fake board.
func boardFor(adapter board.Board) BoardFor {
	return func(context.Context, string) (board.Board, error) { return adapter, nil }
}
