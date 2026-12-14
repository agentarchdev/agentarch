package lessonturn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/rejection"
)

// Activity timeouts and retry bound. Pre-turn reads and create-only writes may
// retry a small bounded number of times; the lesson turn itself is always one
// attempt, so a failed turn cannot mint a second key and pay twice.
const (
	activityStartToClose = 2 * time.Minute
	// turnActivityStartToClose covers the lesson turn's worst case: 15s key
	// mint, 90s model call, 15s key info read, 5s spend read and 15s key
	// delete (up to 140s). The failed outcome must be returned and recorded,
	// so the turn gets a timeout above that sum rather than the 2m used for
	// single reads.
	turnActivityStartToClose = 3 * time.Minute
	// publishActivityStartToClose covers validating against up to 64 lesson
	// files with sequential reads on a slow GitHub, plus branch/file/PR
	// writes. It is one attempt, so this is the full budget for the publish.
	publishActivityStartToClose = 4 * time.Minute
	// retireActivityStartToClose covers the bounded wait for an in-flight
	// lesson workflow plus the publisher's open-PR lookup and close. It sits
	// above the 10m wait bound; the schedule-to-close sits above this timeout.
	retireActivityStartToClose = 12 * time.Minute
	// retireActivityScheduleToClose keeps a retirement attempt from being cut
	// off by the shorter default schedule used by single reads.
	retireActivityScheduleToClose = 15 * time.Minute
	activityScheduleToClose       = 10 * time.Minute
	maxActivityAttempts           = 4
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

// PublishRequest is the validated candidate and its evidence digest handed to
// the separate publisher activity. The workflow augments it with trusted
// rejection-record provenance; the model never supplies that provenance.
type PublishRequest struct {
	RejectionID    string    `json:"rejection_id"`
	EvidenceDigest string    `json:"evidence_digest"`
	Candidate      Candidate `json:"candidate"`
}

// LessonWorkflowResult reports the rejection's resolved status or the lesson
// turn outcome, plus the create-only publish outcome for a valid candidate.
type LessonWorkflowResult struct {
	RejectionID    string                    `json:"rejection_id"`
	Status         string                    `json:"status"`
	EvidenceDigest string                    `json:"evidence_digest,omitempty"`
	CommentOutcome string                    `json:"comment_outcome,omitempty"`
	Reason         string                    `json:"reason,omitempty"`
	Findings       []string                  `json:"findings,omitempty"`
	Candidate      *Candidate                `json:"candidate,omitempty"`
	Publish        *PublishRequest           `json:"publish,omitempty"`
	PublishOutcome *rejection.PublishOutcome `json:"publish_outcome,omitempty"`
}

// LessonWorkflow is the lesson loop's workflow: resolve the rejection,
// assemble bounded evidence for a recorded reason, write the create-only
// rejection record, make one tool-free lesson turn, record its create-only
// outcome, publish a valid candidate once through the separate credential and
// record the create-only publish outcome, or post exactly one reasonless card
// comment. Noop, rejected, failed and publish outcomes end the workflow, and
// a failed publish is recorded without an automatic retry loop. Terminal
// pre-turn statuses end without a model call.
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
		// A re-executed workflow returns the first outcome instead of calling
		// the model and minting a second key.
		var existing ReadOutcomeResult
		if err := workflow.ExecuteActivity(ctx, acts.GetLessonOutcome, ReadOutcomeRequest{RejectionID: id}).Get(ctx, &existing); err != nil {
			return LessonWorkflowResult{}, fmt.Errorf("lessonturn: read outcome for %q: %w", id, err)
		}
		var outcome rejection.Outcome
		if existing.Found {
			outcome = existing.Outcome
		} else {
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
				if cardURL := sanitizeBoundedURL(evidence.CardURL); cardURL != "" {
					record.Card = cardURL
				}
				result.EvidenceDigest = evidence.Digest
			case rejection.StatusPinnedConfigMissing, rejection.StatusEvidenceUnavailable:
				record.Status = evidence.Status
				record.EvidenceDigest = ""
				result.Status = evidence.Status
				if err := writeRejectionRecord(ctx, acts, record); err != nil {
					return LessonWorkflowResult{}, err
				}
				return result, nil
			default:
				return LessonWorkflowResult{}, fmt.Errorf("lessonturn: unexpected evidence status %q", evidence.Status)
			}
			if err := writeRejectionRecord(ctx, acts, record); err != nil {
				return LessonWorkflowResult{}, err
			}

			// One model call, one attempt: never let Temporal retry the turn and
			// mint a second key for one rejection.
			turnCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
				StartToCloseTimeout:    turnActivityStartToClose,
				ScheduleToCloseTimeout: activityScheduleToClose,
				RetryPolicy:            &temporal.RetryPolicy{MaximumAttempts: 1},
			})
			var turn *Turn
			var turnResult TurnResult
			if err := workflow.ExecuteActivity(turnCtx, turn.LessonTurn, TurnRequest{
				RejectionID:    id,
				EvidenceDigest: evidence.Digest,
				Bundle:         evidence.Bundle,
				Context:        evidence.Context,
			}).Get(turnCtx, &turnResult); err != nil {
				return LessonWorkflowResult{}, fmt.Errorf("lessonturn: lesson turn for %q: %w", id, err)
			}

			turnOutcome, err := outcomeFromTurn(id, evidence.Digest, turnResult, workflow.Now(ctx).UTC())
			if err != nil {
				return LessonWorkflowResult{}, err
			}
			if err := writeLessonOutcome(ctx, acts, turnOutcome); err != nil {
				return LessonWorkflowResult{}, err
			}
			outcome = turnOutcome
		}
		result, err := resultFromOutcome(id, outcome)
		if err != nil {
			return LessonWorkflowResult{}, err
		}
		if outcome.Status != rejection.OutcomeCandidate {
			return result, nil
		}
		if record.EvidenceDigest == "" {
			record.EvidenceDigest = outcome.EvidenceDigest
		}
		return publishCandidate(ctx, acts, record, outcome, result)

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

