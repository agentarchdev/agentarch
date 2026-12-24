package cardworkflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
)

// gateBoard answers column ids and records the comments a card posts, keeping
// the markers so a repeated post is one comment.
type gateBoard struct {
	mu       sync.Mutex
	comments []string
	markers  []string
	posted   map[string]bool
	moves    []string
}

func newGateBoard() *gateBoard {
	return &gateBoard{posted: map[string]bool{}}
}

func (b *gateBoard) Read(context.Context, board.ItemRef) (board.Item, error) {
	return board.Item{}, nil
}

func (b *gateBoard) Move(_ context.Context, _ board.ItemRef, column string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.moves = append(b.moves, column)
	return nil
}

func (b *gateBoard) moved() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.moves...)
}

// Comment records the comment and then confirms the marker, the way the real
// adapter does: the board reads its thread back and looks for the marker in the
// body. A body that omits it is a comment the board accepted and cannot
// confirm, which is ErrUnconfirmed rather than silence.
func (b *gateBoard) Comment(_ context.Context, _ board.ItemRef, body, marker string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.posted[marker] {
		return nil
	}
	b.posted[marker] = true
	b.comments = append(b.comments, body)
	b.markers = append(b.markers, marker)
	if !strings.Contains(body, marker) {
		return fmt.Errorf("%w: comment marker %q was not found after posting", board.ErrUnconfirmed, marker)
	}
	return nil
}

func (b *gateBoard) ResolveColumns(_ context.Context, _ board.ItemRef, names []string) (map[string]string, error) {
	ids := make(map[string]string, len(names))
	for _, name := range names {
		ids[name] = "option-" + name
	}
	return ids, nil
}

func (b *gateBoard) bodies() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.comments...)
}

func (b *gateBoard) has(marker string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.posted[marker]
}

// gateInput is a card whose review column waits for a person and whose
// development column fails into a blocked column that starts work of its own.
func gateInput() Input {
	in := testInput()
	stages := []factory.SquadStage{
		{Column: "development", Action: factory.SquadActionAgent, Role: "writer", Priority: 20, OnFailure: "blocked"},
		{Column: "blocked", Action: factory.SquadActionAgent, Role: "writer", Priority: 30, OnFailure: "development"},
		{Column: "review", Action: factory.SquadActionHuman, Approvers: []string{"alice"}, Priority: 10},
		{Column: "done", Action: factory.SquadActionNone},
	}
	in.Squad.Stages = stages
	in.Columns = map[string]Column{
		"development": {OptionID: "OPT_dev", Stage: stages[0]},
		"blocked":     {OptionID: "OPT_blocked", Stage: stages[1]},
		"review":      {OptionID: "OPT_review", Stage: stages[2]},
		"done":        {OptionID: "OPT_done", Stage: stages[3]},
	}
	return in
}

// gateActivities wires a card whose board records comments and whose run
// creator records what it was asked to start.
func gateActivities(card *gateBoard) (*Activities, *fakeCreator) {
	creator := &fakeCreator{}
	return &Activities{Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(card)}, creator
}

// gateEvent is one move with the sender the platform reported.
func gateEvent(deliveryID, from, to, actor, actorType string) CardEvent {
	return CardEvent{
		DeliveryID: deliveryID,
		Kind:       EventColumnChanged,
		From:       from,
		To:         to,
		Actor:      actor,
		ActorType:  actorType,
		OccurredAt: time.Now().UTC(),
	}
}

// A comment the board cannot confirm is a failure, not a silent no-op: the real
// adapter reads its thread back and looks for the marker inside a comment. The
// activity therefore has to put the marker in the body, and the fake has to
// refuse a body that omits it. This is the coupling the acceptance run found
// broken, asserted here instead of remembered.
func TestACommentWhoseBodyOmitsTheMarkerIsUnconfirmed(t *testing.T) {
	card := newGateBoard()
	acts, _ := gateActivities(card)
	cardRef := CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"}

	if err := acts.CommentGate(context.Background(), GateCommentRequest{
		Card:   cardRef,
		Marker: "gate-park:review/1",
		Body:   "This card is waiting at the review stage.",
	}); err != nil {
		t.Fatalf("CommentGate() = %v, want the confirmed post", err)
	}
	body := strings.Join(card.bodies(), "\n")
	if !strings.Contains(body, "gate-park:review/1") {
		t.Fatalf("posted body does not carry its marker:\n%s", body)
	}

	// The board's half of the contract: a comment whose body does not contain
	// the marker is unconfirmed, whatever the caller passed as the marker.
	err := card.Comment(context.Background(), board.ItemRef{}, "no marker in this body", "gate-refuse:d9")
	if !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("Comment(body without the marker) = %v, want ErrUnconfirmed", err)
	}
}

