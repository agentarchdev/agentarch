package cardworkflow

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
)

// childrenStage walks the card's plan: it settles the children it started,
// then starts what the plan, the capacity and the budget allow.
//
// It runs after a leader turn that applied a plan and on the poll timer while a
// child is live or waiting. Nothing here can fail the card: a board that cannot
// create issues, a budget that is spent and a run that cannot be read are all
// recorded on the child, and the card keeps its plan.
func childrenStage(ctx workflow.Context, state *CardState, in Input, patched bool) error {
	now := workflow.Now(ctx)
	// Settlement is not creation. A card whose squad no longer enables children
	// still holds reservations from the ones it made, and they have to end, so
	// this runs before the gate that stops new work.
	if len(state.Children) > 0 {
		if err := settleChildren(ctx, state, now, patched); err != nil {
			return err
		}
	}
	if state.Plan == nil || len(state.Plan.Tasks) == 0 {
		return nil
	}
	// Children are opt-in. A workspace that has not asked for them keeps its
	// plan in state and still gets the plan comment the leader stage mirrors,
	// but no issue, no project item and no run is created.
	if !in.Squad.ChildrenEnabled() {
		return nil
	}
	return startReadyChildren(ctx, state, in, now, patched)
}

// settleChildren dispatches to the branch this card's history takes. The
// settlement rules changed, and a card recorded before the change keeps the
// rules it was recorded with: a replayed execution must resolve the same way it
// did the first time.
func settleChildren(ctx workflow.Context, state *CardState, now time.Time, patched bool) error {
	if !patched {
		return settleChildrenLegacy(ctx, state, now)
	}
	return settleChildrenOnStatus(ctx, state, now)
}

// settleChildrenOnStatus ends a child when its run says how it ended, and
// otherwise holds the reservation and names the run. There is no arithmetic: a
// hold ends when the run ends, or when a person cancels the run.
//
// The charge is the child's reservation, not a reconstruction of what the run
// spent. The reservation is the run's budget, the key that bounds the run was
// minted for it, and charging less would let a second child spend what the
// first already had. It is conservative by design and can never exceed the
// card's cap.
func settleChildrenOnStatus(ctx workflow.Context, state *CardState, now time.Time) error {
	// Iterate the ledger, not the plan: a later plan replaces the plan, and a
	// child started under the earlier one still holds a reservation.
	for i := range state.Children {
		child := &state.Children[i]
		if child.Released {
			continue
		}
		// A child a person has to reconcile keeps whatever it holds. Its run may
		// exist, so releasing would hand its money to a child that could spend
		// it a second time.
		if child.Unresolved {
			continue
		}
		if child.RunID == "" {
			switch {
			case child.Status == ChildRunning:
				// Marked running with no run at all: no key was minted, so
				// nothing could have been spent.
				release(state, child.Key, ChildReleased, fmt.Sprintf(
					"released $%.2f for task %q: it was marked running but no run was ever recorded, so nothing could have spent it",
					child.ReservedUSD, child.Key), now)
			case child.countsCapacity():
				// A record that ended without a run - blocked by a dependency,
				// or left waiting by a plan that replaced it - must not hold
				// budget: nothing could have spent it.
				releaseHeld(state, child.Key, fmt.Sprintf(
					"the child is %s and holds no run, so nothing could spend it", child.Status), now)
			}
			continue
		}
		// The record names a run, and the run is the only thing that can say
		// whether its money was spent. A record that is not marked running is
		// read too: releasing it unread could hand back money a live run is
		// spending.
		running := child.Status == ChildRunning
		held := child.ReservedUSD
		status, err := childRunStatus(ctx, child.RunID, state.ClaimID, child.Key)
		switch {
		case err != nil:
			// Unreadable is not an absence: hold, never release.
			holdRun(state, child.Key, now, fmt.Sprintf(
				"run %s could not be read: %v", child.RunID, err))
		case !status.Found:
			if running {
				// A running child whose run the platform cannot find is held
				// with the run named: it may still exist, and the record must
				// not lose the money until someone says it does not.
				holdRun(state, child.Key, now, fmt.Sprintf(
					"the platform has no record of run %s", child.RunID))
				continue
			}
			// The child ended and its run is gone: the read is an answer, so
			// nothing can spend the reservation.
			releaseHeld(state, child.Key, fmt.Sprintf(
				"the child is %s and the platform has no record of run %s", child.Status, child.RunID), now)
		case status.Terminal:
			// Terminal, so it cannot spend again: charge the reservation once
			// and record the status that ended it. A released record is skipped
			// above, so a second poll cannot charge twice.
			note := fmt.Sprintf("the child's run ended %s; its reservation of $%.2f is charged", status.Status, held)
			if status.Status == succeededStatus() {
				charge(state, child.Key, ChildSucceeded, note, held, now)
				continue
			}
			charge(state, child.Key, ChildFailed, note, held, now)
		default:
			if !running {
				// The run is live, so the child is running whatever the record
				// said. Recording that stops the next poll from starting a
				// second run for the same task.
				setChild(state, child.Key, now, func(record *ChildRecord) {
					record.Status = ChildRunning
				})
			}
			holdRun(state, child.Key, now, fmt.Sprintf(
				"run %s is %s", child.RunID, status.Status))
		}
	}
	return nil
}

