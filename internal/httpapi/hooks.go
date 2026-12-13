package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/factory"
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

// githubHook is the board's inbound surface.
//
// Order matters: the body is read once and verified before it is decoded, the
// delivery is checked against the durable record before a card is woken, and
// the handler returns as soon as the signal is delivered. GitHub allows ten
// seconds and does not redeliver automatically, so no model or pod work
// happens here.
func (h *handlers) githubHook(w http.ResponseWriter, r *http.Request) {
	deps := h.deps
	if len(deps.HookSecret) == 0 {
		writeProblem(w, r, http.StatusServiceUnavailable, "the webhook is not configured")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxHookBodyBytes+1))
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "the webhook body could not be read")
		return
	}
	if len(body) > maxHookBodyBytes {
		writeProblem(w, r, http.StatusBadRequest, "the webhook body exceeds 1 MiB")
		return
	}

	if err := webhook.Verify(deps.HookSecret, r.Header.Get(webhook.SignatureHeader), body); err != nil {
		writeProblem(w, r, http.StatusUnauthorized, "the webhook signature does not match the body")
		return
	}

	// GitHub sends a `ping` when the hook is created and may send other events
	// if one is subscribed by mistake. A verified delivery the board cannot act
	// on is accepted and ignored: answering an error would mark a healthy hook
	// as failing in the repository's delivery log.
	if event := strings.TrimSpace(r.Header.Get(webhook.EventHeader)); event != "" && event != webhook.EventProjectsV2Item {
		writeAccepted(w)
		return
	}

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

	decoder := deps.HookDecoder
	if decoder == nil {
		decoder = webhook.GitHub{}
	}
	result, err := decoder.Decode(deliveryID, body, time.Now())
	if err != nil {
		if errors.Is(err, webhook.ErrNotAColumnChange) {
			writeAccepted(w)
			return
		}
		writeProblem(w, r, http.StatusBadRequest, err.Error())
		return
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
	if deps.CardStarter == nil {
		h.hookError(r, "no card starter configured", errors.New("cardworkflow starter is nil"))
		writeProblem(w, r, http.StatusInternalServerError, "the card workflow is not configured")
		return
	}

	input := cardworkflow.Input{
		Card: cardworkflow.CardRef{
			Workspace: entry.Workspace,
			Project:   result.Project,
			Item:      result.Item,
		},
		PolicyVersion: entry.PolicyVersion,
		Squad:         *entry.Squad,
		Columns:       columnsFor(*entry.Squad),
		// The card bounds a child's reservation by the workspace's own window
		// ceiling, and by the deployment's only when the workspace declares
		// none: a workspace that runs thirty-minute work must not hold a
		// reservation for the platform's day.
		MaxRunSeconds: maxRunSeconds(entry.MaxRunSeconds, deps.PolicyMaxTimeoutSeconds),
		// The leader agent travels with the squad it was resolved with, so a
		// leader stage calls the model and prompt this card was pinned to.
		Leader: cardworkflow.LeaderSpec{
			Agent:        entry.Leader.Name,
			Model:        entry.Leader.Model,
			Instructions: entry.Leader.Instructions,
		},
	}
	if err := deps.CardStarter.SignalWithStart(r.Context(), input, result.Event); err != nil {
		h.hookError(r, "signal card workflow failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not deliver the event to the card")
		return
	}
	writeAccepted(w)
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

// maxRunSeconds prefers the workspace's own ceiling over the deployment's.
func maxRunSeconds(workspace, deployment int) int {
	if workspace > 0 {
		return workspace
	}
	return deployment
}