// The pure rule, in the order it applies.
func TestApproveGate(t *testing.T) {
	cases := []struct {
		name      string
		approvers []string
		event     CardEvent
		want      string
	}{
		{
			name:      "a person with no list",
			approvers: nil,
			event:     CardEvent{Actor: "alice", ActorType: "User"},
			want:      gateAdvance,
		},
		{
			name:      "a listed person",
			approvers: []string{"alice"},
			event:     CardEvent{Actor: "alice", ActorType: "User"},
			want:      gateAdvance,
		},
		{
			name:      "a listed person, different case",
			approvers: []string{"Alice"},
			event:     CardEvent{Actor: "alice", ActorType: "User"},
			want:      gateAdvance,
		},
		{
			name:      "an unlisted person",
			approvers: []string{"bob"},
			event:     CardEvent{Actor: "alice", ActorType: "User"},
			want:      gateRefuse,
		},
		{
			name:      "an unlisted bot",
			approvers: []string{"bob"},
			event:     CardEvent{Actor: "dependabot[bot]", ActorType: "Bot"},
			want:      gateRefuse,
		},
		{
			name:      "a bot with no list at all",
			approvers: nil,
			event:     CardEvent{Actor: "dependabot[bot]", ActorType: "Bot"},
			want:      gateRefuse,
		},
		{
			name:      "a listed bot",
			approvers: []string{"dependabot[bot]"},
			event:     CardEvent{Actor: "dependabot[bot]", ActorType: "Bot"},
			want:      gateAdvance,
		},
		{
			name:      "no sender",
			approvers: []string{"alice"},
			event:     CardEvent{},
			want:      gateRefuse,
		},
		{
			name:      "an organization sender with no list",
			approvers: nil,
			event:     CardEvent{Actor: "acme", ActorType: "Organization"},
			want:      gateRefuse,
		},
		{
			name:      "a mannequin sender with no list",
			approvers: nil,
			event:     CardEvent{Actor: "ghost", ActorType: "Mannequin"},
			want:      gateRefuse,
		},
		{
			name:      "a person whose type the payload omitted",
			approvers: nil,
			event:     CardEvent{Actor: "alice"},
			want:      gateRefuse,
		},
		{
			name:      "a bot login whose type the payload omitted",
			approvers: nil,
			event:     CardEvent{Actor: "dependabot[bot]"},
			want:      gateRefuse,
		},
		{
			name:      "a listed organization",
			approvers: []string{"acme"},
			event:     CardEvent{Actor: "acme", ActorType: "Organization"},
			want:      gateAdvance,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got, why := approveGate(test.approvers, test.event)
			if got != test.want {
				t.Fatalf("approveGate(%v, %+v) = %q (%s), want %q", test.approvers, test.event, got, why, test.want)
			}
			if got == gateRefuse && strings.TrimSpace(why) == "" {
				t.Fatal("a refusal with no reason cannot be posted")
			}
		})
	}
}

// A human stage starts nothing. It parks the card and posts the one comment that
// names who can let it through.
func TestGateParksAndCommentsOnce(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	// The same delivery twice, in one card: the durable record answers the
	// second before anything else runs, so it is one park and one comment.
	park := gateEvent("d1", "intake", "review", "pm", "User")

	state := runQueryCard(t, gateInput(), []CardEvent{park, park}, acts)

	if state.Gate == nil {
		t.Fatal("gate = nil, want the card parked at review")
	}
	if state.Gate.Column != "review" || state.Gate.Attempt != 1 {
		t.Fatalf("gate = %+v, want review on attempt 1", *state.Gate)
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs, want none for a human stage", creator.count())
	}
	if !card.has("gate-park:review/1") {
		t.Fatalf("markers = %v, want the park marker", card.markers)
	}
	if got := len(card.bodies()); got != 1 {
		t.Fatalf("posted %d comments for one delivery twice, want one", got)
	}
	body := strings.Join(card.bodies(), "\n")
	if !strings.Contains(body, "alice") || !strings.Contains(body, "waiting at the \"review\" stage") {
		t.Fatalf("park comment does not name the approvers:\n%s", body)
	}
	if !strings.Contains(body, `Advance options: "blocked", "development", "done".`) ||
		!strings.Contains(body, "Rework options: none.") {
		t.Fatalf("park comment does not list advance and rework options:\n%s", body)
	}
}

