package cardworkflow

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runcreate"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type fakePRReader struct {
	state PRState
	err   error
	calls int
}

func (f *fakePRReader) PullRequestState(context.Context, string, string, int) (PRState, error) {
	f.calls++
	if f.err != nil {
		return PRState{}, f.err
	}
	return f.state, nil
}

type fakePRCommenter struct {
	mu      sync.Mutex
	bodies  []string
	markers []string
}

func (f *fakePRCommenter) Comment(_ context.Context, _, _ string, _ int, body, marker string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.Contains(body, marker) {
		return errors.New("marker missing from body")
	}
	f.bodies = append(f.bodies, body)
	f.markers = append(f.markers, marker)
	return nil
}

func (f *fakePRCommenter) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

func prFeedbackEvent(deliveryID string, feedback *runs.PRFeedback) CardEvent {
	return CardEvent{
		DeliveryID: deliveryID,
		Kind:       EventPRFeedback,
		Actor:      "alice",
		ActorType:  "User",
		OccurredAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
		Event:      "check_run",
		Action:     "completed",
		Repository: feedback.Repository,
		Principal: principal.Principal{
			Kind: principal.KindMember, ID: "alice", Login: "alice",
			ActorType: "User", Resolution: principal.ResolutionMemberLogin,
		},
		PRFeedback: feedback,
	}
}

func prFeedbackFixture() *runs.PRFeedback {
	return &runs.PRFeedback{
		Source:            runs.FeedbackSourceCheckRun,
		Repository:        "agentarchdev/agentarch",
		PullRequestNumber: 7,
		Branch:            "agentarch/run-run-1",
		HeadSHA:           "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		CheckName:         "verify",
		CheckConclusion:   "failure",
		CheckApp:          "ci",
		OriginalRunID:     "run-1",
		Actor:             "alice",
		ActorType:         "User",
		Text:              "make verify failed",
	}
}

func feedbackState(in Input) *CardState {
	return &CardState{
		Card:            in.Card,
		ClaimID:         in.Card.Key(),
		ClaimPatch:      1,
		PRFeedbackPatch: 1,
		Stage:           "development",
		Attempt:         2,
		Gate:            &GateState{Column: "development", Attempt: 2},
		Approvals:       []Approval{{By: "alice", Attempt: 2}},
		Lease: &ClaimLease{
			ClaimID: in.Card.Key(), FencingToken: 7,
			ExpiresAt: time.Now().Add(time.Hour),
		},
	}
}

func TestPRFeedbackStartsOneFollowUpWithoutChangingCardWorkflowFields(t *testing.T) {
	in := testInput()
	in.State = feedbackState(in)
	creator := &fakeCreator{}
	board := &fakeBoard{}
	decisions := &recordingDecisions{}
	prReader := &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1", URL: "https://github.com/agentarchdev/agentarch/pull/7"}}
	prComments := &fakePRCommenter{}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: &scriptedClaims{}, Decisions: decisions, PRReader: prReader, PRComments: prComments,
	}
	events := []CardEvent{
		prFeedbackEvent("d1", prFeedbackFixture()),
		prFeedbackEvent("d2", prFeedbackFixture()), // different delivery, same repo#pr#head
	}
	state := runQueryCard(t, in, events, acts)
	if creator.count() != 1 {
		t.Fatalf("follow-up runs = %d, want 1", creator.count())
	}
	req := creator.requests[0]
	if !req.PRUpdate || req.Branch != "agentarch/run-run-1" || req.PRFeedback == nil || req.PRFeedback.Number != 1 {
		t.Fatalf("follow-up request = %+v", req)
	}
	if req.Stage != "" || req.Attempt != 2 {
		t.Fatalf("follow-up stage=%q attempt=%d, want empty stage and human attempt preserved", req.Stage, req.Attempt)
	}
	if keys := creator.idempotencyKeys(); len(keys) != 1 || !strings.HasSuffix(keys[0], "/pr-update-1") {
		t.Fatalf("idempotency keys = %v, want /pr-update-1", keys)
	}
	if state.Stage != "development" || state.Attempt != 2 || state.Gate == nil || state.Gate.Column != "development" || len(state.Approvals) != 1 {
		t.Fatalf("card workflow fields changed: stage=%q attempt=%d gate=%+v approvals=%v", state.Stage, state.Attempt, state.Gate, state.Approvals)
	}
	if state.PRFixCount != 1 || len(state.PRFeedbackSeen) != 1 {
		t.Fatalf("PR feedback state = count %d seen %v", state.PRFixCount, state.PRFeedbackSeen)
	}
	ids := decisions.ids()
	assertDecisionID(t, ids, "pr-feedback:agentarchdev/agentarch#7#aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	assertDecisionID(t, ids, "pr-fix:agentarchdev/agentarch#7#aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa:started")
	if board.count() != 1 || prComments.count() != 1 {
		t.Fatalf("comments board=%d pr=%d, want one each", board.count(), prComments.count())
	}
	if !strings.Contains(prComments.bodies[0], "auto-fix started") {
		t.Fatalf("PR comment body = %q", prComments.bodies[0])
	}
}

func outcomeStopReason(e ledger.Entry) string {
	if outcome, ok := e.Outcome.(map[string]any); ok {
		reason, _ := outcome["stop_reason"].(string)
		return reason
	}
	return ""
}

func assertDecisionID(t *testing.T, ids []string, want string) {
	t.Helper()
	for _, id := range ids {
		if id == want {
			return
		}
	}
	t.Fatalf("decision ids = %v, missing %q", ids, want)
}

