package lessonturn

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/agentarchdev/agentarch/internal/rejection"
)

// OutcomeStore is the create-only lesson-turn outcome seam. rejection.K8s
// satisfies it; tests use an in-memory fake.
type OutcomeStore interface {
	RecordOutcome(ctx context.Context, outcome rejection.Outcome) (bool, error)
	GetOutcome(ctx context.Context, rejectionID string) (rejection.Outcome, error)
}

// WriteOutcomeRequest is the create-only outcome write.
type WriteOutcomeRequest struct {
	Outcome rejection.Outcome `json:"outcome"`
}

// WriteOutcomeResult reports whether this call created the outcome record or
// found the same rejection already stored (a replay).
type WriteOutcomeResult struct {
	RejectionID string `json:"rejection_id"`
	Written     bool   `json:"written"`
	Duplicate   bool   `json:"duplicate"`
}

// ReadOutcomeRequest names the rejection whose turn outcome is read.
type ReadOutcomeRequest struct {
	RejectionID string `json:"rejection_id"`
}

// ReadOutcomeResult reports whether an outcome exists for the rejection.
type ReadOutcomeResult struct {
	RejectionID string            `json:"rejection_id"`
	Found       bool              `json:"found"`
	Outcome     rejection.Outcome `json:"outcome,omitempty"`
}

// RecordLessonOutcome writes one create-only turn outcome. A duplicate is
// success: the store keeps the first record and the workflow returns it.
func (a *Activities) RecordLessonOutcome(ctx context.Context, req WriteOutcomeRequest) (WriteOutcomeResult, error) {
	outcome := req.Outcome
	if err := outcome.Validate(); err != nil {
		return WriteOutcomeResult{}, fmt.Errorf("lessonturn: turn outcome is invalid: %w", err)
	}
	if a == nil || a.Outcomes == nil {
		return WriteOutcomeResult{}, errors.New("lessonturn: outcome store is not configured")
	}
	written, err := a.Outcomes.RecordOutcome(ctx, outcome)
	if err != nil {
		return WriteOutcomeResult{}, fmt.Errorf("lessonturn: write outcome %q: %w", outcome.RejectionID, err)
	}
	return WriteOutcomeResult{
		RejectionID: outcome.RejectionID,
		Written:     written,
		Duplicate:   !written,
	}, nil
}

// GetLessonOutcome reads an existing turn outcome so a re-executed workflow
// returns the original result instead of minting a second key.
func (a *Activities) GetLessonOutcome(ctx context.Context, req ReadOutcomeRequest) (ReadOutcomeResult, error) {
	id := strings.TrimSpace(req.RejectionID)
	if id == "" {
		return ReadOutcomeResult{}, errors.New("lessonturn: outcome read needs a rejection id")
	}
	if a == nil || a.Outcomes == nil {
		return ReadOutcomeResult{}, errors.New("lessonturn: outcome store is not configured")
	}
	outcome, err := a.Outcomes.GetOutcome(ctx, id)
	if err != nil {
		if errors.Is(err, rejection.ErrNotFound) {
			return ReadOutcomeResult{RejectionID: id}, nil
		}
		return ReadOutcomeResult{}, fmt.Errorf("lessonturn: read outcome %q: %w", id, err)
	}
	if outcome.RejectionID != id {
		return ReadOutcomeResult{}, fmt.Errorf("lessonturn: outcome returned rejection %q for %q",
			outcome.RejectionID, id)
	}
	return ReadOutcomeResult{
		RejectionID: id,
		Found:       true,
		Outcome:     outcome,
	}, nil
}
