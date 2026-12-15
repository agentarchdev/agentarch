package cardworkflow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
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
// constructed test event still records a stable digest.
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
		if event.Kind == EventIssueComment {
			eventName = "issue_comment"
		} else {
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
