package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/boardroute"
	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

// maxHookBodyBytes caps a webhook body. A projects_v2_item delivery is small;
// the cap is the platform's, not the provider's.
const maxHookBodyBytes = 1 << 20

// CardStarter delivers a typed event to a card's workflow, starting it when it
// is not running.
type CardStarter interface {
	SignalWithStart(ctx context.Context, in cardworkflow.Input, event cardworkflow.CardEvent) error
}

// githubHook is the unified App webhook surface.
//
// Order matters: the body is read once and verified before it is decoded, then
// the verified event is dispatched to the board or pull intake. The pull
// handler runs on the same verified body rather than reading or verifying it
// again. GitHub allows ten seconds and does not redeliver automatically, so no
// model or pod work happens here.
func (h *handlers) githubHook(w http.ResponseWriter, r *http.Request) {
	deps := h.deps
	if len(deps.HookSecret) == 0 {
		writeProblem(w, r, http.StatusServiceUnavailable, "the webhook is not configured")
		return
	}

	body, ok := readHookBody(w, r)
	if !ok {
		return
	}
	if err := webhook.Verify(deps.HookSecret, r.Header.Get(webhook.SignatureHeader), body); err != nil {
		writeProblem(w, r, http.StatusUnauthorized, "the webhook signature does not match the body")
		return
	}

	// GitHub sends a `ping` when the hook is created and may send other events
	// if one is subscribed by mistake. A verified delivery the platform cannot
	// act on is accepted and ignored: answering an error would mark a healthy
	// hook as failing in the repository's delivery log.
	eventName := strings.TrimSpace(r.Header.Get(webhook.EventHeader))
	if eventName == "" {
		// Preserve the board route's original default for deliveries that omit
		// the event header.
		eventName = webhook.EventProjectsV2Item
	}
	switch eventName {
	case webhook.EventPullRequest, webhook.EventPullRequestReview:
		h.handlePullDelivery(w, r, body, eventName, true)
	case webhook.EventCheckRun:
		h.handleCheckRunDelivery(w, r, body)
	case webhook.EventProjectsV2Item, webhook.EventIssueComment:
		h.handleBoardDelivery(w, r, body, eventName)
	default:
		writeAccepted(w)
	}
}

// readHookBody reads the bounded webhook body. The same 1 MiB cap and problem
// messages serve both the unified route and the dedicated pull route.
func readHookBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxHookBodyBytes+1))
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "the webhook body could not be read")
		return nil, false
	}
	if len(body) > maxHookBodyBytes {
		writeProblem(w, r, http.StatusBadRequest, "the webhook body exceeds 1 MiB")
		return nil, false
	}
	return body, true
}