func TestPRFeedbackStopsForClosedStaleUnavailableAndCap(t *testing.T) {
	cases := []struct {
		name       string
		reader     *fakePRReader
		capCount   int
		reason     string
		ledgerKind string
	}{
		{name: "closed", reader: &fakePRReader{state: PRState{State: "closed"}}, reason: "closed", ledgerKind: "pr_fix_skipped"},
		{name: "merged", reader: &fakePRReader{state: PRState{State: "closed", Merged: true}}, reason: "merged", ledgerKind: "pr_fix_skipped"},
		{name: "stale", reader: &fakePRReader{state: PRState{State: "open", HeadSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}, reason: "stale_head", ledgerKind: "pr_fix_skipped"},
		{name: "unavailable", reader: &fakePRReader{err: errors.New("github unavailable")}, reason: "refused", ledgerKind: "pr_fix_skipped"},
		{name: "cap", reader: &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1"}}, capCount: MaxPRFixes, reason: "cap", ledgerKind: "pr_fix_skipped"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput()
			in.State = feedbackState(in)
			in.State.PRFixCount = tc.capCount
			creator := &fakeCreator{}
			board := &fakeBoard{}
			decisions := &recordingDecisions{}
			prComments := &fakePRCommenter{}
			acts := &Activities{
				Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
				Claims: &scriptedClaims{}, Decisions: decisions, PRReader: tc.reader, PRComments: prComments,
			}
			state := runQueryCard(t, in, []CardEvent{prFeedbackEvent("d1", prFeedbackFixture())}, acts)
			if creator.count() != 0 {
				t.Fatalf("follow-up runs = %d, want 0", creator.count())
			}
			if state.PRFixCount != tc.capCount {
				t.Fatalf("PRFixCount = %d, want %d", state.PRFixCount, tc.capCount)
			}
			ids := decisions.ids()
			assertDecisionID(t, ids, "pr-feedback:agentarchdev/agentarch#7#aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
			assertDecisionID(t, ids, "pr-fix:agentarchdev/agentarch#7#aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa:skipped")
			if board.count() != 1 || prComments.count() != 1 {
				t.Fatalf("comments board=%d pr=%d, want one each for stop", board.count(), prComments.count())
			}
			found := false
			for _, e := range decisions.entries {
				if e.Kind == tc.ledgerKind {
					if outcomeStopReason(e) == tc.reason {
						found = true
					}
				}
			}
			if !found {
				t.Fatalf("no %s decision with stop_reason %q: %+v", tc.ledgerKind, tc.reason, decisions.entries)
			}
			if len(state.PRFixes) == 0 || state.PRFixes[len(state.PRFixes)-1].Reason != tc.reason {
				t.Fatalf("PRFixes = %+v, want reason %q", state.PRFixes, tc.reason)
			}
		})
	}
}

func TestPRFeedbackBusyRefusalIsNotQueued(t *testing.T) {
	in := testInput()
	in.State = feedbackState(in)
	creator := &fakeCreator{failure: &runcreate.Failure{
		Status: 429, Problem: "coding busy", Outcome: "coding_busy", Refused: true,
	}}
	board := &fakeBoard{}
	decisions := &recordingDecisions{}
	prComments := &fakePRCommenter{}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: &scriptedClaims{}, Decisions: decisions,
		PRReader:   &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1"}},
		PRComments: prComments,
	}
	state := runQueryCard(t, in, []CardEvent{prFeedbackEvent("d1", prFeedbackFixture())}, acts)
	if state.PRFixCount != 0 {
		t.Fatalf("busy refusal consumed cap: PRFixCount=%d", state.PRFixCount)
	}
	if len(decisions.entries) == 0 {
		t.Fatal("no decisions recorded")
	}
	foundBusy := false
	for _, e := range decisions.entries {
		if e.Kind == "pr_fix_skipped" && outcomeStopReason(e) == "coding_busy" {
			foundBusy = true
		}
	}
	if !foundBusy {
		t.Fatalf("decisions = %+v, want coding_busy skip", decisions.entries)
	}
	if !strings.Contains(prComments.bodies[0], "No follow-up run is queued") {
		t.Fatalf("busy comment = %q", prComments.bodies[0])
	}
}

type foreignClaims struct {
	scriptedClaims
	record cardclaim.PullRequestRecord
	found  bool
}

func (f *foreignClaims) LookupPullRequest(context.Context, string, int64) (cardclaim.PullRequestRecord, bool, error) {
	return f.record, f.found, nil
}

func TestPRFeedbackRefusesPullRequestLinkedToAnotherCard(t *testing.T) {
	in := testInput()
	in.State = feedbackState(in)
	claims := &foreignClaims{
		scriptedClaims: scriptedClaims{},
		found:          true,
		record:         cardclaim.PullRequestRecord{CardKey: "card-other", RunID: "run-other"},
	}
	creator := &fakeCreator{}
	board := &fakeBoard{}
	decisions := &recordingDecisions{}
	prComments := &fakePRCommenter{}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: claims, Decisions: decisions,
		PRReader:   &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1"}},
		PRComments: prComments,
	}
	state := runQueryCard(t, in, []CardEvent{prFeedbackEvent("d1", prFeedbackFixture())}, acts)
	if creator.count() != 0 || board.count() != 0 || prComments.count() != 0 {
		t.Fatalf("foreign PR produced runs=%d boardComments=%d prComments=%d", creator.count(), board.count(), prComments.count())
	}
	for _, id := range decisions.ids() {
		if !strings.HasPrefix(id, "intake:") {
			t.Fatalf("foreign PR recorded non-intake decision %q (all %v)", id, decisions.ids())
		}
	}
	if state.PRFixCount != 0 {
		t.Fatalf("foreign PR consumed cap count=%d", state.PRFixCount)
	}
}
