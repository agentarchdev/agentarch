package cardworkflow

import (
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/factory"
)

// Activity timeouts. Each activity is a single request with its own retry
// policy, so a board or gateway outage fails that step instead of the card.
const (
	activityTimeout = time.Minute
	activityRetries = 5
)

// A card lives for days and a ContinueAsNew replays through whatever worker is
// running, so a change in behavior is gated: a history recorded before the
// change takes the branch it took the first time.
const (
	// patchChildSettlement gates the charge-on-finish settlement and the start
	// that reads the platform's facts instead of an error's type.
	patchChildSettlement = "slice-3-child-settlement"
)

// getVersion is workflow.GetVersion. It is a variable so a test can drive the
// branch a pre-slice history takes: the test environment records the markers on
// a fresh execution, so it cannot produce a history that predates them.
var getVersion = workflow.GetVersion

// settlementPatched reports whether this card uses the charge-on-finish
// settlement.
//
// The decision is taken once, on the execution a card starts with, and carried
// in the state. A ContinueAsNew has an empty history, so GetVersion there would
// answer for the fresh execution rather than for the card; asking it again is
// what let a pre-slice card switch rules mid-life. A state without the field is
// a card recorded before the change, which means the pre-slice settlement.
func settlementPatched(state *CardState) bool {
	return state.ChildSettlement == 1
}

// CardWorkflow owns one card. It receives typed events, decides what the
// target column means, and starts at most one run per stage. The claim is the
// workflow id, so the same card never has two live executions.
func CardWorkflow(ctx workflow.Context, in Input) error {
	state := newState(in)
	// A card the starter began is the only execution that asks the version
	// question; every handoff carries the answer in the state it passes on.
	if in.State == nil {
		if getVersion(ctx, patchChildSettlement, workflow.DefaultVersion, 1) >= 1 {
			state.ChildSettlement = 1
		}
	}
	patched := settlementPatched(&state)
	if err := workflow.SetQueryHandler(ctx, QueryCard, func() (CardState, error) {
		return state, nil
	}); err != nil {
		return err
	}

	events := workflow.GetSignalChannel(ctx, SignalCardEvent)
	// childrenTimer is the poll timer a card with a live child arms. It is the
	// status timer and the retry timer in one: nothing else wakes a card whose
	// children are still running.
	var childrenTimer workflow.Future
	for {
		// Arm the poll from the state, not from the event that created it: a
		// handoff starts a new execution with live children and no new board
		// event, so the timer has to be re-armed on entry or the card would
		// never settle them.
		if childrenTimer == nil && childrenLive(state) {
			childrenTimer = workflow.NewTimer(ctx, childPollInterval)
		}
		// A selector on the workflow's own cancellation lets the card retire
		// cleanly instead of being killed mid-activity when an operator
		// cancels it.
		selector := workflow.NewSelector(ctx)
		var event CardEvent
		received := false
		selector.AddReceive(events, func(channel workflow.ReceiveChannel, _ bool) {
			channel.Receive(ctx, &event)
			received = true
		})
		selector.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {})
		ticked := false
		if childrenTimer != nil {
			selector.AddFuture(childrenTimer, func(workflow.Future) { ticked = true })
		}
		selector.Select(ctx)
		if ctx.Err() != nil {
			return nil
		}
		childrenTimer = nil
		if ticked {
			// A tick is a history step like an event: it counts against the
			// handoff trigger so a card with a long-running child still hands
			// off instead of growing one execution forever.
			state.Events++
			if err := childrenStage(ctx, &state, in, patched); err != nil {
				return err
			}
			if state.Events >= ContinueAsNewTrigger {
				return continueAsNew(ctx, in, state)
			}
			// The loop arms the next tick from the state, so a child that is
			// still live or still waiting keeps polling.
			continue
		}
		if !received {
			continue
		}
		if err := apply(ctx, &state, in, event, patched); err != nil {
			return err
		}
		if state.Events >= ContinueAsNewTrigger {
			return continueAsNew(ctx, in, state)
		}
	}
}

// apply handles one event. A duplicate and a stage already started are both
// no-ops; the two guards fail in opposite directions, so both are checked.
func apply(ctx workflow.Context, state *CardState, in Input, event CardEvent, patched bool) error {
	if event.DeliveryID == "" {
		return nil
	}
	if seen(*state, event.DeliveryID) {
		return nil
	}

	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumAttempts:    activityRetries,
		},
	})

	// The durable record is the second guard: it answers a redelivery that
	// arrives after this workflow has closed and forgotten the id.
	var first bool
	if err := workflow.ExecuteActivity(actx, (*Activities).RecordDelivery, event.DeliveryID).Get(actx, &first); err != nil {
		return err
	}
	remember(state, event.DeliveryID)
	if !first {
		return nil
	}

	column := event.To
	policy, configured := in.Columns[column]
	if !configured {
		var ignored any
		return workflow.ExecuteActivity(actx, (*Activities).CommentNoStage, UnconfiguredStageRequest{
			Card:   in.Card,
			Column: column,
		}).Get(actx, &ignored)
	}

	// A stage decision is recorded even when it starts nothing, so the query
	// shows where the card is and the next event can be judged against it.
	state.Stage = column
	state.Events++

	switch policy.Stage.Action {
	case factory.SquadActionLeader:
		// The leader stage is its own decision: one turn, validated before any
		// write. Human stages arrive in a later slice; none does nothing.
		if err := leaderStage(ctx, state, in, column, event); err != nil {
			return err
		}
		// A plan with no children is an intention nobody carries out. The
		// tasks become cards and runs here, bounded by the card's budget.
		return childrenStage(ctx, state, in, patched)
	case factory.SquadActionAgent:
	default:
		return nil
	}
	if _, started := state.Runs[column]; started {
		// One stage starts one run. A second event in the same stage is a
		// duplicate move, not a request for a second run.
		return nil
	}
	agent, ok := memberAgent(in.Squad, policy.Stage.Role)
	if !ok {
		// Validation refuses this at load time, so it is unreachable for a
		// published squad. Starting a run with an empty agent would spend a
		// key to learn the same thing.
		return nil
	}

	// Pin the board's option ids once, on the first event that will start
	// something. A move planned later reads the id, so a rename on the board
	// cannot retarget a card this workflow already decided about.
	if !pinned(*state, in) {
		var resolved map[string]string
		if err := workflow.ExecuteActivity(actx, (*Activities).PinColumns, PinColumnsRequest{
			Card:    in.Card,
			Columns: columns(in),
		}).Get(actx, &resolved); err != nil {
			return err
		}
		pin(state, resolved)
	}

	var started StartRunOutcome
	// The claim id is the card key the workflow was started with, which is
	// also its workflow id. Reading it from the state keeps it identical in a
	// test, where the execution id is the harness's own.
	claimID := state.ClaimID
	if err := workflow.ExecuteActivity(actx, (*Activities).StartRun, StartRunRequest{
		Card:       in.Card,
		Stage:      column,
		Role:       policy.Stage.Role,
		Agent:      agent,
		ClaimID:    claimID,
		DeliveryID: event.DeliveryID,
	}).Get(actx, &started); err != nil {
		return err
	}
	state.Runs[column] = started.RunID
	return nil
}
