package cardworkflow

import (
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
)

// childrenStage walks the card's plan: it settles the children it started,
// then starts what the plan and the budget allow.
//
// It runs after a leader turn that applied a plan and on the poll timer while a
// child is live. Nothing here can fail the card: a board that cannot create
// issues, a budget that is spent and a run that cannot be read are all recorded
// on the child, and the card keeps its plan.
func childrenStage(ctx workflow.Context, state *CardState, in Input) error {
	if state.Plan == nil || len(state.Plan.Tasks) == 0 {
		return nil
	}
	now := workflow.Now(ctx)
	if err := settleChildren(ctx, state, now); err != nil {
		return err
	}
	return startReadyChildren(ctx, state, in, now)
}

// settleChildren reads each live child's run and releases its reservation when
// the run is terminal or gone.
func settleChildren(ctx workflow.Context, state *CardState, now time.Time) error {
	// Iterate the ledger, not the plan: a later plan replaces the plan, and a
	// child started under the earlier one still holds a reservation.
	for i := range state.Children {
		child := &state.Children[i]
		if child.Status != ChildRunning || child.RunID == "" || child.Released {
			continue
		}
		status, err := childRunStatus(ctx, child.RunID, state.ClaimID, child.Key)
		switch {
		case err != nil:
			// A read failure is not a dead child: only a reservation that has
			// outlived the reclaim window is returned.
			if reclaimDue(*child, now) {
				release(state, child.Key, ChildReleased,
					"the child's run could not be read inside the reclaim window: "+err.Error(), now)
			}
		case !status.Found:
			if reclaimDue(*child, now) {
				release(state, child.Key, ChildReleased,
					"the child's run is gone and its reservation outlived the reclaim window", now)
			}
		case status.Terminal:
			if status.Status == succeededStatus() {
				release(state, child.Key, ChildSucceeded, "the child's run succeeded", now)
				continue
			}
			release(state, child.Key, ChildFailed, "the child's run ended "+status.Status, now)
		}
	}
	return nil
}

// startReadyChildren materializes and starts every task whose dependencies have
// succeeded, while the squad's concurrency cap and the card's budget allow.
func startReadyChildren(ctx workflow.Context, state *CardState, in Input, now time.Time) error {
	capacity := childCapacity(in)
	for _, task := range state.Plan.Tasks {
		child := childByKey(*state, task.Key)
		if child != nil && child.Status != ChildPlanned {
			continue
		}
		switch ready(state, task) {
		case taskBlocked:
			setChild(state, task.Key, now, func(record *ChildRecord) {
				record.Status = ChildBlocked
				record.Note = "a task it depends on did not succeed"
			})
			continue
		case taskWaiting:
			continue
		}
		if liveChildren(*state) >= capacity {
			// The plan is ready to start more than the squad allows at once.
			// The poll timer comes back to it as children finish.
			return nil
		}
		amount := reserveAmount(task)
		if remainingUSD(*state, in) < amount {
			setChild(state, task.Key, now, func(record *ChildRecord) {
				record.Status = ChildBlocked
				record.Note = "the card has no budget left for this task"
			})
			continue
		}
		if err := startChild(ctx, state, in, task, amount, now); err != nil {
			return err
		}
	}
	return nil
}

// startChild materializes one task's card and starts its run under a
// reservation. A task that cannot be materialized or started is recorded and
// the walk continues: one stuck child must not stop the others.
func startChild(
	ctx workflow.Context, state *CardState, in Input, task leaderturn.Task, amount float64, now time.Time,
) error {
	agent, ok := memberAgent(in.Squad, task.Role)
	if !ok {
		setChild(state, task.Key, now, func(record *ChildRecord) {
			record.Status = ChildBlocked
			record.Note = "no squad member plays role " + task.Role
		})
		return nil
	}

	// The reservation comes before the card: a task the card cannot pay for
	// leaves nothing behind on the tracker.
	if _, reserved := reserve(state, task.Key, amount, in, now); !reserved {
		setChild(state, task.Key, now, func(record *ChildRecord) {
			record.Status = ChildBlocked
			record.Note = "the card has no budget left for this task"
		})
		return nil
	}

	matCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumAttempts:    activityRetries,
		},
	})
	var materialized MaterializeTaskResult
	err := workflow.ExecuteActivity(matCtx, (*Activities).MaterializeTask, MaterializeTaskRequest{
		Card:    in.Card,
		ClaimID: state.ClaimID,
		Task:    task,
	}).Get(matCtx, &materialized)
	if err != nil {
		// A card the platform could not create is a finding on the task, not a
		// failed parent: the plan stands, and the record says what stopped it.
		// A person moving the card, or a later turn, is the retry.
		release(state, task.Key, ChildBlocked,
			"the child card could not be created: "+err.Error(), now)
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
		record.Item = materialized.Item
		record.Issue = materialized.Issue
		record.URL = materialized.URL
		record.Status = ChildCreated
		record.Note = materialized.Detail
	})

	var started StartRunResult
	err = workflow.ExecuteActivity(matCtx, (*Activities).StartRun, StartRunRequest{
		Card:      childCard(in.Card, materialized.Item),
		Stage:     childStage(task, state.Stage, in),
		Role:      task.Role,
		Agent:     agent,
		ClaimID:   state.ClaimID,
		Parent:    state.ClaimID,
		TaskKey:   task.Key,
		BudgetUSD: amount,
	}).Get(matCtx, &started)
	if err != nil {
		// A run that never started holds no capacity. The task is failed
		// rather than retried here: the card's next event, or a person, decides
		// whether to try again.
		release(state, task.Key, ChildFailed, "the child's run could not be started: "+err.Error(), now)
		return nil
	}
	setChild(state, task.Key, now, func(record *ChildRecord) {
		record.RunID = started.RunID
		record.Status = ChildRunning
		record.Note = "run " + started.RunID + " started"
	})
	return nil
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

// reserveAmount is what one task holds from the card's budget: its declared
// budget, or the platform default when the plan names none. A reservation of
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
// advance: a child holding a reservation, which is either running or about to.
func childrenLive(state CardState) bool {
	if state.Plan == nil {
		return false
	}
	for _, child := range state.Children {
		if child.countsCapacity() {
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
