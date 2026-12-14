package lessonturn

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/lessonpublish"
	"github.com/agentarchdev/agentarch/internal/rejection"
)

// Publisher is the narrow publish/retire seam. lessonpublish.Publisher
// satisfies it; tests use an in-memory fake. The lesson turn itself never
// holds or calls this seam: only the publish and retire activities do.
type Publisher interface {
	Publish(ctx context.Context, input lessonpublish.Input) (lessonpublish.Result, error)
	Retire(ctx context.Context, input lessonpublish.RetireInput) (lessonpublish.RetireResult, error)
}

// PublishOutcomeStore is the create-only publish outcome seam. rejection.K8s
// satisfies it; tests use an in-memory fake.
type PublishOutcomeStore interface {
	RecordPublishOutcome(ctx context.Context, outcome rejection.PublishOutcome) (bool, error)
	GetPublishOutcome(ctx context.Context, rejectionID string) (rejection.PublishOutcome, error)
}

// PublishLessonRequest is the trusted publisher input built by the workflow
// from the rejection record, the validated candidate and the turn outcome.
// The model never supplies the record or provenance fields.
type PublishLessonRequest struct {
	Request  PublishRequest   `json:"request"`
	Record   rejection.Record `json:"record"`
	Model    string           `json:"model,omitempty"`
	KeyAlias string           `json:"key_alias,omitempty"`
}

// PublishLessonResult carries the one outcome the workflow records.
type PublishLessonResult struct {
	Outcome rejection.PublishOutcome `json:"outcome"`
}

// WritePublishOutcomeRequest is the create-only publish outcome write.
type WritePublishOutcomeRequest struct {
	Outcome rejection.PublishOutcome `json:"outcome"`
}

// WritePublishOutcomeResult reports whether this call created the outcome or
// found the rejection already stored (a replay).
type WritePublishOutcomeResult struct {
	RejectionID string `json:"rejection_id"`
	Written     bool   `json:"written"`
	Duplicate   bool   `json:"duplicate"`
}

// ReadPublishOutcomeRequest names the rejection whose publish outcome is read.
type ReadPublishOutcomeRequest struct {
	RejectionID string `json:"rejection_id"`
}

// ReadPublishOutcomeResult reports whether a publish outcome exists.
type ReadPublishOutcomeResult struct {
	RejectionID string                   `json:"rejection_id"`
	Found       bool                     `json:"found"`
	Outcome     rejection.PublishOutcome `json:"outcome,omitempty"`
}

// PublishLesson validates the trusted request, calls the separate lesson
// publisher and maps every publication result, including a failure, into a
// PublishOutcome. It returns a Go error only for a malformed request or a
// missing activity dependency, which is a programming error rather than a
// publish result.
func (a *Activities) PublishLesson(ctx context.Context, req PublishLessonRequest) (PublishLessonResult, error) {
	if a == nil || a.Publisher == nil {
		return PublishLessonResult{}, errors.New("lessonturn: lesson publisher is not configured")
	}
	now := a.now()
	input, id, err := publishInput(req, now)
	if err != nil {
		return PublishLessonResult{}, err
	}
	// Re-read the explicit dismissal before asking the publisher to write.
	// The publisher repeats this check immediately before its first remote
	// write and again after creating the draft PR; this early stop keeps a
	// dismissal visible before publish from reaching the publisher at all.
	if a.Rejections == nil {
		return PublishLessonResult{}, errors.New("lessonturn: rejection store is not configured")
	}
	dismissed, err := DismissalChecker{Rejections: a.Rejections}.Dismissed(ctx, id)
	if err != nil {
		outcome, outcomeErr := failedPublishOutcome(id,
			fmt.Sprintf("lesson candidate %s was not published: check review dismissal: %v", id, err), now)
		if outcomeErr != nil {
			return PublishLessonResult{}, outcomeErr
		}
		return PublishLessonResult{Outcome: outcome}, nil
	}
	if dismissed {
		outcome, outcomeErr := dismissedPublishOutcome(id, now)
		if outcomeErr != nil {
			return PublishLessonResult{}, outcomeErr
		}
		return PublishLessonResult{Outcome: outcome}, nil
	}
	result, publishErr := a.Publisher.Publish(ctx, input)
	if publishErr != nil {
		outcome, outcomeErr := failedPublishOutcome(id,
			fmt.Sprintf("lesson candidate %s was not published: %v", id, publishErr), now)
		if outcomeErr != nil {
			return PublishLessonResult{}, outcomeErr
		}
		return PublishLessonResult{Outcome: outcome}, nil
	}
	outcome, outcomeErr := publishOutcomeFromResult(id, result, now)
	if outcomeErr != nil {
		return PublishLessonResult{}, outcomeErr
	}
	return PublishLessonResult{Outcome: outcome}, nil
}

