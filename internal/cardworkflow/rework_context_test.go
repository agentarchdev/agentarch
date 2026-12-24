package cardworkflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type staticRunProjection struct {
	run runs.Run
}

func (p staticRunProjection) Get(_ context.Context, id string) (runs.Run, error) {
	run := p.run
	run.ID = id
	return run, nil
}

type cardPRClaims struct {
	*scriptedClaims
	records []cardclaim.PullRequestRecord
}

func (c *cardPRClaims) LookupCardPullRequests(context.Context, string) ([]cardclaim.PullRequestRecord, error) {
	return c.records, nil
}

type fakePRFeedbackSource struct {
	text string
	err  error
}

func (f *fakePRFeedbackSource) LatestHumanFeedback(context.Context, string, string, int, []string) (string, error) {
	return f.text, f.err
}

type fakeReworkRejectionRecorder struct {
	signals []rejection.Signal
}

func (f *fakeReworkRejectionRecorder) RecordSignal(_ context.Context, signal rejection.Signal) (bool, error) {
	f.signals = append(f.signals, signal)
	return true, nil
}

type fakeReworkLessonStarter struct {
	ids []string
}

func (f *fakeReworkLessonStarter) StartLesson(_ context.Context, rejectionID string) error {
	f.ids = append(f.ids, rejectionID)
	return nil
}

func openPRRecord() cardclaim.PullRequestRecord {
	return cardclaim.PullRequestRecord{
		CardKey:       "card-ws-7-PVTI_1",
		RunID:         "run-1",
		Repo:          "agentarchdev/agentarch",
		Number:        7,
		URL:           "https://github.com/agentarchdev/agentarch/pull/7",
		HeadCommit:    strings.Repeat("a", 40),
		Branch:        "agentarch/run-run-1",
		OriginalRunID: "run-1",
	}
}

func reworkPRReader() *fakePRReader {
	return &fakePRReader{state: PRState{
		State:   "open",
		HeadSHA: strings.Repeat("a", 40),
		HeadRef: "agentarch/run-run-1",
		URL:     "https://github.com/agentarchdev/agentarch/pull/7",
	}}
}

func TestBoardReworkReusesOpenPullRequestAndCarriesFeedback(t *testing.T) {
	in := gateInput()
	in.FailureColumn = "blocked"
	board := &fakeBoard{dedupeComments: true}
	creator := &fakeCreator{}
	claims := &cardPRClaims{
		scriptedClaims: &scriptedClaims{},
		records:        []cardclaim.PullRequestRecord{openPRRecord()},
	}
	recorder := &fakeReworkRejectionRecorder{}
	starter := &fakeReworkLessonStarter{}
	failed := "verification failed"
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: claims, Decisions: &recordingDecisions{},
		Runs: staticRunProjection{run: runs.Run{
			WorkspaceID: "ws", Repository: "agentarchdev/agentarch",
			Definition: runs.AgentConfig{Name: "coder", Kind: "coding"},
			Verification: &runs.VerificationResult{
				Result: "fail", Findings: json.RawMessage(`{"issues":["unit test failed"]}`),
			},
			Error:     &failed,
			CreatedAt: time.Now().UTC(),
		}},
		PRReader:      reworkPRReader(),
		PRFeedback:    &fakePRFeedbackSource{text: "Fix the broken test"},
		Rejections:    recorder,
		LessonStarter: starter,
	}

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "intake", "development", "pm", "User"),
		gateEvent("d2", "development", "review", "pm", "User"),
		gateEvent("d3", "review", "development", "alice", "User"),
	}, acts)

	if creator.count() != 2 {
		t.Fatalf("started %d runs, want initial run and rework", creator.count())
	}
	req := creator.requests[1]
	if !req.PRUpdate || req.Branch != "agentarch/run-run-1" || req.Repository != "agentarchdev/agentarch" {
		t.Fatalf("rework request = %+v, want the linked branch and repository reused", req)
	}
	if req.PRFeedback == nil || req.PRFeedback.Source != runs.FeedbackSourceRework ||
		req.PRFeedback.PullRequestNumber != 7 || req.PRFeedback.Branch != "agentarch/run-run-1" ||
		req.PRFeedback.HeadSHA != strings.Repeat("a", 40) || req.PRFeedback.OriginalRunID != "run-1" {
		t.Fatalf("rework PR feedback = %+v, want the linked PR identity", req.PRFeedback)
	}
	for _, want := range []string{"Fix the broken test", "unit test failed"} {
		if !strings.Contains(req.PRFeedback.Text, want) {
			t.Fatalf("rework feedback = %q, want %q", req.PRFeedback.Text, want)
		}
	}
	if state.Runs["development/2"] == "" {
		t.Fatalf("runs = %+v, want the rework run under development/2", state.Runs)
	}
	if len(recorder.signals) != 1 {
		t.Fatalf("rejection signals = %+v, want one board-review signal", recorder.signals)
	}
	signal := recorder.signals[0]
	if signal.Source != rejection.SourceBoardReview || signal.Disposition != rejection.DispositionBoardReview ||
		signal.PullRequest != 7 || signal.Reviewer != "alice" ||
		!strings.Contains(signal.Reason, "Fix the broken test") || signal.RunID == "" {
		t.Fatalf("signal = %+v, want a board-review signal with the review reason", signal)
	}
	if len(starter.ids) != 1 || starter.ids[0] != signal.RejectionID {
		t.Fatalf("lesson starts = %v, want [%s]", starter.ids, signal.RejectionID)
	}
}

