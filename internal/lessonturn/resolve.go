// Package lessonturn holds the lesson loop's rejection resolution, bounded
// evidence assembly, reasonless card comment, one-call lesson turn and
// create-only turn outcome record. The pre-turn activities make no model call;
// the tool-free Turn activity makes exactly one.
package lessonturn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/prread"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

const (
	// MaxReviewComments is the most inline review comments folded into a
	// review reason. The review body stays first; comments follow in order.
	MaxReviewComments = 20
	// ReasonTruncatedMarker is appended when a reason had to be cut. It is
	// counted inside the 4,000-character cap.
	ReasonTruncatedMarker = "[reason truncated at 4000 characters]"
	// maxRecordURLChars matches the rejection record's URL bound. External
	// URLs are redacted and clipped to this length before they reach a record
	// or evidence bundle.
	maxRecordURLChars = rejection.MaxURLChars
)

// RejectionStore is the durable signal and rejection record seam. The K8s
// implementation satisfies it; tests use fakes.
type RejectionStore interface {
	GetSignal(ctx context.Context, identifier string) (rejection.Signal, error)
	GetSignalForAction(ctx context.Context, eventKey, action string) (rejection.Signal, error)
	RecordRejection(ctx context.Context, record rejection.Record) (bool, error)
}

// SignalReader is the read half a caller may supply when it only reads
// signals. It keeps the workflow seam narrow for tests.
type SignalReader interface {
	GetSignal(ctx context.Context, identifier string) (rejection.Signal, error)
}

// RejectionWriter is the create-only rejection record writer.
type RejectionWriter interface {
	RecordRejection(ctx context.Context, record rejection.Record) (bool, error)
}

// RunMetaReader reads the durable run metadata joined by the pull hook.
type RunMetaReader interface {
	Get(ctx context.Context, runID string) (runmeta.Record, error)
}

// PinnedConfigReader reads one immutable configuration snapshot by version.
// Evidence must use ByVersion; it never falls back to Current.
type PinnedConfigReader interface {
	ByVersion(ctx context.Context, workspace, version string) (factory.Snapshot, error)
}

// PRReader is the read-only pull-request API seam. prread.Client satisfies it.
type PRReader interface {
	PullRequest(ctx context.Context, workspace, repository string, number int) (prread.PullRequest, error)
	Reviews(ctx context.Context, workspace, repository string, number int) ([]prread.Review, error)
	ReviewComments(ctx context.Context, workspace, repository string, number int, reviewID int64) ([]prread.ReviewComment, error)
	PullRequestReviewComments(ctx context.Context, workspace, repository string, number int) ([]prread.ReviewComment, error)
	IssueComments(ctx context.Context, workspace, repository string, number int) ([]prread.IssueComment, error)
	DiffSummary(ctx context.Context, workspace, repository string, number int) (string, string, error)
}

// BoardFor resolves one workspace's board adapter. It is the same shape the
// card workflow uses, so the control plane builds one adapter per call.
type BoardFor func(ctx context.Context, workspace string) (board.Board, error)

// CardFor resolves one workspace's read-only card reader.
type CardFor func(ctx context.Context, workspace string) (board.CardReader, error)