// publishInput builds the publisher's safe input from the immutable rejection
// record and the validated candidate. It never trusts a model-supplied path,
// branch, URL, digest or provenance field.
func publishInput(req PublishLessonRequest, now time.Time) (lessonpublish.Input, string, error) {
	id := strings.TrimSpace(req.Request.RejectionID)
	if id == "" {
		return lessonpublish.Input{}, "", errors.New("lessonturn: publish request has no rejection id")
	}
	if strings.TrimSpace(req.Record.ID) != id {
		return lessonpublish.Input{}, id, fmt.Errorf("lessonturn: publish record id %q does not match rejection %q",
			req.Record.ID, id)
	}
	if err := req.Record.Validate(); err != nil {
		return lessonpublish.Input{}, id, fmt.Errorf("lessonturn: publish rejection record %q is invalid: %w", id, err)
	}
	candidate := req.Request.Candidate
	if candidate.Kind != CandidateKindLesson || candidate.Lesson == nil {
		return lessonpublish.Input{}, id, errors.New("lessonturn: publish request has no validated lesson candidate")
	}
	digest := strings.TrimSpace(req.Request.EvidenceDigest)
	if digest == "" {
		digest = strings.TrimSpace(candidate.EvidenceDigest)
	}
	if digest == "" {
		digest = strings.TrimSpace(req.Record.EvidenceDigest)
	}
	if digest == "" {
		return lessonpublish.Input{}, id, errors.New("lessonturn: publish request has no evidence digest")
	}
	if candidate.EvidenceDigest != "" && candidate.EvidenceDigest != digest {
		return lessonpublish.Input{}, id, errors.New("lessonturn: publish candidate evidence digest does not match the request")
	}
	reviewID := ""
	if req.Record.ReviewID > 0 {
		reviewID = strconv.FormatInt(req.Record.ReviewID, 10)
	}
	lesson := candidate.Lesson
	return lessonpublish.Input{
		RejectionID:    id,
		Workspace:      req.Record.Workspace,
		Role:           lesson.Role,
		Trigger:        lesson.Trigger,
		AppliesTo:      lesson.AppliesTo,
		Text:           lesson.Text,
		ExpiresInDays:  lesson.ExpiresInDays,
		Supersedes:     lesson.Supersedes,
		EvidenceDigest: digest,
		Model:          req.Model,
		KeyAlias:       req.KeyAlias,
		RunID:          req.Record.RunID,
		ClaimID:        req.Record.ClaimID,
		CardURL:        req.Record.Card,
		PullRequest:    req.Record.PullRequest,
		ReviewID:       reviewID,
		ReviewURL:      req.Record.ReviewURL,
		DeliveryID:     req.Record.DeliveryID,
		Reviewer:       req.Record.ReviewedBy,
		ReviewedAt:     req.Record.ReviewedAt,
		Reason:         req.Record.Reason,
		Now:            now,
	}, id, nil
}

func publishOutcomeFromResult(id string, result lessonpublish.Result, at time.Time) (rejection.PublishOutcome, error) {
	switch result.Status {
	case rejection.PublishStatusPublished, rejection.PublishStatusAlreadyOpen,
		rejection.PublishStatusRejected, rejection.PublishStatusFailed:
	default:
		return failedPublishOutcome(id,
			fmt.Sprintf("lesson candidate %s was not published: publisher returned an unexpected status", id), at)
	}
	outcome := rejection.PublishOutcome{
		RejectionID: id,
		Status:      result.Status,
		Mode:        result.Mode,
		LessonID:    result.LessonID,
		Path:        result.Path,
		PRURL:       sanitizeBoundedURL(result.PRURL),
		PRNumber:    result.PRNumber,
		Branch:      result.Branch,
		Message:     sanitizeOutcomeText(result.Message),
		At:          at,
	}
	if err := outcome.Validate(); err != nil {
		return failedPublishOutcome(id,
			fmt.Sprintf("lesson candidate %s was not published: invalid publisher result: %v", id, err), at)
	}
	return outcome, nil
}