func outcomeFromTurn(
	id, digest string, turn TurnResult, workflowNow time.Time,
) (rejection.Outcome, error) {
	switch turn.Status {
	case rejection.OutcomeNoop, rejection.OutcomeCandidate,
		rejection.OutcomeRejected, rejection.OutcomeFailed:
	default:
		return rejection.Outcome{}, fmt.Errorf("lessonturn: unexpected turn status %q", turn.Status)
	}
	at := turn.At
	if at.IsZero() {
		at = workflowNow
	}
	outcome := rejection.Outcome{
		RejectionID:      id,
		Status:           turn.Status,
		Reason:           turn.Reason,
		Findings:         append([]string(nil), turn.Findings...),
		Model:            turn.Model,
		KeyAlias:         turn.KeyAlias,
		KeyRevoked:       turn.KeyRevoked,
		SpendUSD:         turn.SpendUSD,
		SpendKnown:       turn.SpendKnown,
		PromptTokens:     turn.PromptTokens,
		CompletionTokens: turn.CompletionTokens,
		EvidenceDigest:   digest,
		At:               at,
	}
	if turn.Status == rejection.OutcomeCandidate {
		if turn.Candidate == nil {
			return rejection.Outcome{}, errors.New("lessonturn: candidate outcome carried no candidate")
		}
		candidate := *turn.Candidate
		if candidate.EvidenceDigest == "" {
			candidate.EvidenceDigest = digest
		}
		outcome.Candidate = &candidate
	}
	if err := outcome.Validate(); err != nil {
		return rejection.Outcome{}, fmt.Errorf("lessonturn: turn outcome %q is invalid: %w", id, err)
	}
	return outcome, nil
}

