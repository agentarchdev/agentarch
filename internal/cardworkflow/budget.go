package cardworkflow

import (
	"fmt"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// Where one plan task stands. A child starts as a record with no card, gets a
// card, gets a run with a reservation, and ends when that run does. A refusal
// is not an ending: it is a record that waits for the next poll.
const (
	// ChildPlanned is a task the plan names and the platform has not acted on.
	ChildPlanned = "planned"
	// ChildWaiting is a task the card could not start yet: no capacity, no
	// budget, or a start that failed. It is retried on the poll timer, and
	// stops being retried when its attempts run out.
	ChildWaiting = "waiting"
	// ChildCreated is a task with a card and no run yet.
	ChildCreated = "created"
	// ChildRunning is a task whose run holds a commitment from the card.
	ChildRunning = "running"
	// ChildSucceeded is a task whose run finished succeeded. Its budget is
	// charged to the card.
	ChildSucceeded = "succeeded"
	// ChildFailed is a task whose run finished any other terminal status. Its
	// budget is charged to the card.
	ChildFailed = "failed"
	// ChildBlocked is a task that will not start: a dependency ended without
	// succeeding, no squad member plays its role, the card has no budget and
	// nothing left to finish, or its attempts ran out.
	ChildBlocked = "blocked"
	// ChildReleased is a task whose run the platform could not read past the
	// run's own deadline. Its reservation is charged, because the card cannot
	// prove the run spent nothing.
	ChildReleased = "released"
)

// Budget constants for children.
const (
	// ChildBudgetDefaultUSD is what a task that declares no budget commits.
	// A plan may name a budget per task; when it names none the run still
	// spends something, and a commitment of zero would let the card's total
	// grow past its cap one child at a time. It is the same number the plan
	// validator sums, so a plan is judged on what it will cost.
	ChildBudgetDefaultUSD = leaderturn.TaskBudgetDefaultUSD

	// MaxChildStartAttempts bounds how many times one task may fail to start
	// before the card stops trying and reports it. A transient board failure
	// and a workspace that refuses a second coding run are both retried here;
	// the cap is what keeps a permanently broken task from polling forever.
	MaxChildStartAttempts = 3

	// runStartupAllowance is added to a run's own execution window to get the
	// moment the run must be over by. A run is created with a timeout and its
	// key expires with the same lifetime, so past start + window + allowance
	// the run cannot still be working. It covers pod scheduling and a slow
	// image pull, and is deliberately larger than any startup timeout a
	// deployment configures.
	runStartupAllowance = 15 * time.Minute
	// reclaimGrace is how long a reservation is held past the run's deadline
	// when the platform cannot read the run. A projection blip is not a dead
	// child; only a run that must have ended is reclaimed.
	reclaimGrace = 10 * time.Minute

	// MaxChildRecords bounds the child ledger. A plan carries at most
	// leaderturn.MaxPlanTasks tasks, so the ledger can hold every one.
	MaxChildRecords = leaderturn.MaxPlanTasks
)

// childPollInterval is how often a card with live or waiting children checks
// them. It is the status timer, the retry timer and the reclaim timer in one: a
// card that starts nothing wakes up this often and does nothing. It is a
// variable so a test can slow the poll down and watch a whole reclaim window
// without the card handing off.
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
	// Issue and URL name the child on the tracker. They are recorded as soon
	// as the issue exists, so a retry adopts it by id instead of searching.
	Issue string `json:"issue,omitempty"`
	URL   string `json:"url,omitempty"`
	// Item is the child's project item, which is its card. It is recorded as
	// soon as the item exists, before the parent is linked.
	Item string `json:"item,omitempty"`
	// RunID is the child's run once one is started.
	RunID string `json:"run_id,omitempty"`
	// ReservedUSD is what the child holds from the card's budget right now.
	ReservedUSD float64 `json:"reserved_usd,omitempty"`
	// ReservedAt is when the reservation was taken.
	ReservedAt time.Time `json:"reserved_at,omitempty"`
	// Deadline is when the run must be over: its start, its execution window
	// and a startup allowance. A reservation is reclaimed only after it.
	Deadline time.Time `json:"deadline,omitempty"`
	// SpentUSD is what the child is charged once it ends: its run's budget,
	// which is the run's key limit and so an upper bound on what it spent. It
	// keeps counting against the card's cap for the card's whole life.
	SpentUSD float64 `json:"spent_usd,omitempty"`
	// Released reports that the reservation no longer counts against the cap.
	Released bool `json:"released,omitempty"`
	// Attempts counts starts that failed or were refused for a reason a retry
	// could fix. A task stopped by its dependency or by a permanent error is
	// blocked without spending an attempt.
	Attempts int `json:"attempts,omitempty"`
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

// waits reports whether the card still has work it can advance on a timer.
func (c ChildRecord) waits() bool {
	return c.Status == ChildWaiting
}

// cardCap is the most a card may spend: its leader turns plus every child's
// committed budget, live or finished. A declared workspace budget bounds it;
// without one the bound is the decision log's depth, because a card can run at
// most MaxTurns turns.
func cardCap(in Input) float64 {
	capUSD := in.Squad.Limits.BudgetUSD
	ceiling := float64(MaxTurns) * leaderturn.DefaultTurnBudgetUSD
	if capUSD <= 0 || capUSD > ceiling {
		capUSD = ceiling
	}
	return capUSD
}

// reservedUSD is what live children hold from the card's budget right now.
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

// chargedUSD is what finished children have committed to the card. A finished
// child is charged its run's budget even when it died early, because the key
// that bounds the run was minted for that budget and the card cannot prove the
// run spent less. Charging less than the reservation would let a second child
// spend what the first already had.
func chargedUSD(state CardState) float64 {
	total := 0.0
	for _, child := range state.Children {
		total += child.SpentUSD
	}
	return total
}

// committedUSD is everything the card has committed: live reservations plus
// what finished children were charged. The cap bounds this, so a card whose
// children run one after another cannot spend the cap once per child.
func committedUSD(state CardState) float64 {
	return reservedUSD(state) + chargedUSD(state)
}

// remainingUSD is what the card can still commit: its cap minus leader spend
// and everything children committed.
func remainingUSD(state CardState, in Input) float64 {
	return cardCap(in) - state.LeaderSpendUSD - committedUSD(state)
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
		state.Children = trimChildren(state.Children, MaxChildRecords, state.Plan)
	}
	return record
}