func failedPublishOutcome(id, message string, at time.Time) (rejection.PublishOutcome, error) {
	message = sanitizeOutcomeText(message)
	if message == "" {
		message = fmt.Sprintf("lesson candidate %s was not published", id)
	}
	outcome := rejection.PublishOutcome{
		RejectionID: id,
		Status:      rejection.PublishStatusFailed,
		Message:     message,
		At:          at,
	}
	if err := outcome.Validate(); err != nil {
		return rejection.PublishOutcome{}, fmt.Errorf("lessonturn: failed publish outcome for %q is invalid: %w", id, err)
	}
	return outcome, nil
}

func dismissedPublishOutcome(id string, at time.Time) (rejection.PublishOutcome, error) {
	lessonID, err := lessonpublish.LessonID(id)
	label := lessonID
	if err != nil || strings.TrimSpace(label) == "" {
		label = id
	}
	outcome := rejection.PublishOutcome{
		RejectionID: id,
		Status:      rejection.PublishStatusRejected,
		LessonID:    lessonID,
		Message:     sanitizeOutcomeText(fmt.Sprintf("lesson candidate %s was not published: review was dismissed", label)),
		At:          at,
	}
	if err := outcome.Validate(); err != nil {
		return rejection.PublishOutcome{}, fmt.Errorf("lessonturn: dismissed publish outcome for %q is invalid: %w", id, err)
	}
	return outcome, nil
}

// RecordPublishOutcome writes one create-only publish outcome. A duplicate is
// success: the store keeps the first record and the workflow returns it.
func (a *Activities) RecordPublishOutcome(
	ctx context.Context, req WritePublishOutcomeRequest,
) (WritePublishOutcomeResult, error) {
	outcome := req.Outcome
	if err := outcome.Validate(); err != nil {
		return WritePublishOutcomeResult{}, fmt.Errorf("lessonturn: publish outcome is invalid: %w", err)
	}
	if a == nil || a.PublishOutcomes == nil {
		return WritePublishOutcomeResult{}, errors.New("lessonturn: publish outcome store is not configured")
	}
	written, err := a.PublishOutcomes.RecordPublishOutcome(ctx, outcome)
	if err != nil {
		return WritePublishOutcomeResult{}, fmt.Errorf("lessonturn: write publish outcome %q: %w", outcome.RejectionID, err)
	}
	return WritePublishOutcomeResult{
		RejectionID: outcome.RejectionID,
		Written:     written,
		Duplicate:   !written,
	}, nil
}

// GetPublishOutcome reads an existing publish outcome so a replay returns the
// original result instead of opening a second draft PR.
func (a *Activities) GetPublishOutcome(
	ctx context.Context, req ReadPublishOutcomeRequest,
) (ReadPublishOutcomeResult, error) {
	id := strings.TrimSpace(req.RejectionID)
	if id == "" {
		return ReadPublishOutcomeResult{}, errors.New("lessonturn: publish outcome read needs a rejection id")
	}
	if a == nil || a.PublishOutcomes == nil {
		return ReadPublishOutcomeResult{}, errors.New("lessonturn: publish outcome store is not configured")
	}
	outcome, err := a.PublishOutcomes.GetPublishOutcome(ctx, id)
	if err != nil {
		if errors.Is(err, rejection.ErrNotFound) {
			return ReadPublishOutcomeResult{RejectionID: id}, nil
		}
		return ReadPublishOutcomeResult{}, fmt.Errorf("lessonturn: read publish outcome %q: %w", id, err)
	}
	if outcome.RejectionID != id {
		return ReadPublishOutcomeResult{}, fmt.Errorf("lessonturn: publish outcome returned rejection %q for %q",
			outcome.RejectionID, id)
	}
	return ReadPublishOutcomeResult{
		RejectionID: id,
		Found:       true,
		Outcome:     outcome,
	}, nil
}

// sanitizeOutcomeText keeps a publisher message inside the record bounds and
// removes control characters and credential shapes before it is recorded.
func sanitizeOutcomeText(value string) string {
	value = credscan.Redact(value)
	value = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	value = strings.TrimSpace(value)
	clipped, _ := clipRunes(value, rejection.MaxReasonChars)
	return clipped
}
