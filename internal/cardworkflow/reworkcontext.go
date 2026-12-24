package cardworkflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// Rework PR statuses beyond the shared PRStatus* values.
const (
	ReworkPRNone        = "none"
	ReworkPRUnavailable = "unavailable"
)

// PRFeedbackSource reads the latest human review or comment text from a linked
// pull request. It is optional: without it board rework still carries the
// previous run failure reason and the reviewer's login.
type PRFeedbackSource interface {
	LatestHumanFeedback(ctx context.Context, workspace, repository string, number int, excluded []string) (string, error)
}

// ReworkRejectionRecorder writes the create-only rejection signal for a board
// rework rejection. *rejection.K8s satisfies it in production.
type ReworkRejectionRecorder interface {
	RecordSignal(ctx context.Context, signal rejection.Signal) (bool, error)
}

// ReworkLessonStarter starts the lesson workflow by rejection id.
type ReworkLessonStarter interface {
	StartLesson(ctx context.Context, rejectionID string) error
}

// ReworkContextRequest asks for the linked pull request and bounded feedback a
// rework run should carry.
type ReworkContextRequest struct {
	Card         CardRef
	ClaimID      string
	FencingToken int64
	Workspace    string
	RunIDs       []string
	From         string
	To           string
	Trigger      string
	Actor        string
	ActorType    string
}

// ReworkPR is the linked pull request a rework can reuse.
type ReworkPR struct {
	Status        string `json:"status"`
	Repository    string `json:"repository,omitempty"`
	Number        int    `json:"number,omitempty"`
	URL           string `json:"url,omitempty"`
	Branch        string `json:"branch,omitempty"`
	HeadSHA       string `json:"head_sha,omitempty"`
	OriginalRunID string `json:"original_run_id,omitempty"`
}

// ReworkContextResult is what the card workflow uses to reuse a pull request,
// fail on a merged pull request, or carry feedback into a fresh run.
type ReworkContextResult struct {
	Target       ReworkPR `json:"target"`
	TargetRunID  string   `json:"target_run_id,omitempty"`
	Feedback     string   `json:"feedback,omitempty"`
	ReviewReason string   `json:"review_reason,omitempty"`
	Detail       string   `json:"detail,omitempty"`
}

// ResolveReworkContext finds the card's newest linked pull request, reads its
// state, and builds bounded feedback for the next run. A merged pull request is
// reported as PRStatusMerged so the caller fails the card with reason "PR was
// merged" instead of starting another run.
func (a *Activities) ResolveReworkContext(ctx context.Context, req ReworkContextRequest) (ReworkContextResult, error) {
	if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
		return ReworkContextResult{}, err
	}
	var (
		latestAny, latestImplementing *runs.Run
	)
	if a.Runs != nil {
		for _, id := range req.RunIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			run, err := a.Runs.Get(ctx, id)
			if errors.Is(err, runs.ErrNotFound) {
				continue
			}
			if err != nil {
				return ReworkContextResult{}, fmt.Errorf("read rework run %s: %w", id, err)
			}
			copied := run
			if latestAny == nil || runNewer(copied, *latestAny) {
				latestAny = &copied
			}
			if copied.Definition.Verify() {
				continue
			}
			if latestImplementing == nil || runNewer(copied, *latestImplementing) {
				latestImplementing = &copied
			}
		}
	}
	result := ReworkContextResult{Target: ReworkPR{Status: ReworkPRNone}}
	if latestImplementing != nil {
		result.TargetRunID = latestImplementing.ID
	}

	record, found, err := a.linkedPullRequest(ctx, req, latestImplementing)
	if err != nil {
		return ReworkContextResult{}, err
	}
	if !found {
		result.Feedback = reworkFailureFeedback(latestAny, req)
		return result, nil
	}

	repo := strings.TrimSpace(record.Repo)
	number := record.Number
	url := strings.TrimSpace(record.URL)
	branch := strings.TrimSpace(record.Branch)
	original := strings.TrimSpace(record.OriginalRunID)
	if original == "" && strings.HasPrefix(branch, runs.RunBranchPrefix) {
		original = strings.TrimPrefix(branch, runs.RunBranchPrefix)
	}
	target := ReworkPR{Repository: repo, Number: int(number), URL: url, Branch: branch, OriginalRunID: original}
	if repo == "" || number <= 0 {
		result.Target = ReworkPR{Status: ReworkPRUnavailable}
		result.Feedback = reworkFailureFeedback(latestAny, req)
		return result, nil
	}
	if a.PRReader == nil {
		target.Status = ReworkPRUnavailable
		result.Target = target
		result.Detail = "the pull request reader is not configured"
		result.Feedback = reworkFailureFeedback(latestAny, req)
		return result, nil
	}
	pr, err := a.PRReader.PullRequestState(ctx, req.Workspace, repo, int(number))
	if err != nil {
		if ctx.Err() != nil {
			return ReworkContextResult{}, err
		}
		target.Status = ReworkPRUnavailable
		target.URL = firstNonEmpty(url, target.URL)
		result.Target = target
		result.Detail = "the pull request state could not be resolved"
		result.Feedback = reworkFailureFeedback(latestAny, req)
		return result, nil
	}
	if strings.TrimSpace(pr.URL) != "" {
		target.URL = strings.TrimSpace(pr.URL)
	}
	if strings.TrimSpace(pr.HeadSHA) != "" {
		target.HeadSHA = strings.TrimSpace(pr.HeadSHA)
	}
	if branch == "" {
		branch = strings.TrimSpace(pr.HeadRef)
		target.Branch = branch
	}
	if target.OriginalRunID == "" && strings.HasPrefix(branch, runs.RunBranchPrefix) {
		target.OriginalRunID = strings.TrimPrefix(branch, runs.RunBranchPrefix)
	}
	switch {
	case pr.Merged || strings.EqualFold(strings.TrimSpace(pr.State), "merged"):
		target.Status = PRStatusMerged
	case strings.EqualFold(strings.TrimSpace(pr.State), "open"):
		if pr.HeadRepo != "" && !strings.EqualFold(pr.HeadRepo, repo) ||
			pr.BaseRepo != "" && !strings.EqualFold(pr.BaseRepo, repo) {
			target.Status = ReworkPRUnavailable
			result.Detail = "the linked pull request is not same-repository"
		} else if !runs.ValidRunBranch(branch) {
			target.Status = ReworkPRUnavailable
			result.Detail = "the linked pull request branch is not a managed run branch"
		} else {
			target.Status = PRStatusOpen
		}
	default:
		target.Status = PRStatusClosed
	}
	result.Target = target

	var reviewReason string
	if a.PRFeedback != nil {
		text, feedbackErr := a.PRFeedback.LatestHumanFeedback(
			ctx, req.Workspace, repo, int(number), a.BoardLogins,
		)
		if feedbackErr != nil && a.Logger != nil {
			a.Logger.Warn("read review feedback for rework", "repository", repo, "pull_request", number, "error", feedbackErr)
		}
		reviewReason = boundReworkText(text)
	}
	result.ReviewReason = reviewReason
	result.Feedback = withReviewReason(reworkFailureFeedback(latestAny, req), reviewReason)
	return result, nil
}