// Activities are the lesson loop's pre-turn side effects, create-only
// outcome records and the separate publish/retire activities. The tool-free
// turn is the separate *Turn activity and holds none of these dependencies.
type Activities struct {
	Rejections  RejectionStore
	Outcomes    OutcomeStore
	RunMeta     RunMetaReader
	Factory     PinnedConfigReader
	PRRead      PRReader
	Boards      BoardFor
	Cards       CardFor
	BoardLogins []string
	// Publisher is the separate-credential configuration-repository client
	// used only by PublishLesson and RetireLessonCandidate.
	Publisher       Publisher
	PublishOutcomes PublishOutcomeStore
	RetireOutcomes  RetireStore
	// LessonWorkflowRunning reports whether LessonWorkflow for a rejection is
	// still running. Retirement waits (bounded) for it to finish or for a
	// publish outcome to appear, so it never concludes no_candidate for an
	// in-flight publish. Nil fails closed.
	LessonWorkflowRunning func(ctx context.Context, rejectionID string) (bool, error)
	// RetireWaitTimeout bounds that wait. Zero uses retireWaitTimeout.
	RetireWaitTimeout time.Duration
	// RetirePollInterval is the interval between checks. Zero uses
	// retirePollInterval.
	RetirePollInterval time.Duration
	// Sleep waits between retirement polls. Nil uses a context-aware timer.
	Sleep func(ctx context.Context, d time.Duration) error
	// Now is the clock used for record creation and lesson expiry. Nil uses
	// time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

func (a *Activities) now() time.Time {
	if a != nil && a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

// ResolveRequest names the rejection whose signal and reason are resolved.
type ResolveRequest struct {
	RejectionID string `json:"rejection_id"`
}

// ResolveResult carries the draft rejection record and the terminal status.
//
// Status recorded means a human reason and a role were resolved; the workflow
// proceeds to AssembleEvidence before writing the record. Every other status
// is terminal: the workflow writes the record and, for reasonless, posts the
// one card comment.
type ResolveResult struct {
	RejectionID string           `json:"rejection_id"`
	Status      string           `json:"status"`
	Record      rejection.Record `json:"record"`
	Workspace   string           `json:"workspace,omitempty"`
	Card        runmeta.CardRef  `json:"card,omitempty"`
}

// ResolveRejection reads the durable signal and run metadata, resolves the
// reason, reviewer, timestamps, URLs and role, and checks the fetched
// direction/state. It makes no model call and writes nothing: the workflow
// writes the immutable rejection record once evidence (if needed) is ready.
func (a *Activities) ResolveRejection(ctx context.Context, req ResolveRequest) (ResolveResult, error) {
	id := strings.TrimSpace(req.RejectionID)
	if id == "" {
		return ResolveResult{}, errors.New("lessonturn: rejection id is required")
	}
	if a == nil || a.Rejections == nil {
		return ResolveResult{}, errors.New("lessonturn: rejection store is not configured")
	}
	signal, err := a.Rejections.GetSignal(ctx, id)
	if err != nil {
		return ResolveResult{}, fmt.Errorf("lessonturn: read rejection signal %q: %w", id, err)
	}
	if err := signal.Validate(); err != nil {
		return ResolveResult{}, fmt.Errorf("lessonturn: rejection signal %q is invalid: %w", id, err)
	}
	if signal.RejectionID != id {
		return ResolveResult{}, fmt.Errorf("lessonturn: signal %q holds rejection %q", id, signal.RejectionID)
	}
	// A submitted and a dismissed review share the rejection id. The shared
	// id lookup returns whichever signal was received latest, so a dismissal
	// that arrived first would otherwise be ignored when the submission is
	// latest. Read the dismissal action explicitly before resolving a reason;
	// a dismissal always wins and never produces a lesson.
	if signal.Source == rejection.SourcePullRequestReview {
		dismissed, dismissErr := a.Rejections.GetSignalForAction(
			ctx, signal.EventKey(), rejection.SignalActionDismissed)
		switch {
		case dismissErr == nil:
			if err := dismissed.Validate(); err != nil {
				return ResolveResult{}, fmt.Errorf("lessonturn: dismissal signal for %q is invalid: %w", id, err)
			}
			if dismissed.RejectionID != id {
				return ResolveResult{}, fmt.Errorf("lessonturn: dismissal signal for %q holds rejection %q", id, dismissed.RejectionID)
			}
			signal = dismissed
		case errors.Is(dismissErr, rejection.ErrNotFound):
		default:
			return ResolveResult{}, fmt.Errorf("lessonturn: read dismissal signal for %q: %w", id, dismissErr)
		}
	}

	var meta runmeta.Record
	metaAvailable := true
	if a.RunMeta == nil {
		metaAvailable = false
	} else {
		meta, err = a.RunMeta.Get(ctx, signal.RunID)
		if err != nil {
			if errors.Is(err, runmeta.ErrNotFound) {
				metaAvailable = false
				a.logWarn("lessonturn: run metadata is missing", "rejection_id", id, "run_id", signal.RunID)
			} else {
				return ResolveResult{}, fmt.Errorf("lessonturn: read run metadata for %q: %w", signal.RunID, err)
			}
		}
	}
	if metaAvailable && meta.RunID == "" {
		meta.RunID = signal.RunID
	}
	metaValid := metaAvailable && metadataMatchesSignal(meta, signal)
	if metaAvailable && !metaValid {
		a.logWarn("lessonturn: run metadata does not match the rejection signal",
			"rejection_id", id, "run_id", signal.RunID)
	}

	record := baseRecord(signal, meta, a.now())
	result := ResolveResult{ // filled after status and role resolution
		RejectionID: signal.RejectionID,
		Record:      record,
		Workspace:   record.Workspace,
	}
	if metaAvailable {
		result.Card = meta.Card()
		result.Card.URL = sanitizeBoundedURL(result.Card.URL)
	}

	// Resolve the card URL through CardReader from the durable run references
	// on every path that writes a rejection record, not only on the
	// evidence-bearing path. Production run metadata deliberately stores an
	// empty CardURL. A read failure is logged and never prevents the terminal
	// record or the reasonless comment; the URL is never fabricated from refs.
	if metaAvailable && metaValid {
		if cardURL, ok := a.resolveCardURL(ctx, meta, id); ok {
			record.Card = cardURL
			result.Record = record
		}
	}

	// The signal itself can already be terminal. These branches do not call
	// GitHub: a stale or dismissed review never becomes a lesson.
	switch signal.Disposition {
	case rejection.DispositionStale:
		record.Status = rejection.StatusStale
		return a.finishResolve(result, record), nil
	case rejection.DispositionReviewDismissed:
		record.Status = rejection.StatusDismissed
		return a.finishResolve(result, record), nil
	}
	if !consistentSourceDisposition(signal) {
		record.Status = rejection.StatusStale
		a.logInfo("lessonturn: source and disposition disagree; no lesson",
			"rejection_id", id, "source", signal.Source, "disposition", signal.Disposition)
		return a.finishResolve(result, record), nil
	}
	if !metaAvailable || !metaValid {
		record.Status = rejection.StatusEvidenceUnavailable
		return a.finishResolve(result, record), nil
	}

	// Metadata role wins. Otherwise the pinned squad's unique member for the
	// agent resolves it; no match is role_unresolved, never an invented role.
	role := strings.TrimSpace(meta.Role)
	if role == "" {
		if a.Factory == nil {
			return ResolveResult{}, errors.New("lessonturn: pinned configuration reader is not configured")
		}
		snapshot, snapErr := a.Factory.ByVersion(ctx, meta.Workspace, meta.ConfigVersion)
		if snapErr != nil {
			if errors.Is(snapErr, factory.ErrNotConfigured) {
				record.Status = rejection.StatusPinnedConfigMissing
				a.logInfo("lessonturn: pinned configuration is missing; no lesson",
					"rejection_id", id, "workspace", meta.Workspace, "config_version", meta.ConfigVersion)
				return a.finishResolve(result, record), nil
			}
			return ResolveResult{}, fmt.Errorf("lessonturn: read pinned configuration for %q: %w", meta.Workspace, snapErr)
		}
		if snapshot.Workspace != "" && snapshot.Workspace != meta.Workspace {
			record.Status = rejection.StatusPinnedConfigMissing
			return a.finishResolve(result, record), nil
		}
		role = snapshot.RoleForAgent(meta.Agent)
		if role == "" {
			record.Status = rejection.StatusRoleUnresolved
			a.logInfo("lessonturn: role_unresolved; no lesson",
				"rejection_id", id, "run_id", meta.RunID, "agent", meta.Agent)
			return a.finishResolve(result, record), nil
		}
	}
	record.Role = role

	if signal.Source == rejection.SourceBoardReview || signal.Source == rejection.SourceVerify ||
		signal.Source == rejection.SourcePullRequestMerged || signal.Source == rejection.SourceRevert ||
		signal.Source == rejection.SourceProduction {
		return a.finishResolve(result, resolveStoredReason(signal, record)), nil
	}
	if a.PRRead == nil {
		record.Status = rejection.StatusReasonUnavailable
		a.logWarn("lessonturn: pull-request reader is not configured; reason unavailable",
			"rejection_id", id, "run_id", meta.RunID)
		return a.finishResolve(result, record), nil
	}

	switch signal.Source {
	case rejection.SourcePullRequestReview:
		record = a.resolveReviewReason(ctx, signal, record)
	case rejection.SourcePullRequest:
		record = a.resolveCloseReason(ctx, signal, record)
	default:
		record.Status = rejection.StatusStale
	}
	return a.finishResolve(result, record), nil
}

func (a *Activities) finishResolve(result ResolveResult, record rejection.Record) ResolveResult {
	record = sanitizeRecordURLs(record)
	result.Status = record.Status
	result.Record = record
	result.Workspace = record.Workspace
	result.Card.URL = record.Card
	return result
}

// resolveCardURL reads the card through the existing CardReader seam using the
// durable references and returns its redacted, bounded URL. Any missing
// reader, malformed reference or read failure returns ok=false so terminal
// paths can still record conservatively and never invent a URL from refs.
func (a *Activities) resolveCardURL(ctx context.Context, meta runmeta.Record, rejectionID string) (string, bool) {
	switch cardReferenceState(meta) {
	case cardRefAbsent:
		return "", false
	case cardRefMalformed:
		a.logWarn("lessonturn: card reference is incomplete; card URL not resolved",
			"rejection_id", rejectionID, "workspace", meta.Workspace)
		return "", false
	}
	if provider := strings.TrimSpace(meta.CardProvider); provider != "" &&
		!strings.EqualFold(provider, "github") {
		a.logInfo("lessonturn: card provider has no reader; card URL not resolved",
			"rejection_id", rejectionID, "provider", provider)
		return "", false
	}
	if a == nil || a.Cards == nil {
		a.logInfo("lessonturn: card reader is not configured; card URL not resolved",
			"rejection_id", rejectionID)
		return "", false
	}
	reader, err := a.Cards(ctx, meta.Workspace)
	if err != nil {
		a.logWarn("lessonturn: card reader could not be resolved",
			"rejection_id", rejectionID, "workspace", meta.Workspace, "error", err)
		return "", false
	}
	if reader == nil {
		a.logWarn("lessonturn: workspace has no card reader",
			"rejection_id", rejectionID, "workspace", meta.Workspace)
		return "", false
	}
	card, err := reader.ReadCard(ctx, board.ItemRef{
		Board: strings.TrimSpace(meta.CardProject),
		Item:  strings.TrimSpace(meta.CardItem),
	})
	if err != nil {
		a.logWarn("lessonturn: card could not be read; card URL not resolved",
			"rejection_id", rejectionID, "workspace", meta.Workspace, "error", err)
		return "", false
	}
	cardURL := sanitizeBoundedURL(card.URL)
	if cardURL == "" {
		a.logInfo("lessonturn: the resolved card has no URL; card URL not set",
			"rejection_id", rejectionID, "workspace", meta.Workspace)
		return "", false
	}
	return cardURL, true
}

func metadataMatchesSignal(meta runmeta.Record, signal rejection.Signal) bool {
	if meta.RunID != "" && meta.RunID != signal.RunID {
		return false
	}
	if meta.Workspace != "" && meta.Workspace != signal.Workspace {
		return false
	}
	if meta.Repository != "" && !strings.EqualFold(strings.TrimSpace(meta.Repository), strings.TrimSpace(signal.Repository)) {
		return false
	}
	return true
}

func consistentSourceDisposition(signal rejection.Signal) bool {
	switch signal.Source {
	case rejection.SourcePullRequestReview:
		return signal.Disposition == rejection.DispositionReviewChangesRequested
	case rejection.SourcePullRequest:
		return signal.Disposition == rejection.DispositionPRClosedUnmerged
	case rejection.SourcePullRequestMerged:
		return signal.Disposition == rejection.DispositionPRMerged
	case rejection.SourceBoardReview:
		return signal.Disposition == rejection.DispositionBoardReview
	case rejection.SourceVerify:
		return signal.Disposition == rejection.DispositionVerifyFailed
	case rejection.SourceRevert:
		return signal.Disposition == rejection.DispositionPRReverted
	case rejection.SourceProduction:
		return signal.Disposition == rejection.DispositionProductionFailed
	}
	return false
}

func baseRecord(signal rejection.Signal, meta runmeta.Record, now time.Time) rejection.Record {
	trigger := rejection.TriggerPRChangesRequested
	switch signal.Source {
	case rejection.SourcePullRequest:
		trigger = rejection.TriggerPRClosedUnmerged
	case rejection.SourcePullRequestMerged:
		trigger = rejection.TriggerPRMerged
	case rejection.SourceBoardReview:
		trigger = rejection.TriggerBoardRework
	case rejection.SourceVerify:
		trigger = rejection.TriggerVerifyFailed
	case rejection.SourceRevert:
		trigger = rejection.TriggerPRReverted
	case rejection.SourceProduction:
		trigger = rejection.TriggerProductionFailed
	}
	workspace := strings.TrimSpace(meta.Workspace)
	if workspace == "" {
		workspace = strings.TrimSpace(signal.Workspace)
	}
	runID := strings.TrimSpace(meta.RunID)
	if runID == "" {
		runID = strings.TrimSpace(signal.RunID)
	}
	pullURL := strings.TrimSpace(signal.PullRequestURL)
	if pullURL == "" && strings.TrimSpace(signal.Repository) != "" && signal.PullRequest > 0 {
		pullURL = fmt.Sprintf("https://github.com/%s/pull/%d", signal.Repository, signal.PullRequest)
	}
	record := rejection.Record{
		ID:          signal.RejectionID,
		Workspace:   workspace,
		Source:      signal.Source,
		Trigger:     trigger,
		RunID:       runID,
		ClaimID:     meta.ClaimID,
		Stage:       meta.Stage,
		Role:        strings.TrimSpace(meta.Role),
		Card:        sanitizeBoundedURL(meta.CardURL),
		PullRequest: sanitizeBoundedURL(pullURL),
		ReviewID:    signal.ReviewID,
		CommentID:   signal.CommentID,
		DeliveryID:  signal.DeliveryID,
		ReviewedBy:  strings.TrimSpace(signal.Reviewer),
		ReviewedAt:  signal.ReceivedAt.UTC(),
		CreatedAt:   now,
	}
	if record.ReviewID > 0 && pullURL != "" {
		record.ReviewURL = fmt.Sprintf("%s#pullrequestreview-%d", pullURL, record.ReviewID)
	}
	return record
}

// resolveStoredReason turns a board-review or verify-failure signal into a
// record. The reason was bounded and sanitized by the producer before the
// signal was written; an empty reason stays reasonless so the lesson workflow
// posts the opt-in card comment.
func resolveStoredReason(signal rejection.Signal, record rejection.Record) rejection.Record {
	reason := sanitizeReasonText(signal.Reason)
	if reason == "" {
		record.Status = rejection.StatusReasonless
		record.Reason = ""
		record.ReasonPresent = false
	} else {
		record.Status = rejection.StatusRecorded
		record.Reason = reason
		record.ReasonPresent = true
	}
	if record.ReviewedAt.IsZero() {
		record.ReviewedAt = signal.ReceivedAt.UTC()
	}
	if strings.TrimSpace(record.PullRequest) != "" {
		record.ReviewURL = strings.TrimSpace(record.PullRequest)
	} else if strings.TrimSpace(record.Card) != "" {
		record.ReviewURL = strings.TrimSpace(record.Card)
	}
	return record
}

func (a *Activities) resolveReviewReason(
	ctx context.Context, signal rejection.Signal, record rejection.Record,
) rejection.Record {
	pr, err := a.PRRead.PullRequest(ctx, signal.Workspace, signal.Repository, signal.PullRequest)
	if err != nil {
		return a.reasonUnavailable(record, "read pull request", err)
	}
	if !prMatches(pr, signal) || pr.Merged || mergedAtPresent(pr.MergedAt) {
		record.Status = rejection.StatusStale
		a.logInfo("lessonturn: pull request direction/state is not a current rejection; no lesson",
			"rejection_id", record.ID, "pull_request", signal.PullRequest, "state", pr.State, "merged", pr.Merged)
		return record
	}
	if strings.TrimSpace(pr.HTMLURL) != "" {
		record.PullRequest = strings.TrimSpace(pr.HTMLURL)
	}
	if signal.ReviewID <= 0 {
		record.Status = rejection.StatusStale
		return record
	}
	reviews, err := a.PRRead.Reviews(ctx, signal.Workspace, signal.Repository, signal.PullRequest)
	if err != nil {
		return a.reasonUnavailable(record, "read pull request reviews", err)
	}
	var review *prread.Review
	for i := range reviews {
		if reviews[i].ID == signal.ReviewID {
			copied := reviews[i]
			review = &copied
			break
		}
	}
	if review == nil {
		record.Status = rejection.StatusStale
		a.logInfo("lessonturn: review is no longer present on the pull request; no lesson",
			"rejection_id", record.ID, "review_id", signal.ReviewID)
		return record
	}
	record.ReviewID = review.ID
	record.ReviewURL = firstNonEmpty(strings.TrimSpace(review.HTMLURL), reviewURL(record.PullRequest, review.ID))
	if login := strings.TrimSpace(review.User.Login); login != "" {
		record.ReviewedBy = login
	}
	record.ReviewedAt = parsedTimeOr(review.SubmittedAt, signal.ReceivedAt)

	state := strings.ToUpper(strings.TrimSpace(review.State))
	switch state {
	case webhook.ReviewStateDismissed:
		record.Status = rejection.StatusDismissed
		return record
	case webhook.ReviewStateChangesRequested:
	default:
		record.Status = rejection.StatusStale
		a.logInfo("lessonturn: review state is not changes requested; no lesson",
			"rejection_id", record.ID, "review_id", review.ID, "state", state)
		return record
	}
	if !a.isHuman(review.User) {
		record.Status = rejection.StatusStale
		a.logInfo("lessonturn: review author is not a human reviewer; no lesson",
			"rejection_id", record.ID, "review_id", review.ID)
		return record
	}
	if webhook.StaleReview(review.CommitID, pr.Head.SHA) {
		record.Status = rejection.StatusStale
		a.logInfo("lessonturn: review targets an old commit; no lesson",
			"rejection_id", record.ID, "review_id", review.ID)
		return record
	}

	comments, err := a.PRRead.ReviewComments(ctx, signal.Workspace, signal.Repository, signal.PullRequest, review.ID)
	if err != nil {
		return a.reasonUnavailable(record, "read review comments", err)
	}
	reason := a.reviewReason(*review, comments)
	if reason == "" {
		record.Status = rejection.StatusReasonless
		record.Reason = ""
		record.ReasonPresent = false
		return record
	}
	record.Status = rejection.StatusRecorded
	record.Reason = reason
	record.ReasonPresent = true
	return record
}

func (a *Activities) resolveCloseReason(
	ctx context.Context, signal rejection.Signal, record rejection.Record,
) rejection.Record {
	pr, err := a.PRRead.PullRequest(ctx, signal.Workspace, signal.Repository, signal.PullRequest)
	if err != nil {
		return a.reasonUnavailable(record, "read pull request", err)
	}
	if !prMatches(pr, signal) {
		record.Status = rejection.StatusStale
		return record
	}
	if !strings.EqualFold(strings.TrimSpace(pr.State), "closed") || pr.Merged || mergedAtPresent(pr.MergedAt) {
		record.Status = rejection.StatusStale
		a.logInfo("lessonturn: pull request is not closed unmerged; no lesson",
			"rejection_id", record.ID, "pull_request", signal.PullRequest, "state", pr.State, "merged", pr.Merged)
		return record
	}
	if strings.TrimSpace(pr.HTMLURL) != "" {
		record.PullRequest = strings.TrimSpace(pr.HTMLURL)
	}

	var (
		best  reasonCandidate
		found bool
	)
	consider := func(candidate reasonCandidate) {
		if candidate.body == "" {
			return
		}
		if !found || newerReason(candidate, best) {
			best = candidate
			found = true
		}
	}

	issueComments, err := a.PRRead.IssueComments(ctx, signal.Workspace, signal.Repository, signal.PullRequest)
	if err != nil {
		return a.reasonUnavailable(record, "read pull request comments", err)
	}
	for _, comment := range issueComments {
		if !a.isHuman(comment.User) {
			continue
		}
		body := sanitizeReasonText(comment.Body)
		if body == "" {
			continue
		}
		consider(reasonCandidate{
			at:        parsedTimeOr(firstNonEmpty(comment.CreatedAt, comment.UpdatedAt), time.Time{}),
			author:    strings.TrimSpace(comment.User.Login),
			body:      body,
			url:       strings.TrimSpace(comment.HTMLURL),
			id:        comment.ID,
			commentID: comment.ID,
			order:     1,
		})
	}

	reviews, err := a.PRRead.Reviews(ctx, signal.Workspace, signal.Repository, signal.PullRequest)
	if err != nil {
		return a.reasonUnavailable(record, "read pull request reviews", err)
	}
	reviewsByID := make(map[int64]prread.Review, len(reviews))
	for _, review := range reviews {
		reviewsByID[review.ID] = review
		if !a.isHuman(review.User) {
			continue
		}
		body := sanitizeReasonText(review.Body)
		if body == "" {
			continue
		}
		reviewURLValue := firstNonEmpty(strings.TrimSpace(review.HTMLURL), reviewURL(record.PullRequest, review.ID))
		consider(reasonCandidate{
			at:        parsedTimeOr(review.SubmittedAt, time.Time{}),
			author:    strings.TrimSpace(review.User.Login),
			body:      body,
			url:       reviewURLValue,
			id:        review.ID,
			reviewID:  review.ID,
			reviewURL: reviewURLValue,
			order:     2,
		})
	}
	// Review comments are fetched across the whole pull request, not only per
	// recent review id: a reply on an older review thread can be the latest
	// human text. The client bounds the fetch by pages, items and bytes.
	comments, err := a.PRRead.PullRequestReviewComments(ctx, signal.Workspace, signal.Repository, signal.PullRequest)
	if err != nil {
		return a.reasonUnavailable(record, "read review comments", err)
	}
	for _, comment := range comments {
		if !a.isHuman(comment.User) {
			continue
		}
		body := sanitizeReasonText(comment.Body)
		if body == "" {
			continue
		}
		review := reviewsByID[comment.PullRequestReviewID]
		reviewURLValue := firstNonEmpty(strings.TrimSpace(review.HTMLURL), reviewURL(record.PullRequest, comment.PullRequestReviewID))
		consider(reasonCandidate{
			at:        parsedTimeOr(comment.CreatedAt, time.Time{}),
			author:    strings.TrimSpace(comment.User.Login),
			body:      body,
			url:       strings.TrimSpace(comment.HTMLURL),
			id:        comment.ID,
			commentID: comment.ID,
			reviewID:  comment.PullRequestReviewID,
			reviewURL: reviewURLValue,
			order:     3,
		})
	}

	if issueNumber, ok := linkedCardIssue(pr.Body, signal.Repository, record.Card); ok {
		linked, err := a.PRRead.IssueComments(ctx, signal.Workspace, signal.Repository, issueNumber)
		if err != nil {
			return a.reasonUnavailable(record, "read linked card comments", err)
		}
		for _, comment := range linked {
			if !a.isHuman(comment.User) {
				continue
			}
			body := sanitizeReasonText(comment.Body)
			if body == "" {
				continue
			}
			consider(reasonCandidate{
				at:        parsedTimeOr(firstNonEmpty(comment.CreatedAt, comment.UpdatedAt), time.Time{}),
				author:    strings.TrimSpace(comment.User.Login),
				body:      body,
				url:       strings.TrimSpace(comment.HTMLURL),
				id:        comment.ID,
				commentID: comment.ID,
				order:     4,
			})
		}
	}

	if !found {
		record.Status = rejection.StatusReasonless
		record.Reason = ""
		record.ReasonPresent = false
		return record
	}
	record.Status = rejection.StatusRecorded
	record.Reason = joinReason([]string{best.body})
	record.ReasonPresent = true
	record.ReviewedBy = best.author
	record.ReviewedAt = best.at
	if record.ReviewedAt.IsZero() {
		record.ReviewedAt = signal.ReceivedAt.UTC()
	}
	if best.reviewID > 0 {
		record.ReviewID = best.reviewID
		record.ReviewURL = best.reviewURL
	}
	if best.commentID > 0 {
		record.CommentID = best.commentID
		record.CommentURL = best.url
	}
	return record
}

type reasonCandidate struct {
	at        time.Time
	author    string
	body      string
	url       string
	id        int64
	commentID int64
	reviewID  int64
	reviewURL string
	order     int
}

func newerReason(candidate, best reasonCandidate) bool {
	if !candidate.at.Equal(best.at) {
		return candidate.at.After(best.at)
	}
	if candidate.id != best.id {
		return candidate.id > best.id
	}
	if candidate.reviewID != best.reviewID {
		return candidate.reviewID > best.reviewID
	}
	return candidate.order > best.order
}

func (a *Activities) reviewReason(review prread.Review, comments []prread.ReviewComment) string {
	parts := make([]string, 0, MaxReviewComments+1)
	if body := sanitizeReasonText(review.Body); body != "" {
		parts = append(parts, body)
	}
	added := 0
	for _, comment := range comments {
		if added >= MaxReviewComments {
			break
		}
		if !a.isHuman(comment.User) {
			continue
		}
		body := sanitizeReasonText(comment.Body)
		if body == "" {
			continue
		}
		added++
		parts = append(parts, formatCommentReason(strings.TrimSpace(comment.User.Login), strings.TrimSpace(comment.HTMLURL), body))
	}
	return joinReason(parts)
}

// sanitizeReasonText removes NUL bytes and redacts credential-shaped text so a
// reviewer pasting a token cannot make the immutable record invalid or leak
// the token into evidence.
func sanitizeReasonText(value string) string {
	value = strings.ReplaceAll(value, "\x00", "")
	return credscan.Redact(strings.TrimSpace(value))
}

// sanitizeBoundedURL removes control characters, redacts credential-shaped
// substrings and clips an external URL to the rejection record's URL bound.
// External readers and metadata must pass through it before a URL reaches a
// record or the canonical evidence bundle.
func sanitizeBoundedURL(value string) string {
	return rejection.SanitizeURL(value)
}

func sanitizeRecordURLs(record rejection.Record) rejection.Record {
	record.Card = sanitizeBoundedURL(record.Card)
	record.PullRequest = sanitizeBoundedURL(record.PullRequest)
	record.ReviewURL = sanitizeBoundedURL(record.ReviewURL)
	record.CommentURL = sanitizeBoundedURL(record.CommentURL)
	return record
}

func formatCommentReason(author, url, body string) string {
	switch {
	case author != "" && url != "":
		return fmt.Sprintf("comment by %s (%s):\n%s", author, url, body)
	case author != "":
		return fmt.Sprintf("comment by %s:\n%s", author, body)
	case url != "":
		return fmt.Sprintf("comment (%s):\n%s", url, body)
	default:
		return body
	}
}

// joinReason combines ordered parts under MaxReasonChars, preserving earlier
// parts first and appending the truncation marker inside the cap. The full
// marker is always present when any text was cut.
func joinReason(parts []string) string {
	cleaned := make([]string, 0, len(parts))
	fullLen := 0
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		addLen := utf8.RuneCountInString(part)
		if len(cleaned) > 0 {
			addLen += 2 // "\n\n"
		}
		fullLen += addLen
		cleaned = append(cleaned, part)
	}
	if len(cleaned) == 0 {
		return ""
	}
	if fullLen <= rejection.MaxReasonChars {
		return strings.Join(cleaned, "\n\n")
	}

	marker := "\n\n" + ReasonTruncatedMarker
	markerLen := utf8.RuneCountInString(marker)
	budget := rejection.MaxReasonChars - markerLen
	var b strings.Builder
	used := 0
	for i, part := range cleaned {
		sep := ""
		if i > 0 {
			sep = "\n\n"
		}
		sepLen := utf8.RuneCountInString(sep)
		partLen := utf8.RuneCountInString(part)
		if used+sepLen+partLen <= budget {
			b.WriteString(sep)
			b.WriteString(part)
			used += sepLen + partLen
			continue
		}
		remaining := budget - used - sepLen
		if remaining > 0 {
			b.WriteString(sep)
			b.WriteString(truncateRunes(part, remaining))
		}
		break
	}
	if b.Len() == 0 {
		// The marker alone still communicates that a reason was too large.
		marker = ReasonTruncatedMarker
	}
	return b.String() + marker
}

func (a *Activities) reasonUnavailable(record rejection.Record, action string, cause error) rejection.Record {
	record.Status = rejection.StatusReasonUnavailable
	record.Reason = ""
	record.ReasonPresent = false
	a.logWarn("lessonturn: reason could not be read; no lesson",
		"rejection_id", record.ID, "action", action, "error", cause)
	return record
}

func (a *Activities) isHuman(user prread.User) bool {
	return webhook.IsHumanExcluding(webhook.Actor{Login: user.Login, Type: user.Type}, a.BoardLogins...)
}

func prMatches(pr prread.PullRequest, signal rejection.Signal) bool {
	if pr.Number > 0 && pr.Number != signal.PullRequest {
		return false
	}
	if repo := strings.TrimSpace(pr.Base.Repo.FullName); repo != "" &&
		!strings.EqualFold(repo, strings.TrimSpace(signal.Repository)) {
		return false
	}
	return true
}

func mergedAtPresent(value *string) bool {
	return value != nil && strings.TrimSpace(*value) != ""
}

func reviewURL(pullURL string, reviewID int64) string {
	pullURL = strings.TrimSpace(pullURL)
	if pullURL == "" || reviewID <= 0 {
		return ""
	}
	return fmt.Sprintf("%s#pullrequestreview-%d", pullURL, reviewID)
}

func parsedTimeOr(raw string, fallback time.Time) time.Time {
	if parsed := parsedTime(raw); !parsed.IsZero() {
		return parsed
	}
	return fallback.UTC()
}

func parsedTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func truncateRunes(value string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(value) <= max {
		return value
	}
	runes := []rune(value)
	return string(runes[:max])
}

var (
	githubIssueURLPattern = regexp.MustCompile(`https?://github\.com/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/issues/([0-9]+)`)
	// wrapperIssueLinkPattern matches the wrapper's generated PR sentence
	// "Implements <card URL> for AgentArch run ...".
	wrapperIssueLinkPattern = regexp.MustCompile(`(?i)\bimplements\s+(https?://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/issues/[0-9]+)`)
)

// linkedCardIssue extracts the card's same-repository issue number from a
// pull-request body. The card reference resolved from run metadata wins when
// it appears in the body; otherwise the wrapper's "Implements <card URL>"
// phrasing identifies it. A single link is unambiguous; several unrelated
// links without either signal are deliberately treated as no linked card so
// an unrelated issue's comment cannot become the reason.
func linkedCardIssue(body, repository string, preferredCardURL string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(repository), "/")
	if len(parts) != 2 {
		return 0, false
	}
	owner, name := strings.ToLower(parts[0]), strings.ToLower(parts[1])
	type issueLink struct {
		number int
	}
	candidates := make([]issueLink, 0)
	for _, loc := range githubIssueURLPattern.FindAllStringSubmatchIndex(body, -1) {
		if len(loc) < 8 {
			continue
		}
		if strings.ToLower(body[loc[2]:loc[3]]) != owner ||
			strings.ToLower(body[loc[4]:loc[5]]) != name {
			continue
		}
		number, err := strconv.Atoi(body[loc[6]:loc[7]])
		if err != nil || number <= 0 {
			continue
		}
		candidates = append(candidates, issueLink{number: number})
	}
	if preferred, ok := issueNumberForRepository(preferredCardURL, repository); ok {
		for _, candidate := range candidates {
			if candidate.number == preferred {
				return preferred, true
			}
		}
	}
	for _, loc := range wrapperIssueLinkPattern.FindAllStringSubmatchIndex(body, -1) {
		if len(loc) < 4 {
			continue
		}
		if number, ok := issueNumberForRepository(body[loc[2]:loc[3]], repository); ok {
			return number, true
		}
	}
	if len(candidates) == 1 {
		return candidates[0].number, true
	}
	return 0, false
}

func issueNumberForRepository(raw, repository string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(repository), "/")
	if len(parts) != 2 {
		return 0, false
	}
	owner, name := strings.ToLower(parts[0]), strings.ToLower(parts[1])
	match := githubIssueURLPattern.FindStringSubmatch(strings.TrimSpace(raw))
	if len(match) != 4 {
		return 0, false
	}
	if strings.ToLower(match[1]) != owner || strings.ToLower(match[2]) != name {
		return 0, false
	}
	number, err := strconv.Atoi(match[3])
	if err != nil || number <= 0 {
		return 0, false
	}
	return number, true
}

func (a *Activities) logInfo(msg string, args ...any) {
	if a != nil && a.Logger != nil {
		a.Logger.Info(msg, args...)
	}
}

func (a *Activities) logWarn(msg string, args ...any) {
	if a != nil && a.Logger != nil {
		a.Logger.Warn(msg, args...)
	}
}