// The park comment names which moves advance and which rework the attempt, so
// the approver sees the effect of each destination before moving the card.
func TestGateCommentSeparatesAdvanceAndReworkOptions(t *testing.T) {
	card := newGateBoard()
	acts, _ := gateActivities(card)
	in := gateInput()
	in.State = &CardState{
		ChildSettlement: 1,
		GatePatch:       1,
		ReworkPatch:     1,
		ClaimPatch:      1,
		Stage:           "development",
		Attempt:         1,
		Runs:            map[string]string{"development": "run-1"},
	}

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "development", "review", "pm", "User"),
	}, acts)

	if state.Gate == nil || state.Gate.Column != "review" {
		t.Fatalf("gate = %+v, want the card parked at review", state.Gate)
	}
	body := strings.Join(card.bodies(), "\n")
	if !strings.Contains(body, `Advance options: "blocked", "done".`) ||
		!strings.Contains(body, `Rework options: "development" (starts a new attempt; max 3).`) {
		t.Fatalf("park comment does not separate advance and rework options:\n%s", body)
	}
}

// The approval is the move out: it starts the stage the card landed on and
// records who let it through.
func TestGateApprovesAnAllowedHuman(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)

	state := runQueryCard(t, gateInput(), []CardEvent{
		gateEvent("d1", "intake", "review", "pm", "User"),
		gateEvent("d2", "review", "development", "alice", "User"),
	}, acts)

	if state.Gate != nil {
		t.Fatalf("gate = %+v, want the approval to clear the park", *state.Gate)
	}
	if len(state.Approvals) != 1 || state.Approvals[0].By != "alice" {
		t.Fatalf("approvals = %+v, want alice's", state.Approvals)
	}
	if creator.count() != 1 {
		t.Fatalf("started %d runs, want one for development", creator.count())
	}
	if got := creator.requests[0].ApprovedBy; got != "alice" {
		t.Fatalf("run approved_by = %q, want the approver", got)
	}
	if got := creator.requests[0].Attempt; got != 1 {
		t.Fatalf("run attempt = %d, want 1", got)
	}
}

// A move by someone the gate does not accept posts one refusal and leaves the
// card parked.
func TestGateRefusesANonApprover(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)

	state := runQueryCard(t, gateInput(), []CardEvent{
		gateEvent("d1", "intake", "review", "pm", "User"),
		gateEvent("d2", "review", "development", "mallory", "User"),
	}, acts)

	if state.Gate == nil || state.Gate.Column != "review" {
		t.Fatalf("gate = %+v, want the card still parked at review", state.Gate)
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs, want none after a refused move", creator.count())
	}
	if len(state.Approvals) != 0 {
		t.Fatalf("approvals = %+v, want none", state.Approvals)
	}
	if !card.has("gate-refuse:d2") {
		t.Fatalf("markers = %v, want the refusal marker for d2", card.markers)
	}
}

// A bot cannot cross a gate by default: an empty approver list means any
// person with write access, not any sender.
func TestGateRefusesABotWithAnEmptyApproverList(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := gateInput()
	open := in.Columns["review"].Stage
	open.Approvers = nil
	in.Columns["review"] = Column{OptionID: "OPT_review", Stage: open}

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "intake", "review", "pm", "User"),
		gateEvent("d2", "review", "development", "dependabot[bot]", "Bot"),
	}, acts)

	if state.Gate == nil {
		t.Fatal("gate = nil, want a bot's move to leave the card parked")
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs, want none: a bot crossed a gate nobody opened for it", creator.count())
	}
	body := strings.Join(card.bodies(), "\n")
	if !strings.Contains(body, "bot account") {
		t.Fatalf("the refusal does not say why a bot was refused:\n%s", body)
	}
}

