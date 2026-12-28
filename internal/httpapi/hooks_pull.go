package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/cardref"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/specialistworkflow"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

// SpecialistPullStarter starts cardless specialist workflows from PR events.
type SpecialistPullStarter interface {
	StartPullRequest(ctx context.Context, req specialistworkflow.PullRequestInput) (string, error)
}

// CardResolver resolves one workspace's read-only card reader, matching the
// board.CardReader seam the lesson activities use. Nil is a conservative
// fallback: the hook still writes the terminal record without fabricating a
// card URL from refs.
type CardResolver func(ctx context.Context, workspace string) (board.CardReader, error)

// LessonStarter starts the lesson loop's workflows. Both methods must use a
// deterministic workflow id derived from rejectionID:
//
//	StartLesson      -> "lesson-" + rejectionID
//	StartRetire      -> "lesson-retire-" + rejectionID
//
// A repeated start of an existing execution is a success, so a redelivery can
// heal a start that previously failed without creating a second execution.
type LessonStarter interface {
	StartLesson(ctx context.Context, rejectionID string) error
	StartRetire(ctx context.Context, rejectionID string) error
}

// LessonWorkflowID is the idempotent Temporal workflow id for one rejection's
// lesson turn.
func LessonWorkflowID(rejectionID string) string {
	return "lesson-" + strings.TrimSpace(rejectionID)
}

// LessonRetireWorkflowID is the idempotent Temporal workflow id for retiring
// a candidate after a review dismissal. It differs from LessonWorkflowID
// because a submitted and a dismissed review share the rejection id.
func LessonRetireWorkflowID(rejectionID string) string {
	return "lesson-retire-" + strings.TrimSpace(rejectionID)
}

// RejectionSignalRecorder stores the create-only rejection signal. The
// handler optionally reads an existing dismissal signal through GetSignal to
// enforce dismissal-before-submission ordering; a signal-only test double that
// omits GetSignal still exercises the normal path. The lesson workflow reads
// the signal by rejection key or id later.
type RejectionSignalRecorder interface {
	RecordSignal(ctx context.Context, signal rejection.Signal) (bool, error)
}

// rejectionRecordWriter is the optional part of a rejection store the handler
// uses for the role-unresolved branch. rejection.K8s implements both
// RejectionSignalRecorder and this method; keeping this separate lets a
// signal-only test double exercise the normal path without implementing record
// writes it never reaches.
type rejectionRecordWriter interface {
	RecordRejection(ctx context.Context, record rejection.Record) (bool, error)
}

// githubPullHook is the dedicated lesson-loop inbound surface with its own
// GITHUB_PULL_WEBHOOK_SECRET.
//
// The order is deliberate: verify the body's HMAC before decoding, classify
// and join before writing anything, write at most one durable signal, then
// start the workflow by its deterministic id. No GitHub call, model call or
// pod work happens here; GitHub allows ten seconds and a retry may heal a
// failed start.
func (h *handlers) githubPullHook(w http.ResponseWriter, r *http.Request) {
	deps := h.deps
	if len(deps.PullHookSecret) == 0 {
		writeProblem(w, r, http.StatusServiceUnavailable, "the pull webhook is not configured")
		return
	}

	body, ok := readHookBody(w, r)
	if !ok {
		return
	}
	if err := webhook.Verify(deps.PullHookSecret, r.Header.Get(webhook.SignatureHeader), body); err != nil {
		writeProblem(w, r, http.StatusUnauthorized, "the webhook signature does not match the body")
		return
	}

	event := strings.TrimSpace(r.Header.Get(webhook.EventHeader))
	// A verified event the pull route does not handle (ping, installation,
	// issues, ...) is accepted without reading further: answering an error
	// would mark a healthy hook as failing in GitHub's delivery log.
	if event != webhook.EventPullRequest && event != webhook.EventPullRequestReview {
		if deps.Logger != nil {
			deps.Logger.Info("pull webhook ignored event", "event", event, "delivery", strings.TrimSpace(r.Header.Get(webhook.DeliveryHeader)))
		}
		writeAccepted(w)
		return
	}

	h.handlePullDelivery(w, r, body, event, false)
}

