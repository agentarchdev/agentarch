package cardworkflow

import (
	"errors"
	"fmt"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// childrenStage walks the card's plan: it settles the children it started,
// then starts what the plan, the capacity and the budget allow.
//
// It runs after a leader turn that applied a plan and on the poll timer while a
// child is live or waiting. Nothing here can fail the card: a board that cannot
// create issues, a budget that is spent and a run that cannot be read are all
// recorded on the child, and the card keeps its plan.
func childrenStage(ctx workflow.Context, state *CardState, in Input, patches cardPatches) error {
	if state.Plan == nil || len(state.Plan.Tasks) == 0 {
		return nil
	}
	now := workflow.Now(ctx)
	if err := settleChildren(ctx, state, in, now, patches.childSettlement); err != nil {
		return err
	}
	return startReadyChildren(ctx, state, in, now, patches.childStart)
}

// settleChildren dispatches to the branch this card's history takes. The
// settlement rules changed twice: a card recorded before the patch keeps the
// rules it was recorded with, because a replayed execution must resolve the
// same way it did the first time.
func settleChildren(ctx workflow.Context, state *CardState, in Input, now time.Time, patched bool) error {
	if !patched {
		return settleChildrenLegacy(ctx, state, in, now)
	}
	return settleChildrenBounded(ctx, state, in, now)
}

// settleChildrenBounded reads each live child's run and ends the child when the
// run is terminal. A run the platform cannot read is not a dead child: it is
// reclaimed only once the run must have ended, by its own deadline or by the
// ceiling its workspace policy allows. Every record therefore has a bound, and
// while a hold is outstanding the note says which run it waits on and when it
// is reclaimed.
func settleChildrenBounded(ctx workflow.Context, state *CardState, in Input, now time.Time) error {
	// Iterate the ledger, not the plan: a later plan replaces the plan, and a
	// child started under the earlier one still holds a reservation.
	for i := range state.Children {
		child := &state.Children[i]
		if child.Released || child.Status != ChildRunning {
			continue
		}
		if child.RunID == "" {
			// Marked running with no run at all: no key was minted, so nothing
			// could have been spent. Saying so is better than skipping it and
			// leaving the reservation to hold a slot for the card's life.
			release(state, child.Key, ChildReleased, fmt.Sprintf(
				"released $%.2f for task %q: it was marked running but no run was ever recorded, so nothing could have spent it",
				child.ReservedUSD, child.Key), now)
			continue
		}
		held := child.ReservedUSD
		status, err := childRunStatus(ctx, child.RunID, state.ClaimID, child.Key)
		switch {
		case err != nil:
			settleUnreadable(state, child, in, now, held, "its run could not be read: "+err.Error())
		case !status.Found:
			settleUnreadable(state, child, in, now, held, "the platform has no record of the run")
		case status.Terminal:
			if status.Status == succeededStatus() {
				charge(state, child.Key, ChildSucceeded, "the child's run succeeded", held, now)
				continue
			}
			charge(state, child.Key, ChildFailed, "the child's run ended "+status.Status, held, now)
		default:
			// The run is still working. A record without a deadline learns it
			// from the run itself, so a later reclaim has the run's own window.
			if child.Deadline.IsZero() && status.WindowSeconds > 0 {
				setChild(state, child.Key, now, func(record *ChildRecord) {
					record.Deadline = record.ReservedAt.Add(
						time.Duration(status.WindowSeconds)*time.Second + runStartupAllowance)
				})
			}
			waiting := status.Status == string(runs.StatusWaitingForApproval)
			if waiting && reclaimDue(*child, in, now) {
				// The gate was never answered and the key has expired. A run is
				// approved before its pod exists, so a run that only ever
				// waited cannot have spent: the reservation goes back.
				release(state, child.Key, ChildReleased, approvalLapsedNote(*child, in), now)
				continue
			}
			setChild(state, child.Key, now, func(record *ChildRecord) {
				if waiting {
					record.Note = approvalHoldNote(*record, in)
					return
				}
				record.Note = liveHoldNote(*record, in)
			})
		}
	}
	return nil
}

// liveHoldNote is what a person sees while a child's run is still working: the
// run, the money it holds, and when the hold ends.
func liveHoldNote(child ChildRecord, in Input) string {
	return cutText(fmt.Sprintf(
		"waiting on run %s: its reservation of $%.2f is held until %s (the longest the run can still be alive), and reclaimed after that if the run never answers",
		child.RunID, child.ReservedUSD, reclaimHorizon(child, in).UTC().Format(time.RFC3339)),
		leaderturn.MaxReasonChars)
}

// approvalHoldNote is what a person sees while a child's run waits for a gate.
// The key was minted before the wait, so the reservation covers it, and the
// run's own approval timeout ends it: a run whose wait times out ends without a
// spend. The hold runs to the key's expiry, not to the execution window, so a
// reclaim cannot fire while an approval is still possible.
func approvalHoldNote(child ChildRecord, in Input) string {
	return cutText(fmt.Sprintf(
		"run %s is waiting for an approval: its reservation of $%.2f is held until the gate answers or the run's approval window ends the run without a spend, and it is reclaimed at %s, when that window and the run's own have both expired",
		child.RunID, child.ReservedUSD, reclaimHorizon(child, in).UTC().Format(time.RFC3339)),
		leaderturn.MaxReasonChars)
}

// approvalLapsedNote is what a person sees when an approval gate never answered
// and the run's key expired: the wait ended the run, and nothing was charged.
func approvalLapsedNote(child ChildRecord, in Input) string {
	return cutText(fmt.Sprintf(
		"released $%.2f for run %s: it was still waiting for an approval when its window ended at %s, and a run is approved before its pod exists, so nothing could have been spent",
		child.ReservedUSD, child.RunID, reclaimHorizon(child, in).UTC().Format(time.RFC3339)),
		leaderturn.MaxReasonChars)
}

// settleUnreadable reclaims a reservation past its horizon and says what a
// person sees before then.
func settleUnreadable(state *CardState, child *ChildRecord, in Input, now time.Time, held float64, why string) {
	if reclaimDue(*child, in, now) {
		charge(state, child.Key, ChildReleased, reclaimNote(*child, why, in), held, now)
		return
	}
	setChild(state, child.Key, now, func(record *ChildRecord) {
		record.Note = cutText(fmt.Sprintf(
			"waiting on run %s: %s. Its reservation of $%.2f is held until %s and is reclaimed after that; nothing is released while the run could still be alive",
			record.RunID, why, record.ReservedUSD, reclaimHorizon(*record, in).UTC().Format(time.RFC3339)),
			leaderturn.MaxReasonChars)
	})
}

// settleChildrenLegacy is the settlement a card recorded before the patch
// takes. It reclaims only from a deadline the card already had: a record with
// no window is held, because that branch could not prove the run had ended.
func settleChildrenLegacy(ctx workflow.Context, state *CardState, in Input, now time.Time) error {
	for i := range state.Children {
		child := &state.Children[i]
		if child.Released || child.Status != ChildRunning || child.RunID == "" {
			continue
		}
		held := child.ReservedUSD
		status, err := childRunStatus(ctx, child.RunID, state.ClaimID, child.Key)
		switch {
		case err != nil:
			if child.Deadline.IsZero() {
				holdUnboundedLegacy(state, child.Key, err.Error(), now)
				continue
			}
			if reclaimDueDeadline(*child, now) {
				charge(state, child.Key, ChildReleased,
					"the child's run could not be read past its deadline; its budget stays charged: "+err.Error(),
					held, now)
			}
		case !status.Found:
			if child.Deadline.IsZero() {
				holdUnboundedLegacy(state, child.Key, "the platform has no record of the run", now)
				continue
			}
			if reclaimDueDeadline(*child, now) {
				charge(state, child.Key, ChildReleased,
					"the child's run is gone and its deadline passed; its budget stays charged",
					held, now)
			}
		case status.Terminal:
			if status.Status == succeededStatus() {
				charge(state, child.Key, ChildSucceeded, "the child's run succeeded", held, now)
				continue
			}
			charge(state, child.Key, ChildFailed, "the child's run ended "+status.Status, held, now)
		default:
			if child.Deadline.IsZero() && status.WindowSeconds > 0 {
				setChild(state, child.Key, now, func(record *ChildRecord) {
					record.Deadline = record.ReservedAt.Add(
						time.Duration(status.WindowSeconds)*time.Second + runStartupAllowance)
				})
			}
		}
	}
	return nil
}

// holdUnboundedLegacy records a reservation the pre-patch branch cannot settle
// and will not release.
func holdUnboundedLegacy(state *CardState, key, reason string, now time.Time) {
	setChild(state, key, now, func(child *ChildRecord) {
		child.Note = cutText(fmt.Sprintf(
			"this child has no recorded run window and its run cannot be read (%s); its budget of $%.2f stays committed until a person settles it",
			reason, child.ReservedUSD), leaderturn.MaxReasonChars)
	})
}

// startReadyChildren materializes and starts every task whose dependencies have
// succeeded, while the squad's concurrency cap and the card's budget allow. A
// task it cannot start waits for the next poll; a task it can never start is
// blocked with a sentence a person can act on.
func startReadyChildren(ctx workflow.Context, state *CardState, in Input, now time.Time, patched bool) error {
	capacity := childCapacity(in)
	for _, task := range state.Plan.Tasks {
		child := childByKey(*state, task.Key)
		if child != nil && (child.terminal() || child.Status == ChildRunning) {
			continue
		}
		switch ready(state, task) {
		case taskBlocked:
			blockChild(state, task.Key, now, "a task it depends on did not succeed")
			continue
		case taskWaiting:
			continue
		}
		if liveChildren(*state) >= capacity {
			// Nothing can start until a running child ends; the timer comes
			// back to this task when one does.
			waitForChild(state, task.Key, now, fmt.Sprintf(
				"waiting for a free child slot: %d of %d children are running", liveChildren(*state), capacity))
			return nil
		}
		amount := reserveAmount(task)
		if remaining := remainingUSD(*state, in); remaining < amount {
			if liveChildren(*state) == 0 {
				// Nothing is left to finish, so waiting would never end. The
				// card keeps its plan and says what it could not afford.
				blockChild(state, task.Key, now, fmt.Sprintf(
					"the card has $%.2f left and this task needs $%.2f; children already charged the rest of the $%.2f cap",
					remaining, amount, cardCap(in)))
			} else {
				waitForChild(state, task.Key, now, fmt.Sprintf(
					"waiting for budget: $%.2f left, $%.2f needed, %d children still hold the rest",
					remaining, amount, liveChildren(*state)))
			}
			return nil
		}
		if err := startChild(ctx, state, in, task, amount, now, patched); err != nil {
			return err
		}
	}
	return nil
}

// startChild takes a reservation, materializes the task's card, and starts its
// run. Each step records what it produced before the next one runs, so a retry
// adopts the card instead of searching for it. A start that fails for a reason
// a retry can fix leaves the task waiting; one that keeps failing is blocked.
func startChild(
	ctx workflow.Context, state *CardState, in Input, task leaderturn.Task,
	amount float64, now time.Time, patchedStart bool,
) error {
	agent, ok := memberAgent(in.Squad, task.Role)
	if !ok {
		blockChild(state, task.Key, now, "no squad member plays role "+task.Role)
		return nil
	}

	record := childByKey(*state, task.Key)
	if record == nil || record.Released || record.ReservedUSD == 0 {
		// The reservation comes before the card: a task the card cannot pay
		// for leaves nothing behind on the tracker.
		if _, reserved := reserve(state, task.Key, amount, in, now); !reserved {
			waitForChild(state, task.Key, now, "waiting for the card's budget")
			return nil
		}
	}

	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumAttempts:    activityRetries,
		},
	})

	record = childByKey(*state, task.Key)
	var materialized MaterializeTaskResult
	err := workflow.ExecuteActivity(actx, (*Activities).MaterializeTask, MaterializeTaskRequest{
		Card:       in.Card,
		ClaimID:    state.ClaimID,
		Task:       task,
		KnownIssue: board.IssueRef{ID: record.Issue, URL: record.URL},
	}).Get(actx, &materialized)
	if err != nil {
		failStart(state, task.Key, "the child card", err, now)
		return nil
	}
	switch materialized.Outcome {
	case MaterializedNoBoard, MaterializedNoWriter:
		release(state, task.Key, ChildBlocked, materialized.Detail, now)
		// No further task can be materialized either, so the walk stops here.
		return nil
	}
	setChild(state, task.Key, now, func(record *ChildRecord) {
		record.Title = task.Title
		record.Role = task.Role
		record.Issue = materialized.Issue
		record.URL = materialized.URL
		record.Status = ChildCreated
		record.Note = materialized.Detail
	})

	var attached AttachChildResult
	err = workflow.ExecuteActivity(actx, (*Activities).AttachChild, AttachChildRequest{
		Card:    in.Card,
		ClaimID: state.ClaimID,
		TaskKey: task.Key,
		Issue:   board.IssueRef{ID: materialized.Issue, URL: materialized.URL},
		// A known item is either recorded by an earlier attempt or found on
		// the parent's project by the marker search. Either way the issue must
		// not be added again, and with no item the activity searches the
		// marker before it adds.
		KnownItem: firstNonEmpty(record.Item, materialized.Item),
		Marker:    ChildMarker(state.ClaimID, task.Key),
	}).Get(actx, &attached)
	if err != nil {
		failStart(state, task.Key, "the child's project item", err, now)
		return nil
	}
	// The item is recorded before the link, so a link that fails cannot lose
	// it: the retry adopts this item and never adds the issue again.
	setChild(state, task.Key, now, func(record *ChildRecord) {
		record.Item = attached.Item
		record.Note = attached.Detail
	})

	// The link is its own step so its failure leaves the item recorded.
	var linkNote string
	err = workflow.ExecuteActivity(actx, (*Activities).LinkChild, LinkChildRequest{
		Card:    in.Card,
		ClaimID: state.ClaimID,
		TaskKey: task.Key,
		Issue:   board.IssueRef{ID: materialized.Issue, URL: materialized.URL},
	}).Get(actx, &linkNote)
	if err != nil {
		failStart(state, task.Key, "the child's link under the parent card", err, now)
		return nil
	}
	setChild(state, task.Key, now, func(record *ChildRecord) {
		record.Note = linkNote
	})

	var outcome StartRunOutcome
	err = workflow.ExecuteActivity(actx, (*Activities).StartRun, StartRunRequest{
		Card:      childCard(in.Card, attached.Item),
		Stage:     childStage(task, state.Stage, in),
		Role:      task.Role,
		Agent:     agent,
		ClaimID:   state.ClaimID,
		Parent:    state.ClaimID,
		TaskKey:   task.Key,
		BudgetUSD: amount,
	}).Get(actx, &outcome)
	if err != nil {
		// Nothing is known: not a refusal, not a fact about what exists. The
		// reservation stays with the card while it retries, because releasing
		// it could let a second child commit money a run is still spending.
		if patchedStart {
			holdUnknownStart(state, task.Key, err, now)
			return nil
		}
		// Pre-patch: the failure carried its classification on the error, and a
		// replayed execution holds exactly that payload. Reading it keeps the
		// card resolving the way it did when the history was recorded.
		if details, ok := legacyStartFailureOf(err); ok && details.MayExist {
			setChild(state, task.Key, now, func(record *ChildRecord) {
				record.RunID = details.RunID
				record.Status = ChildRunning
				record.Deadline = now.Add(reclaimCeiling(in))
				record.Note = cutText(
					"the start failed after a run may have been created, so its budget stays committed until that run is settled: "+
						details.Reason, leaderturn.MaxReasonChars)
			})
			return nil
		}
		failStart(state, task.Key, "the child's run", err, now)
		return nil
	}

	if patchedStart {
		// The platform said what exists, so the card does not guess. A run is
		// recorded and settled later; a refusal or a failure with no run hands
		// the reservation back through the bounded retry path.
		switch outcome.State {
		case StartCreated:
			setChild(state, task.Key, now, func(record *ChildRecord) {
				record.RunID = outcome.RunID
				record.Status = ChildRunning
				record.Deadline = now.Add(outcome.Lifetime())
				record.Note = runStartedNote(outcome, now)
			})
			return nil
		case StartKeptRun:
			// A run was written and kept: no workflow may own it, but its key
			// exists and can spend, so the card bounds the hold by the same
			// ceiling and lets settlement end it.
			setChild(state, task.Key, now, func(record *ChildRecord) {
				record.RunID = outcome.RunID
				record.Status = ChildRunning
				record.Deadline = now.Add(reclaimCeiling(in))
				record.Note = cutText(
					"the start failed after the platform kept run "+outcome.RunID+
						"; its reservation is held until that run is settled: "+outcome.Reason,
					leaderturn.MaxReasonChars)
			})
			return nil
		case StartRefused, StartFailedNoRun:
			failStart(state, task.Key, "the child's run", errors.New(outcome.Reason), now)
			return nil
		default:
			// An answer this build does not know (a replayed result from an
			// older worker, for instance): treat it as unknown rather than
			// releasing money on a guess.
			holdUnknownStart(state, task.Key, fmt.Errorf("the start answered %q", outcome.State), now)
			return nil
		}
	}

	// The pre-patch branch reads the run id it always did.
	if outcome.RunID == "" {
		failStart(state, task.Key, "the child's run", errors.New(outcome.Reason), now)
		return nil
	}
	setChild(state, task.Key, now, func(record *ChildRecord) {
		record.RunID = outcome.RunID
		record.Status = ChildRunning
		record.Deadline = now.Add(outcome.Lifetime())
		record.Note = runStartedNote(outcome, now)
	})
	return nil
}

