package prconflict

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type fakeSource struct {
	links []LinkedPullRequest
	err   error
	since time.Time
}

func (f *fakeSource) RecentLinkedPullRequests(_ context.Context, since time.Time) ([]LinkedPullRequest, error) {
	f.since = since
	if f.err != nil {
		return nil, f.err
	}
	return f.links, nil
}

type fakeReader struct {
	states map[string]PRState
	errs   map[string]error
}

func (f *fakeReader) PullRequestState(_ context.Context, _, repository string, number int) (PRState, error) {
	key := repository + "#" + intString(number)
	if err := f.errs[key]; err != nil {
		return PRState{}, err
	}
	return f.states[key], nil
}

type fakeSignaler struct {
	keys   []string
	events []cardworkflow.CardEvent
	err    error
}

func (f *fakeSignaler) SignalCard(_ context.Context, cardKey string, event cardworkflow.CardEvent) error {
	if f.err != nil {
		return f.err
	}
	f.keys = append(f.keys, cardKey)
	f.events = append(f.events, event)
	return nil
}

func intString(v int) string {
	return strconv.Itoa(v)
}

func TestReconcileOnceSignalsConflictAndBehindAndRespectsCooldown(t *testing.T) {
	now := time.Date(2026, 4, 1, 12, 10, 0, 0, time.UTC)
	link := func(card string, number int) LinkedPullRequest {
		return LinkedPullRequest{
			Workspace: "ws", CardKey: card, Repo: "owner/repo", Number: number,
			Branch: "agentarch/run-run-orig", OriginalRunID: "run-orig",
			LinkedAt: now.Add(-time.Hour),
		}
	}
	falseValue := false
	source := &fakeSource{links: []LinkedPullRequest{
		link("card-a", 1), link("card-b", 2), link("card-c", 3),
		link("card-d", 4), link("card-e", 5), link("card-f", 6),
	}}
	reader := &fakeReader{states: map[string]PRState{
		"owner/repo#1": {State: "open", HeadSHA: "aaa", HeadRef: "agentarch/run-run-orig", HeadRepo: "owner/repo", BaseRepo: "owner/repo", Mergeable: &falseValue, MergeableState: "dirty"},
		"owner/repo#2": {State: "open", HeadSHA: "bbb", HeadRef: "agentarch/run-run-orig", HeadRepo: "owner/repo", BaseRepo: "owner/repo", MergeableState: "behind"},
		"owner/repo#3": {State: "open", HeadSHA: "ccc", HeadRef: "agentarch/run-run-orig", HeadRepo: "owner/repo", BaseRepo: "owner/repo", MergeableState: "unknown"},
		"owner/repo#4": {State: "closed", HeadSHA: "ddd", HeadRef: "agentarch/run-run-orig", HeadRepo: "owner/repo", BaseRepo: "owner/repo", MergeableState: "dirty"},
		"owner/repo#5": {State: "open", HeadSHA: "eee", HeadRef: "different", HeadRepo: "owner/repo", BaseRepo: "owner/repo", MergeableState: "dirty"},
		"owner/repo#6": {State: "open", HeadSHA: "fff", HeadRef: "agentarch/run-run-orig", HeadRepo: "owner/repo", BaseRepo: "owner/repo", MergeableState: "clean"},
	}}
	signaler := &fakeSignaler{}
	reconciler := New(Config{
		Source: source, Reader: reader, Signaler: signaler,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return now },
	})
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if len(signaler.events) != 2 {
		t.Fatalf("signals = %d, want 2 (conflict and behind)", len(signaler.events))
	}
	if !source.since.Equal(now.Add(-DefaultLookback)) {
		t.Fatalf("source since = %s", source.since)
	}
	conflict := signaler.events[0]
	if signaler.keys[0] != "card-a" || conflict.Kind != cardworkflow.EventPRFeedback ||
		conflict.PRFeedback == nil || conflict.PRFeedback.Source != runs.FeedbackSourceMergeConflict ||
		conflict.PRFeedback.PullRequestNumber != 1 || conflict.PRFeedback.HeadSHA != "aaa" ||
		conflict.PRFeedback.Branch != "agentarch/run-run-orig" ||
		conflict.PRFeedback.OriginalRunID != "run-orig" ||
		!strings.Contains(conflict.PRFeedback.Text, "conflicted with its base branch") {
		t.Fatalf("conflict event = %+v feedback=%+v", conflict, conflict.PRFeedback)
	}
	behind := signaler.events[1]
	if signaler.keys[1] != "card-b" || behind.PRFeedback == nil ||
		behind.PRFeedback.Source != runs.FeedbackSourceBaseStale ||
		!strings.Contains(behind.PRFeedback.Text, "behind its base branch") {
		t.Fatalf("behind event = %+v feedback=%+v", behind, behind.PRFeedback)
	}
	// Second sweep inside the cooldown sends nothing new.
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("second ReconcileOnce: %v", err)
	}
	if len(signaler.events) != 2 {
		t.Fatalf("signals after cooldown sweep = %d, want 2", len(signaler.events))
	}
}

func TestReconcileOnceHandlesErrorsAndClosedCards(t *testing.T) {
	now := time.Date(2026, 4, 1, 12, 10, 0, 0, time.UTC)
	link := LinkedPullRequest{
		Workspace: "ws", CardKey: "card-a", Repo: "owner/repo", Number: 1,
		Branch: "agentarch/run-run-orig", OriginalRunID: "run-orig", LinkedAt: now,
	}
	source := &fakeSource{err: errors.New("db down")}
	reconciler := New(Config{Source: source, Reader: &fakeReader{}, Signaler: &fakeSignaler{}, Now: func() time.Time { return now }})
	if err := reconciler.ReconcileOnce(context.Background()); err == nil {
		t.Fatal("ReconcileOnce hid source error")
	}
	falseValue := false
	source.err = nil
	source.links = []LinkedPullRequest{link}
	reader := &fakeReader{states: map[string]PRState{
		"owner/repo#1": {State: "open", HeadSHA: "aaa", HeadRef: "agentarch/run-run-orig", HeadRepo: "owner/repo", BaseRepo: "owner/repo", Mergeable: &falseValue, MergeableState: "dirty"},
	}}
	signaler := &fakeSignaler{}
	reconciler = New(Config{Source: source, Reader: reader, Signaler: signaler, Now: func() time.Time { return now }})
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if len(signaler.events) != 1 {
		t.Fatalf("signals = %d, want 1", len(signaler.events))
	}
	// Reader and signaler failures are logged and left for the next sweep.
	reader.errs = map[string]error{"owner/repo#1": errors.New("github down")}
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce with reader error: %v", err)
	}
	reader.errs = nil
	reconciler.signaled = map[string]time.Time{}
	signaler.err = errors.New("temporal down")
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce with signal error: %v", err)
	}
}
