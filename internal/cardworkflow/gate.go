package cardworkflow

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/factory"
)

// Gate decisions. A gate advances only when the delivery that leaves it names
// an account this gate accepts.
const (
	gateAdvance = "advance"
	gateRefuse  = "refuse"
)

// Sender kinds a gate can tell apart. GitHub reports sender.type, and a login
// alone carries the [bot] suffix it gives an App's bot user, so either signal is
// enough to classify one.
const (
	senderUser    = "user"
	senderBot     = "bot"
	senderUnknown = "unknown"
)

// botLoginSuffix is what GitHub appends to an App's bot user login.
const botLoginSuffix = "[bot]"

// senderKind classifies a delivery's sender. A gate fails closed: only the
// provider's own "User" is a person. A login alone is not evidence, because
// every automation that writes through a token has one too, including this
// platform: an absent or unrecognized type is refused, and a login carrying the
// [bot] suffix is a bot whatever type came with it.
func senderKind(actorType, actor string) string {
	switch strings.ToLower(strings.TrimSpace(actorType)) {
	case "bot":
		return senderBot
	case "user":
		if strings.HasSuffix(strings.ToLower(strings.TrimSpace(actor)), botLoginSuffix) {
			return senderBot
		}
		return senderUser
	case "":
		if strings.HasSuffix(strings.ToLower(strings.TrimSpace(actor)), botLoginSuffix) {
			return senderBot
		}
		return senderUnknown
	default:
		return senderUnknown
	}
}

// approveGate decides whether one delivery may take a card out of a gate.
//
// The rule, in the order it applies: a gate that names this account accepts it,
// whoever it is, because naming an account is the gate's whole decision. No
// sender never approves, because the platform cannot say who moved the card. A
// bot, or a sender the provider classifies as something other than a person,
// advances only when it is named. A person advances when the list is empty or
// names them, so an empty list means "any person", and empty never means "any
// automation".
func approveGate(approvers []string, event CardEvent) (string, string) {
	actor := strings.TrimSpace(event.Actor)
	if actor == "" {
		return gateRefuse, "the delivery named no sender, so the platform cannot tell who moved the card"
	}
	for _, approver := range approvers {
		if strings.EqualFold(strings.TrimSpace(approver), actor) {
			return gateAdvance, ""
		}
	}
	switch senderKind(event.ActorType, actor) {
	case senderBot:
		if len(approvers) == 0 {
			return gateRefuse, "the sender is a bot account, and this gate accepts people rather than automation"
		}
		return gateRefuse, "the sender is a bot account, and this gate's approvers do not name it"
	case senderUser:
		if len(approvers) == 0 {
			return gateAdvance, ""
		}
		return gateRefuse, "the sender is not one of this gate's approvers"
	default:
		return gateRefuse, fmt.Sprintf(
			"the delivery says the sender is %q, which the platform cannot read as a person; a gate accepts a person, or an account its approvers name",
			strings.TrimSpace(event.ActorType),
		)
	}
}

// approverNames renders a gate's approvers for a comment.
func approverNames(approvers []string) string {
	if len(approvers) == 0 {
		return "any person with write access to this board"
	}
	return strings.Join(approvers, ", ")
}

// humanColumn reports whether column is one of the card's configured human
// stages, from the squad pinned in its input.
func humanColumn(in Input, column string) bool {
	column = strings.TrimSpace(column)
	if column == "" {
		return false
	}
	policy, ok := in.Columns[column]
	return ok && policy.Stage.Action == factory.SquadActionHuman
}

// gateReaches reports whether a delivery can be one the gate answers: it leaves
// a human column, enters one, or arrives while the card records one as its
// stage or its park. A delivery that cannot reach the gate keeps the branch it
// always took and asks no version question.
func gateReaches(state CardState, in Input, event CardEvent) bool {
	if humanColumn(in, event.From) || humanColumn(in, event.To) {
		return true
	}
	if state.Gate != nil && humanColumn(in, state.Gate.Column) {
		return true
	}
	return humanColumn(in, state.Stage)
}