// runStartedNote is what a person sees while a child run holds a reservation:
// which run, and until when the hold is bounded.
func runStartedNote(outcome StartRunOutcome, now time.Time) string {
	return cutText(fmt.Sprintf(
		"run %s started; its reservation is held until %s, when the run's key expires and it can no longer spend",
		outcome.RunID, now.Add(outcome.Lifetime()).UTC().Format(time.RFC3339)),
		leaderturn.MaxReasonChars)
}

// holdUnknownStart keeps a reservation while the card retries a start that told
// it nothing. Releasing is the last resort: until the attempts run out a run
// may exist, and the money it could spend must stay committed.
func holdUnknownStart(state *CardState, key string, err error, now time.Time) {
	setChild(state, key, now, func(record *ChildRecord) {
		record.Attempts++
		if record.Attempts >= MaxChildStartAttempts {
			record.Status = ChildBlocked
			record.Released = true
			record.ReservedUSD = 0
			record.ReservedAt = time.Time{}
			record.Deadline = time.Time{}
			record.Note = cutText(fmt.Sprintf(
				"the start never answered after %d attempts (%v); the reservation is released, but a run may exist under this task's idempotency key, so check the platform before trusting the card's spend",
				record.Attempts, err), leaderturn.MaxReasonChars)
			return
		}
		record.Status = ChildWaiting
		record.Note = cutText(fmt.Sprintf(
			"the start did not answer (attempt %d of %d), so its reservation is held while the card retries: %v",
			record.Attempts, MaxChildStartAttempts, err), leaderturn.MaxReasonChars)
	})
}

