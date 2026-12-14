package lessonturn

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/rejection"
)

func testOutcome() rejection.Outcome {
	return rejection.Outcome{
		RejectionID:      "R-ABC",
		Status:           rejection.OutcomeNoop,
		Reason:           "the review states no reusable rule",
		Model:            DefaultModel,
		KeyAlias:         "lesson-R-ABC",
		KeyRevoked:       true,
		SpendUSD:         0.01,
		SpendKnown:       true,
		PromptTokens:     100,
		CompletionTokens: 20,
		EvidenceDigest:   "sha256:evidence",
		At:               testNow,
	}
}

func TestRecordLessonOutcomeIsCreateOnly(t *testing.T) {
	store := newMemOutcomes()
	acts := &Activities{Outcomes: store}
	outcome := testOutcome()
	first, err := acts.RecordLessonOutcome(context.Background(), WriteOutcomeRequest{Outcome: outcome})
	if err != nil || !first.Written || first.Duplicate || first.RejectionID != outcome.RejectionID {
		t.Fatalf("first RecordLessonOutcome() = %+v, %v; want written", first, err)
	}
	second, err := acts.RecordLessonOutcome(context.Background(), WriteOutcomeRequest{Outcome: outcome})
	if err != nil || second.Written || !second.Duplicate {
		t.Fatalf("second RecordLessonOutcome() = %+v, %v; want duplicate", second, err)
	}
	if store.count() != 1 {
		t.Fatalf("stored outcomes = %d, want 1", store.count())
	}
	got, ok := store.outcome(outcome.RejectionID)
	if !ok || got.Status != outcome.Status || got.EvidenceDigest != outcome.EvidenceDigest ||
		got.KeyAlias != outcome.KeyAlias || got.SpendUSD != outcome.SpendUSD {
		t.Fatalf("stored outcome = %+v, want %+v", got, outcome)
	}
}

func TestRecordLessonOutcomeRejectsInvalidOutcomeAndMissingStore(t *testing.T) {
	acts := &Activities{Outcomes: newMemOutcomes()}
	bad := testOutcome()
	bad.Status = "published"
	if _, err := acts.RecordLessonOutcome(context.Background(), WriteOutcomeRequest{Outcome: bad}); err == nil ||
		!strings.Contains(err.Error(), "invalid") {
		t.Fatalf("RecordLessonOutcome(invalid) = %v, want validation error", err)
	}
	unconfigured := &Activities{}
	if _, err := unconfigured.RecordLessonOutcome(context.Background(), WriteOutcomeRequest{Outcome: testOutcome()}); err == nil {
		t.Fatal("RecordLessonOutcome() without a store succeeded")
	}
	store := newMemOutcomes()
	store.err = errors.New("apiserver down")
	failing := &Activities{Outcomes: store}
	if _, err := failing.RecordLessonOutcome(context.Background(), WriteOutcomeRequest{Outcome: testOutcome()}); err == nil {
		t.Fatal("RecordLessonOutcome() ignored a store error")
	}
}

func TestGetLessonOutcomeReadsExistingAndReportsMissing(t *testing.T) {
	store := newMemOutcomes()
	acts := &Activities{Outcomes: store}
	missing, err := acts.GetLessonOutcome(context.Background(), ReadOutcomeRequest{RejectionID: "R-ABC"})
	if err != nil || missing.Found {
		t.Fatalf("GetLessonOutcome(missing) = %+v, %v; want not found without error", missing, err)
	}
	outcome := testOutcome()
	if _, err := store.RecordOutcome(context.Background(), outcome); err != nil {
		t.Fatalf("seed outcome: %v", err)
	}
	found, err := acts.GetLessonOutcome(context.Background(), ReadOutcomeRequest{RejectionID: "R-ABC"})
	if err != nil || !found.Found || found.Outcome.RejectionID != "R-ABC" ||
		!found.Outcome.At.Equal(time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC)) {
		t.Fatalf("GetLessonOutcome() = %+v, %v; want the stored outcome", found, err)
	}
	if _, err := acts.GetLessonOutcome(context.Background(), ReadOutcomeRequest{RejectionID: " "}); err == nil {
		t.Fatal("GetLessonOutcome() accepted an empty rejection id")
	}
	if _, err := (&Activities{}).GetLessonOutcome(context.Background(), ReadOutcomeRequest{RejectionID: "R-ABC"}); err == nil {
		t.Fatal("GetLessonOutcome() without a store succeeded")
	}
}
