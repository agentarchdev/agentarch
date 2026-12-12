package cardworkflow

import (
	"context"
	"errors"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

// Starter turns a verified board event into a signal, starting the card's
// workflow when it is not running.
//
// The workflow id is the claim: a live execution receives the event as a
// signal, and a second start is refused. The reuse policy is REJECT_DUPLICATE,
// so slice 1 never starts a new generation for a card that already closed;
// reopening a card is a later slice with its own delivery rule.
type Starter struct {
	Client    client.Client
	TaskQueue string
}

// SignalWithStart delivers event to the card's workflow.
func (s *Starter) SignalWithStart(ctx context.Context, in Input, event CardEvent) error {
	if s == nil || s.Client == nil {
		return errors.New("cardworkflow: starter has no Temporal client")
	}
	if s.TaskQueue == "" {
		return errors.New("cardworkflow: starter has no task queue")
	}
	if in.Card.Key() == "" {
		return errors.New("cardworkflow: a card key is required")
	}
	options := client.StartWorkflowOptions{
		ID:        in.Card.Key(),
		TaskQueue: s.TaskQueue,
		// A card already closed keeps its single execution. A redelivered
		// event is dropped by the durable delivery record before it reaches
		// here, so the refusal is a backstop, not the primary guard.
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}
	if _, err := s.Client.SignalWithStartWorkflow(
		ctx, in.Card.Key(), SignalCardEvent, event, options, CardWorkflow, in,
	); err != nil {
		var started *serviceerror.WorkflowExecutionAlreadyStarted
		if errors.As(err, &started) {
			return nil
		}
		return err
	}
	return nil
}