func (a *Activities) linkedPullRequest(
	ctx context.Context, req ReworkContextRequest, latest *runs.Run,
) (cardclaim.PullRequestRecord, bool, error) {
	if lookup, ok := a.Claims.(cardclaim.CardPullRequestLookup); ok {
		records, err := lookup.LookupCardPullRequests(ctx, req.Card.Key())
		if err != nil {
			return cardclaim.PullRequestRecord{}, false, fmt.Errorf("lookup card pull requests: %w", err)
		}
		for _, record := range records {
			if strings.TrimSpace(record.Repo) != "" && record.Number > 0 &&
				strings.TrimSpace(record.URL) != "" {
				return record, true, nil
			}
		}
	}
	if latest == nil || latest.PullRequest == nil || strings.TrimSpace(latest.PullRequest.URL) == "" {
		return cardclaim.PullRequestRecord{}, false, nil
	}
	repo := repoFromPullURL(latest.PullRequest.URL)
	if repo == "" {
		repo = strings.TrimSpace(latest.Repository)
	}
	branch := strings.TrimSpace(latest.PullRequest.Branch)
	original := ""
	if strings.HasPrefix(branch, runs.RunBranchPrefix) {
		original = strings.TrimPrefix(branch, runs.RunBranchPrefix)
	}
	if original == "" {
		original = latest.ID
	}
	return cardclaim.PullRequestRecord{
		CardKey:       req.Card.Key(),
		RunID:         latest.ID,
		Repo:          repo,
		Number:        int64(latest.PullRequest.Number),
		URL:           strings.TrimSpace(latest.PullRequest.URL),
		HeadCommit:    strings.TrimSpace(latest.PullRequest.HeadCommit),
		Branch:        branch,
		OriginalRunID: original,
	}, true, nil
}