// handlePullDelivery handles one verified pull event. The unified route calls
// it after verifying the shared App secret once; the dedicated route calls it
// after its own verification with allowFollowUp false so its rejection/lesson
// behavior stays unchanged. The body is already read and verified here.
func (h *handlers) handlePullDelivery(w http.ResponseWriter, r *http.Request, body []byte, event string, allowFollowUp bool) {
	deps := h.deps
	deliveryID := strings.TrimSpace(r.Header.Get(webhook.DeliveryHeader))
	if deliveryID == "" {
		writeProblem(w, r, http.StatusBadRequest, "the delivery id header is required")
		return
	}

	if allowFollowUp && event == webhook.EventPullRequest && deps.SpecialistPullStarter != nil {
		if err := h.dispatchSpecialistPullTriggers(r.Context(), body, deliveryID); err != nil {
			h.hookError(r, "start specialist pull request workflow failed", err)
			writeProblem(w, r, http.StatusInternalServerError, "could not start the specialist workflow")
			return
		}
	}

	result, err := webhook.DecodePull(event, deliveryID, body, time.Now())
	if err != nil {
		switch {
		case errors.Is(err, webhook.ErrNotPullEvent), errors.Is(err, webhook.ErrPullIgnored):
			writeAccepted(w)
			return
		default:
			writeProblem(w, r, http.StatusBadRequest, err.Error())
			return
		}
	}
	class := webhook.ClassifyPull(result, deps.BoardLogins...)
	if class.Ignored != "" {
		if deps.Logger != nil {
			deps.Logger.Info("pull webhook ignored delivery",
				"reason", class.Ignored, "detail", class.IgnoredDetail,
				"delivery", deliveryID, "pull_request", result.PullRequest.Number)
		}
		writeAccepted(w)
		return
	}

	if class.Kind == webhook.PullMerged {
		if target, ok := webhook.RevertTargetFromPull(result.PullRequest); ok {
			h.handleMergedRevert(w, r, result, class, target, deliveryID)
			return
		}
		if strings.HasPrefix(strings.TrimSpace(result.PullRequest.Head.Ref), lessonBranchPrefix) {
			if err := h.recordLessonMerged(r.Context(), result); err != nil {
				h.hookError(r, "record lesson merge failed", err)
				writeProblem(w, r, http.StatusInternalServerError, "could not record the merged lesson")
				return
			}
			writeAccepted(w)
			return
		}
	}

	runID := webhook.RunIDFromPull(result.PullRequest)
	if runID == "" {
		h.logPRNotLinked(result, deliveryID, "no run id in branch or body")
		writeAccepted(w)
		return
	}
	if !webhook.SameRepositoryHead(result.Repository, result.PullRequest.Head.Repo.FullName) {
		h.logPRNotLinked(result, deliveryID, "pull request head repository is not the base repository")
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
	if meta.Workspace == "" || !strings.EqualFold(strings.TrimSpace(meta.Repository), strings.TrimSpace(result.Repository)) {
		h.logPRNotLinked(result, deliveryID, "run metadata repository or workspace does not match the pull request")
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

	if class.Kind == webhook.PullMerged {
		feedback := &runs.PRFeedback{
			Source:            runs.FeedbackSourceMerged,
			Repository:        result.Repository,
			PullRequestNumber: result.PullRequest.Number,
			Branch:            strings.TrimSpace(result.PullRequest.Head.Ref),
			HeadSHA:           strings.TrimSpace(result.PullRequest.Head.SHA),
			OriginalRunID:     runID,
			Actor:             result.Sender.Login,
			ActorType:         result.Sender.Type,
			Text:              "PR was merged",
		}
		if err := h.signalPRFeedback(
			r.Context(), result.DeliveryID, meta, feedback, result.Sender,
			result.Event, result.Action, result.DecisionTime(), true,
		); err != nil {
			h.hookError(r, "signal merged pull request failed", err)
			writeProblem(w, r, http.StatusInternalServerError, "could not deliver the merged pull request to the card")
			return
		}
		if snapshot.Settings.LessonsOnMerge() {
			if err := h.recordMergedLessonSignal(r.Context(), result, class, meta, runID, snapshot); err != nil {
				h.hookError(r, "record merged lesson signal failed", err)
				writeProblem(w, r, http.StatusInternalServerError, "could not start the merged lesson workflow")
				return
			}
		}
		writeAccepted(w)
		return
	}

	if deps.Rejections == nil {
		h.hookError(r, "no rejection signal store configured", errors.New("rejection signal recorder is nil"))
		writeProblem(w, r, http.StatusInternalServerError, "the rejection signal store is not configured")
		return
	}
	signal := buildPullSignal(result, class, meta, runID)
	if _, err := deps.Rejections.RecordSignal(r.Context(), signal); err != nil {
		h.hookError(r, "record rejection signal failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not record the rejection signal")
		return
	}
	if err := h.recordRejectionDecision(r.Context(), result, class, signal, meta, snapshot); err != nil {
		h.hookError(r, "record rejection decision failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not record the rejection decision")
		return
	}

	if class.Stale {
		if deps.Logger != nil {
			deps.Logger.Info(fmt.Sprintf(
				"review %d targets commit %s, the pull request head is %s; no lesson",
				result.Review.ID, result.Review.CommitID, result.PullRequest.Head.SHA),
				"delivery", deliveryID, "pull_request", result.PullRequest.Number,
				"rejection_id", signal.RejectionID)
		}
		writeAccepted(w)
		return
	}

	if class.Kind == webhook.PullReviewDismissed {
		if deps.LessonStarter == nil {
			h.hookError(r, "no lesson starter configured", errors.New("lesson starter is nil"))
			writeProblem(w, r, http.StatusInternalServerError, "the lesson workflow is not configured")
			return
		}
		if err := deps.LessonStarter.StartRetire(r.Context(), signal.RejectionID); err != nil {
			h.hookError(r, "start lesson retire workflow failed", err)
			writeProblem(w, r, http.StatusInternalServerError, "could not start the lesson retirement workflow")
			return
		}
		writeAccepted(w)
		return
	}

	// A dismissal that arrived before its submitted review is durable under
	// its own action-scoped signal key. It must never let the later submitted
	// delivery create a lesson; the retirement workflow owns this review.
	if class.Kind == webhook.PullReviewChangesRequested {
		dismissed, err := dismissalRecorded(r.Context(), deps.Rejections, signal)
		if err != nil {
			h.hookError(r, "read dismissal signal failed", err)
			writeProblem(w, r, http.StatusInternalServerError, "could not check the dismissal signal")
			return
		}
		if dismissed {
			if deps.Logger != nil {
				deps.Logger.Info("review was dismissed before submission; no lesson",
					"delivery", deliveryID, "pull_request", result.PullRequest.Number,
					"rejection_id", signal.RejectionID)
			}
			writeAccepted(w)
			return
		}
		// The rejection/lesson workflow above keeps its behavior. On the
		// unified App route only, a human changes-requested review on a PR
		// linked to a card additionally asks the card for a bounded automatic
		// follow-up. This is best-effort here: a missing card route or signal
		// does not undo the recorded rejection.
		if allowFollowUp {
			feedback := &runs.PRFeedback{
				Source:            runs.FeedbackSourceReviewChangesReq,
				Repository:        result.Repository,
				PullRequestNumber: result.PullRequest.Number,
				Branch:            strings.TrimSpace(result.PullRequest.Head.Ref),
				HeadSHA:           strings.TrimSpace(result.PullRequest.Head.SHA),
				ReviewID:          result.Review.ID,
				ReviewState:       strings.TrimSpace(result.Review.State),
				Reviewer:          strings.TrimSpace(result.Review.User.Login),
				OriginalRunID:     runID,
				Actor:             result.Sender.Login,
				ActorType:         result.Sender.Type,
				Text:              boundPRFeedbackText(result.Review.Body),
			}
			if err := h.signalPRFeedback(
				r.Context(), result.DeliveryID, meta, feedback, result.Sender,
				result.Event, result.Action, result.DecisionTime(), false,
			); err != nil && deps.Logger != nil {
				deps.Logger.Warn("changes-requested auto-fix signal failed",
					"delivery", deliveryID, "pull_request", result.PullRequest.Number, "error", err)
			}
		}
	}

	if resolveRole(meta, snapshot) == "" {
		if writer, ok := deps.Rejections.(rejectionRecordWriter); ok {
			cardURL := h.resolveUnresolvedCardURL(r.Context(), meta, signal.RejectionID)
			record := buildRoleUnresolvedRecord(result, class, meta, signal, cardURL)
			if _, err := writer.RecordRejection(r.Context(), record); err != nil {
				h.hookError(r, "record role-unresolved rejection failed", err)
				writeProblem(w, r, http.StatusInternalServerError, "could not record the rejection")
				return
			}
		} else if deps.Logger != nil {
			deps.Logger.Warn("rejection record writer is not configured; role_unresolved was not persisted",
				"rejection_id", signal.RejectionID)
		}
		if deps.Logger != nil {
			deps.Logger.Info("role_unresolved",
				"rejection_id", signal.RejectionID, "run_id", meta.RunID,
				"agent", meta.Agent, "delivery", deliveryID)
		}
		writeAccepted(w)
		return
	}

	if deps.LessonStarter == nil {
		h.hookError(r, "no lesson starter configured", errors.New("lesson starter is nil"))
		writeProblem(w, r, http.StatusInternalServerError, "the lesson workflow is not configured")
		return
	}
	if err := deps.LessonStarter.StartLesson(r.Context(), signal.RejectionID); err != nil {
		h.hookError(r, "start lesson workflow failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not start the lesson workflow")
		return
	}
	writeAccepted(w)
}

// recordRejectionDecision appends the PR-linked rejection_recorded entry for
// one recorded signal. The deterministic id is scoped by the rejection id and
// the action, so a redelivery is a no-op while a submitted and dismissed review
// that share a rejection id stay two decisions.
func (h *handlers) recordRejectionDecision(
	ctx context.Context, result webhook.PullResult, class webhook.PullClassification,
	signal rejection.Signal, meta runmeta.Record, snapshot factory.Snapshot,
) error {
	if h.deps.Decisions == nil {
		return nil
	}
	var directory factory.MemberDirectory
	if snapshot.Members != nil {
		directory = *snapshot.Members
	}
	actor := principal.Resolve(meta.Workspace, result.Sender.Login, result.Sender.Type, directory)
	outcome := map[string]any{
		"disposition": signal.Disposition,
		"stale":       class.Stale,
		"kind":        string(class.Kind),
		"repository":  result.Repository,
		"workspace":   meta.Workspace,
		"role":        resolveRole(meta, snapshot),
		"agent":       meta.Agent,
		"trigger":     triggerForRejection(signal, class),
	}
	_, err := h.deps.Decisions.Append(ctx, ledger.Entry{
		ID:                "rejection:" + signal.RejectionID + ":" + signal.Action(),
		Kind:              "rejection_recorded",
		OccurredAt:        result.DecisionTime(),
		CardKey:           cardKeyForRecord(meta),
		RunID:             meta.RunID,
		PullRequestRepo:   result.Repository,
		PullRequestNumber: int64(result.PullRequest.Number),
		PullRequestURL:    result.PullRequest.HTMLURL,
		ActorKind:         actor.Kind,
		ActorID:           actor.ID,
		ActorLogin:        actor.Login,
		ActorType:         actor.ActorType,
		ActorResolution:   actor.Resolution,
		Outcome:           outcome,
		Why:               signal.Disposition,
		SourceDeliveryID:  result.DeliveryID,
		SourceRunID:       meta.RunID,
	})
	return err
}

// cardKeyForRecord derives the card key from run metadata when it names a
// card. The key format is shared with cardref.
func cardKeyForRecord(meta runmeta.Record) string {
	if strings.TrimSpace(meta.CardItem) == "" {
		return ""
	}
	return cardref.Ref{Workspace: meta.Workspace, Project: meta.CardProject, Item: meta.CardItem}.Key()
}

func (h *handlers) logPRNotLinked(result webhook.PullResult, deliveryID, reason string) {
	if h.deps.Logger == nil {
		return
	}
	h.deps.Logger.Info("pr_not_linked",
		"pull_request", result.PullRequest.Number,
		"repository", result.Repository,
		"delivery", deliveryID,
		"reason", reason)
}

// dismissalRecorded reports whether this review already has a durable
// review-dismissed signal. The reader is optional on the seam so a signal-only
// test double still exercises the normal path; rejection.K8s implements it in
// production.
func dismissalRecorded(ctx context.Context, store RejectionSignalRecorder, signal rejection.Signal) (bool, error) {
	reader, ok := store.(interface {
		GetSignal(ctx context.Context, identifier string) (rejection.Signal, error)
	})
	if !ok {
		return false, nil
	}
	key := rejection.SignalKey(signal.EventKey(), rejection.SignalActionDismissed)
	var (
		existing rejection.Signal
		err      error
	)
	// Prefer the explicit action read so a stored submitted signal (which
	// shares the rejection id) can never satisfy or hide the dismissal check.
	if byAction, ok := store.(interface {
		GetSignalForAction(ctx context.Context, eventKey, action string) (rejection.Signal, error)
	}); ok {
		existing, err = byAction.GetSignalForAction(ctx, signal.EventKey(), rejection.SignalActionDismissed)
	} else {
		existing, err = reader.GetSignal(ctx, key)
	}
	if errors.Is(err, rejection.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if existing.RejectionID != signal.RejectionID ||
		existing.Disposition != rejection.DispositionReviewDismissed {
		return false, fmt.Errorf("rejection: dismissal signal %q has a conflicting identity", key)
	}
	return true, nil
}

// buildPullSignal turns a joined delivery into the create-only signal the
// lesson loop reads. The provider event key includes the canonical repository
// full name and the review id or pull request number, so the same numeric id
// in two repositories cannot collide. Submitted and dismissed review events
// share that event key (and therefore the rejection id); their signal keys
// differ by action.
func buildPullSignal(result webhook.PullResult, class webhook.PullClassification, meta runmeta.Record, runID string) rejection.Signal {
	source := rejection.SourcePullRequest
	repository := strings.ToLower(strings.TrimSpace(result.Repository))
	providerKey := repository + "#pr-" + strconv.Itoa(result.PullRequest.Number)
	var reviewID int64
	if result.Event == webhook.EventPullRequestReview {
		source = rejection.SourcePullRequestReview
		if result.Review != nil {
			reviewID = result.Review.ID
			providerKey = repository + "#review-" + strconv.FormatInt(result.Review.ID, 10)
		}
	}
	if class.Kind == webhook.PullMerged {
		source = rejection.SourcePullRequestMerged
	}
	disposition := class.Disposition
	if disposition == "" {
		switch class.Kind {
		case webhook.PullReviewChangesRequested:
			disposition = rejection.DispositionReviewChangesRequested
		case webhook.PullReviewDismissed:
			disposition = rejection.DispositionReviewDismissed
		case webhook.PullClosedUnmerged:
			disposition = rejection.DispositionPRClosedUnmerged
		case webhook.PullMerged:
			disposition = rejection.DispositionPRMerged
		}
	}
	reviewer := strings.TrimSpace(result.Reviewer.Login)
	if reviewer == "" {
		reviewer = strings.TrimSpace(result.Sender.Login)
	}
	if reviewer == "" && class.Kind == webhook.PullMerged {
		reviewer = "merge-event"
	}
	signal := rejection.Signal{
		RejectionID:      rejection.ID(source, providerKey),
		Source:           source,
		ProviderEventKey: providerKey,
		DeliveryID:       result.DeliveryID,
		Workspace:        meta.Workspace,
		RunID:            runID,
		Repository:       result.Repository,
		PullRequest:      result.PullRequest.Number,
		PullRequestURL:   result.PullRequest.HTMLURL,
		ReviewID:         reviewID,
		Reviewer:         reviewer,
		ReceivedAt:       result.ReceivedAt,
		Disposition:      disposition,
	}
	if class.Kind == webhook.PullMerged {
		signal.Reason = mergedLessonReason
	}
	return signal
}

const mergedLessonReason = "Pull request was merged after review. " +
	"Capture one reusable lesson from what worked in the implementation, review, and checks."

// recordMergedLessonSignal records the optional successful-outcome signal and
// starts the same lesson workflow used for rejections. It runs only for a
// workspace that opted in with lessons.on_merge: true.
func (h *handlers) recordMergedLessonSignal(
	ctx context.Context, result webhook.PullResult, class webhook.PullClassification,
	meta runmeta.Record, runID string, snapshot factory.Snapshot,
) error {
	deps := h.deps
	if deps.Rejections == nil {
		return errors.New("rejection signal recorder is nil")
	}
	signal := buildPullSignal(result, class, meta, runID)
	if _, err := deps.Rejections.RecordSignal(ctx, signal); err != nil {
		return fmt.Errorf("record merged lesson signal: %w", err)
	}
	if err := h.recordRejectionDecision(ctx, result, class, signal, meta, snapshot); err != nil {
		return fmt.Errorf("record merged lesson decision: %w", err)
	}
	if resolveRole(meta, snapshot) == "" {
		if writer, ok := deps.Rejections.(rejectionRecordWriter); ok {
			cardURL := h.resolveUnresolvedCardURL(ctx, meta, signal.RejectionID)
			record := buildRoleUnresolvedRecord(result, class, meta, signal, cardURL)
			if _, err := writer.RecordRejection(ctx, record); err != nil {
				return fmt.Errorf("record merged role-unresolved lesson record: %w", err)
			}
		}
		return nil
	}
	if deps.LessonStarter == nil {
		return errors.New("lesson starter is nil")
	}
	if err := deps.LessonStarter.StartLesson(ctx, signal.RejectionID); err != nil {
		return fmt.Errorf("start merged lesson workflow: %w", err)
	}
	return nil
}

func triggerForRejection(signal rejection.Signal, class webhook.PullClassification) string {
	switch signal.Source {
	case rejection.SourceRevert:
		return rejection.TriggerPRReverted
	case rejection.SourceProduction:
		return rejection.TriggerProductionFailed
	}
	switch class.Kind {
	case webhook.PullClosedUnmerged:
		return rejection.TriggerPRClosedUnmerged
	case webhook.PullMerged:
		return rejection.TriggerPRMerged
	case webhook.PullReviewDismissed, webhook.PullReviewChangesRequested:
		return rejection.TriggerPRChangesRequested
	default:
		return rejection.TriggerPRChangesRequested
	}
}

// resolveRole returns the run's role from metadata, falling back to the
// workspace squad's unique member bound to the run's agent. An empty result
// means role_unresolved; the platform never invents a role.
func resolveRole(meta runmeta.Record, snapshot factory.Snapshot) string {
	if role := strings.TrimSpace(meta.Role); role != "" {
		return role
	}
	return snapshot.RoleForAgent(meta.Agent)
}

func buildRoleUnresolvedRecord(
	result webhook.PullResult,
	class webhook.PullClassification,
	meta runmeta.Record,
	signal rejection.Signal,
	cardURL string,
) rejection.Record {
	trigger := triggerForRejection(signal, class)
	record := rejection.Record{
		ID:            signal.RejectionID,
		Workspace:     meta.Workspace,
		Source:        signal.Source,
		Trigger:       trigger,
		Status:        rejection.StatusRoleUnresolved,
		RunID:         meta.RunID,
		ClaimID:       meta.ClaimID,
		Stage:         meta.Stage,
		Card:          rejection.SanitizeURL(cardURL),
		PullRequest:   pullURL(result),
		DeliveryID:    signal.DeliveryID,
		ReviewedBy:    signal.Reviewer,
		ReviewedAt:    reviewedAt(result),
		CreatedAt:     result.ReceivedAt,
		ReasonPresent: false,
	}
	if result.Review != nil {
		record.ReviewID = result.Review.ID
		record.ReviewURL = result.Review.HTMLURL
	}
	return record
}

// resolveUnresolvedCardURL resolves the card URL best-effort for the hook's
// immediate role_unresolved record. Production run metadata stores card refs
// with an empty URL, so the URL is read through the CardReader seam. A read
// failure, missing resolver or malformed reference falls back to an already
// resolved metadata URL (sanitized and bounded) and never invents a URL from
// refs; the required terminal record and 202 response still happen.
func (h *handlers) resolveUnresolvedCardURL(ctx context.Context, meta runmeta.Record, rejectionID string) string {
	fallback := rejection.SanitizeURL(meta.CardURL)
	provider := strings.TrimSpace(meta.CardProvider)
	project := strings.TrimSpace(meta.CardProject)
	item := strings.TrimSpace(meta.CardItem)
	if provider == "" && project == "" && item == "" {
		return fallback
	}
	if project == "" || item == "" {
		h.logCardURLWarning("card reference is incomplete; card URL not resolved", rejectionID, meta.Workspace, nil)
		return fallback
	}
	if provider != "" && !strings.EqualFold(provider, "github") {
		h.logCardURLWarning("card provider has no reader; card URL not resolved", rejectionID, meta.Workspace, nil)
		return fallback
	}
	if h == nil || h.deps.Cards == nil {
		return fallback
	}
	reader, err := h.deps.Cards(ctx, meta.Workspace)
	if err != nil {
		h.logCardURLWarning("card reader could not be resolved", rejectionID, meta.Workspace, err)
		return fallback
	}
	if reader == nil {
		return fallback
	}
	card, err := reader.ReadCard(ctx, board.ItemRef{Board: project, Item: item})
	if err != nil {
		h.logCardURLWarning("card could not be read; card URL not resolved", rejectionID, meta.Workspace, err)
		return fallback
	}
	if cardURL := rejection.SanitizeURL(card.URL); cardURL != "" {
		return cardURL
	}
	return fallback
}

func (h *handlers) logCardURLWarning(message, rejectionID, workspace string, cause error) {
	if h == nil || h.deps.Logger == nil {
		return
	}
	attrs := []any{"rejection_id", rejectionID, "workspace", workspace}
	if cause != nil {
		attrs = append(attrs, "error", cause)
	}
	h.deps.Logger.Warn(message, attrs...)
}

func pullURL(result webhook.PullResult) string {
	if url := strings.TrimSpace(result.PullRequest.HTMLURL); url != "" {
		return url
	}
	if repo := strings.TrimSpace(result.Repository); repo != "" {
		return fmt.Sprintf("https://github.com/%s/pull/%d", repo, result.PullRequest.Number)
	}
	return ""
}

func reviewedAt(result webhook.PullResult) time.Time {
	if result.Review != nil {
		if raw := strings.TrimSpace(result.Review.SubmittedAt); raw != "" {
			if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
				return parsed.UTC()
			}
		}
	}
	return result.ReceivedAt
}

// dispatchSpecialistPullTriggers starts every workspace workflow whose
// pull_request trigger names this action. The delivery has already been
// verified by the unified hook; the deterministic workflow id makes a
// redelivery or startup retry idempotent.
func (h *handlers) dispatchSpecialistPullTriggers(ctx context.Context, body []byte, deliveryID string) error {
	deps := h.deps
	if deps.Factory == nil || len(deps.Repositories) == 0 {
		return nil
	}
	trigger, err := webhook.DecodePullTrigger(webhook.EventPullRequest, deliveryID, body, time.Now())
	if err != nil {
		if errors.Is(err, webhook.ErrPullTriggerIgnored) || errors.Is(err, webhook.ErrNotPullEvent) {
			return nil
		}
		// A malformed body is answered by the lesson path's decode below.
		return nil
	}
	if !webhook.SameRepositoryHead(trigger.Repository, trigger.PullRequest.Head.Repo.FullName) {
		return nil
	}
	repository := strings.ToLower(strings.TrimSpace(trigger.Repository))
	var workspaces []string
	for workspace, repos := range deps.Repositories {
		for _, raw := range repos {
			if strings.EqualFold(strings.TrimSpace(raw), repository) {
				workspaces = append(workspaces, workspace)
				break
			}
		}
	}
	sort.Strings(workspaces)
	url := strings.TrimSpace(trigger.PullRequest.HTMLURL)
	if url == "" {
		url = fmt.Sprintf("https://github.com/%s/pull/%d", trigger.Repository, trigger.PullRequest.Number)
	}
	for _, workspace := range workspaces {
		snapshot, err := deps.Factory.Current(ctx, workspace)
		if err != nil {
			if errors.Is(err, factory.ErrNotConfigured) {
				continue
			}
			return err
		}
		if snapshot.Workspace != "" && snapshot.Workspace != workspace {
			continue
		}
		names := make([]string, 0, len(snapshot.Workflows))
		for name := range snapshot.Workflows {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			definition := snapshot.Workflows[name]
			if !definition.TriggersPullRequest(trigger.Action) {
				continue
			}
			if _, err := deps.SpecialistPullStarter.StartPullRequest(ctx, specialistworkflow.PullRequestInput{
				Workspace:         workspace,
				Workflow:          name,
				WorkflowVersion:   snapshot.Version,
				Definition:        definition,
				Repository:        repository,
				PullRequestNumber: trigger.PullRequest.Number,
				PullRequestURL:    url,
				HeadSHA:           strings.TrimSpace(trigger.PullRequest.Head.SHA),
				Branch:            strings.TrimSpace(trigger.PullRequest.Head.Ref),
				BaseSHA:           strings.TrimSpace(trigger.PullRequest.Base.SHA),
				Action:            trigger.Action,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}