// failStart records a start that did not finish. The reservation returns
// because no run was minted; the card and item the record already holds are
// kept, so the next attempt continues instead of starting over. Attempts are
// bounded, and the last one leaves a sentence that says what failed and that
// the card stopped trying.
func failStart(state *CardState, key, what string, err error, now time.Time) {
	release(state, key, ChildWaiting, "", now)
	setChild(state, key, now, func(record *ChildRecord) {
		record.Attempts++
		switch {
		case record.Attempts >= MaxChildStartAttempts:
			record.Status = ChildBlocked
			record.Note = fmt.Sprintf(
				"%s failed %d times and the card stopped trying; the last failure: %v",
				what, record.Attempts, err)
		default:
			record.Status = ChildWaiting
			record.Note = fmt.Sprintf(
				"%s failed (attempt %d of %d), retrying on the next poll: %v",
				what, record.Attempts, MaxChildStartAttempts, err)
		}
	})
}

// blockChild records a task that will not start, saying why.
func blockChild(state *CardState, key string, now time.Time, note string) {
	setChild(state, key, now, func(record *ChildRecord) {
		record.Status = ChildBlocked
		record.Note = cutText(note, leaderturn.MaxReasonChars)
	})
}

// waitForChild records a task the card could not start yet. The poll timer
// comes back to it, so a refusal is never an ending.
func waitForChild(state *CardState, key string, now time.Time, note string) {
	setChild(state, key, now, func(record *ChildRecord) {
		if record.terminal() {
			return
		}
		record.Status = ChildWaiting
		record.Note = cutText(note, leaderturn.MaxReasonChars)
	})
}

