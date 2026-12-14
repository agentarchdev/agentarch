package lessonturn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/rejection"
)

// Activity timeouts and retry bound. Reads may retry a small bounded number of
// times; no activity here calls a model.
const (
	activityStartToClose    = 2 * time.Minute
	activityScheduleToClose = 10 * time.Minute
	maxActivityAttempts     = 4
)

// LessonWorkflowName is the Temporal workflow type name. Registering
// LessonWorkflow gives the same name by default; the constant is exported so
// callers can name the workflow type without importing the workflow package's
// registration.
const LessonWorkflowName = "LessonWorkflow"

// LessonWorkflowInput carries only the rejection id. The signal, run
// metadata, evidence and reason are read from the durable stores, never from
// workflow input.
type LessonWorkflowInput struct {
	RejectionID string `json:"rejection_id"`
}

// LessonWorkflowResult is the pre-turn outcome. P5 extends this workflow after
// a recorded rejection with a complete evidence digest; until then a recorded
// result is the clean seam where the lesson turn begins.
type LessonWorkflowResult struct {
	RejectionID    string `json:"rejection_id"`
	Status         string `json:"status"`
	EvidenceDigest string `json:"evidence_digest,omitempty"`
	CommentOutcome string `json:"comment_outcome,omitempty"`
}

// LessonWorkflow is the lesson loop's pre-turn workflow: resolve the
// rejection, assemble bounded evidence for a recorded reason, write the
// create-only rejection record, and post exactly one reasonless card comment.
// Terminal statuses end the workflow without a model or a lesson.
//
// Later slices insert the lesson turn after a recorded record with an
// evidence digest. This workflow performs no publish, merge or retirement.
func LessonWorkflow(ctx workflow.Context, input LessonWorkflowInput) (LessonWorkflowResult, error) {
	id := strings.TrimSpace(input.RejectionID)
	if id == "" {
		return LessonWorkflowResult{}, errors.New("lessonturn: rejection id is required")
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
	var resolved ResolveResult
	if err := workflow.ExecuteActivity(ctx, acts.ResolveRejection, ResolveRequest{RejectionID: id}).Get(ctx, &resolved); err != nil {
		return LessonWorkflowResult{}, fmt.Errorf("lessonturn: resolve rejection %q: %w", id, err)
	}
	if strings.TrimSpace(resolved.RejectionID) != id {
		return LessonWorkflowResult{}, fmt.Errorf("lessonturn: resolve returned rejection %q for %q", resolved.RejectionID, id)
	}
	record := resolved.Record
	if record.ID != id {
		return LessonWorkflowResult{}, fmt.Errorf("lessonturn: resolved record id %q does not match %q", record.ID, id)
	}
	result := LessonWorkflowResult{RejectionID: id, Status: resolved.Status}

	switch resolved.Status {
	case rejection.StatusRecorded:
		var evidence EvidenceResult
		if err := workflow.ExecuteActivity(ctx, acts.AssembleEvidence, EvidenceRequest{
			RejectionID: id,
			Record:      record,
		}).Get(ctx, &evidence); err != nil {
			return LessonWorkflowResult{}, fmt.Errorf("lessonturn: assemble evidence for %q: %w", id, err)
		}
		if strings.TrimSpace(evidence.RejectionID) != id {
			return LessonWorkflowResult{}, fmt.Errorf("lessonturn: evidence returned rejection %q for %q", evidence.RejectionID, id)
		}
		switch evidence.Status {
		case rejection.StatusRecorded:
			if strings.TrimSpace(evidence.Digest) == "" {
				return LessonWorkflowResult{}, fmt.Errorf("lessonturn: evidence for %q has no digest", id)
			}
			record.EvidenceDigest = evidence.Digest
			if strings.TrimSpace(evidence.CardURL) != "" {
				record.Card = strings.TrimSpace(evidence.CardURL)
			}
			result.EvidenceDigest = evidence.Digest
		case rejection.StatusPinnedConfigMissing, rejection.StatusEvidenceUnavailable:
			record.Status = evidence.Status
			record.EvidenceDigest = ""
			result.Status = evidence.Status
		default:
			return LessonWorkflowResult{}, fmt.Errorf("lessonturn: unexpected evidence status %q", evidence.Status)
		}
		if err := writeRejectionRecord(ctx, acts, record); err != nil {
			return LessonWorkflowResult{}, err
		}
		return result, nil

	case rejection.StatusReasonless, rejection.StatusStale, rejection.StatusDismissed,
		rejection.StatusRoleUnresolved, rejection.StatusReasonUnavailable,
		rejection.StatusPinnedConfigMissing, rejection.StatusEvidenceUnavailable:
		if err := writeRejectionRecord(ctx, acts, record); err != nil {
			return LessonWorkflowResult{}, err
		}
		if resolved.Status == rejection.StatusReasonless {
			var comment ReasonlessResult
			if err := workflow.ExecuteActivity(ctx, acts.CommentReasonless, ReasonlessRequest{
				RejectionID: id,
				Workspace:   resolved.Workspace,
				Card:        resolved.Card,
			}).Get(ctx, &comment); err != nil {
				return LessonWorkflowResult{}, fmt.Errorf("lessonturn: comment reasonless %q: %w", id, err)
			}
			result.CommentOutcome = comment.Outcome
		}
		return result, nil

	default:
		return LessonWorkflowResult{}, fmt.Errorf("lessonturn: unexpected resolve status %q", resolved.Status)
	}
}

// WriteRejectionRequest is the create-only record write.
type WriteRejectionRequest struct {
	Record rejection.Record `json:"record"`
}

// WriteRejectionResult reports whether this call created the record or found
// the same event already stored (a replay).
type WriteRejectionResult struct {
	RejectionID string `json:"rejection_id"`
	Written     bool   `json:"written"`
	Duplicate   bool   `json:"duplicate"`
}

// RecordRejection writes the immutable rejection record once. A duplicate for
// the same event is success: the create-only store confirms the identity and
// the workflow continues without rewriting it.
func (a *Activities) RecordRejection(ctx context.Context, req WriteRejectionRequest) (WriteRejectionResult, error) {
	record := req.Record
	if err := record.Validate(); err != nil {
		return WriteRejectionResult{}, fmt.Errorf("lessonturn: rejection record is invalid: %w", err)
	}
	if a == nil || a.Rejections == nil {
		return WriteRejectionResult{}, errors.New("lessonturn: rejection store is not configured")
	}
	written, err := a.Rejections.RecordRejection(ctx, record)
	if err != nil {
		return WriteRejectionResult{}, fmt.Errorf("lessonturn: write rejection %q: %w", record.ID, err)
	}
	return WriteRejectionResult{
		RejectionID: record.ID,
		Written:     written,
		Duplicate:   !written,
	}, nil
}

func writeRejectionRecord(ctx workflow.Context, acts *Activities, record rejection.Record) error {
	if err := record.Validate(); err != nil {
		return fmt.Errorf("lessonturn: rejection record %q is invalid: %w", record.ID, err)
	}
	if err := workflow.ExecuteActivity(ctx, acts.RecordRejection, WriteRejectionRequest{Record: record}).Get(ctx, nil); err != nil {
		return fmt.Errorf("lessonturn: write rejection %q: %w", record.ID, err)
	}
	return nil
}
