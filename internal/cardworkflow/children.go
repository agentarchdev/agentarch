package cardworkflow

import (
	"fmt"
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
func childrenStage(ctx workflow.Context, state *CardState, in Input) error {
	if state.Plan == nil || len(state.Plan.Tasks) == 0 {
		return nil
	}
	now := workflow.Now(ctx)
	if err := settleChildren(ctx, state, in, now); err != nil {
		return err
	}
	return startReadyChildren(ctx, state, in, now)
}

// settleChildren reads each live child's run and ends the child when the run
// is terminal. A run the platform cannot read is not a dead child: it is
// reclaimed only once the run must have ended, by its own window or by the
// platform ceiling.
//
// A record carried forward from a version that did not store the deadline has
// no window of its own until its run is read once: the read reports the run's
// window, which is recorded here. With no window the ceiling bounds it, so no
// record is held forever.
func settleChildren(ctx workflow.Context, state *CardState, in Input, now time.Time) error {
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
				"reclaimed $%.2f for task %q: it was marked running but no run was ever recorded, so nothing could have spent it",
				child.ReservedUSD, child.Key), now)
			continue
		}
		held := child.ReservedUSD
		status, err := childRunStatus(ctx, child.RunID, state.ClaimID, child.Key)
		switch {
		case err != nil:
			if reclaimDue(*child, in, now) {
				charge(state, child.Key, ChildReleased,
					reclaimNote(*child, "its run could not be read: "+err.Error(), in), held, now)
			}
		case !status.Found:
			if reclaimDue(*child, in, now) {
				charge(state, child.Key, ChildReleased,
					reclaimNote(*child, "the platform has no record of the run", in), held, now)
			}
		case status.Terminal:
			if status.Status == succeededStatus() {
				charge(state, child.Key, ChildSucceeded, "the child's run succeeded", held, now)
				continue
			}
			charge(state, child.Key, ChildFailed, "the child's run ended "+status.Status, held, now)
		default:
			// The run is still working. A record without a deadline learns it
			// from the run itself, so a later reclaim has a real window.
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

// startReadyChildren materializes and starts every task whose dependencies have
// succeeded, while the squad's concurrency cap and the card's budget allow. A
// task it cannot start waits for the next poll; a task it can never start is
// blocked with a sentence a person can act on.
func startReadyChildren(ctx workflow.Context, state *CardState, in Input, now time.Time) error {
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
		if err := startChild(ctx, state, in, task, amount, now); err != nil {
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
	ctx workflow.Context, state *CardState, in Input, task leaderturn.Task, amount float64, now time.Time,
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

	var started StartRunResult
	err = workflow.ExecuteActivity(actx, (*Activities).StartRun, StartRunRequest{
		Card:      childCard(in.Card, attached.Item),
		Stage:     childStage(task, state.Stage, in),
		Role:      task.Role,
		Agent:     agent,
		ClaimID:   state.ClaimID,
		Parent:    state.ClaimID,
		TaskKey:   task.Key,
		BudgetUSD: amount,
	}).Get(actx, &started)
	if err != nil {
		// What a failed start leaves behind decides what the card does with the
		// reservation. The create tells the card which case this is:
		//
		//   - a run may exist: keep the reservation, record the run and the
		//     ceiling, and let settlement end it. Blocking would orphan a run
		//     that may be spending, and releasing would let a second child
		//     commit the same money.
		//   - a refusal before anything was minted (a busy coding queue, an
		//     invalid request): nothing to settle, so retry under the attempt
		//     cap and end released, never charged.
		if details, ok := startFailureOf(err); ok && details.MayExist {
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
	setChild(state, task.Key, now, func(record *ChildRecord) {
		record.RunID = started.RunID
		record.Status = ChildRunning
		record.Deadline = now.Add(started.Lifetime())
		record.Note = "run " + started.RunID + " started"
	})
	return nil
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