// How a task stands relative to the work it waits on.
type readiness int

const (
	taskReady readiness = iota
	taskWaiting
	taskBlocked
)

// ready judges a task against the children the plan already has: every
// dependency must have succeeded, and any dependency that ended otherwise
// blocks it.
func ready(state *CardState, task leaderturn.Task) readiness {
	for _, key := range task.DependsOn {
		dependency := childByKey(*state, key)
		if dependency == nil {
			return taskWaiting
		}
		switch dependency.Status {
		case ChildSucceeded:
		case ChildFailed, ChildBlocked, ChildReleased:
			return taskBlocked
		default:
			return taskWaiting
		}
	}
	return taskReady
}

// reserveAmount is what one task commits from the card's budget: its declared
// budget, or the platform default when the plan names none. A commitment of
// zero would let the card's total grow past its cap one child at a time.
func reserveAmount(task leaderturn.Task) float64 {
	if task.BudgetUSD > 0 {
		return task.BudgetUSD
	}
	return ChildBudgetDefaultUSD
}

// childStage is the column a child's run serves: the task's own stage, the
// column configured for its role, or the card's current column.
func childStage(task leaderturn.Task, cardStage string, in Input) string {
	if task.Stage != "" {
		return task.Stage
	}
	for _, name := range columns(in) {
		policy := in.Columns[name]
		if policy.Stage.Action == factory.SquadActionAgent && policy.Stage.Role == task.Role {
			return name
		}
	}
	return cardStage
}

// childrenLive reports whether the card still has work that a timer can
// advance: a child holding capacity, or a task waiting for capacity or budget.
func childrenLive(state CardState) bool {
	if state.Plan == nil {
		return false
	}
	for _, child := range state.Children {
		if child.countsCapacity() || child.waits() {
			return true
		}
	}
	return false
}

// childRunStatus asks the run projection for one child's status.
func childRunStatus(
	ctx workflow.Context, runID, claimID, taskKey string,
) (ChildStatusResult, error) {
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumAttempts:    activityRetries,
		},
	})
	var status ChildStatusResult
	err := workflow.ExecuteActivity(actx, (*Activities).ChildRunStatus, ChildStatusRequest{
		RunID:   runID,
		ClaimID: claimID,
		TaskKey: taskKey,
	}).Get(actx, &status)
	if err != nil {
		return ChildStatusResult{}, err
	}
	return status, nil
}

// succeededStatus is the run status a child must reach for its dependents to
// start.
func succeededStatus() string { return "succeeded" }