// gateColumn is the human stage one delivery is judged against: the recorded
// park, else the stage the card itself records, else the column the move
// leaves. The park record is evidence of what the card asked, not the condition
// for asking it: a park delivery the hook dropped, a card the platform first
// saw already sitting at a human stage, and a card recorded before this slice
// all reach the gate, because the stage they leave is a human one.
func gateColumn(state CardState, in Input, event CardEvent) string {
	if state.Gate != nil {
		return state.Gate.Column
	}
	for _, candidate := range []string{state.Stage, event.From} {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || candidate == event.To {
			continue
		}
		if humanColumn(in, candidate) {
			return candidate
		}
	}
	return ""
}

// The platform writes to a card's board column with the run handoff and nothing
// else (cmd/board-smoke/main.go moves a card too, but it is an operator's tool
// run by hand, not a writer a card's delivery can come from). The handoff never
// moves a card out of a human stage column - it is handed the workspace's human
// columns, pinned at create, for every run it serves, including a public create
// and a child run that carry no started column - and a run never starts in a
// human stage either, because a human stage parks the card instead of starting
// work. So within one pinned snapshot a move out of a gate column is never the
// platform's own. That is what lets the gate read a User sender's move as a
// person's even though the platform's token belongs to the same account: within
// one snapshot the platform cannot produce the delivery a gate waits for.
//
// The snapshot is pinned at both ends and the two ends can differ. A run pins
// the human columns when it is created; this card pins the squad, and so which
// columns are human stages, when its workflow starts (humanColumn above reads
// the card's input). A squad republish that adds or renames a human column
// while an older run is live leaves that run without the new column. A run
// with no started column - a public create or a child run - has only the list
// to go on, so if a card started after the republish parks at the new column,
// that older run's handoff can still move it out; on a token workspace that
// move arrives as the token's owner. A run a card started is not exposed this
// way: its started-column guard leaves any card a person moved. The exposure is
// narrow (a mid-run republish, an older run, a card started after it) and it is
// the cost of pinning the list at create, which is what keeps a merge from
// changing where a live run may move a card.
//
// gateMove judges one delivery against the gate the card is at.
//
// handled reports that the gate answered the delivery, in which case the caller
// starts nothing. approval is the person who let the card through when it did:
// the run the move starts records them as approved_by. A refusal never clears
// the park and never moves the card back: an unapproved move may be a mistake
// or a revert someone meant, and a board write on an unverified decision is the
// thing this gate exists to prevent.
func gateMove(ctx workflow.Context, state *CardState, in Input, event CardEvent) (*Approval, bool, error) {
	column := gateColumn(*state, in, event)
	if column == "" {
		return nil, false, nil
	}
	policy, ok := in.Columns[column]
	if !ok {
		// The card is at a column this squad no longer configures. Clearing the
		// park judges the move as an ordinary delivery instead of wedging the
		// card behind a gate that no longer exists.
		state.Gate = nil
		return nil, false, nil
	}
	attempt := currentAttempt(*state)
	gate := state.Gate
	if gate == nil || gate.Column != column {
		gate = &GateState{Column: column, Attempt: attempt, Since: workflow.Now(ctx), DeliveryID: event.DeliveryID}
	}
	if event.To == column {
		// The board put the card on the gate column. It is the same park on the
		// same attempt, so the card stays parked and says nothing new, but it
		// records the move: a reader asking where the card is gets the board's
		// answer, not the stage it left.
		state.Stage = column
		state.Events++
		return nil, true, nil
	}
	if event.From != column {
		why := fmt.Sprintf(
			"the board moved this card from %q to %q, but it is waiting at the %q gate and no approval was recorded",
			event.From, event.To, column,
		)
		state.Gate = gate
		if err := commentGate(ctx, state, in, event, gate, why); err != nil {
			return nil, true, err
		}
		refused := RecordDecisionRequest{
			ID: "gate_refused:" + event.DeliveryID, Kind: "gate_refused",
			OccurredAt: workflow.Now(ctx),
			Outcome:    map[string]any{"column": gate.Column, "decision": gateRefuse}, Why: why,
			SourceDeliveryID: event.DeliveryID,
		}
		applyPrincipal(&refused, eventPrincipal(state, in, event))
		return nil, true, recordCardDecision(ctx, state, in, refused)
	}
	decision, why := approveGate(policy.Stage.Approvers, event)
	if decision != gateAdvance {
		// A move out of a human stage the card never recorded as a park is
		// recorded as one here, so the board and the card agree about where the
		// card is waiting and the next move out is judged the same way.
		state.Gate = gate
		if err := commentGate(ctx, state, in, event, gate, why); err != nil {
			return nil, true, err
		}
		refused := RecordDecisionRequest{
			ID: "gate_refused:" + event.DeliveryID, Kind: "gate_refused",
			OccurredAt: workflow.Now(ctx),
			Outcome:    map[string]any{"column": gate.Column, "decision": gateRefuse}, Why: why,
			SourceDeliveryID: event.DeliveryID,
		}
		applyPrincipal(&refused, eventPrincipal(state, in, event))
		return nil, true, recordCardDecision(ctx, state, in, refused)
	}
	p := eventPrincipal(state, in, event)
	approval := &Approval{
		Column:     column,
		Attempt:    attempt,
		By:         strings.TrimSpace(event.Actor),
		ActorType:  strings.TrimSpace(event.ActorType),
		Principal:  p,
		DeliveryID: event.DeliveryID,
		At:         workflow.Now(ctx),
	}
	state.Approvals = appendBounded(state.Approvals, *approval, MaxApprovals)
	state.Gate = nil
	approvalOutcome := map[string]any{
		"column": column, "attempt": attempt, "approver": approval.By,
		"decision": gateAdvance, "target": event.To,
	}
	if gate.Evidence != nil {
		approvalOutcome["evidence_verdict"] = gate.Evidence.Verdict
	}
	route := "advance"
	if event.To == column {
		route = "stay"
	} else if ranThisAttempt(*state, event.To) {
		route = "rework"
	} else if failure, ok := failureColumn(in, event.From); ok && failure == event.To {
		route = "rework"
	}
	approvalOutcome["route"] = route
	approved := RecordDecisionRequest{
		ID: "approval_recorded:" + event.DeliveryID, Kind: "approval_recorded",
		OccurredAt:       workflow.Now(ctx),
		Outcome:          approvalOutcome,
		Why:              "gate approved by " + approval.By,
		SourceDeliveryID: event.DeliveryID,
	}
	applyPrincipal(&approved, p)
	if err := recordCardDecision(ctx, state, in, approved); err != nil {
		return nil, false, err
	}
	return approval, false, nil
}

