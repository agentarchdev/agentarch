package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

// handleCheckRunDelivery handles a verified check_run delivery on the unified
// App route. It only decodes and routes: the linked pull request's open state
// and current head are resolved later by the card workflow activity.
func (h *handlers) handleCheckRunDelivery(w http.ResponseWriter, r *http.Request, body []byte) {
	deps := h.deps
	deliveryID := strings.TrimSpace(r.Header.Get(webhook.DeliveryHeader))
	if deliveryID == "" {
		writeProblem(w, r, http.StatusBadRequest, "the delivery id header is required")
		return
	}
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
	result, err := webhook.DecodeCheckRun(
		webhook.EventCheckRun, deliveryID, body, time.Now(), deps.BoardLogins...,
	)
	if err != nil {
		switch {
		case errors.Is(err, webhook.ErrCheckRunIgnored), errors.Is(err, webhook.ErrNotCheckRunEvent):
			if deps.Logger != nil {
				deps.Logger.Info("check_run webhook ignored delivery",
					"reason", err.Error(), "delivery", deliveryID)
			}
			writeAccepted(w)
			return
		default:
			writeProblem(w, r, http.StatusBadRequest, err.Error())
			return
		}
	}
	if deps.RunMeta == nil {
		h.hookError(r, "no run metadata recorder configured", errors.New("runmeta recorder is nil"))
		writeProblem(w, r, http.StatusInternalServerError, "the run metadata store is not configured")
		return
	}
	meta, err := deps.RunMeta.Get(r.Context(), result.RunID)
	if err != nil {
		if errors.Is(err, runmeta.ErrNotFound) {
			if deps.Logger != nil {
				deps.Logger.Info("pr_not_linked",
					"pull_request", result.PullRequestNumber, "repository", result.Repository,
					"delivery", deliveryID, "reason", "no run metadata for "+result.RunID)
			}
			writeAccepted(w)
			return
		}
		h.hookError(r, "read run metadata failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not read the run metadata")
		return
	}
	if meta.RunID == "" {
		meta.RunID = result.RunID
	}
	if meta.Workspace == "" || !strings.EqualFold(strings.TrimSpace(meta.Repository), strings.TrimSpace(result.Repository)) {
		if deps.Logger != nil {
			deps.Logger.Info("pr_not_linked",
				"pull_request", result.PullRequestNumber, "repository", result.Repository,
				"delivery", deliveryID, "reason", "run metadata repository or workspace does not match the check_run")
		}
		writeAccepted(w)
		return
	}
	if result.PullRequestMissing {
		resolved, ok, err := h.resolveCheckRunPullRequest(r.Context(), meta.Workspace, result)
		if err != nil {
			h.hookError(r, "resolve check_run pull request failed", err)
			writeProblem(w, r, http.StatusInternalServerError, "could not resolve the check_run pull request")
			return
		}
		if !ok {
			if deps.Logger != nil {
				deps.Logger.Info("pr_not_linked",
					"pull_request", result.PullRequestNumber, "repository", result.Repository,
					"delivery", deliveryID, "reason", "no open same-repository pull request for the managed check_run branch")
			}
			writeAccepted(w)
			return
		}
		result.PullRequestNumber = resolved.Number
		result.PullRequestURL = strings.TrimSpace(resolved.HTMLURL)
		if result.PullRequestURL == "" {
			result.PullRequestURL = fmt.Sprintf("https://github.com/%s/pull/%d", result.Repository, result.PullRequestNumber)
		}
		result.PullRequestMissing = false
	}
	feedback := &runs.PRFeedback{
		Source:            runs.FeedbackSourceCheckRun,
		Repository:        result.Repository,
		PullRequestNumber: result.PullRequestNumber,
		Branch:            result.HeadRef,
		HeadSHA:           result.HeadSHA,
		CheckName:         result.CheckName,
		CheckConclusion:   result.CheckConclusion,
		CheckApp:          result.CheckApp,
		CheckAppID:        result.CheckAppID,
		CheckAppSlug:      result.CheckAppSlug,
		CheckAppName:      result.CheckAppName,
		CheckSuiteApp:     result.CheckSuiteApp,
		CheckSuiteAppID:   result.CheckSuiteAppID,
		CheckSuiteAppSlug: result.CheckSuiteAppSlug,
		CheckSuiteAppName: result.CheckSuiteAppName,
		OriginalRunID:     result.RunID,
		Actor:             result.Sender.Login,
		ActorType:         result.Sender.Type,
		Text:              boundPRFeedbackText(result.Text),
	}
	if err := h.signalPRFeedback(
		r.Context(), deliveryID, meta, feedback, result.Sender, webhook.EventCheckRun,
		result.Action, result.DecisionTime(), true,
	); err != nil {
		h.hookError(r, "signal card workflow failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not deliver the event to the card")
		return
	}
	writeAccepted(w)
}