func TestBoardReworkFailsWhenLinkedPullRequestWasMerged(t *testing.T) {
	in := gateInput()
	in.FailureColumn = "blocked"
	board := &fakeBoard{dedupeComments: true}
	creator := &fakeCreator{}
	claims := &cardPRClaims{
		scriptedClaims: &scriptedClaims{},
		records:        []cardclaim.PullRequestRecord{openPRRecord()},
	}
	merged := &fakePRReader{state: PRState{State: "closed", Merged: true,
		URL: "https://github.com/agentarchdev/agentarch/pull/7"}}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: claims, Decisions: &recordingDecisions{}, Runs: staticRunProjection{run: runs.Run{
			WorkspaceID: "ws", Repository: "agentarchdev/agentarch",
			Definition: runs.AgentConfig{Name: "coder", Kind: "coding"},
			CreatedAt:  time.Now().UTC(),
		}},
		PRReader:   merged,
		PRFeedback: &fakePRFeedbackSource{text: "looks good"},
	}

	state := runQueryCard(t, in, []CardEvent{
		gateEvent("d1", "intake", "development", "pm", "User"),
		gateEvent("d2", "development", "review", "pm", "User"),
		gateEvent("d3", "review", "development", "alice", "User"),
	}, acts)

	if creator.count() != 1 {
		t.Fatalf("started %d runs, want no rework run after merge", creator.count())
	}
	if state.Failure == nil || state.Failure.Reason != "PR was merged" || state.Failure.Column != "blocked" {
		t.Fatalf("failure = %+v, want PR was merged at blocked", state.Failure)
	}
	if moves := board.moved(); len(moves) != 1 || moves[0] != "blocked" {
		t.Fatalf("moves = %v, want one move to blocked", moves)
	}
	foundReason := false
	for _, body := range board.bodies {
		if strings.Contains(body, "- Reason: PR was merged") {
			foundReason = true
		}
	}
	if !foundReason {
		t.Fatalf("comments = %v, want the merged reason", board.bodies)
	}
}

func mergedPRActorEvent(deliveryID string) CardEvent {
	return CardEvent{
		DeliveryID: deliveryID,
		Kind:       EventPRMerged,
		Actor:      "alice",
		ActorType:  "User",
		OccurredAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
		Event:      "pull_request",
		Action:     "closed",
		Repository: "agentarchdev/agentarch",
		Principal: principal.Principal{
			Kind: principal.KindMember, ID: "alice", Login: "alice",
			ActorType: "User", Resolution: principal.ResolutionMemberLogin,
		},
		PRFeedback: &runs.PRFeedback{
			Source:            runs.FeedbackSourceMerged,
			Repository:        "agentarchdev/agentarch",
			PullRequestNumber: 7,
			Branch:            "agentarch/run-run-1",
			HeadSHA:           strings.Repeat("a", 40),
			OriginalRunID:     "run-1",
			Actor:             "alice",
			ActorType:         "User",
			Text:              "PR was merged",
		},
	}
}

func TestMergedPRWebhookEventFailsTheCard(t *testing.T) {
	in := testInput()
	in.FailureColumn = "Blocked"
	board := &fakeBoard{dedupeComments: true}
	creator := &fakeCreator{}
	decisions := &recordingDecisions{}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: &scriptedClaims{}, Decisions: decisions,
		PRReader: &fakePRReader{state: PRState{State: "closed", Merged: true,
			URL: "https://github.com/agentarchdev/agentarch/pull/7"}},
	}
	state := runQueryCard(t, in, []CardEvent{mergedPRActorEvent("m1")}, acts)
	if creator.count() != 0 {
		t.Fatalf("runs started = %d, want 0", creator.count())
	}
	if state.Failure == nil || state.Failure.Reason != "PR was merged" || state.Failure.Column != "Blocked" {
		t.Fatalf("failure = %+v, want PR was merged at Blocked", state.Failure)
	}
	if moves := board.moved(); len(moves) != 1 || moves[0] != "Blocked" {
		t.Fatalf("moves = %v, want Blocked", moves)
	}
	if board.count() != 1 || !strings.Contains(board.bodies[0], "- Reason: PR was merged") {
		t.Fatalf("comments = %v, want PR merged reason", board.bodies)
	}
	assertDecisionID(t, decisions.ids(), "card-failed:pr-merged:agentarchdev/agentarch#7")
}