// The recommended exception: a bot the gate names crosses, and is recorded.
func TestGateAllowsAListedBot(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := gateInput()
	named := in.Columns["review"].Stage
	named.Approvers = []string{"dependabot[bot]"}
	in.Columns["review"] = Column{OptionID: "OPT_review", Stage: named}

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "intake", "review", "pm", "User"),
		gateEvent("d2", "review", "development", "dependabot[bot]", "Bot"),
	}, acts)

	if state.Gate != nil {
		t.Fatalf("gate = %+v, want the named bot's move to clear the park", *state.Gate)
	}
	if len(state.Approvals) != 1 || state.Approvals[0].ActorType != "Bot" {
		t.Fatalf("approvals = %+v, want the bot recorded as one", state.Approvals)
	}
	if creator.count() != 1 {
		t.Fatalf("started %d runs, want one", creator.count())
	}
	if got := creator.requests[0].ApprovedBy; got != "dependabot[bot]" {
		t.Fatalf("run approved_by = %q, want the bot", got)
	}
}

// An empty approver list means any person with write access, and a delivery
// that names nobody cannot prove one.
func TestGateRefusesAnAbsentActor(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := gateInput()
	open := in.Columns["review"].Stage
	open.Approvers = nil
	in.Columns["review"] = Column{OptionID: "OPT_review", Stage: open}

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "intake", "review", "pm", "User"),
		gateEvent("d2", "review", "development", "", ""),
	}, acts)

	if state.Gate == nil {
		t.Fatal("gate = nil, want the card parked while the sender is unknown")
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs, want none", creator.count())
	}
	if !card.has("gate-refuse:d2") {
		t.Fatalf("markers = %v, want a refusal that asks who moved it", card.markers)
	}
}

// A delivery the board reports as an arrival on the gate column records the
// move. The card stays parked on the same attempt and says nothing new, but the
// stage it reads is the board's answer: a refused move out can leave the card
// waiting at a column it does not claim to be in.
func TestADeliveryOntoTheGateColumnRecordsTheStage(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)

	state := runQueryCard(t, gateInput(), []CardEvent{
		gateEvent("d1", "intake", "review", "pm", "User"),
		gateEvent("d2", "review", "development", "mallory", "User"),
		gateEvent("d3", "development", "review", "pm", "User"),
	}, acts)

	if state.Stage != "review" {
		t.Fatalf("stage = %q, want the arrival recorded", state.Stage)
	}
	if state.Gate == nil || state.Gate.Column != "review" || state.Gate.Attempt != 1 {
		t.Fatalf("gate = %+v, want the same park on the same attempt", state.Gate)
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs, want none: an arrival is not an approval", creator.count())
	}
	if len(state.Approvals) != 0 {
		t.Fatalf("approvals = %+v, want none", state.Approvals)
	}
	// One park comment and one refusal: the arrival posts nothing new.
	if len(card.bodies()) != 2 {
		t.Fatalf("posted %d comments, want the park and the refusal", len(card.bodies()))
	}
}

// A move that does not start at the parked gate is refused: the card is waiting
// for the gate column to be left, not for any delivery to arrive.
func TestGateStaysParkedWhenTheBoardMovedOn(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)

	state := runQueryCard(t, gateInput(), []CardEvent{
		gateEvent("d1", "intake", "review", "pm", "User"),
		gateEvent("d2", "done", "development", "alice", "User"),
	}, acts)

	if state.Gate == nil {
		t.Fatal("gate = nil, want the card parked")
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs, want none from a move the gate never saw leave", creator.count())
	}
	if !card.has("gate-refuse:d2") {
		t.Fatalf("markers = %v, want the refusal", card.markers)
	}
}

// A refusal never moves the card back: a board write on an unverified decision
// is what the gate exists to prevent.
func TestARefusedGateMoveWritesNothingToTheBoard(t *testing.T) {
	card := newGateBoard()
	acts, _ := gateActivities(card)

	state := runQueryCard(t, gateInput(), []CardEvent{
		gateEvent("d1", "intake", "review", "pm", "User"),
		gateEvent("d2", "review", "development", "mallory", "User"),
	}, acts)

	if len(state.Approvals) != 0 || state.Gate == nil {
		t.Fatalf("approvals = %+v gate = %+v, want a refusal that records nothing", state.Approvals, state.Gate)
	}
	if state.Stage != "review" {
		t.Fatalf("stage = %q, want the card read as still at review", state.Stage)
	}
}