// resolveCheckRunPullRequest is the documented fallback for a GitHub
// check_run or check_suite payload whose pull_requests arrays are both empty.
// It reads the one open pull request for the managed run branch through the
// bounded read-only client and accepts it only when the head repository,
// branch and commit still match the check_run.
func (h *handlers) resolveCheckRunPullRequest(
	ctx context.Context, workspace string, result webhook.CheckRunResult,
) (PRHead, bool, error) {
	if h.deps.PRHeads == nil {
		return PRHead{}, false, nil
	}
	pr, found, err := h.deps.PRHeads.PullRequestByHead(
		ctx, workspace, result.Repository, result.HeadRef, result.HeadSHA,
	)
	if err != nil {
		return PRHead{}, false, err
	}
	if !found || pr.Number <= 0 {
		return PRHead{}, false, nil
	}
	if state := strings.ToLower(strings.TrimSpace(pr.State)); state != "" && state != "open" {
		return PRHead{}, false, nil
	}
	if !webhook.SameRepositoryHead(result.Repository, pr.HeadRepo) {
		return PRHead{}, false, nil
	}
	if pr.BaseRepo != "" && !strings.EqualFold(strings.TrimSpace(pr.BaseRepo), result.Repository) {
		return PRHead{}, false, nil
	}
	if pr.HeadRef != "" && !strings.EqualFold(strings.TrimSpace(pr.HeadRef), result.HeadRef) {
		return PRHead{}, false, nil
	}
	if pr.HeadSHA != "" && !strings.EqualFold(strings.TrimSpace(pr.HeadSHA), result.HeadSHA) {
		return PRHead{}, false, nil
	}
	return pr, true, nil
}

// signalPRFeedback joins one PR feedback event to its card and signals the
// card workflow. When failOnError is false (the review path keeps its existing
// rejection/lesson answer), a missing route or signal error is logged and does
// not change the response.
func (h *handlers) signalPRFeedback(
	ctx context.Context, deliveryID string, meta runmeta.Record, feedback *runs.PRFeedback, sender webhook.Actor,
	eventName, action string, occurred time.Time, failOnError bool,
) error {
	deps := h.deps
	logSkip := func(reason string, err error) error {
		if deps.Logger != nil {
			attrs := []any{
				"reason", reason, "workspace", meta.Workspace, "project", meta.CardProject,
				"item", meta.CardItem, "pull_request", feedback.PullRequestNumber,
				"repository", feedback.Repository,
			}
			if err != nil {
				attrs = append(attrs, "error", err)
			}
			deps.Logger.Info("pr_feedback not signalled", attrs...)
		}
		if failOnError && err != nil {
			return err
		}
		return nil
	}
	if strings.TrimSpace(deliveryID) == "" {
		return logSkip("missing delivery identity", nil)
	}
	if deps.CardStarter == nil || deps.BoardRoutes == nil {
		return logSkip("card starter or board route index is not configured", nil)
	}
	if strings.TrimSpace(meta.CardItem) == "" || strings.TrimSpace(meta.CardProject) == "" {
		return logSkip("run metadata names no card", nil)
	}
	provider := strings.TrimSpace(meta.CardProvider)
	if provider == "" {
		provider = webhook.ProviderGitHub
	}
	entry, ok := deps.BoardRoutes.Lookup(provider, meta.CardProject)
	if !ok || entry.Squad == nil || entry.Workspace != meta.Workspace {
		return logSkip("no routed workspace board matches the run metadata card", nil)
	}
	card := cardworkflow.CardRef{Workspace: entry.Workspace, Project: meta.CardProject, Item: meta.CardItem}
	actor := principal.Resolve(entry.Workspace, sender.Login, sender.Type, entry.Members)
	event := cardworkflow.CardEvent{
		DeliveryID: deliveryID,
		Kind:       cardworkflow.EventPRFeedback,
		Actor:      sender.Login,
		ActorType:  sender.Type,
		OccurredAt: occurred,
		Event:      eventName,
		Action:     action,
		Repository: feedback.Repository,
		Principal:  actor,
		PRFeedback: feedback,
	}
	input := inputForEntry(entry, card)
	if err := deps.CardStarter.SignalWithStart(ctx, input, event); err != nil {
		return logSkip("signal card workflow failed", err)
	}
	return nil
}

func boundPRFeedbackText(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= runs.MaxPRFeedbackRunes {
		return value
	}
	return strings.TrimSpace(string(runes[:runs.MaxPRFeedbackRunes-1])) + "…"
}