// publishCandidate publishes one validated candidate through the separate
// credential and records the create-only publish outcome. A recorded outcome
// (including failed or already_open) ends the workflow and is returned
// unchanged on replay, so the publisher is never called twice for one
// rejection.
func publishCandidate(
	ctx workflow.Context,
	acts *Activities,
	record rejection.Record,
	outcome rejection.Outcome,
	result LessonWorkflowResult,
) (LessonWorkflowResult, error) {
	id := result.RejectionID
	var existing ReadPublishOutcomeResult
	if err := workflow.ExecuteActivity(ctx, acts.GetPublishOutcome, ReadPublishOutcomeRequest{RejectionID: id}).Get(ctx, &existing); err != nil {
		return LessonWorkflowResult{}, fmt.Errorf("lessonturn: read publish outcome for %q: %w", id, err)
	}
	if existing.Found {
		recorded := existing.Outcome
		result.PublishOutcome = &recorded
		return result, nil
	}
	if result.Publish == nil {
		return LessonWorkflowResult{}, fmt.Errorf("lessonturn: candidate for %q has no publisher request", id)
	}
	// One publish attempt: an operational failure is recorded as a failed
	// outcome, not retried automatically. The publisher itself checks for an
	// open PR by rejection id, so a re-executed activity cannot open a second.
	publishCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout:    publishActivityStartToClose,
		ScheduleToCloseTimeout: activityScheduleToClose,
		RetryPolicy:            &temporal.RetryPolicy{MaximumAttempts: 1},
	})
	var published PublishLessonResult
	if err := workflow.ExecuteActivity(publishCtx, acts.PublishLesson, PublishLessonRequest{
		Request:  *result.Publish,
		Record:   record,
		Model:    outcome.Model,
		KeyAlias: outcome.KeyAlias,
	}).Get(publishCtx, &published); err != nil {
		return LessonWorkflowResult{}, fmt.Errorf("lessonturn: publish lesson for %q: %w", id, err)
	}
	if published.Outcome.RejectionID != id {
		return LessonWorkflowResult{}, fmt.Errorf("lessonturn: publish returned rejection %q for %q",
			published.Outcome.RejectionID, id)
	}
	var write WritePublishOutcomeResult
	if err := workflow.ExecuteActivity(ctx, acts.RecordPublishOutcome, WritePublishOutcomeRequest{
		Outcome: published.Outcome,
	}).Get(ctx, &write); err != nil {
		return LessonWorkflowResult{}, fmt.Errorf("lessonturn: write publish outcome for %q: %w", id, err)
	}
	final := published.Outcome
	if write.Duplicate {
		var stored ReadPublishOutcomeResult
		if err := workflow.ExecuteActivity(ctx, acts.GetPublishOutcome, ReadPublishOutcomeRequest{RejectionID: id}).Get(ctx, &stored); err != nil {
			return LessonWorkflowResult{}, fmt.Errorf("lessonturn: read stored publish outcome for %q: %w", id, err)
		}
		if stored.Found {
			final = stored.Outcome
		}
	}
	result.PublishOutcome = &final
	return result, nil
}

func resultFromOutcome(id string, outcome rejection.Outcome) (LessonWorkflowResult, error) {
	if outcome.RejectionID != id {
		return LessonWorkflowResult{}, fmt.Errorf("lessonturn: outcome returned rejection %q for %q",
			outcome.RejectionID, id)
	}
	result := LessonWorkflowResult{
		RejectionID:    id,
		Status:         outcome.Status,
		EvidenceDigest: outcome.EvidenceDigest,
		Reason:         outcome.Reason,
		Findings:       append([]string(nil), outcome.Findings...),
	}
	if outcome.Status == rejection.OutcomeCandidate {
		candidate, err := decodeOutcomeCandidate(outcome.Candidate)
		if err != nil {
			return LessonWorkflowResult{}, err
		}
		result.Candidate = candidate
		result.Publish = &PublishRequest{
			RejectionID:    id,
			EvidenceDigest: outcome.EvidenceDigest,
			Candidate:      *candidate,
		}
	}
	return result, nil
}

func decodeOutcomeCandidate(value any) (*Candidate, error) {
	if value == nil {
		return nil, errors.New("lessonturn: candidate outcome has no candidate")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("lessonturn: encode recorded candidate: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var candidate Candidate
	if err := decoder.Decode(&candidate); err != nil {
		return nil, fmt.Errorf("lessonturn: decode recorded candidate: %w", err)
	}
	if err := ensureNoTrailing(decoder); err != nil {
		return nil, fmt.Errorf("lessonturn: decode recorded candidate: %w", err)
	}
	return &candidate, nil
}

func writeLessonOutcome(ctx workflow.Context, acts *Activities, outcome rejection.Outcome) error {
	if err := outcome.Validate(); err != nil {
		return fmt.Errorf("lessonturn: turn outcome %q is invalid: %w", outcome.RejectionID, err)
	}
	if err := workflow.ExecuteActivity(ctx, acts.RecordLessonOutcome, WriteOutcomeRequest{Outcome: outcome}).Get(ctx, nil); err != nil {
		return fmt.Errorf("lessonturn: write outcome %q: %w", outcome.RejectionID, err)
	}
	return nil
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