// An approval is recorded against the attempt it unlocked. A card parked on
// attempt 2 records attempt 2, and a later attempt does not inherit it.
func TestGateApprovalIsScopedToTheAttempt(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := gateInput()
	in.State = &CardState{
		ChildSettlement: 1,
		GatePatch:       1,
		ReworkPatch:     1,
		ClaimID:         "card-ws-7-PVTI_1",
		Stage:           "review",
		Attempt:         2,
		Gate:            &GateState{Column: "review", Attempt: 2, Since: time.Now().UTC()},
		Runs:            map[string]string{"blocked": "run-first", "development/2": "run-second"},
		Options:         map[string]string{"development": "option-development"},
	}

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "review", "blocked", "alice", "User"),
	}, acts)

	if len(state.Approvals) != 1 {
		t.Fatalf("approvals = %+v, want one", state.Approvals)
	}
	if got := state.Approvals[0].Attempt; got != 2 {
		t.Fatalf("approval attempt = %d, want the parked attempt 2", got)
	}
	if state.Attempt != 2 {
		t.Fatalf("attempt = %d, want the approval to leave the attempt alone", state.Attempt)
	}
	if creator.count() != 1 {
		t.Fatalf("started %d runs, want the blocked stage's run", creator.count())
	}
	if got := creator.requests[0].Attempt; got != 2 {
		t.Fatalf("run attempt = %d, want 2", got)
	}
	if got := creator.requests[0].ApprovedBy; got != "alice" {
		t.Fatalf("run approved_by = %q, want alice", got)
	}
}

// A card waiting too long reminds once. The reminder is a status line: the card
// stays parked and nothing starts.
func TestAParkedCardRemindsOnceAndNeverAdvances(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := gateInput()
	in.Squad.Limits.HumanTimeoutSeconds = 1

	state := runQueryCardUntil(t, in, []CardEvent{
		gateEvent("d1", "intake", "review", "pm", "User"),
	}, acts, 3*time.Second, 4*time.Second)

	if state.Gate == nil {
		t.Fatal("gate = nil, want the card still parked after its reminder")
	}
	if !state.Gate.Reminded {
		t.Fatal("reminded = false, want the one reminder recorded")
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs, want none: a reminder is not an approval", creator.count())
	}
	if !card.has("gate-remind:review/1") {
		t.Fatalf("markers = %v, want the reminder marker", card.markers)
	}
	reminders := 0
	for _, marker := range card.markers {
		if strings.HasPrefix(marker, "gate-remind:") {
			reminders++
		}
	}
	if reminders != 1 {
		t.Fatalf("posted %d reminders, want exactly one", reminders)
	}
}

// A squad that asks for no timeout waits quietly: no reminder, no timer.
func TestAGateWithNoTimeoutNeverReminds(t *testing.T) {
	card := newGateBoard()
	acts, _ := gateActivities(card)

	state := runQueryCardUntil(t, gateInput(), []CardEvent{
		gateEvent("d1", "intake", "review", "pm", "User"),
	}, acts, 3*time.Second, 4*time.Second)

	if state.Gate == nil || state.Gate.Reminded {
		t.Fatalf("gate = %+v, want a park with no reminder", state.Gate)
	}
	for _, marker := range card.markers {
		if strings.HasPrefix(marker, "gate-remind:") {
			t.Fatalf("posted %q, want no reminder without a timeout", marker)
		}
	}
}

// A card recorded before this slice is gated on its next delivery. It is sitting
// at a human column when the slice lands - the card the migration row was
// written for - and its next move out is checked against that stage's
// approvers: a person the gate does not name is refused and the card records
// the park. The version question is asked per delivery, so the deliveries the
// old history already holds keep the branch that history recorded (the next
// test and the replay of the pre-slice capture cover that half).
func TestAPreSliceCardIsGatedOnItsNextMoveOut(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := gateInput()
	in.State = preSliceState(t)
	in.State.Stage = "review"

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "review", "development", "mallory", "User"),
	}, acts)

	if state.Gate == nil || state.Gate.Column != "review" {
		t.Fatalf("gate = %+v, want the refusal recorded as a park at review", state.Gate)
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs, want none: the move out was not approved", creator.count())
	}
	if !card.has("gate-refuse:d1") {
		t.Fatalf("markers = %v, want the refusal", card.markers)
	}
	if len(state.Approvals) != 0 {
		t.Fatalf("approvals = %+v, want none", state.Approvals)
	}
}

