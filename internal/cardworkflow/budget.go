package cardworkflow

import (
	"time"

	"github.com/agentarchdev/agentarch/internal/leaderturn"
)

// Where one plan task stands. A child starts as a record with no card, gets a
// card, gets a run with a reservation, and ends when that run does.
const (
	// ChildPlanned is a task the plan names and the platform has not
	// materialized yet.
	ChildPlanned = "planned"
	// ChildCreated is a task with a card and no run yet.
	ChildCreated = "created"
	// ChildRunning is a task whose run holds a reservation from the card.
	ChildRunning = "running"
	// ChildSucceeded is a task whose run finished succeeded.
	ChildSucceeded = "succeeded"
	// ChildFailed is a task whose run finished any other terminal status.
	ChildFailed = "failed"
	// ChildBlocked is a task that will not start because a dependency ended
	// without succeeding.
	ChildBlocked = "blocked"
	// ChildReleased is a task whose reservation was returned because its run
	// could no longer be found. Its card stays on the board as the record.
	ChildReleased = "released"
)

// Budget constants for children.
const (
	// ChildBudgetDefaultUSD is what a task that declares no budget reserves.
	// A plan may name a budget per task; when it names none the run still
	// spends something, and a reservation of zero would let the card's total
	// grow past its cap one child at a time.
	ChildBudgetDefaultUSD = 0.10
	// ReclaimWindow is how long a reservation is held for a child whose run the
	// platform can no longer read. It is deliberately generous: reclaiming a
	// live child's capacity would let the card start work it cannot pay for,
	// while holding a dead child's reservation only delays new work. Thirty
	// minutes is longer than any run this slice starts in the demo and short
	// enough that a card recovers its capacity in the same working session.
	ReclaimWindow = 30 * time.Minute
	// MaxChildRecords bounds the child ledger. A plan carries at most
	// leaderturn.MaxPlanTasks tasks, so the ledger can hold every one.
	MaxChildRecords = leaderturn.MaxPlanTasks
)

// childPollInterval is how often a card with a live child checks its runs. It
// is the reclaim timer and the status timer in one: a card that starts nothing
// wakes up this often and does nothing. It is a variable so a test can slow the
// poll down and watch a whole reclaim window without the card handing off.
var childPollInterval = 15 * time.Second

// ChildRecord is one plan task as the card's ledger holds it. The card's
// comment is the plan; this is what the platform did about each task.
type ChildRecord struct {
	// Key is the plan task key, stable within the parent card.
	Key string `json:"key"`
	// Title and Role are what the task asked for, kept so a query reader does
	// not have to join against the plan.
	Title string `json:"title,omitempty"`
	Role  string `json:"role,omitempty"`
	// Status is one of the Child* constants.
	Status string `json:"status"`
	// Issue and URL name the child on the tracker.
	Issue string `json:"issue,omitempty"`
	URL   string `json:"url,omitempty"`
	// Item is the child's project item, which is its card.
	Item string `json:"item,omitempty"`
	// RunID is the child's run once one is started.
	RunID string `json:"run_id,omitempty"`
	// ReservedUSD is what the child holds from the parent's budget. It counts
	// against the cap until Released.
	ReservedUSD float64 `json:"reserved_usd,omitempty"`
	// ReservedAt is when the reservation was taken, which the reclaim window
	// measures from.
	ReservedAt time.Time `json:"reserved_at,omitempty"`
	// Released reports that the reservation no longer counts against the cap.
	Released bool `json:"released,omitempty"`
	// Note says why a status changed, in a sentence a person can read.
	Note string `json:"note,omitempty"`
	// UpdatedAt is when the record last changed.
	UpdatedAt time.Time `json:"updated_at"`
}

// terminal reports whether a child needs no further work from the card.
func (c ChildRecord) terminal() bool {
	switch c.Status {
	case ChildSucceeded, ChildFailed, ChildBlocked, ChildReleased:
		return true
	default:
		return false
	}
}

// countsCapacity reports whether the child holds a reservation against the
// card's budget and one of the squad's child slots. The reservation is the
// capacity: a child between its reservation and its run's start holds both.
func (c ChildRecord) countsCapacity() bool {
	return !c.Released && c.ReservedUSD > 0
}

