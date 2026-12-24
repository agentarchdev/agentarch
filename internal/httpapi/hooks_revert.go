package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/prread"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

// workspaceForRepository returns the one workspace allowed to use repository.
// Zero or multiple matches are ambiguous and intake does nothing.
func workspaceForRepository(repositories map[string][]string, repository string) string {
	repository = strings.TrimSpace(repository)
	if repository == "" {
		return ""
	}
	matches := make([]string, 0, 1)
	for workspace, repos := range repositories {
		for _, candidate := range repos {
			if strings.EqualFold(strings.TrimSpace(candidate), repository) {
				matches = append(matches, workspace)
				break
			}
		}
	}
	if len(matches) != 1 {
		return ""
	}
	sort.Strings(matches)
	return matches[0]
}

// handleMergedRevert turns a merged revert pull request that names a linked
// AgentArch run pull request into one revert lesson signal. It never starts a
// run or fails a card.
func (h *handlers) handleMergedRevert(
	w http.ResponseWriter,
	r *http.Request,
	result webhook.PullResult,
	class webhook.PullClassification,
	target webhook.RevertTarget,
	deliveryID string,
) {
	deps := h.deps
	recordID := "revert:" + strings.TrimSpace(deliveryID)
	if deps.Deliveries != nil && recordID != "revert:" {
		handled, err := deps.Deliveries.Handled(r.Context(), recordID)
		if err != nil {
			h.hookError(r, "read revert delivery record failed", err)
			writeProblem(w, r, http.StatusInternalServerError, "could not read the delivery record")
			return
		}
		if handled {
			writeAccepted(w)
			return
		}
	}
	targetRepo := strings.TrimSpace(target.Repository)
	if targetRepo == "" {
		targetRepo = result.Repository
	}
	if !strings.EqualFold(targetRepo, result.Repository) {
		h.logPRNotLinked(result, deliveryID, fmt.Sprintf(
			"revert target #%d is in another repository", target.PullRequest))
		writeAccepted(w)
		return
	}
	workspace := workspaceForRepository(deps.Repositories, result.Repository)
	if workspace == "" {
		h.logPRNotLinked(result, deliveryID, fmt.Sprintf(
			"revert target repository is not mapped to one workspace for #%d", target.PullRequest))
		writeAccepted(w)
		return
	}
	if deps.PRRead == nil {
		h.hookError(r, "no pull request reader configured for revert intake",
			errors.New("pull request reader is nil"))
		writeProblem(w, r, http.StatusInternalServerError, "the pull request reader is not configured")
		return
	}
	targetPR, err := deps.PRRead.PullRequest(r.Context(), workspace, result.Repository, target.PullRequest)
	if err != nil {
		var apiErr *prread.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			h.logPRNotLinked(result, deliveryID, fmt.Sprintf("revert target #%d was not found", target.PullRequest))
			writeAccepted(w)
			return
		}
		h.hookError(r, "read revert target pull request failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not read the reverted pull request")
		return
	}
	if targetPR.Number > 0 && targetPR.Number != target.PullRequest {
		h.logPRNotLinked(result, deliveryID, "revert target response named another pull request")
		writeAccepted(w)
		return
	}
	if baseRepo := strings.TrimSpace(targetPR.Base.Repo.FullName); baseRepo != "" &&
		!strings.EqualFold(baseRepo, result.Repository) {
		h.logPRNotLinked(result, deliveryID, "revert target pull request belongs to another repository")
		writeAccepted(w)
		return
	}
	runID := webhook.RunIDFromBranchAndBody(targetPR.Head.Ref, targetPR.Body)
	if runID == "" {
		h.logPRNotLinked(result, deliveryID, fmt.Sprintf(
			"revert target #%d names no run id", target.PullRequest))
		writeAccepted(w)
		return
	}
	if deps.RunMeta == nil {
		h.hookError(r, "no run metadata recorder configured", errors.New("runmeta recorder is nil"))
		writeProblem(w, r, http.StatusInternalServerError, "the run metadata store is not configured")
		return
	}
	meta, err := deps.RunMeta.Get(r.Context(), runID)
	if err != nil {
		if errors.Is(err, runmeta.ErrNotFound) {
			h.logPRNotLinked(result, deliveryID, "no run metadata for "+runID)
			writeAccepted(w)
			return
		}
		h.hookError(r, "read run metadata failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not read the run metadata")
		return
	}
	if meta.RunID == "" {
		meta.RunID = runID
	}
	if meta.Workspace != workspace || meta.Workspace == "" ||
		!strings.EqualFold(strings.TrimSpace(meta.Repository), strings.TrimSpace(result.Repository)) {
		h.logPRNotLinked(result, deliveryID, "run metadata repository or workspace does not match the revert target")
		writeAccepted(w)
		return
	}
	if deps.Factory == nil {
		h.hookError(r, "no factory provider configured", errors.New("factory provider is nil"))
		writeProblem(w, r, http.StatusInternalServerError, "the workspace configuration is not configured")
		return
	}
	snapshot, err := deps.Factory.Current(r.Context(), meta.Workspace)
	if err != nil {
		if errors.Is(err, factory.ErrNotConfigured) {
			h.logPRNotLinked(result, deliveryID, "workspace "+meta.Workspace+" is not configured")
			writeAccepted(w)
			return
		}
		h.hookError(r, "read workspace snapshot failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not read the workspace configuration")
		return
	}
	if snapshot.Workspace != "" && snapshot.Workspace != meta.Workspace {
		h.logPRNotLinked(result, deliveryID, "workspace snapshot belongs to another workspace")
		writeAccepted(w)
		return
	}

	revertURL := pullURLFromParts(result.Repository, result.PullRequest.Number, result.PullRequest.HTMLURL)
	reason := fmt.Sprintf("Reverted by %s", revertURL)
	if title := normalizeIntakeReason(result.PullRequest.Title); title != "" {
		reason += ": " + title
	}
	if body := normalizeIntakeReason(result.PullRequest.Body); body != "" {
		reason += " — " + body
	}
	reason = clipRunes(normalizeIntakeReason(reason), rejection.MaxReasonChars)
	reviewer := sanitizeActorLabel(result.Sender.Login, "merge-event")
	eventKey := fmt.Sprintf("%s#revert-pr-%d", strings.ToLower(strings.TrimSpace(result.Repository)), result.PullRequest.Number)
	signal := rejection.Signal{
		RejectionID:      rejection.ID(rejection.SourceRevert, eventKey),
		Source:           rejection.SourceRevert,
		ProviderEventKey: eventKey,
		DeliveryID:       result.DeliveryID,
		Workspace:        meta.Workspace,
		RunID:            meta.RunID,
		Repository:       result.Repository,
		PullRequest:      target.PullRequest,
		PullRequestURL:   pullURLFromParts(result.Repository, target.PullRequest, targetPR.HTMLURL),
		Reviewer:         reviewer,
		ReceivedAt:       result.DecisionTime(),
		Disposition:      rejection.DispositionPRReverted,
		Reason:           reason,
	}
	if err := signal.Validate(); err != nil {
		h.hookError(r, "merged revert signal is invalid", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not build the revert lesson signal")
		return
	}
	if deps.Rejections == nil {
		h.hookError(r, "no rejection signal store configured", errors.New("rejection signal recorder is nil"))
		writeProblem(w, r, http.StatusInternalServerError, "the rejection signal store is not configured")
		return
	}
	if _, err := deps.Rejections.RecordSignal(r.Context(), signal); err != nil {
		h.hookError(r, "record revert lesson signal failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not record the revert lesson signal")
		return
	}
	actor := principal.Resolve(meta.Workspace, result.Sender.Login, result.Sender.Type, memberDirectory(snapshot.Members))
	if err := h.appendIntakeDecision(r.Context(), signal, meta, result.Repository,
		target.PullRequest, signal.PullRequestURL, snapshot.Members, actor, map[string]any{
			"kind":                      string(class.Kind),
			"revert_pull_request":       result.PullRequest.Number,
			"revert_pull_request_url":   revertURL,
			"revert_pull_request_title": clipRunes(normalizeIntakeReason(result.PullRequest.Title), 200),
		}); err != nil {
		h.hookError(r, "record revert decision failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not record the revert decision")
		return
	}
	if _, err := h.revertFixCard(r.Context(), meta.Workspace, result.Repository, snapshot,
		target.PullRequest, targetPR.Title, signal.PullRequestURL, revertURL, reason, eventKey); err != nil {
		h.hookError(r, "create revert fix card failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not create the revert fix card")
		return
	}
	if resolveRole(meta, snapshot) == "" {
		if writer, ok := deps.Rejections.(rejectionRecordWriter); ok {
			original := result
			original.Review = nil
			original.PullRequest.Number = target.PullRequest
			original.PullRequest.HTMLURL = signal.PullRequestURL
			original.PullRequest.Body = targetPR.Body
			original.PullRequest.Head.Ref = targetPR.Head.Ref
			original.PullRequest.Head.SHA = targetPR.Head.SHA
			cardURL := h.resolveUnresolvedCardURL(r.Context(), meta, signal.RejectionID)
			record := buildRoleUnresolvedRecord(original, class, meta, signal, cardURL)
			if _, err := writer.RecordRejection(r.Context(), record); err != nil {
				h.hookError(r, "record revert role-unresolved rejection failed", err)
				writeProblem(w, r, http.StatusInternalServerError, "could not record the revert rejection")
				return
			}
		}
		h.recordRevertDelivery(w, r, recordID)
		return
	}
	if deps.LessonStarter == nil {
		h.hookError(r, "no lesson starter configured", errors.New("lesson starter is nil"))
		writeProblem(w, r, http.StatusInternalServerError, "the lesson workflow is not configured")
		return
	}
	if err := deps.LessonStarter.StartLesson(r.Context(), signal.RejectionID); err != nil {
		h.hookError(r, "start revert lesson workflow failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not start the revert lesson workflow")
		return
	}
	h.recordRevertDelivery(w, r, recordID)
}

func (h *handlers) recordRevertDelivery(w http.ResponseWriter, r *http.Request, recordID string) {
	if h.deps.Deliveries != nil {
		if _, err := h.deps.Deliveries.Record(r.Context(), recordID); err != nil {
			h.hookError(r, "record revert delivery failed", err)
			writeProblem(w, r, http.StatusInternalServerError, "could not record the delivery")
			return
		}
	}
	writeAccepted(w)
}

func memberDirectory(members *factory.MemberDirectory) factory.MemberDirectory {
	if members == nil {
		return factory.MemberDirectory{}
	}
	return *members
}