// The same move by a listed approver is the approval, even though the card was
// recorded before the gate: the run the move starts names the approver.
func TestAPreSliceCardAcceptsAListedApproverOnItsNextMoveOut(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := gateInput()
	in.State = preSliceState(t)
	in.State.Stage = "review"

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "review", "development", "alice", "User"),
	}, acts)

	if len(state.Approvals) != 1 || state.Approvals[0].By != "alice" {
		t.Fatalf("approvals = %+v, want alice's", state.Approvals)
	}
	if state.Gate != nil {
		t.Fatalf("gate = %+v, want the approval to leave no park", state.Gate)
	}
	if creator.count() != 1 {
		t.Fatalf("started %d runs, want the development stage's", creator.count())
	}
	if got := creator.requests[0].ApprovedBy; got != "alice" {
		t.Fatalf("run approved_by = %q, want the approver", got)
	}
}

// A delivery into a human column arriving on a pre-slice card is a park like
// any other: the card records the gate, names the approvers once, and starts
// nothing.
func TestAPreSliceCardParksOnANewDeliveryIntoAHumanColumn(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := gateInput()
	in.State = preSliceState(t)
	in.State.Stage = "development"

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "development", "review", "pm", "User"),
	}, acts)

	if state.Gate == nil || state.Gate.Column != "review" {
		t.Fatalf("gate = %+v, want the card parked at review", state.Gate)
	}
	if state.Stage != "review" {
		t.Fatalf("stage = %q, want the column the card moved into", state.Stage)
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs, want none: a human stage parks the card", creator.count())
	}
	if !card.has("gate-park:review/1") {
		t.Fatalf("markers = %v, want the park comment", card.markers)
	}
}

// The other half of the migration: a delivery already in a history recorded
// before the gate existed keeps the branch that history recorded - the stage
// recorded, nothing posted, the move out an ordinary delivery. That is what
// makes replaying the pre-slice capture deterministic (it has a park delivery
// and a move out with no comment in it); TestAPreSliceHistoryReplaysUnderThisCode
// replays that capture itself.
func TestAHistoryRecordedBeforeTheGateKeepsItsOldBranch(t *testing.T) {
	previous := getVersion
	getVersion = func(_ workflow.Context, _ string, minSupported, _ workflow.Version) workflow.Version {
		return minSupported
	}
	t.Cleanup(func() { getVersion = previous })

	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := gateInput()
	in.State = preSliceState(t)
	in.State.Stage = "review"

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "review", "development", "mallory", "User"),
	}, acts)

	if state.Gate != nil {
		t.Fatalf("gate = %+v, want the recorded branch to record nothing", state.Gate)
	}
	if len(card.bodies()) != 0 {
		t.Fatalf("posted %d comments, want none: the recorded history has no comment to match", len(card.bodies()))
	}
	// The old branch starts the target stage's run, which is what its history
	// already holds.
	if creator.count() != 1 {
		t.Fatalf("started %d runs, want the one the old branch starts", creator.count())
	}
}

// A card recorded before the gate that reaches its next execution through a
// handoff is gated from the start of that execution: the carried state says so,
// and the gate judges the move out like any other.
func TestACardIsGatedFromItsNextExecution(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := gateInput()
	pre := preSliceState(t)
	pre.Stage = "review"
	carried := carryInput(in, *pre)
	if carried.State == nil || carried.State.GatePatch != 1 {
		t.Fatalf("carried state = %+v, want the gate recorded on the handoff", carried.State)
	}
	in = carried

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "review", "development", "mallory", "User"),
	}, acts)

	if state.Gate == nil || state.Gate.Column != "review" {
		t.Fatalf("gate = %+v, want the refused move recorded as a park", state.Gate)
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs, want none after the handoff", creator.count())
	}
	if !card.has("gate-refuse:d1") {
		t.Fatalf("markers = %v, want the refusal", card.markers)
	}
}

// A park delivery the hook dropped is not an excuse to skip the gate. The park
// record is evidence of what the card asked, not the condition for asking it:
// the card knows which of its columns is a human one, so a move that leaves one
// is judged even though no park was ever recorded.
func TestADroppedParkStillGatesTheMoveOut(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := gateInput()
	in.State = &CardState{
		ChildSettlement: 1,
		GatePatch:       1,
		ReworkPatch:     1,
		ClaimID:         "card-ws-7-PVTI_1",
		Stage:           "intake",
		Attempt:         1,
		Runs:            map[string]string{},
	}

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "review", "development", "mallory", "User"),
	}, acts)

	if state.Gate == nil || state.Gate.Column != "review" {
		t.Fatalf("gate = %+v, want the refused move recorded as a park at review", state.Gate)
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs, want none with no approval", creator.count())
	}
	if !card.has("gate-refuse:d1") {
		t.Fatalf("markers = %v, want the refusal", card.markers)
	}
	if len(state.Approvals) != 0 {
		t.Fatalf("approvals = %+v, want none", state.Approvals)
	}
}

