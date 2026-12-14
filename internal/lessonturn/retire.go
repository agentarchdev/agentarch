package lessonturn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/lessonpublish"
	"github.com/agentarchdev/agentarch/internal/rejection"
)

// LessonRetireWorkflowName is the Temporal workflow type name registered by
// the worker for a dismissed review's retirement.
const LessonRetireWorkflowName = "LessonRetireWorkflow"

// RetireStore is the create-only retirement record seam. rejection.K8s
// satisfies it; tests use an in-memory fake.
type RetireStore interface {
	RecordRetire(ctx context.Context, record rejection.RetireRecord) (bool, error)
	GetRetire(ctx context.Context, rejectionID string) (rejection.RetireRecord, error)
}

// RetireRequest names the rejected review whose candidate is withdrawn.
type RetireRequest struct {
	RejectionID string `json:"rejection_id"`
}

// RetireCandidateResult carries the retire record produced by the activity
// before the workflow writes it through the create-only store.
type RetireCandidateResult struct {
	Record rejection.RetireRecord `json:"record"`
}

// WriteRetireRequest is the create-only retire record write.
type WriteRetireRequest struct {
	Record rejection.RetireRecord `json:"record"`
}

// WriteRetireResult reports whether this call created the retire record or
// found it already stored (a replay).
type WriteRetireResult struct {
	RejectionID string `json:"rejection_id"`
	Written     bool   `json:"written"`
	Duplicate   bool   `json:"duplicate"`
}

// ReadRetireRequest names the rejection whose retire record is read.
type ReadRetireRequest struct {
	RejectionID string `json:"rejection_id"`
}

// ReadRetireResult reports whether a retire record exists.
type ReadRetireResult struct {
	RejectionID string                 `json:"rejection_id"`
	Found       bool                   `json:"found"`
	Record      rejection.RetireRecord `json:"record,omitempty"`
}

// LessonRetireResult is the retirement workflow's result: the create-only
// record's human-facing fields. It never carries a token or PR body.
type LessonRetireResult struct {
	RejectionID string    `json:"rejection_id"`
	ReviewID    int64     `json:"review_id,omitempty"`
	Status      string    `json:"status"`
	PRURL       string    `json:"pr_url,omitempty"`
	Message     string    `json:"message,omitempty"`
	At          time.Time `json:"at"`
}

// LessonRetireWorkflow retires a lesson candidate after a review dismissal.
// It reads the dismissal signal and prior outcomes, asks the publisher to
// close an open unmerged draft PR if one exists, records one create-only
// retire record, and ends. It never merges or deletes a file, and a replay
// returns the first record without calling the publisher again.
func LessonRetireWorkflow(ctx workflow.Context, input LessonWorkflowInput) (LessonRetireResult, error) {
	id := strings.TrimSpace(input.RejectionID)
	if id == "" {
		return LessonRetireResult{}, errors.New("lessonturn: rejection id is required")
	}
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout:    activityStartToClose,
		ScheduleToCloseTimeout: activityScheduleToClose,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    30 * time.Second,
			MaximumAttempts:    maxActivityAttempts,
		},
	})

	var acts *Activities
	var existing ReadRetireResult
	if err := workflow.ExecuteActivity(ctx, acts.GetLessonRetire, ReadRetireRequest{RejectionID: id}).Get(ctx, &existing); err != nil {
		return LessonRetireResult{}, fmt.Errorf("lessonturn: read retire record for %q: %w", id, err)
	}
	if existing.Found {
		return retireResultFromRecord(id, existing.Record)
	}

	var retired RetireCandidateResult
	if err := workflow.ExecuteActivity(ctx, acts.RetireLessonCandidate, RetireRequest{RejectionID: id}).Get(ctx, &retired); err != nil {
		return LessonRetireResult{}, fmt.Errorf("lessonturn: retire candidate %q: %w", id, err)
	}
	if retired.Record.RejectionID != id {
		return LessonRetireResult{}, fmt.Errorf("lessonturn: retire activity returned rejection %q for %q",
			retired.Record.RejectionID, id)
	}
	var write WriteRetireResult
	if err := workflow.ExecuteActivity(ctx, acts.RecordRetireOutcome, WriteRetireRequest{Record: retired.Record}).Get(ctx, &write); err != nil {
		return LessonRetireResult{}, fmt.Errorf("lessonturn: write retire record %q: %w", id, err)
	}
	final := retired.Record
	if write.Duplicate {
		var stored ReadRetireResult
		if err := workflow.ExecuteActivity(ctx, acts.GetLessonRetire, ReadRetireRequest{RejectionID: id}).Get(ctx, &stored); err != nil {
			return LessonRetireResult{}, fmt.Errorf("lessonturn: read stored retire record for %q: %w", id, err)
		}
		if stored.Found {
			final = stored.Record
		}
	}
	return retireResultFromRecord(id, final)
}