// reworkFailureFeedback composes the bounded context the next coding run sees:
// reviewer feedback when one was found, then the latest failure or verification
// findings. When a human rejected without a written reason, it says so with the
// actor and column names.
func reworkFailureFeedback(latest *runs.Run, req ReworkContextRequest) string {
	parts := make([]string, 0, 3)
	if req.Trigger == TriggerRejection && strings.TrimSpace(req.Actor) != "" {
		parts = append(parts, fmt.Sprintf(
			"Reviewer %s moved the card from %q back to %q.",
			strings.TrimSpace(req.Actor), strings.TrimSpace(req.From), strings.TrimSpace(req.To),
		))
	}
	if latest != nil {
		if latest.Verification != nil && strings.EqualFold(latest.Verification.Result, "fail") {
			summary := strings.TrimSpace(string(latest.Verification.Findings))
			if summary != "" {
				parts = append(parts, "Verification failed: "+summary)
			} else {
				parts = append(parts, "Verification failed for the previous commit.")
			}
		}
		if latest.Error != nil && strings.TrimSpace(*latest.Error) != "" {
			parts = append(parts, "Previous run failed: "+strings.TrimSpace(*latest.Error))
		}
	}
	return boundReworkText(strings.Join(parts, "\n\n"))
}

// addReviewReason prepends reviewer feedback to feedback text in a helper used
// by the card workflow after ResolveReworkContext returns.
func withReviewReason(feedback, reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return boundReworkText(feedback)
	}
	if strings.TrimSpace(feedback) == "" {
		return boundReworkText(reason)
	}
	return boundReworkText("Reviewer feedback:\n" + reason + "\n\n" + feedback)
}

func boundReworkText(raw string) string {
	text := strings.TrimSpace(credscan.Redact(strings.ReplaceAll(raw, "\r\n", "\n")))
	if text == "" {
		return ""
	}
	if utf8.RuneCountInString(text) <= runs.MaxPRFeedbackRunes {
		return text
	}
	runes := []rune(text)
	return strings.TrimSpace(string(runes[:runs.MaxPRFeedbackRunes-3])) + "..."
}

func sanitizeSignalReason(raw string) string {
	text := strings.Join(strings.Fields(credscan.Redact(strings.ReplaceAll(raw, "\r\n", " "))), " ")
	if utf8.RuneCountInString(text) <= rejection.MaxReasonChars {
		return text
	}
	runes := []rune(text)
	return strings.TrimSpace(string(runes[:rejection.MaxReasonChars-3])) + "..."
}

func runNewer(a, b runs.Run) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID > b.ID
}

// repoFromPullURL returns owner/repo from a GitHub pull request URL.
func repoFromPullURL(raw string) string {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	marker := "/pull/"
	index := strings.LastIndex(raw, marker)
	if index <= 0 {
		return ""
	}
	prefix := raw[:index]
	parts := strings.Split(prefix, "/")
	if len(parts) < 2 {
		return ""
	}
	owner, repo := strings.TrimSpace(parts[len(parts)-2]), strings.TrimSpace(parts[len(parts)-1])
	if owner == "" || repo == "" {
		return ""
	}
	return owner + "/" + repo
}

// ReworkRejectionRequest carries one board-rejection signal from the card
// workflow to the lesson loop.
type ReworkRejectionRequest struct {
	Card           CardRef
	ClaimID        string
	FencingToken   int64
	EventKey       string
	DeliveryID     string
	Workspace      string
	RunID          string
	Repository     string
	PullRequest    int
	PullRequestURL string
	Reviewer       string
	Reason         string
	OccurredAt     time.Time
}

// RecordReworkRejection writes the create-only board-review signal and starts
// the lesson workflow. It is idempotent by rejection id.
func (a *Activities) RecordReworkRejection(ctx context.Context, req ReworkRejectionRequest) error {
	if a.Rejections == nil || a.LessonStarter == nil {
		return nil
	}
	if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
		return err
	}
	if strings.TrimSpace(req.Workspace) == "" || strings.TrimSpace(req.RunID) == "" ||
		strings.TrimSpace(req.Repository) == "" || req.PullRequest <= 0 ||
		strings.TrimSpace(req.Reviewer) == "" || strings.TrimSpace(req.EventKey) == "" {
		return nil
	}
	occurred := req.OccurredAt.UTC()
	if occurred.IsZero() {
		occurred = time.Now().UTC()
	}
	source := rejection.SourceBoardReview
	signal := rejection.Signal{
		RejectionID:      rejection.ID(source, req.EventKey),
		Source:           source,
		ProviderEventKey: req.EventKey,
		DeliveryID:       req.DeliveryID,
		Workspace:        req.Workspace,
		RunID:            req.RunID,
		Repository:       req.Repository,
		PullRequest:      req.PullRequest,
		PullRequestURL:   req.PullRequestURL,
		Reviewer:         strings.TrimSpace(req.Reviewer),
		ReceivedAt:       occurred,
		Disposition:      rejection.DispositionBoardReview,
		Reason:           sanitizeSignalReason(req.Reason),
	}
	if _, err := a.Rejections.RecordSignal(ctx, signal); err != nil {
		return fmt.Errorf("record board-review rejection signal: %w", err)
	}
	if err := a.LessonStarter.StartLesson(ctx, signal.RejectionID); err != nil {
		return fmt.Errorf("start board-review lesson workflow: %w", err)
	}
	return nil
}