// handleBoardDelivery handles a verified board event. The delivery is checked
// against the durable record before a card is woken, and the handler returns as
// soon as the signal is delivered.
func (h *handlers) handleBoardDelivery(w http.ResponseWriter, r *http.Request, body []byte, eventName string) {
	deps := h.deps
	deliveryID := strings.TrimSpace(r.Header.Get(webhook.DeliveryHeader))
	if deliveryID == "" {
		writeProblem(w, r, http.StatusBadRequest, "the delivery id header is required")
		return
	}

	// A recorded delivery is answered without waking anything. This is what
	// keeps a redelivery from starting a new generation of a closed card.
	if deps.Deliveries != nil {
		handled, err := deps.Deliveries.Handled(r.Context(), deliveryID)
		if err != nil {
			h.hookError(r, "read delivery record failed", err)
			writeProblem(w, r, http.StatusInternalServerError, "could not read the delivery record")
			return
		}
		if handled {
			writeAccepted(w)
			return
		}
	}

	var result webhook.Result
	var err error
	if eventName == webhook.EventIssueComment {
		result, err = webhook.DecodeIssueComment(deliveryID, body, time.Now())
		if err != nil {
			if errors.Is(err, webhook.ErrIssueCommentIgnored) {
				writeAccepted(w)
				return
			}
			writeProblem(w, r, http.StatusBadRequest, err.Error())
			return
		}
		// A comment that does not start the command is ignored before anything
		// is signalled. A malformed /answer is still a command: it wakes the
		// card so the workflow can refuse it with a comment.
		if _, isCommand := webhook.ParseComment(result.Event.CommentBody); !isCommand {
			writeAccepted(w)
			return
		}
		if deps.IssueCards == nil {
			writeProblem(w, r, http.StatusServiceUnavailable, "issue comment routing is not configured")
			return
		}
		link, found, lookupErr := deps.IssueCards.LookupIssue(r.Context(), result.Event.IssueNodeID)
		if lookupErr != nil {
			h.hookError(r, "lookup issue mapping failed", lookupErr)
			writeProblem(w, r, http.StatusInternalServerError, "could not resolve the issue mapping")
			return
		}
		if !found {
			writeAccepted(w)
			return
		}
		result.Provider = link.Provider
		if result.Provider == "" {
			result.Provider = webhook.ProviderGitHub
		}
		result.Project = link.Project
		result.Item = link.Item
		result.CardKey = link.CardKey
	} else {
		decoder := deps.HookDecoder
		if decoder == nil {
			decoder = webhook.GitHub{}
		}
		result, err = decoder.Decode(deliveryID, body, time.Now())
		if err != nil {
			if errors.Is(err, webhook.ErrNotAColumnChange) {
				writeAccepted(w)
				return
			}
			writeProblem(w, r, http.StatusBadRequest, err.Error())
			return
		}
	}

	// An unknown project is ignored: a delivery for a board this platform does
	// not route is not an error, and the answer must not enumerate boards.
	entry, ok := deps.BoardRoutes.Lookup(result.Provider, result.Project)
	if !ok || entry.Squad == nil {
		if deps.Logger != nil {
			deps.Logger.Info("webhook ignored an unrouted board",
				"provider", result.Provider, "project", result.Project, "delivery", deliveryID)
		}
		writeAccepted(w)
		return
	}
	card := cardworkflow.CardRef{
		Workspace: entry.Workspace,
		Project:   result.Project,
		Item:      result.Item,
	}
	if eventName == webhook.EventIssueComment && result.CardKey != "" && card.Key() != result.CardKey {
		// The board route resolved a different workspace than the one the
		// issue mapping names, so signalling this card would cross workspaces.
		writeAccepted(w)
		return
	}
	if deps.CardStarter == nil {
		h.hookError(r, "no card starter configured", errors.New("cardworkflow starter is nil"))
		writeProblem(w, r, http.StatusInternalServerError, "the card workflow is not configured")
		return
	}

	// The sender is resolved through the workspace's pinned member directory
	// and pinned on the event, so a later members.yaml publish cannot rewrite
	// who acted.
	result.Event.Principal = principal.Resolve(
		entry.Workspace, result.Event.Actor, result.Event.ActorType, entry.Members,
	)

	input := inputForEntry(entry, card)
	if err := deps.CardStarter.SignalWithStart(r.Context(), input, result.Event); err != nil {
		h.hookError(r, "signal card workflow failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not deliver the event to the card")
		return
	}
	writeAccepted(w)
}

// inputForEntry builds the pinned card workflow input from one board route
// entry and card reference.
func inputForEntry(entry boardroute.Entry, card cardworkflow.CardRef) cardworkflow.Input {
	return cardworkflow.Input{
		Card:          card,
		PolicyVersion: entry.PolicyVersion,
		Squad:         *entry.Squad,
		Columns:       columnsFor(*entry.Squad),
		// The board's failure column travels with the squad: a card reads a
		// failed move against it when the stage names no on_failure.
		FailureColumn: entry.FailureColumn,
		SuccessColumn: entry.SuccessColumn,
		// The leader agent travels with the squad it was resolved with, so a
		// leader stage calls the model and prompt this card was pinned to.
		Leader: cardworkflow.LeaderSpec{
			Agent:        entry.Leader.Name,
			Model:        entry.Leader.Model,
			Instructions: entry.Leader.Instructions,
		},
		Lessons:        entry.Lessons,
		Members:        entry.Members,
		Policy:         entry.Policy,
		RequiredChecks: append([]string(nil), entry.RequiredChecks...),
	}
}

// columnsFor keys the squad's stages by the board's column display name.
//
// The option id is left empty here on purpose: the route does not read the
// board, so it cannot resolve one. The card workflow resolves every configured
// column on the first event and pins the ids into its state.
func columnsFor(squad factory.Squad) map[string]cardworkflow.Column {
	columns := make(map[string]cardworkflow.Column, len(squad.Stages))
	for _, stage := range squad.Stages {
		columns[stage.Column] = cardworkflow.Column{Stage: stage}
	}
	return columns
}

func (h *handlers) hookError(r *http.Request, message string, err error) {
	if h.deps.Logger != nil {
		h.deps.Logger.Error(message, "path", r.URL.Path, "error", err)
	}
}

func writeAccepted(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte(`{"status":"accepted"}` + "\n"))
}