// trimChildren bounds the ledger without losing anything the card still needs:
// a record holding capacity stays, a record the current plan can still ask
// about (a dependency of a task that has not finished) stays, and a **charged**
// record always stays. The last rule is the cap: a charged record's SpentUSD is
// money the card already committed, and dropping it would hand that budget back
// to a later plan. Older released records that were never charged go first. The
// ledger can therefore exceed the bound while every record in it is needed,
// which the plan's own cap of leaderturn.MaxPlanTasks and the charge rule bound.
func trimChildren(children []ChildRecord, limit int, plan *leaderturn.Plan) []ChildRecord {
	drop := len(children) - limit
	if drop <= 0 {
		return children
	}
	keep := make(map[string]bool, len(children))
	if plan != nil {
		for _, task := range plan.Tasks {
			keep[task.Key] = true
			for _, dependency := range task.DependsOn {
				keep[dependency] = true
			}
		}
	}
	kept := make([]ChildRecord, 0, len(children))
	for _, child := range children {
		charged := child.SpentUSD > 0
		if drop > 0 && !charged && !child.countsCapacity() && !keep[child.Key] {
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

// charge ends a child and keeps its budget counted: the reservation becomes
// spend that the card never gets back. spentUSD is what the child is charged,
// which is never less than what its run could have spent.
func charge(state *CardState, key, status, note string, spentUSD float64, now time.Time) ChildRecord {
	return setChild(state, key, now, func(child *ChildRecord) {
		child.Status = status
		child.Released = true
		child.ReservedUSD = 0
		child.SpentUSD += spentUSD
		child.ReservedAt = time.Time{}
		child.Deadline = time.Time{}
		child.Note = cutText(note, leaderturn.MaxReasonChars)
	})
}

// release returns a reservation the card never used: a child that has no run
// yet, or whose run never started. It charges nothing, because no key was
// minted and nothing could have been spent.
func release(state *CardState, key, status, note string, now time.Time) ChildRecord {
	return setChild(state, key, now, func(child *ChildRecord) {
		child.Status = status
		child.Released = true
		child.ReservedUSD = 0
		child.ReservedAt = time.Time{}
		child.Deadline = time.Time{}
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

// reclaimCeiling is the longest time after a reservation that its budget may
// stay committed without a recorded deadline. It is the same computation the
// key itself is minted with, given the worst case a workspace allows: its own
// execution-window ceiling, the longest approval wait a policy may declare, and
// the startup allowance. Past it the key would have expired, so no run started
// under that reservation can still be spending.
//
// A run the platform reports uses the key's own lifespan instead; this is the
// bound for a record that predates stored deadlines or could not be read.
func reclaimCeiling(in Input) time.Duration {
	seconds := in.MaxRunSeconds
	if seconds <= 0 {
		seconds = factory.DefaultPolicyMaxTimeoutSeconds
	}
	return runs.KeyLifetimeWithApproval(
		runStartupAllowance,
		time.Duration(seconds)*time.Second,
		time.Duration(factory.MaxApprovalTimeoutSeconds)*time.Second,
	)
}

// reclaimHorizon is the moment after which a reservation may be reclaimed: the
// record's own deadline when it has one, and the ceiling measured from the
// reservation when it does not. Every record therefore has a bound, so the card
// never holds a child forever on an unreadable run.
func reclaimHorizon(child ChildRecord, in Input) time.Time {
	if !child.Deadline.IsZero() {
		return child.Deadline
	}
	base := child.ReservedAt
	if base.IsZero() {
		base = child.UpdatedAt
	}
	return base.Add(reclaimCeiling(in))
}

// reclaimDue reports whether a reservation may be reclaimed because its run
// cannot be read or is gone. The answer is no until the run must have ended,
// plus a grace period for a projection blip: a run may still be live and spend,
// and reclaiming early would let a second child commit that money.
func reclaimDue(child ChildRecord, in Input, now time.Time) bool {
	if child.Released || child.RunID == "" || child.ReservedUSD == 0 {
		return false
	}
	return !now.Before(reclaimHorizon(child, in).Add(reclaimGrace))
}

// reclaimDueDeadline is the pre-patch rule: a reservation may be reclaimed only
// from a deadline the card already held. It exists so a card recorded before
// the patch resolves exactly as it did.
func reclaimDueDeadline(child ChildRecord, now time.Time) bool {
	if child.Released || child.RunID == "" || child.ReservedUSD == 0 || child.Deadline.IsZero() {
		return false
	}
	return !now.Before(child.Deadline.Add(reclaimGrace))
}

// reclaimNote is what a reclaimed child carries: which task, which run, why the
// card stopped holding the slot, and where the money went.
func reclaimNote(child ChildRecord, why string, in Input) string {
	return fmt.Sprintf(
		"reclaimed $%.2f for task %q: run %s is provably over (%s; no run outlives the %s window plus the start allowance), "+
			"so the reservation no longer holds a slot. The budget stays charged.",
		child.ReservedUSD, child.Key, child.RunID, why, reclaimCeiling(in),
	)
}
