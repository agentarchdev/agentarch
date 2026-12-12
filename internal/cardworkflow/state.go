// Package cardworkflow owns one card for its whole life.
//
// The claim is the workflow itself: the workflow id is derived from the card,
// so a second event signals the running execution instead of starting a second
// one. The workflow decides what a column means, starts at most one run per
// stage, and mirrors what it did back to the card. It holds no credential and
// performs no side effect directly; activities do that.
package cardworkflow

import (
	"sort"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
)

// Signal names.
const (
	// SignalCardEvent delivers one verified board event.
	SignalCardEvent = "card-event"
	// QueryCard returns the card's state.
	QueryCard = "card"
)

// Event kinds. A kind says why the event exists; the stage machine only reads
// the column.
const (
	// EventColumnChanged is a person or automation moving the card.
	EventColumnChanged = "column_changed"
	// EventReconcile is a periodic read that repairs a missed delivery.
	EventReconcile = "reconcile"
)

// CardRef names one card and derives its claim.
type CardRef struct {
	Workspace string
	Project   string
	Item      string
}

// Key is the deterministic workflow id and the claim id. It contains only the
// three identifiers a card has, so the same card always maps to one claim.
func (c CardRef) Key() string {
	return "card-" + c.Workspace + "-" + c.Project + "-" + c.Item
}

// Column is one resolved column policy: the provider's option id, resolved on
// the first event, plus the stage the squad assigns to it. Storing the option
// id rather than the display name makes a rename harmless.
type Column struct {
	OptionID string
	Stage    factory.SquadStage
}

// Input starts a card workflow. The squad and its columns are pinned here, so
// a configuration publish during the card's life cannot change its policy.
type Input struct {
	Card          CardRef
	PolicyVersion string
	Squad         factory.Squad
	Columns       map[string]Column
	Generation    int
}

// CardEvent is one verified board event, already typed. A provider payload is
// decoded into this before it reaches the workflow.
type CardEvent struct {
	DeliveryID string    `json:"delivery_id"`
	Kind       string    `json:"kind"`
	From       string    `json:"from,omitempty"`
	To         string    `json:"to,omitempty"`
	Actor      string    `json:"actor,omitempty"`
	OccurredAt time.Time `json:"occurred_at"`
}

// CardState is the bounded ledger a turn reads and the query returns.
type CardState struct {
	Card          CardRef `json:"card"`
	Stage         string  `json:"stage,omitempty"`
	ClaimID       string  `json:"claim_id"`
	PolicyVersion string  `json:"policy_version,omitempty"`
	Generation    int     `json:"generation"`

	// Seen is a bounded list of recent delivery ids. It answers a duplicate
	// while the workflow is live; delivery.Recorder answers one that arrives
	// after it closed.
	Seen []string `json:"seen,omitempty"`
	// Runs maps a stage to the run it started, so a second event in one stage
	// never starts a second run.
	Runs map[string]string `json:"runs,omitempty"`
	// Options maps a column name to the provider's option id, pinned from the
	// board on the first event. It is filled once and never re-resolved, so a
	// rename on the board cannot slide an already-planned card.
	Options map[string]string `json:"options,omitempty"`
	// Notebook is bounded room for the leader's notes. Slice 1 never writes
	// to it; it exists so the shape does not change later.
	Notebook []string `json:"notebook,omitempty"`
}

// Caps on the state a workflow carries. Every growing field has one, because
// the state is what a handoff carries forward.
const (
	// MaxSeenDeliveries bounds the recent-delivery list.
	MaxSeenDeliveries = 32
	// MaxNotebookEntries bounds the leader's notes.
	MaxNotebookEntries = 32
)

func newState(in Input) CardState {
	return CardState{
		Card:          in.Card,
		ClaimID:       in.Card.Key(),
		PolicyVersion: in.PolicyVersion,
		Generation:    in.Generation,
		Runs:          make(map[string]string, len(in.Columns)),
		Options:       make(map[string]string, len(in.Columns)),
	}
}

// columns returns the sorted column names the squad configured.
func columns(in Input) []string {
	names := make([]string, 0, len(in.Columns))
	for name := range in.Columns {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// pinned reports whether every configured column already has an option id.
func pinned(state CardState, in Input) bool {
	for name := range in.Columns {
		if state.Options[name] == "" {
			return false
		}
	}
	return true
}

// pin records the option ids resolved on the board.
func pin(state *CardState, resolved map[string]string) {
	if state.Options == nil {
		state.Options = make(map[string]string, len(resolved))
	}
	for name, id := range resolved {
		state.Options[name] = id
	}
}

// seen reports whether the delivery id is in the recent list.
func seen(state CardState, deliveryID string) bool {
	for _, id := range state.Seen {
		if id == deliveryID {
			return true
		}
	}
	return false
}

// remember appends a delivery id and drops the oldest beyond the cap.
func remember(state *CardState, deliveryID string) {
	state.Seen = append(state.Seen, deliveryID)
	if len(state.Seen) > MaxSeenDeliveries {
		state.Seen = append([]string(nil), state.Seen[len(state.Seen)-MaxSeenDeliveries:]...)
	}
}

// memberAgent resolves a roster role to its agent name.
func memberAgent(squad factory.Squad, role string) (string, bool) {
	for _, member := range squad.Members {
		if member.Role == role {
			return member.Agent, true
		}
	}
	return "", false
}
