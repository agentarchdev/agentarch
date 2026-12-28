package cardworkflow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/commentcmd"
	"github.com/agentarchdev/agentarch/internal/delivery"
	"github.com/agentarchdev/agentarch/internal/principal"
)

// eventPrincipal returns the principal pinned on the event, resolving it
// through the card's pinned member directory when the hook did not pin one.
func eventPrincipal(state *CardState, in Input, event CardEvent) principal.Principal {
	if !event.Principal.IsZero() {
		return event.Principal
	}
	return principal.Resolve(in.Card.Workspace, event.Actor, event.ActorType, in.Members)
}

// requesterFromPrincipal converts a principal to the claim requester shape.
func requesterFromPrincipal(p principal.Principal) cardclaim.Requester {
	if p.IsZero() {
		return cardclaim.Requester{}
	}
	return cardclaim.Requester{
		Kind:       p.Kind,
		ID:         p.ID,
		Login:      p.Login,
		ActorType:  p.ActorType,
		Resolution: p.Resolution,
	}
}

// applyPrincipal fills the actor fields of a decision request from a principal.
func applyPrincipal(req *RecordDecisionRequest, p principal.Principal) {
	if p.IsZero() {
		return
	}
	req.ActorKind = p.Kind
	req.ActorID = p.ID
	req.ActorLogin = p.Login
	req.ActorType = p.ActorType
	req.ActorResolution = p.Resolution
}

// intakeForEvent builds the delivery intake record written once per accepted
// delivery. A missing payload digest is computed from the event so a manually
// constructed test event still records a stable digest. Command facts are set
// by the caller, which knows the delivery's replay gate.
func intakeForEvent(in Input, event CardEvent, p principal.Principal, at time.Time) delivery.Intake {
	if at.IsZero() {
		at = event.OccurredAt
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	digest := event.PayloadDigest
	if digest == "" {
		raw, err := json.Marshal(event)
		if err == nil {
			sum := sha256.Sum256(raw)
			digest = hex.EncodeToString(sum[:])
		}
	}
	eventName := event.Event
	if eventName == "" {
		switch event.Kind {
		case EventIssueComment:
			eventName = "issue_comment"
		case EventPRFeedback:
			eventName = "pr_feedback"
		case EventPRMerged:
			eventName = "pull_request"
		case EventReconcile:
			eventName = "reconcile"
		case EventSpecialistResult:
			eventName = "specialist_result"
		default:
			eventName = "projects_v2_item"
		}
	}
	return delivery.Intake{
		DeliveryID: event.DeliveryID,
		Provider:   "github",
		Event:      eventName,
		Action:     event.Action,
		Sender: delivery.Sender{
			Login:  event.Actor,
			Type:   event.ActorType,
			ID:     event.ActorID,
			NodeID: event.ActorNodeID,
		},
		Principal: p,
		Card: delivery.CardTarget{
			Workspace: in.Card.Workspace,
			Provider:  "github",
			Project:   in.Card.Project,
			Item:      in.Card.Item,
		},
		PayloadDigest: digest,
		ReceivedAt:    at.UTC(),
		Outcome:       "accepted",
	}
}

// Bounds for command fact fields that do not already have a parser cap. The
// reason and the /answer ids are capped by commentcmd, and these keep the
// board columns, repository and comment ids from growing without limit.
const (
	maxColumnFactChars  = 200
	maxCommentFactChars = 200
	maxProblemFactChars = 300
)

// commandFactsForEvent extracts the bounded command facts of one delivery. An
// issue comment records the parsed /answer command even when the parse is
// malformed or the workflow later refuses it; a board event records the move.
func commandFactsForEvent(event CardEvent) *delivery.CommandFacts {
	if event.Kind == EventIssueComment {
		facts := &delivery.CommandFacts{
			CommentID:  cutFact(event.CommentID, maxCommentFactChars),
			Repository: cutFact(event.Repository, maxCommentFactChars),
		}
		command, isCommand := commentcmd.ParseComment(event.CommentBody)
		if !isCommand {
			facts.Kind = "comment"
			return facts
		}
		facts.Kind = "answer"
		facts.QuestionID = cutFact(command.QuestionID, commentcmd.MaxQuestionIDChars)
		facts.OptionID = cutFact(command.OptionID, commentcmd.MaxOptionIDChars)
		facts.Reason = cutFact(command.Reason, commentcmd.MaxReasonChars)
		facts.Valid = command.Valid
		facts.Problem = cutFact(command.Problem, maxProblemFactChars)
		return facts
	}
	if (event.Kind == EventPRFeedback || event.Kind == EventPRMerged) && event.PRFeedback != nil {
		fb := event.PRFeedback
		facts := &delivery.CommandFacts{
			Kind:       "pr_feedback",
			Repository: cutFact(fb.Repository, maxCommentFactChars),
			Problem:    cutFact(fb.CheckConclusion, maxProblemFactChars),
		}
		if fb.Source != "" {
			facts.Reason = cutFact(fb.Source, maxProblemFactChars)
		}
		return facts
	}
	return &delivery.CommandFacts{
		Kind: "move",
		From: cutFact(event.From, maxColumnFactChars),
		To:   cutFact(event.To, maxColumnFactChars),
	}
}

// cutFact trims and cuts a fact to at most max runes so the durable intake
// record stays bounded.
func cutFact(value string, max int) string {
	value = strings.TrimSpace(value)
	if max <= 0 || utf8.RuneCountInString(value) <= max {
		return value
	}
	return strings.TrimSpace(string([]rune(value)[:max]))
}