// parkGate records a card waiting at a human stage and posts the one comment
// that names who can let it through. It starts nothing. Evidence collection is
// gated for older card histories so their recorded park comment stays matched.
func parkGate(ctx workflow.Context, state *CardState, in Input, column string, event CardEvent, withEvidence, routing bool) error {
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
	advance, rework := gateOptions(in, *state, column)
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy:         cardRetryPolicy(),
	})
	if routing && strings.TrimSpace(policy.Stage.Reviewers) != "" {
		var assigned ReviewerAssignment
		if err := workflow.ExecuteActivity(actx, (*Activities).ResolveReviewer, ReviewerRequest{
			Card:      in.Card,
			Source:    policy.Stage.Reviewers,
			Approvers: append([]string(nil), policy.Stage.Approvers...),
			Members:   in.Members,
			Paths:     append([]string(nil), policy.Stage.ReviewerPaths...),
		}).Get(actx, &assigned); err != nil {
			return err
		}
		state.Gate.Assignee = assigned.Login
		state.Gate.AssigneeSource = assigned.Source
		state.Gate.AssigneeReason = assigned.Reason
	} else if routing {
		state.Gate.AssigneeReason = "reviewer routing is not configured"
	}
	var evidence *GateEvidence
	if withEvidence {
		claimID, token := claimFence(state)
		runIDs := make([]string, 0, len(state.Runs))
		for _, runID := range state.Runs {
			if strings.TrimSpace(runID) != "" {
				runIDs = append(runIDs, runID)
			}
		}
		var collected GateEvidence
		if err := workflow.ExecuteActivity(actx, (*Activities).CollectGateEvidence, GateEvidenceRequest{
			Card:           in.Card,
			ClaimID:        claimID,
			FencingToken:   token,
			Workspace:      in.Card.Workspace,
			RunIDs:         runIDs,
			RequiredChecks: append([]string(nil), in.RequiredChecks...),
		}).Get(actx, &collected); err != nil {
			return err
		}
		evidence = &collected
		state.Gate.Evidence = evidence
	}
	body := fmt.Sprintf(
		"This card is waiting at the %q stage for an approval.\n\nApprovers: %s.\n\n"+
			"Move the card out of %q to let it through. The move is recorded against the account that made it, "+
			"so a bot cannot approve by default.\n\nAdvance options: %s.\nRework options: %s.",
		column, approverNames(policy.Stage.Approvers), column,
		gateOptionNames(advance), gateReworkNames(rework, attemptCap(in)),
	)
	if routing {
		body += "\n\n" + reviewerLine(state.Gate) + " The approver list above still decides every move out."
	}
	if evidence != nil {
		body += "\n\n" + gateEvidenceText(evidence, advance, rework, attemptCap(in))
	}
	if routing {
		parked := RecordDecisionRequest{
			ID: "gate_parked:" + event.DeliveryID, Kind: "gate_parked",
			OccurredAt: workflow.Now(ctx),
			Outcome: map[string]any{
				"column": state.Gate.Column, "attempt": state.Gate.Attempt,
				"assignee": state.Gate.Assignee, "assignee_source": state.Gate.AssigneeSource,
			},
			Why:              "card parked at human gate",
			SourceDeliveryID: event.DeliveryID,
		}
		applyPrincipal(&parked, eventPrincipal(state, in, event))
		if err := recordCardDecision(ctx, state, in, parked); err != nil {
			return err
		}
	}
	return commentCard(ctx, state, in.Card, "gate-park:"+AttemptKey(column, attempt), body)
}