// The same shape by a listed approver is an approval: the gate judges the move,
// not the park it never saw.
func TestADroppedParkStillAcceptsAListedApprover(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := gateInput()
	in.State = &CardState{
		ChildSettlement: 1,
		GatePatch:       1,
		ReworkPatch:     1,
		ClaimID:         "card-ws-7-PVTI_1",
		Stage:           "intake",
		Attempt:         1,
		Runs:            map[string]string{},
	}

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "review", "development", "alice", "User"),
	}, acts)

	if len(state.Approvals) != 1 || state.Approvals[0].By != "alice" {
		t.Fatalf("approvals = %+v, want alice's", state.Approvals)
	}
	if state.Gate != nil {
		t.Fatalf("gate = %+v, want the approval to leave no park", state.Gate)
	}
	if creator.count() != 1 {
		t.Fatalf("started %d runs, want the development stage's", creator.count())
	}
	if got := creator.requests[0].ApprovedBy; got != "alice" {
		t.Fatalf("run approved_by = %q, want the approver", got)
	}
}

// The platform only learns about a card from a delivery, so the first delivery
// it ever sees for a card may be one that leaves a human column. It is judged
// like any other: no park, no approval, no run.
func TestACardFirstSeenAtAHumanColumnIsGated(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)

	state := runQueryCard(t, gateInput(), []CardEvent{
		gateEvent("d1", "review", "development", "mallory", "User"),
	}, acts)

	if state.Gate == nil || state.Gate.Column != "review" {
		t.Fatalf("gate = %+v, want the first-seen move refused and parked", state.Gate)
	}
	if creator.count() != 0 {
		t.Fatalf("started %d runs, want none", creator.count())
	}
	if !card.has("gate-refuse:d1") {
		t.Fatalf("markers = %v, want the refusal", card.markers)
	}
}

// preSliceState is the state a card recorded before this slice carries: the
// payload in testdata/pre-slice-card-state.json, which is the card query output
// a slice-3 acceptance run recorded against the cluster. It has no gate, no
// attempt and no rework bit, because none of them existed when it was written.
// Reading it is the migration path: the fields absent are the answers, and the
// test drives the branch the payload selects instead of stubbing the version.
func preSliceState(t *testing.T) *CardState {
	t.Helper()
	blob, err := os.ReadFile(filepath.Join("testdata", "pre-slice-card-state.json"))
	if err != nil {
		t.Fatalf("read the recorded payload: %v", err)
	}
	var state CardState
	if err := json.Unmarshal(blob, &state); err != nil {
		t.Fatalf("decode the recorded payload: %v", err)
	}
	if state.Gate != nil || state.Attempt != 0 || state.ReworkPatch != 0 {
		t.Fatalf("payload = %+v, want one recorded before this slice", state)
	}
	return &state
}

func TestGateReviewerAssignmentIsAdvisoryAndCommentNamesIt(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	in := gateInput()
	review := in.Columns["review"].Stage
	review.Reviewers = factory.ReviewerSourceMembers
	review.Approvers = []string{"alice", "bob"}
	in.Columns["review"] = Column{OptionID: "OPT_review", Stage: review}
	in.Members = factory.MemberDirectory{Members: []factory.Member{
		{ID: "alice", DisplayName: "Alice", GitHubLogins: []string{"alice"}},
		{ID: "bob", DisplayName: "Bob", GitHubLogins: []string{"bob"}},
	}}

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "intake", "review", "pm", "User"),
		gateEvent("d2", "review", "development", "mallory", "User"),
		gateEvent("d3", "review", "development", "alice", "User"),
	}, acts)

	if len(state.Approvals) != 1 || state.Approvals[0].By != "alice" || creator.count() != 1 {
		t.Fatalf("approvals = %+v creator=%d, want only alice's approval to start", state.Approvals, creator.count())
	}
	body := strings.Join(card.bodies(), "\n")
	if !strings.Contains(body, "Assigned reviewer: @alice (members).") ||
		!strings.Contains(body, "The approver list above still decides every move out.") {
		t.Fatalf("park comment missing advisory reviewer line:\n%s", body)
	}
}