// cardCap is the most a card may spend: its leader turns plus every child
// reservation. A declared workspace budget bounds it; without one the bound is
// the decision log's depth, because a card can run at most MaxTurns turns.
func cardCap(in Input) float64 {
	capUSD := in.Squad.Limits.BudgetUSD
	ceiling := float64(MaxTurns) * leaderturn.DefaultTurnBudgetUSD
	if capUSD <= 0 || capUSD > ceiling {
		capUSD = ceiling
	}
	return capUSD
}

// reservedUSD is what live children hold from the card's budget.
func reservedUSD(state CardState) float64 {
	total := 0.0
	for _, child := range state.Children {
		if child.Released {
			continue
		}
		total += child.ReservedUSD
	}
	return total
}

// remainingUSD is what the card can still commit: its cap minus what leader
// turns spent and what live children reserved.
func remainingUSD(state CardState, in Input) float64 {
	return cardCap(in) - state.LeaderSpendUSD - reservedUSD(state)
}

// childByKey returns the child record for a task key, or nil.
func childByKey(state CardState, key string) *ChildRecord {
	for i := range state.Children {
		if state.Children[i].Key == key {
			return &state.Children[i]
		}
	}
	return nil
}

// setChild updates one child record, creating it when it is new, and keeps the
// ledger bounded.
func setChild(state *CardState, key string, now time.Time, apply func(*ChildRecord)) ChildRecord {
	if child := childByKey(*state, key); child != nil {
		apply(child)
		child.UpdatedAt = now
		return *child
	}
	record := ChildRecord{Key: key, Status: ChildPlanned, UpdatedAt: now}
	apply(&record)
	record.UpdatedAt = now
	state.Children = append(state.Children, record)
	if len(state.Children) > MaxChildRecords {
		state.Children = trimChildren(state.Children, MaxChildRecords)
	}
	return record
}

// trimChildren bounds the ledger without dropping a reservation: a record that
// still holds capacity is kept, because losing it would lose the budget it
// holds. The ledger can therefore exceed the bound while every record in it is
// live, which is bounded by the squad's concurrency cap.
func trimChildren(children []ChildRecord, limit int) []ChildRecord {
	drop := len(children) - limit
	kept := make([]ChildRecord, 0, len(children))
	for _, child := range children {
		if drop > 0 && !child.countsCapacity() {
			drop--
			continue
		}
		kept = append(kept, child)
	}
	return kept
}

// reserve takes a reservation for a child from the card's remainder. It
// refuses when the remainder cannot cover the amount, so two live children can
// never commit more than the cap between them.
func reserve(state *CardState, key string, usd float64, in Input, now time.Time) (ChildRecord, bool) {
	if usd <= 0 {
		return ChildRecord{}, false
	}
	if remainingUSD(*state, in) < usd {
		return ChildRecord{}, false
	}
	return setChild(state, key, now, func(child *ChildRecord) {
		child.ReservedUSD = usd
		child.ReservedAt = now
		child.Released = false
	}), true
}

// release returns a child's reservation to the card and records why.
func release(state *CardState, key, status, note string, now time.Time) ChildRecord {
	return setChild(state, key, now, func(child *ChildRecord) {
		child.Status = status
		child.Released = true
		child.ReservedUSD = 0
		child.ReservedAt = time.Time{}
		child.Note = cutText(note, leaderturn.MaxReasonChars)
	})
}

// liveChildren counts the children holding capacity.
func liveChildren(state CardState) int {
	count := 0
	for _, child := range state.Children {
		if child.countsCapacity() {
			count++
		}
	}
	return count
}

// childCapacity is how many children may run at once: the squad's declared cap,
// clamped by the platform ceiling.
func childCapacity(in Input) int {
	maxChildren := leaderturn.EffectiveLimits(limits(in.Squad)).MaxChildren
	if maxChildren > MaxChildRecords {
		maxChildren = MaxChildRecords
	}
	return maxChildren
}

// reclaimDue reports whether a reservation is old enough to reclaim when its
// run cannot be read. The window is what keeps a transient read failure from
// releasing a reservation for a child that is still alive.
func reclaimDue(child ChildRecord, now time.Time) bool {
	if child.Released || child.RunID == "" || child.ReservedAt.IsZero() {
		return false
	}
	return !now.Before(child.ReservedAt.Add(ReclaimWindow))
}