func reviewerLine(gate *GateState) string {
	if gate == nil {
		return "Reviewer: not assigned."
	}
	if strings.TrimSpace(gate.Assignee) != "" {
		source := strings.TrimSpace(gate.AssigneeSource)
		if source == "" {
			source = "configured source"
		}
		return fmt.Sprintf("Assigned reviewer: @%s (%s).", gate.Assignee, source)
	}
	reason := strings.TrimSpace(gate.AssigneeReason)
	if reason == "" {
		reason = "no reviewer was resolved"
	}
	return "Reviewer: not assigned (" + reason + ")."
}

// gateOptions splits the configured columns a person can move the card to out
// of a gate into the two effects R12 asks the comment to name: an advance to a
// stage this attempt has not run, and a rework back to one it already ran.
// The gate column itself is excluded, and names are ordered so the comment is
// deterministic across replays.
func gateOptions(in Input, state CardState, gateColumn string) (advance, rework []string) {
	columns := make([]string, 0, len(in.Columns))
	for column := range in.Columns {
		if column == gateColumn {
			continue
		}
		columns = append(columns, column)
	}
	sort.Strings(columns)
	for _, column := range columns {
		if ranThisAttempt(state, column) {
			rework = append(rework, column)
		} else {
			advance = append(advance, column)
		}
	}
	return advance, rework
}

func gateOptionNames(columns []string) string {
	if len(columns) == 0 {
		return "none"
	}
	quoted := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = fmt.Sprintf("%q", column)
	}
	return strings.Join(quoted, ", ")
}

func gateReworkNames(columns []string, cap int) string {
	if len(columns) == 0 {
		return "none"
	}
	return fmt.Sprintf("%s (starts a new attempt; max %d)", gateOptionNames(columns), cap)
}