func retireResultFromRecord(id string, record rejection.RetireRecord) (LessonRetireResult, error) {
	if record.RejectionID != id {
		return LessonRetireResult{}, fmt.Errorf("lessonturn: retire record holds rejection %q for %q",
			record.RejectionID, id)
	}
	if err := record.Validate(); err != nil {
		return LessonRetireResult{}, fmt.Errorf("lessonturn: retire record %q is invalid: %w", id, err)
	}
	return LessonRetireResult{
		RejectionID: id,
		ReviewID:    record.ReviewID,
		Status:      record.Status,
		PRURL:       record.PRURL,
		Message:     record.Message,
		At:          record.At,
	}, nil
}

// RetireLessonCandidate reads the dismissal action explicitly, reads the turn
// and publish outcomes to find any candidate PR, asks the publisher to close
// an open unmerged draft PR, and returns the retire record for the workflow to
// write. It never merges a PR or deletes a lesson file.
func (a *Activities) RetireLessonCandidate(ctx context.Context, req RetireRequest) (RetireCandidateResult, error) {
	id := strings.TrimSpace(req.RejectionID)
	if id == "" {
		return RetireCandidateResult{}, errors.New("lessonturn: rejection id is required")
	}
	if a == nil || a.Rejections == nil {
		return RetireCandidateResult{}, errors.New("lessonturn: rejection store is not configured")
	}
	now := a.now()

	base, err := a.Rejections.GetSignal(ctx, id)
	if err != nil {
		if errors.Is(err, rejection.ErrNotFound) {
			return a.retireRecordResult(id, 0, rejection.RetireStatusNoCandidate, "",
				"no rejection signal is recorded; nothing to retire", now)
		}
		return RetireCandidateResult{}, fmt.Errorf("lessonturn: read rejection signal %q: %w", id, err)
	}
	if err := base.Validate(); err != nil {
		return RetireCandidateResult{}, fmt.Errorf("lessonturn: rejection signal %q is invalid: %w", id, err)
	}
	if base.RejectionID != id {
		return RetireCandidateResult{}, fmt.Errorf("lessonturn: signal %q holds rejection %q", id, base.RejectionID)
	}
	reviewID := base.ReviewID
	if base.Source != rejection.SourcePullRequestReview {
		return a.retireRecordResult(id, reviewID, rejection.RetireStatusNoCandidate, "",
			"retirement applies only to a dismissed review; nothing to retire", now)
	}
	// A submitted and a dismissed review share the rejection id, and the id
	// lookup can return either one. Read the dismissal action explicitly so a
	// submitted signal received later never stands in for the dismissal.
	dismissed, err := a.Rejections.GetSignalForAction(ctx, base.EventKey(), rejection.SignalActionDismissed)
	if err != nil {
		if errors.Is(err, rejection.ErrNotFound) {
			return a.retireRecordResult(id, reviewID, rejection.RetireStatusNoCandidate, "",
				"review dismissal is not recorded; nothing to retire", now)
		}
		return RetireCandidateResult{}, fmt.Errorf("lessonturn: read dismissal signal for %q: %w", id, err)
	}
	if err := dismissed.Validate(); err != nil {
		return RetireCandidateResult{}, fmt.Errorf("lessonturn: dismissal signal for %q is invalid: %w", id, err)
	}
	if dismissed.RejectionID != id {
		return RetireCandidateResult{}, fmt.Errorf("lessonturn: dismissal signal for %q holds rejection %q", id, dismissed.RejectionID)
	}
	if dismissed.Source != rejection.SourcePullRequestReview ||
		dismissed.Action() != rejection.SignalActionDismissed {
		return RetireCandidateResult{}, fmt.Errorf("lessonturn: signal %q is not a review dismissal", id)
	}
	if dismissed.ReviewID > 0 {
		reviewID = dismissed.ReviewID
	}

	// Read the turn outcome and any prior publish outcome. An early dismissal
	// may have neither; the publisher still checks for an open draft PR in
	// case a publish raced ahead, and returns no_candidate when none exists.
	if a.Outcomes == nil {
		return RetireCandidateResult{}, errors.New("lessonturn: outcome store is not configured")
	}
	turn, err := a.Outcomes.GetOutcome(ctx, id)
	if err != nil && !errors.Is(err, rejection.ErrNotFound) {
		return RetireCandidateResult{}, fmt.Errorf("lessonturn: read turn outcome %q: %w", id, err)
	}
	if err == nil && turn.RejectionID != id {
		return RetireCandidateResult{}, fmt.Errorf("lessonturn: turn outcome holds rejection %q for %q",
			turn.RejectionID, id)
	}

	prNumber := 0
	prURL := ""
	if a.PublishOutcomes == nil {
		return RetireCandidateResult{}, errors.New("lessonturn: publish outcome store is not configured")
	}
	publishOutcome, err := a.PublishOutcomes.GetPublishOutcome(ctx, id)
	if err != nil && !errors.Is(err, rejection.ErrNotFound) {
		return RetireCandidateResult{}, fmt.Errorf("lessonturn: read publish outcome %q: %w", id, err)
	}
	if err == nil {
		if publishOutcome.RejectionID != id {
			return RetireCandidateResult{}, fmt.Errorf("lessonturn: publish outcome holds rejection %q for %q",
				publishOutcome.RejectionID, id)
		}
		prNumber = publishOutcome.PRNumber
		prURL = publishOutcome.PRURL
	}

	if a.Publisher == nil {
		return a.retireRecordResult(id, reviewID, rejection.RetireStatusFailed, prURL,
			fmt.Sprintf("lesson candidate for %s was not retired: the publisher is not configured", id), now)
	}
	retired, retireErr := a.Publisher.Retire(ctx, lessonpublish.RetireInput{
		RejectionID: id,
		PRNumber:    prNumber,
		PRURL:       prURL,
	})
	if retireErr != nil {
		return a.retireRecordResult(id, reviewID, rejection.RetireStatusFailed, prURL,
			fmt.Sprintf("lesson candidate for %s was not retired: %v", id, retireErr), now)
	}
	status := retired.Status
	switch status {
	case rejection.RetireStatusRetired, rejection.RetireStatusNoCandidate, rejection.RetireStatusFailed:
	default:
		status = rejection.RetireStatusFailed
		retired.Message = fmt.Sprintf("lesson candidate for %s was not retired: publisher returned an unexpected status", id)
		retired.PRURL = ""
	}
	message := retired.Message
	if strings.TrimSpace(message) == "" {
		switch status {
		case rejection.RetireStatusRetired:
			message = lessonpublish.WithdrawnMessage
		case rejection.RetireStatusNoCandidate:
			message = fmt.Sprintf("lesson candidate for %s has no open draft; nothing to retire", id)
		default:
			message = fmt.Sprintf("lesson candidate for %s was not retired", id)
		}
	}
	return a.retireRecordResult(id, reviewID, status, firstNonEmpty(retired.PRURL, prURL), message, now)
}

