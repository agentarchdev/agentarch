package cardworkflow

import (
	"fmt"
	"strings"

	"go.temporal.io/sdk/workflow"
)

// Gate decisions. A gate advances only when the delivery that leaves it names
// an account this gate accepts.
const (
	gateAdvance = "advance"
	gateRefuse  = "refuse"
)

// approveGate decides whether one delivery may take a card out of a gate.
//
// The rule, in the order it applies: no sender never approves, because the
// platform cannot say who moved the card; a bot advances only when the gate
// names it, because an empty approver list means "any person", not "any
// sender"; a person advances when the list is empty or names them.
func approveGate(approvers []string, event CardEvent) (string, string) {
	actor := strings.TrimSpace(event.Actor)
	if actor == "" {
		return gateRefuse, "the delivery named no sender, so the platform cannot tell who moved the card"
	}
	listed := false
	for _, approver := range approvers {
		if strings.EqualFold(strings.TrimSpace(approver), actor) {
			listed = true
			break
		}
	}
	if strings.EqualFold(strings.TrimSpace(event.ActorType), "bot") {
		if listed {
			return gateAdvance, ""
		}
		return gateRefuse, "the sender is a bot account, and this gate's approvers do not name it"
	}
	if listed || len(approvers) == 0 {
		return gateAdvance, ""
	}
	return gateRefuse, "the sender is not one of this gate's approvers"
}

// approverNames renders a gate's approvers for a comment.
func approverNames(approvers []string) string {
	if len(approvers) == 0 {
		return "any person with write access to this board"
	}
	return strings.Join(approvers, ", ")
}

// gateMove judges one delivery against the gate the card is parked at.
//
// handled reports that the gate answered the delivery, in which case the caller
// starts nothing. approval is the person who let the card through when it did:
// the run the move starts records them as approved_by. A refusal never clears
// the park and never moves the card back: an unapproved move may be a mistake
// or a revert someone meant, and a board write on an unverified decision is the
// thing this gate exists to prevent.
func gateMove(ctx workflow.Context, state *CardState, in Input, event CardEvent) (*Approval, bool, error) {
	gate := state.Gate
	if gate == nil {
		return nil, false, nil
	}
	policy, ok := in.Columns[gate.Column]
	if !ok {
		// The card is parked at a column this squad no longer configures.
		// Clearing the park judges the move as an ordinary delivery instead of
		// wedging the card behind a gate that no longer exists.
		state.Gate = nil
		return nil, false, nil
	}
	if event.From == gate.Column {
		decision, why := approveGate(policy.Stage.Approvers, event)
		if decision == gateAdvance {
			approval := &Approval{
				Column:     gate.Column,
				Attempt:    gate.Attempt,
				By:         strings.TrimSpace(event.Actor),
				ActorType:  strings.TrimSpace(event.ActorType),
				DeliveryID: event.DeliveryID,
				At:         workflow.Now(ctx),
			}
			state.Approvals = appendBounded(state.Approvals, *approval, MaxApprovals)
			state.Gate = nil
			return approval, false, nil
		}
		return nil, true, commentGate(ctx, state, in, event, gate, why)
	}
	if event.To == gate.Column {
		// The board put the card back on the gate column. It is the same park
		// on the same attempt, so the card stays parked and says nothing new.
		return nil, true, nil
	}
	why := fmt.Sprintf(
		"the board moved this card from %q to %q, but it is waiting at the %q gate and no approval was recorded",
		event.From, event.To, gate.Column,
	)
	return nil, true, commentGate(ctx, state, in, event, gate, why)
}

// parkGate records a card waiting at a human stage and posts the one comment
// that names who can let it through. It starts nothing.
func parkGate(ctx workflow.Context, state *CardState, in Input, column string, event CardEvent) error {
	attempt := currentAttempt(*state)
	if gate := state.Gate; gate != nil && gate.Column == column && gate.Attempt == attempt {
		// Already parked at this gate on this attempt: a redelivery or a
		// second move to the same column changes nothing.
		return nil
	}
	state.Gate = &GateState{
		Column:     column,
		Attempt:    attempt,
		Since:      workflow.Now(ctx),
		DeliveryID: event.DeliveryID,
	}
	policy := in.Columns[column]
	body := fmt.Sprintf(
		"This card is waiting at the %q stage for an approval.\n\nApprovers: %s.\n\n"+
			"Move the card out of %q to let it through. The move is recorded against the account that made it, "+
			"so a bot cannot approve by default.",
		column, approverNames(policy.Stage.Approvers), column,
	)
	return commentCard(ctx, in.Card, "gate-park:"+AttemptKey(column, attempt), body)
}

// commentGate posts the refusal for one delivery. The marker carries the
// delivery id, so a redelivery or a retried activity posts it once.
func commentGate(ctx workflow.Context, state *CardState, in Input, event CardEvent, gate *GateState, why string) error {
	policy := in.Columns[gate.Column]
	body := fmt.Sprintf(
		"%s.\n\nThis card is still waiting at the %q gate (%s), so nothing started. "+
			"To let it through, move it out of %q with an approving account.",
		strings.TrimSuffix(why, "."), gate.Column, approverNames(policy.Stage.Approvers), gate.Column,
	)
	return commentCard(ctx, in.Card, "gate-refuse:"+event.DeliveryID, body)
}

// commentCard posts one card comment as an activity. A board that cannot be
// reached fails the step, so the delivery is retried rather than silently
// unrecorded.
func commentCard(ctx workflow.Context, card CardRef, marker, body string) error {
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy:         cardRetryPolicy(),
	})
	var ignored any
	return workflow.ExecuteActivity(actx, (*Activities).CommentGate, GateCommentRequest{
		Card:   card,
		Marker: marker,
		Body:   body,
	}).Get(actx, &ignored)
}