// gateReminder is how long a parked card waits before its one reminder. Zero
// means the squad asked for none: a gate with no timeout waits quietly.
func gateReminder(in Input) time.Duration {
	seconds := in.Squad.Limits.HumanTimeoutSeconds
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// reminderDue reports whether the parked card still owes its reminder.
func reminderDue(state CardState, in Input) bool {
	return state.Gate != nil && !state.Gate.Reminded && gateReminder(in) > 0
}

// reminderWait is the time left before the reminder, never negative. Counting
// from the park time in the state rather than from the timer keeps the answer
// the same across a handoff: a card that hands off while parked still reminds
// once, at the same moment.
func reminderWait(ctx workflow.Context, state CardState, in Input) time.Duration {
	if state.Gate == nil {
		return 0
	}
	wait := state.Gate.Since.Add(gateReminder(in)).Sub(workflow.Now(ctx))
	if wait < 0 {
		return 0
	}
	return wait
}

// remindGate posts the one reminder a parked card gets. It is a status line,
// not a decision: the card stays parked, nothing starts, and no approval is
// recorded, because a timeout says the card is still waiting rather than that
// someone said yes.
func remindGate(ctx workflow.Context, state *CardState, in Input, routing bool) error {
	gate := state.Gate
	if gate == nil || gate.Reminded {
		return nil
	}
	gate.Reminded = true
	policy := in.Columns[gate.Column]
	body := fmt.Sprintf(
		"This card has been waiting at the %q gate since %s.\n\nApprovers: %s.\n\n"+
			"Nothing has started and nothing will until one of them moves the card out of %q. "+
			"This is the only reminder, and the card stays parked after it.",
		gate.Column, gate.Since.UTC().Format(time.RFC3339),
		approverNames(policy.Stage.Approvers), gate.Column,
	)
	if routing {
		body = fmt.Sprintf(
			"This card has been waiting at the %q gate since %s.\n\nApprovers: %s.\n%s\n\n"+
				"Nothing has started and nothing will until one of them moves the card out of %q. "+
				"This reminder does not approve anything; the card stays parked after it.",
			gate.Column, gate.Since.UTC().Format(time.RFC3339),
			approverNames(policy.Stage.Approvers), reviewerLine(gate), gate.Column,
		)
		if escalationDelay(in) > 0 {
			body += " An escalation reminder follows if the card is still parked."
		} else {
			body += " This is the only reminder for this park."
		}
	}
	return commentCard(ctx, state, in.Card, "gate-remind:"+AttemptKey(gate.Column, gate.Attempt), body)
}

// escalationDelay is the optional second reminder delay from park time. Zero
// means the squad asked for the single reminder only.
func escalationDelay(in Input) time.Duration {
	seconds := in.Squad.Limits.HumanEscalationSeconds
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

func escalationDue(state CardState, in Input) bool {
	return state.Gate != nil && !state.Gate.Escalated && escalationDelay(in) > 0
}

func escalationWait(ctx workflow.Context, state CardState, in Input) time.Duration {
	if state.Gate == nil {
		return 0
	}
	wait := state.Gate.Since.Add(escalationDelay(in)).Sub(workflow.Now(ctx))
	if wait < 0 {
		return 0
	}
	return wait
}

// escalateGate posts the bounded second reminder. It never moves the card,
// records an approval, or starts work.
func escalateGate(ctx workflow.Context, state *CardState, in Input) error {
	gate := state.Gate
	if gate == nil || gate.Escalated {
		return nil
	}
	gate.Escalated = true
	policy := in.Columns[gate.Column]
	contacts := policy.Stage.Escalation
	if len(contacts) == 0 {
		contacts = policy.Stage.Approvers
	}
	body := fmt.Sprintf(
		"Escalation: this card has been waiting at the %q gate since %s.\n\nApprovers: %s.\n%s\n"+
			"Escalation contacts: %s.\n\nNothing has started and nothing will until an approver moves the card out of %q. "+
			"This escalation is a status line, not an approval; the card stays parked after it.",
		gate.Column, gate.Since.UTC().Format(time.RFC3339),
		approverNames(policy.Stage.Approvers), reviewerLine(gate),
		approverNames(contacts), gate.Column,
	)
	if err := commentCard(ctx, state, in.Card, "gate-escalate:"+AttemptKey(gate.Column, gate.Attempt), body); err != nil {
		return err
	}
	escalated := RecordDecisionRequest{
		ID:         "gate_escalated:" + AttemptKey(gate.Column, gate.Attempt),
		Kind:       "gate_escalated",
		OccurredAt: workflow.Now(ctx),
		Outcome: map[string]any{
			"column": gate.Column, "attempt": gate.Attempt, "assignee": gate.Assignee,
		},
		Why: "second gate reminder sent",
	}
	return recordCardDecision(ctx, state, in, escalated)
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
	return commentCard(ctx, state, in.Card, "gate-refuse:"+event.DeliveryID, body)
}

// commentCard posts one card comment as an activity. A board that cannot be
// reached fails the step, so the delivery is retried rather than silently
// unrecorded.
func commentCard(ctx workflow.Context, state *CardState, card CardRef, marker, body string) error {
	claimID, token := claimFence(state)
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy:         cardRetryPolicy(),
	})
	var ignored any
	return workflow.ExecuteActivity(actx, (*Activities).CommentGate, GateCommentRequest{
		Card:         card,
		Marker:       marker,
		Body:         body,
		ClaimID:      claimID,
		FencingToken: token,
	}).Get(actx, &ignored)
}
