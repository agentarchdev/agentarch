package cardworkflow

import (
	"go.temporal.io/sdk/workflow"
)

// continueAsNew hands the card to a fresh execution.
//
// A card lives for days and its history grows with every event, so the workflow
// bounds one execution by ContinueAsNewTrigger events and carries its bounded
// ledger forward. The claim id and the generation travel unchanged: the new
// execution is the same card, not a second one, so the workflow id still
// refuses a duplicate start and every pinned decision still holds.
//
// The event counter restarts at zero because it bounds one execution's history,
// not the card's life.
func continueAsNew(ctx workflow.Context, in Input, state CardState) error {
	return workflow.NewContinueAsNewError(ctx, CardWorkflow, carryInput(in, state))
}

// carryInput is the next execution's input: the pinned policy, the pinned
// leader and the ledger, with the per-execution event counter reset.
func carryInput(in Input, state CardState) Input {
	carried := state
	carried.Events = 0
	next := in
	next.State = &carried
	return next
}