func TestGateEscalationIsSecondReminderAndNeverApproves(t *testing.T) {
	card := newGateBoard()
	acts, creator := gateActivities(card)
	decisions := &recordingDecisions{}
	acts.Decisions = decisions
	claims := &scriptedClaims{}
	acts.Claims = claims
	in := gateInput()
	in.Squad.Limits.HumanTimeoutSeconds = 1
	in.Squad.Limits.HumanEscalationSeconds = 2
	review := in.Columns["review"].Stage
	review.Escalation = []string{"ops"}
	in.Columns["review"] = Column{OptionID: "OPT_review", Stage: review}

	state := runQueryCardUntil(t, in, []CardEvent{
		gateEvent("d1", "intake", "review", "pm", "User"),
	}, acts, 4*time.Second, 5*time.Second)

	if state.Gate == nil || !state.Gate.Reminded || !state.Gate.Escalated {
		t.Fatalf("gate = %+v, want reminded and escalated", state.Gate)
	}
	if creator.count() != 0 || len(state.Approvals) != 0 {
		t.Fatalf("creator=%d approvals=%+v, escalation must not approve or start", creator.count(), state.Approvals)
	}
	if !card.has("gate-remind:review/1") || !card.has("gate-escalate:review/1") {
		t.Fatalf("markers = %v, want reminder and escalation", card.markers)
	}
	body := strings.Join(card.bodies(), "\n")
	if !strings.Contains(body, "Escalation contacts: ops.") {
		t.Fatalf("escalation comment lost contacts:\n%s", body)
	}
	found := false
	for _, id := range decisions.ids() {
		if id == "gate_escalated:review/1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("decisions = %v, want gate_escalated:review/1", decisions.ids())
	}
	if len(claims.verifyReqs) == 0 || claims.releaseCount() < 2 {
		t.Fatalf("claims verifies=%d releases=%d, want fenced timer comments with reacquire/release", len(claims.verifyReqs), claims.releaseCount())
	}
}

func TestOldGateHistoryKeepsOldParkComment(t *testing.T) {
	card := newGateBoard()
	acts, _ := gateActivities(card)
	in := gateInput()
	in.State = &CardState{
		ChildSettlement: 1, GatePatch: 1, ReworkPatch: 1, ClaimPatch: 1,
		GateEvidencePatch: 1, GateRoutingPatch: 0,
		Stage: "intake", Attempt: 1,
	}
	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "intake", "review", "pm", "User"),
	}, acts)
	if state.Gate == nil {
		t.Fatal("gate = nil")
	}
	body := strings.Join(card.bodies(), "\n")
	if strings.Contains(body, "Assigned reviewer") || strings.Contains(body, "Reviewer:") {
		t.Fatalf("pre-routing history got a new park comment:\n%s", body)
	}
	if !strings.Contains(body, `This card is waiting at the "review" stage for an approval.`) {
		t.Fatalf("old park comment changed:\n%s", body)
	}
}

type cardReaderGateBoard struct {
	*gateBoard
	repo string
}

func (b *cardReaderGateBoard) ReadCard(context.Context, board.ItemRef) (board.Card, error) {
	return board.Card{Repository: b.repo}, nil
}

type staticCodeowners struct{ text string }

func (s staticCodeowners) ReadCodeowners(context.Context, string, string) (string, error) {
	return s.text, nil
}

func TestResolveReviewerActivityResolvesCodeowners(t *testing.T) {
	adapter := &cardReaderGateBoard{gateBoard: newGateBoard(), repo: "octo/repo"}
	acts := &Activities{
		Boards:     boardFor(adapter),
		Codeowners: staticCodeowners{text: "*.go @alice\n/src/** @bob @ops\n"},
	}
	got, err := acts.ResolveReviewer(context.Background(), ReviewerRequest{
		Card:   CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"},
		Source: factory.ReviewerSourceCodeowners,
		Paths:  []string{"src/main.go"},
	})
	if err != nil {
		t.Fatalf("ResolveReviewer: %v", err)
	}
	if got.Login != "bob" || got.Source != factory.ReviewerSourceCodeowners || got.Reason != "" {
		t.Fatalf("assignment = %+v, want deterministic bob", got)
	}
	missed, err := acts.ResolveReviewer(context.Background(), ReviewerRequest{
		Card:   CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"},
		Source: factory.ReviewerSourceCodeowners,
		Paths:  []string{"README.md"},
	})
	if err != nil || missed.Login != "" || missed.Reason == "" {
		t.Fatalf("missed assignment = %+v err=%v", missed, err)
	}
}