// holdRun keeps a reservation while a run exists and has not ended, and says
// what a person can do about it. A held child is a stalled card with a named
// run and a call that ends it, not an invisible budget leak.
func holdRun(state *CardState, key string, now time.Time, condition string) {
	setChild(state, key, now, func(record *ChildRecord) {
		record.Note = runHoldNote(*record, condition)
	})
}

// runHoldNote is the sentence a held child carries: what the run is doing, the
// money it holds, and the call that ends it. It is only for a run the platform
// started, because only then does the cancel call exist.
func runHoldNote(child ChildRecord, condition string) string {
	return cutText(fmt.Sprintf(
		"%s, so its reservation of $%.2f is held. To settle it now, POST /v1/runs/%s/cancel: cancelling ends the run, and the next poll charges the child",
		condition, child.ReservedUSD, child.RunID), leaderturn.MaxReasonChars)
}

// releaseHeld ends a reservation that outlived the child holding it. It keeps
// the child's status: the work is still blocked or waiting, only its money goes
// back, and the note says why. A child a person has to reconcile is never
// released here, whatever its status says.
func releaseHeld(state *CardState, key, why string, now time.Time) {
	setChild(state, key, now, func(child *ChildRecord) {
		if child.Unresolved {
			return
		}
		held := child.ReservedUSD
		child.Released = true
		child.ReservedUSD = 0
		child.ReservedAt = time.Time{}
		child.Note = cutText(fmt.Sprintf(
			"released $%.2f: %s. %s", held, why, child.Note), leaderturn.MaxReasonChars)
	})
}