func (a *Activities) retireRecordResult(
	id string, reviewID int64, status, prURL, message string, at time.Time,
) (RetireCandidateResult, error) {
	record := rejection.RetireRecord{
		RejectionID: id,
		ReviewID:    reviewID,
		Status:      status,
		PRURL:       sanitizeBoundedURL(prURL),
		Message:     sanitizeOutcomeText(message),
		At:          at,
	}
	if err := record.Validate(); err != nil {
		return RetireCandidateResult{}, fmt.Errorf("lessonturn: retire record for %q is invalid: %w", id, err)
	}
	return RetireCandidateResult{Record: record}, nil
}

// RecordRetireOutcome writes one create-only retire record. A duplicate is
// success: the store keeps the first record and the workflow returns it.
func (a *Activities) RecordRetireOutcome(
	ctx context.Context, req WriteRetireRequest,
) (WriteRetireResult, error) {
	record := req.Record
	if err := record.Validate(); err != nil {
		return WriteRetireResult{}, fmt.Errorf("lessonturn: retire record is invalid: %w", err)
	}
	if a == nil || a.RetireOutcomes == nil {
		return WriteRetireResult{}, errors.New("lessonturn: retire outcome store is not configured")
	}
	written, err := a.RetireOutcomes.RecordRetire(ctx, record)
	if err != nil {
		return WriteRetireResult{}, fmt.Errorf("lessonturn: write retire record %q: %w", record.RejectionID, err)
	}
	return WriteRetireResult{
		RejectionID: record.RejectionID,
		Written:     written,
		Duplicate:   !written,
	}, nil
}

// GetLessonRetire reads an existing retire record so a re-executed workflow
// returns the first result without calling the publisher again.
func (a *Activities) GetLessonRetire(
	ctx context.Context, req ReadRetireRequest,
) (ReadRetireResult, error) {
	id := strings.TrimSpace(req.RejectionID)
	if id == "" {
		return ReadRetireResult{}, errors.New("lessonturn: retire record read needs a rejection id")
	}
	if a == nil || a.RetireOutcomes == nil {
		return ReadRetireResult{}, errors.New("lessonturn: retire outcome store is not configured")
	}
	record, err := a.RetireOutcomes.GetRetire(ctx, id)
	if err != nil {
		if errors.Is(err, rejection.ErrNotFound) {
			return ReadRetireResult{RejectionID: id}, nil
		}
		return ReadRetireResult{}, fmt.Errorf("lessonturn: read retire record %q: %w", id, err)
	}
	if record.RejectionID != id {
		return ReadRetireResult{}, fmt.Errorf("lessonturn: retire record returned rejection %q for %q",
			record.RejectionID, id)
	}
	return ReadRetireResult{
		RejectionID: id,
		Found:       true,
		Record:      record,
	}, nil
}