// settleChildrenLegacy is the settlement a card recorded before the patch
// takes. It reclaims only from a deadline the card already had: a record with
// no window is held, because that branch could not prove the run had ended.
func settleChildrenLegacy(ctx workflow.Context, state *CardState, now time.Time) error {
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
						time.Duration(status.WindowSeconds)*time.Second + legacyRunStartupAllowance)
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
	claimID, fencingToken := claimFence(state)
	var materialized MaterializeTaskResult
	err := workflow.ExecuteActivity(actx, (*Activities).MaterializeTask, MaterializeTaskRequest{
		Card:         in.Card,
		ClaimID:      claimID,
		FencingToken: fencingToken,
		Attempt:      currentAttempt(*state),
		Task:         task,
		KnownIssue:   board.IssueRef{ID: record.Issue, URL: record.URL},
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
	if fencingToken != 0 && materialized.Issue != "" {
		var ignored any
		if err := workflow.ExecuteActivity(actx, (*Activities).LinkIssue, LinkIssueRequest{
			Card:         in.Card,
			ClaimID:      claimID,
			FencingToken: fencingToken,
			IssueNodeID:  materialized.Issue,
			IssueURL:     materialized.URL,
		}).Get(actx, &ignored); err != nil {
			failStart(state, task.Key, "the child issue mapping", err, now)
			return nil
		}
	}

	var attached AttachChildResult
	err = workflow.ExecuteActivity(actx, (*Activities).AttachChild, AttachChildRequest{
		Card:         in.Card,
		ClaimID:      claimID,
		FencingToken: fencingToken,
		TaskKey:      task.Key,
		Issue:        board.IssueRef{ID: materialized.Issue, URL: materialized.URL},
		// A known item is either recorded by an earlier attempt or found on
		// the parent's project by the marker search. Either way the issue must
		// not be added again, and with no item the activity searches the
		// marker before it adds.
		KnownItem: firstNonEmpty(record.Item, materialized.Item),
		Marker:    ChildMarker(state.ClaimID, currentAttempt(*state), task.Key),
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
		Card:         in.Card,
		ClaimID:      claimID,
		FencingToken: fencingToken,
		TaskKey:      task.Key,
		Issue:        board.IssueRef{ID: materialized.Issue, URL: materialized.URL},
	}).Get(actx, &linkNote)
	if err != nil {
		failStart(state, task.Key, "the child's link under the parent card", err, now)
		return nil
	}
	setChild(state, task.Key, now, func(record *ChildRecord) {
		record.Note = linkNote
	})

	var outcome StartRunOutcome
	planSummary, taskTitles, briefDigest, turnReason := planContextForRun(*state)
	err = workflow.ExecuteActivity(actx, (*Activities).StartRun, StartRunRequest{
		Card:         childCard(in.Card, attached.Item),
		Stage:        childStage(task, state.Stage, in),
		Role:         task.Role,
		Agent:        agent,
		ClaimID:      state.ClaimID,
		CardKey:      in.Card.Key(),
		FencingToken: fencingToken,
		Parent:       state.ClaimID,
		TaskKey:      task.Key,
		BudgetUSD:    amount,
		Attempt:      currentAttempt(*state),
		PlanSummary:  planSummary,
		TaskTitles:   taskTitles,
		BriefDigest:  briefDigest,
		TurnReason:   turnReason,
	}).Get(actx, &outcome)
	if err != nil {
		// Nothing is known: not a refusal, not a fact about what exists. The
		// reservation stays with the card while it retries, because releasing
		// it could let a second child commit money a run is still spending.
		if patchedStart {
			holdUnknownStart(state, task.Key, claimStageKey(state.ClaimID, "child-"+task.Key), err, now)
			return nil
		}
		// Pre-patch: the failure carried its classification on the error, and a
		// replayed execution holds exactly that payload. Reading it keeps the
		// card resolving the way it did when the history was recorded.
		// This branch only runs on a replay: a current execution reports a
		// start outcome instead of failing. It records no deadline, so the
		// pre-slice settlement holds the reservation and a person settles it,
		// rather than reintroducing the deadline arithmetic here.
		if details, ok := legacyStartFailureOf(err); ok && details.MayExist {
			setChild(state, task.Key, now, func(record *ChildRecord) {
				record.RunID = details.RunID
				record.Status = ChildRunning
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
		// The start key is the card's idempotency answer for this task: a person
		// reconciling a child needs it to find what the platform did.
		startKey := claimStageKey(state.ClaimID, "child-"+task.Key)
		// The platform said what exists, so the card does not guess.
		switch outcome.State {
		case StartCreated:
			// A run exists and a workflow owns it. The reservation stays until
			// it ends, and the note names the run and the call that ends it.
			setChild(state, task.Key, now, func(record *ChildRecord) {
				record.RunID = outcome.RunID
				record.Status = ChildRunning
				// The start answered: a person is no longer needed, and
				// settlement must read this run when it ends.
				record.Unresolved = false
				record.Note = runHoldNote(*record, "run "+outcome.RunID+" started")
			})
			return nil
		case StartKeptRun:
			// The record was kept but its workflow never started, so nothing can
			// spend it and the cancel call would not answer. Release, and say
			// what remains: the record and a key nobody revoked.
			setChild(state, task.Key, now, func(record *ChildRecord) {
				held := record.ReservedUSD
				record.RunID = outcome.RunID
				record.Status = ChildBlocked
				record.Released = true
				record.ReservedUSD = 0
				record.ReservedAt = time.Time{}
				record.Deadline = time.Time{}
				record.Note = cutText(fmt.Sprintf(
					"run %s was recorded but its workflow never started, so nothing can spend it and its reservation of $%.2f is released. The run's key was not revoked, so the record remains.",
					outcome.RunID, held), leaderturn.MaxReasonChars)
			})
			return nil
		case StartAmbiguous:
			// The key holds a run, but the card cannot tell whether anything
			// owns it. Holding is the only honest answer, and a person settles
			// it: no endpoint is named that may not answer.
			holdUnresolved(state, task.Key, outcome.RunID, startKey,
				"the platform kept a run for this task but the card could not confirm its workflow started", now)
			return nil
		case StartRefused, StartFailedNoRun:
			failStart(state, task.Key, "the child's run", errors.New(outcome.Reason), now)
			return nil
		default:
			// An answer this build does not know (a replayed result from an
			// older worker, for instance): treat it as unknown rather than
			// releasing money on a guess.
			holdUnknownStart(state, task.Key, startKey,
				fmt.Errorf("the start answered %q", outcome.State), now)
			return nil
		}
	}

	// The pre-patch branch reads the run id and window it always did.
	if outcome.RunID == "" {
		failStart(state, task.Key, "the child's run", errors.New(outcome.Reason), now)
		return nil
	}
	setChild(state, task.Key, now, func(record *ChildRecord) {
		record.RunID = outcome.RunID
		record.Status = ChildRunning
		record.Deadline = now.Add(time.Duration(outcome.TimeoutSeconds)*time.Second + legacyRunStartupAllowance)
		record.Note = "run " + outcome.RunID + " started"
	})
	return nil
}

// holdUnknownStart keeps a reservation while the card retries a start that told
// it nothing. It never releases on an unknown: a run may exist under the start
// key, and handing its money to the next child could spend it twice. When the
// attempts run out the child blocks with the reservation still held, and the
// note names the key a person has to reconcile.
func holdUnknownStart(state *CardState, key, startKey string, err error, now time.Time) {
	setChild(state, key, now, func(record *ChildRecord) {
		record.Attempts++
		if record.Attempts >= MaxChildStartAttempts {
			record.Status = ChildBlocked
			record.Unresolved = true
			record.Note = cutText(fmt.Sprintf(
				"the start never answered after %d attempts (%v). A run may exist under idempotency key %s, so the reservation of $%.2f is held and a person must reconcile it: find the run the key names, end it if it exists, then settle the child.",
				record.Attempts, err, startKey, record.ReservedUSD), leaderturn.MaxReasonChars)
			return
		}
		record.Status = ChildWaiting
		// Unresolved from the first unanswered attempt: settlement must never
		// read the wait as an ended child and hand the reservation back while
		// the run it may have started is alive.
		record.Unresolved = true
		record.Note = cutText(fmt.Sprintf(
			"the start did not answer (attempt %d of %d): a run may exist under idempotency key %s, so its reservation of $%.2f is held while the card retries: %v",
			record.Attempts, MaxChildStartAttempts, startKey, record.ReservedUSD, err), leaderturn.MaxReasonChars)
	})
}

// holdUnresolved blocks a child the platform will not answer for. The
// reservation stays held and the note names the run and the key, never an
// action that may not exist: a person reconciles it.
func holdUnresolved(state *CardState, key, runID, startKey, why string, now time.Time) {
	setChild(state, key, now, func(record *ChildRecord) {
		record.RunID = runID
		record.Status = ChildBlocked
		record.Unresolved = true
		record.Note = cutText(fmt.Sprintf(
			"%s: run %s exists under idempotency key %s, so its reservation of $%.2f is held and a person must reconcile it. Settle it once the run ends, or discard the record if nothing ever started it.",
			why, runID, startKey, record.ReservedUSD), leaderturn.MaxReasonChars)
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
		// A refusal or a failure with no run is an answer: nothing exists to
		// reconcile, so the next attempt starts from a settled record.
		record.Unresolved = false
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

// blockChild records a task that will not start, saying why. It returns the
// reservation: a blocked child that never reached a run must not hold budget.
func blockChild(state *CardState, key string, now time.Time, note string) {
	release(state, key, ChildBlocked, note, now)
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
// advance: a child holding capacity, a task waiting for capacity or budget, or
// a pull-request follow-up run still in flight.
func childrenLive(state CardState) bool {
	if prFixesLive(state) {
		return true
	}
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

func prFixesLive(state CardState) bool {
	for _, fix := range state.PRFixes {
		if fix.Outcome == "started" && fix.RunID != "" {
			return true
		}
	}
	return false
}

// settlePRFixes updates each started pull-request follow-up record when its
// run reaches a terminal status. The run workflow writes the pr_fix_stopped
// ledger entry and comments; the card record mirrors the same terminal
// disposition so a reader of the card does not see "started" forever.
func settlePRFixes(ctx workflow.Context, state *CardState) {
	if state == nil {
		return
	}
	for i := range state.PRFixes {
		fix := &state.PRFixes[i]
		if fix.Outcome != "started" || fix.RunID == "" {
			continue
		}
		status, err := childRunStatus(ctx, fix.RunID, state.ClaimID, "pr-fix")
		if err != nil {
			workflow.GetLogger(ctx).Warn("read pull-request follow-up status", "error", err, "run_id", fix.RunID)
			continue
		}
		if !status.Found || !status.Terminal {
			continue
		}
		fix.Outcome, fix.Reason = prFixTerminalOutcome(status)
	}
}

func prFixTerminalOutcome(status ChildStatusResult) (string, string) {
	switch strings.ToLower(strings.TrimSpace(status.Status)) {
	case "succeeded":
		if status.HasPullRequest {
			return "succeeded", ""
		}
		if strings.TrimSpace(status.Error) != "" {
			return "stopped", "failed"
		}
		return "stopped", "no_change"
	case "canceled":
		return "stopped", "canceled"
	case "budget_exhausted":
		return "stopped", "budget_exhausted"
	case "failed":
		lower := strings.ToLower(status.Error)
		if strings.Contains(lower, "timed out") || strings.Contains(lower, "timeout") ||
			strings.Contains(lower, "deadline exceeded") {
			return "stopped", "timed_out"
		}
		return "stopped", "failed"
	default:
		return "stopped", "failed"
	}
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
