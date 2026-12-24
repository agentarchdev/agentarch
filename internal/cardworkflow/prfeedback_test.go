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
	"github.com/agentarchdev/agentarch/internal/prmarker"
	"github.com/agentarchdev/agentarch/internal/runcreate"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type fakePRReader struct {
	state PRState
	err   error
	calls int
}

func (f *fakePRReader) PullRequestState(_ context.Context, _, repository string, _ int) (PRState, error) {
	f.calls++
	if f.err != nil {
		return PRState{}, f.err
	}
	state := f.state
	if state.HeadRepo == "" {
		state.HeadRepo = repository
	}
	if state.BaseRepo == "" {
		state.BaseRepo = repository
	}
	return state, nil
}

// LookupPullRequest gives the scripted claim store one valid linked pull
// request for the feedback fixture. Tests needing another card or an unlinked
// pull request override it with their own type.
func (f *scriptedClaims) LookupPullRequest(_ context.Context, repo string, number int64) (cardclaim.PullRequestRecord, bool, error) {
	return cardclaim.PullRequestRecord{
		CardKey:       "card-ws-7-PVTI_1",
		RunID:         "run-1",
		Repo:          repo,
		Number:        number,
		Branch:        "agentarch/run-run-1",
		OriginalRunID: "run-1",
	}, true, nil
}

type fakePRCommenter struct {
	mu      sync.Mutex
	bodies  []string
	markers []string
	seen    map[string]bool
}

func (f *fakePRCommenter) Comment(_ context.Context, _, _ string, _ int, body, marker string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	if f.seen[marker] {
		return nil
	}
	if !strings.Contains(body, marker) {
		return errors.New("marker missing from body")
	}
	f.seen[marker] = true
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

const (
	checkFeedbackSource = "failed check verify (failure)"
	checkFeedbackHead   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func assertPRFeedbackCommentBody(t *testing.T, body, source, head, disposition, label string) {
	t.Helper()
	for _, want := range []string{
		"source: " + source,
		"head: " + head,
		"disposition: " + disposition,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("%s body = %q, want %q", label, body, want)
		}
	}
}

func assertPRFeedbackCommentPair(
	t *testing.T, board *fakeBoard, prComments *fakePRCommenter,
	index int, source, head, disposition, label string,
) {
	t.Helper()
	if index >= len(board.bodies) || index >= len(prComments.bodies) {
		t.Fatalf("%s comments card=%d PR=%d, want index %d", label, len(board.bodies), len(prComments.bodies), index)
	}
	assertPRFeedbackCommentBody(t, board.bodies[index], source, head, disposition, label+" card comment")
	assertPRFeedbackCommentBody(t, prComments.bodies[index], source, head, disposition, label+" PR comment")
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
	board := &fakeBoard{dedupeComments: true}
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
	key := prFeedbackKey("agentarchdev/agentarch", 7, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	token := prDeliveryToken("d1")
	assertDecisionID(t, ids, "pr-feedback:"+key+":"+token)
	assertDecisionID(t, ids, "pr-fix:"+key+":started:"+token)
	if board.count() != 1 || prComments.count() != 1 {
		t.Fatalf("comments board=%d pr=%d, want one each", board.count(), prComments.count())
	}
	if !strings.Contains(prComments.bodies[0], "auto-fix started") {
		t.Fatalf("PR comment body = %q", prComments.bodies[0])
	}
	assertPRFeedbackCommentPair(t, board, prComments, 0,
		checkFeedbackSource, checkFeedbackHead, "started", "start")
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
		{name: "branch changed", reader: &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-other"}}, reason: "refused", ledgerKind: "pr_fix_skipped"},
		{name: "closed", reader: &fakePRReader{state: PRState{State: "closed"}}, reason: "closed", ledgerKind: "pr_fix_skipped"},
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
			key := prFeedbackKey("agentarchdev/agentarch", 7, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
			token := prDeliveryToken("d1")
			assertDecisionID(t, ids, "pr-feedback:"+key+":"+token)
			assertDecisionID(t, ids, "pr-fix:"+key+":skipped:"+token)
			if board.count() != 1 || prComments.count() != 1 {
				t.Fatalf("comments board=%d pr=%d, want one each for stop", board.count(), prComments.count())
			}
			assertPRFeedbackCommentPair(t, board, prComments, 0,
				checkFeedbackSource, checkFeedbackHead, "skipped "+tc.reason, tc.name)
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
	assertPRFeedbackCommentPair(t, board, prComments, 0,
		checkFeedbackSource, checkFeedbackHead, "skipped coding_busy", "busy skip")
}

type fakePRHeadResolver struct {
	head  PRHead
	found bool
	err   error
	calls int
	last  []string
}

func (f *fakePRHeadResolver) PullRequestByHead(
	_ context.Context, workspace, repository, branch, headSHA string,
) (PRHead, bool, error) {
	f.calls++
	f.last = []string{workspace, repository, branch, headSHA}
	return f.head, f.found, f.err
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

type sequencedPRReader struct {
	mu     sync.Mutex
	states []PRState
	errs   []error
	calls  int
}

func (f *sequencedPRReader) PullRequestState(_ context.Context, _, repository string, _ int) (PRState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.calls
	if i >= len(f.states) {
		i = len(f.states) - 1
	}
	f.calls++
	if i >= 0 && i < len(f.errs) && f.errs[i] != nil {
		return PRState{}, f.errs[i]
	}
	state := f.states[i]
	if state.HeadRepo == "" {
		state.HeadRepo = repository
	}
	if state.BaseRepo == "" {
		state.BaseRepo = repository
	}
	return state, nil
}

type transientCreator struct {
	mu        sync.Mutex
	calls     int
	failFirst *runcreate.Failure
	failures  []*runcreate.Failure
	requests  []runcreate.Request
}

func (c *transientCreator) Create(_ context.Context, req runcreate.Request, _, _ string) (runcreate.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.requests = append(c.requests, req)
	if c.calls <= len(c.failures) && c.failures[c.calls-1] != nil {
		return runcreate.Result{}, c.failures[c.calls-1]
	}
	if c.calls == 1 && c.failFirst != nil {
		return runcreate.Result{}, c.failFirst
	}
	return runcreate.Result{
		Creation: runs.Creation{Run: runs.Run{ID: "run-followup-1"}},
		Outcome:  "created",
	}, nil
}

func (c *transientCreator) Replay(context.Context, string, string) (runs.Creation, bool, error) {
	return runs.Creation{}, false, nil
}

func TestPRFeedbackTransientSkipsRemainRetryableAcrossDeliveries(t *testing.T) {
	cases := []struct {
		name       string
		creator    *transientCreator
		reader     PRReader
		wantReason string
	}{
		{
			name:       "coding_busy",
			creator:    &transientCreator{failFirst: &runcreate.Failure{Status: 429, Outcome: "coding_busy", Refused: true}},
			reader:     &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1"}},
			wantReason: "coding_busy",
		},
		{
			name:    "unavailable",
			creator: &transientCreator{},
			reader: &sequencedPRReader{
				states: []PRState{
					{},
					{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1"},
				},
				errs: []error{errors.New("github unavailable"), nil},
			},
			wantReason: "refused",
		},
		{
			name:       "refused_start",
			creator:    &transientCreator{failFirst: &runcreate.Failure{Status: 422, Outcome: "policy_rejected", Refused: true}},
			reader:     &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1"}},
			wantReason: "refused",
		},
	}
	key := prFeedbackKey("agentarchdev/agentarch", 7, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput()
			in.State = feedbackState(in)
			board := &fakeBoard{dedupeComments: true}
			decisions := &recordingDecisions{}
			prComments := &fakePRCommenter{}
			acts := &Activities{
				Creator: tc.creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
				Claims: &scriptedClaims{}, Decisions: decisions, PRReader: tc.reader, PRComments: prComments,
			}
			state := runQueryCard(t, in, []CardEvent{
				prFeedbackEvent("d1", prFeedbackFixture()),
				prFeedbackEvent("d2", prFeedbackFixture()),
			}, acts)
			if state.PRFixCount != 1 {
				t.Fatalf("PRFixCount = %d, want 1 after retry", state.PRFixCount)
			}
			if len(state.PRFixes) != 2 || state.PRFixes[0].Outcome != "skipped" ||
				state.PRFixes[0].Reason != tc.wantReason || state.PRFixes[1].Outcome != "started" {
				t.Fatalf("PRFixes = %+v, want transient %q skip then started", state.PRFixes, tc.wantReason)
			}
			if len(state.PRFeedbackSeen) != 1 || state.PRFeedbackSeen[0] != key {
				t.Fatalf("seen = %v, want the head consumed only once started", state.PRFeedbackSeen)
			}
			if board.count() != 2 || prComments.count() != 2 {
				t.Fatalf("comments board=%d pr=%d, want one skip and one start comment", board.count(), prComments.count())
			}
			ids := decisions.ids()
			assertDecisionID(t, ids, "pr-feedback:"+key+":"+prDeliveryToken("d1"))
			assertDecisionID(t, ids, "pr-feedback:"+key+":"+prDeliveryToken("d2"))
			assertDecisionID(t, ids, "pr-fix:"+key+":skipped:"+prDeliveryToken("d1"))
			assertDecisionID(t, ids, "pr-fix:"+key+":started:"+prDeliveryToken("d2"))
		})
	}
}

func TestPRFeedbackRepeatedTransientSkipsPostOneCommentPerDelivery(t *testing.T) {
	in := testInput()
	in.State = feedbackState(in)
	busy := &runcreate.Failure{Status: 429, Outcome: "coding_busy", Refused: true}
	creator := &transientCreator{failures: []*runcreate.Failure{busy, busy}}
	board := &fakeBoard{dedupeComments: true}
	decisions := &recordingDecisions{}
	prComments := &fakePRCommenter{}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: &scriptedClaims{}, Decisions: decisions,
		PRReader:   &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1"}},
		PRComments: prComments,
	}
	state := runQueryCard(t, in, []CardEvent{
		prFeedbackEvent("d1", prFeedbackFixture()),
		prFeedbackEvent("d2", prFeedbackFixture()),
	}, acts)
	if state.PRFixCount != 0 || len(state.PRFeedbackSeen) != 0 {
		t.Fatalf("transient skips consumed the head: count=%d seen=%v", state.PRFixCount, state.PRFeedbackSeen)
	}
	if len(state.PRFixes) != 2 || state.PRFixes[0].Reason != "coding_busy" || state.PRFixes[1].Reason != "coding_busy" {
		t.Fatalf("PRFixes = %+v, want two coding_busy skips", state.PRFixes)
	}
	if board.count() != 2 || prComments.count() != 2 {
		t.Fatalf("comments board=%d pr=%d, want one per distinct skip delivery", board.count(), prComments.count())
	}
	key := prFeedbackKey("agentarchdev/agentarch", 7, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	want := []string{prmarker.Skipped(key, "d1"), prmarker.Skipped(key, "d2")}
	if want[0] == want[1] {
		t.Fatal("distinct delivery skip markers collided")
	}
	for i, marker := range want {
		if board.comments[i] != marker || prComments.markers[i] != marker {
			t.Fatalf("comment %d markers board=%q pr=%q, want %q", i, board.comments[i], prComments.markers[i], marker)
		}
		assertDecisionID(t, decisions.ids(), "pr-fix:"+key+":skipped:"+prDeliveryToken(eventID(i)))
	}
}

func eventID(i int) string {
	if i == 0 {
		return "d1"
	}
	return "d2"
}

func TestPRFeedbackTerminalSkipAfterTransientSkipPostsDistinctStopComment(t *testing.T) {
	in := testInput()
	in.State = feedbackState(in)
	creator := &transientCreator{}
	board := &fakeBoard{dedupeComments: true}
	decisions := &recordingDecisions{}
	prComments := &fakePRCommenter{}
	reader := &sequencedPRReader{
		states: []PRState{
			{},
			{State: "open", HeadSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", HeadRef: "agentarch/run-run-1"},
		},
		errs: []error{errors.New("github unavailable"), nil},
	}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: &scriptedClaims{}, Decisions: decisions, PRReader: reader, PRComments: prComments,
	}
	state := runQueryCard(t, in, []CardEvent{
		prFeedbackEvent("d1", prFeedbackFixture()),
		prFeedbackEvent("d2", prFeedbackFixture()),
		prFeedbackEvent("d3", prFeedbackFixture()),
	}, acts)
	if len(state.PRFixes) != 2 ||
		state.PRFixes[0].Reason != "refused" || state.PRFixes[1].Reason != "stale_head" {
		t.Fatalf("PRFixes = %+v, want transient refusal then terminal stale skip", state.PRFixes)
	}
	if len(state.PRFeedbackSeen) != 1 {
		t.Fatalf("seen = %v, want the terminal stale head consumed after the transient skip", state.PRFeedbackSeen)
	}
	if board.count() != 2 || prComments.count() != 2 {
		t.Fatalf("comments board=%d pr=%d, want skip and terminal stop comments", board.count(), prComments.count())
	}
	key := prFeedbackKey("agentarchdev/agentarch", 7, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	skipMarker := prmarker.Skipped(key, "d1")
	stopMarker := prmarker.CardStopped(key, "d2")
	if skipMarker == stopMarker {
		t.Fatal("transient skip and terminal stop markers collided")
	}
	if board.comments[0] != skipMarker || board.comments[1] != stopMarker ||
		prComments.markers[0] != skipMarker || prComments.markers[1] != stopMarker {
		t.Fatalf("markers board=%v pr=%v, want [%q %q]", board.comments, prComments.markers, skipMarker, stopMarker)
	}
	ids := decisions.ids()
	assertDecisionID(t, ids, "pr-fix:"+key+":skipped:"+prDeliveryToken("d1"))
	assertDecisionID(t, ids, "pr-fix:"+key+":skipped:"+prDeliveryToken("d2"))
}

func prFeedbackFallbackFixture() *runs.PRFeedback {
	feedback := prFeedbackFixture()
	feedback.PullRequestNumber = 0
	return feedback
}

func validFallbackHead() PRHead {
	return PRHead{
		Number:   7,
		URL:      "https://github.com/agentarchdev/agentarch/pull/7",
		State:    "open",
		HeadRef:  "agentarch/run-run-1",
		HeadSHA:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		HeadRepo: "agentarchdev/agentarch",
		BaseRepo: "agentarchdev/agentarch",
	}
}

func TestPRFeedbackMissingPRResolvesByHeadInCardActivity(t *testing.T) {
	in := testInput()
	in.State = feedbackState(in)
	creator := &fakeCreator{}
	board := &fakeBoard{}
	decisions := &recordingDecisions{}
	prComments := &fakePRCommenter{}
	heads := &fakePRHeadResolver{found: true, head: validFallbackHead()}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: &scriptedClaims{}, Decisions: decisions,
		PRReader:   &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1", URL: "https://github.com/agentarchdev/agentarch/pull/7"}},
		PRHeads:    heads,
		PRComments: prComments,
	}
	state := runQueryCard(t, in, []CardEvent{prFeedbackEvent("d1", prFeedbackFallbackFixture())}, acts)
	if heads.calls != 1 || len(heads.last) != 4 ||
		heads.last[0] != "ws" || heads.last[1] != "agentarchdev/agentarch" ||
		heads.last[2] != "agentarch/run-run-1" || heads.last[3] != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("PR-by-head calls=%d args=%v, want one bounded lookup for the managed branch/head", heads.calls, heads.last)
	}
	if creator.count() != 1 {
		t.Fatalf("follow-up runs = %d, want 1", creator.count())
	}
	req := creator.requests[0]
	if req.PRFeedback == nil || req.PRFeedback.PullRequestNumber != 7 {
		t.Fatalf("follow-up feedback = %+v, want resolved PR number 7", req.PRFeedback)
	}
	key := prFeedbackKey("agentarchdev/agentarch", 7, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if state.PRFixCount != 1 || len(state.PRFeedbackSeen) != 1 || state.PRFeedbackSeen[0] != key {
		t.Fatalf("state count=%d seen=%v, want resolved key consumed", state.PRFixCount, state.PRFeedbackSeen)
	}
	if board.count() != 1 || prComments.count() != 1 {
		t.Fatalf("comments board=%d pr=%d, want one each", board.count(), prComments.count())
	}
	if !strings.Contains(prComments.bodies[0], "agentarchdev/agentarch#7") {
		t.Fatalf("PR comment = %q, want the resolved PR number", prComments.bodies[0])
	}
	ids := decisions.ids()
	token := prDeliveryToken("d1")
	assertDecisionID(t, ids, "pr-feedback:"+key+":"+token)
	assertDecisionID(t, ids, "pr-fix:"+key+":started:"+token)
	for _, e := range decisions.entries {
		if e.Kind == "pr_fix_started" && (e.PullRequestNumber != 7 || outcomePullRequestNumber(e) != 7) {
			t.Fatalf("started ledger PR number = %d outcome=%v, want 7", e.PullRequestNumber, e.Outcome)
		}
	}
}

func outcomePullRequestNumber(e ledger.Entry) int {
	outcome, ok := e.Outcome.(map[string]any)
	if !ok {
		return 0
	}
	switch value := outcome["pull_request_number"].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	default:
		return 0
	}
}

func TestPRFeedbackMissingPRFallbackIgnoresUnresolvedCandidates(t *testing.T) {
	valid := validFallbackHead()
	cases := []struct {
		name     string
		resolver PRHeadResolver
	}{
		{name: "no resolver configured"},
		{name: "not found", resolver: &fakePRHeadResolver{found: false}},
		{name: "fork head", resolver: &fakePRHeadResolver{found: true, head: func() PRHead {
			h := valid
			h.HeadRepo = "fork/agentarch"
			return h
		}()}},
		{name: "fork base", resolver: &fakePRHeadResolver{found: true, head: func() PRHead {
			h := valid
			h.BaseRepo = "fork/agentarch"
			return h
		}()}},
		{name: "closed", resolver: &fakePRHeadResolver{found: true, head: func() PRHead {
			h := valid
			h.State = "closed"
			return h
		}()}},
		{name: "wrong branch", resolver: &fakePRHeadResolver{found: true, head: func() PRHead {
			h := valid
			h.HeadRef = "agentarch/run-other"
			return h
		}()}},
		{name: "wrong head commit", resolver: &fakePRHeadResolver{found: true, head: func() PRHead {
			h := valid
			h.HeadSHA = strings.Repeat("b", 40)
			return h
		}()}},
		{name: "lookup error", resolver: &fakePRHeadResolver{err: errors.New("github unavailable")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput()
			in.State = feedbackState(in)
			creator := &fakeCreator{}
			board := &fakeBoard{}
			decisions := &recordingDecisions{}
			prComments := &fakePRCommenter{}
			acts := &Activities{
				Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
				Claims: &scriptedClaims{}, Decisions: decisions,
				PRReader:   &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1"}},
				PRHeads:    tc.resolver,
				PRComments: prComments,
			}
			state := runQueryCard(t, in, []CardEvent{prFeedbackEvent("d1", prFeedbackFallbackFixture())}, acts)
			if creator.count() != 0 || board.count() != 0 || prComments.count() != 0 {
				t.Fatalf("unresolved fallback produced runs=%d board=%d pr=%d", creator.count(), board.count(), prComments.count())
			}
			if state.PRFixCount != 0 || len(state.PRFixes) != 0 || len(state.PRFeedbackSeen) != 0 {
				t.Fatalf("unresolved fallback changed state: count=%d fixes=%+v seen=%v", state.PRFixCount, state.PRFixes, state.PRFeedbackSeen)
			}
			for _, id := range decisions.ids() {
				if !strings.HasPrefix(id, "intake:") {
					t.Fatalf("unresolved fallback recorded decision %q", id)
				}
			}
		})
	}
}

func TestPRFeedbackTerminalSkipSuppressesLaterSameHeadDelivery(t *testing.T) {
	in := testInput()
	in.State = feedbackState(in)
	creator := &fakeCreator{}
	board := &fakeBoard{}
	decisions := &recordingDecisions{}
	prComments := &fakePRCommenter{}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: &scriptedClaims{}, Decisions: decisions, PRComments: prComments,
		PRReader: &fakePRReader{state: PRState{State: "open", HeadSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", HeadRef: "agentarch/run-run-1"}},
	}
	state := runQueryCard(t, in, []CardEvent{
		prFeedbackEvent("d1", prFeedbackFixture()),
		prFeedbackEvent("d2", prFeedbackFixture()),
	}, acts)
	if creator.count() != 0 || state.PRFixCount != 0 || len(state.PRFixes) != 1 {
		t.Fatalf("runs=%d count=%d fixes=%+v, want one terminal stale skip", creator.count(), state.PRFixCount, state.PRFixes)
	}
	if len(state.PRFeedbackSeen) != 1 {
		t.Fatalf("seen = %v, want the terminal stale head consumed", state.PRFeedbackSeen)
	}
	recorded, skipped := 0, 0
	for _, e := range decisions.entries {
		switch e.Kind {
		case "pr_feedback_recorded":
			recorded++
		case "pr_fix_skipped":
			skipped++
		}
	}
	if recorded != 1 || skipped != 1 {
		t.Fatalf("decisions recorded=%d skipped=%d, want second delivery ignored", recorded, skipped)
	}
	if board.count() != 1 || prComments.count() != 1 {
		t.Fatalf("comments board=%d pr=%d, want one skip comment", board.count(), prComments.count())
	}
}

func TestPRFeedbackIgnoresUnlinkedForkAndMismatchedLinks(t *testing.T) {
	cardKey := testInput().Card.Key()
	validRecord := cardclaim.PullRequestRecord{
		CardKey: cardKey, RunID: "run-1", Repo: "agentarchdev/agentarch", Number: 7,
		Branch: "agentarch/run-run-1", OriginalRunID: "run-1",
	}
	cases := []struct {
		name   string
		claims ClaimStore
		reader PRReader
	}{
		{
			name:   "fork head repository",
			claims: &scriptedClaims{},
			reader: &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1", HeadRepo: "fork/agentarch", BaseRepo: "agentarchdev/agentarch"}},
		},
		{
			name:   "unlinked pull request",
			claims: &foreignClaims{found: false},
			reader: &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1"}},
		},
		{
			name: "link branch mismatch",
			claims: &foreignClaims{found: true, record: func() cardclaim.PullRequestRecord {
				r := validRecord
				r.Branch = "agentarch/run-other"
				r.OriginalRunID = "other"
				return r
			}()},
			reader: &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1"}},
		},
		{
			name: "link original run mismatch",
			claims: &foreignClaims{found: true, record: func() cardclaim.PullRequestRecord {
				r := validRecord
				r.OriginalRunID = "run-other"
				return r
			}()},
			reader: &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1"}},
		},
		{
			name: "link has no run",
			claims: &foreignClaims{found: true, record: func() cardclaim.PullRequestRecord {
				r := validRecord
				r.RunID = ""
				return r
			}()},
			reader: &fakePRReader{state: PRState{State: "open", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRef: "agentarch/run-run-1"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput()
			in.State = feedbackState(in)
			creator := &fakeCreator{}
			board := &fakeBoard{}
			decisions := &recordingDecisions{}
			prComments := &fakePRCommenter{}
			acts := &Activities{
				Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
				Claims: tc.claims, Decisions: decisions, PRReader: tc.reader, PRComments: prComments,
			}
			state := runQueryCard(t, in, []CardEvent{prFeedbackEvent("d1", prFeedbackFixture())}, acts)
			if creator.count() != 0 || board.count() != 0 || prComments.count() != 0 {
				t.Fatalf("produced runs=%d board=%d pr=%d, want none", creator.count(), board.count(), prComments.count())
			}
			if state.PRFixCount != 0 || len(state.PRFixes) != 0 || len(state.PRFeedbackSeen) != 0 {
				t.Fatalf("card state changed: count=%d fixes=%+v seen=%v", state.PRFixCount, state.PRFixes, state.PRFeedbackSeen)
			}
			for _, id := range decisions.ids() {
				if !strings.HasPrefix(id, "intake:") {
					t.Fatalf("ignored feedback recorded decision %q", id)
				}
			}
		})
	}
}

func TestPRFixTerminalOutcomeMirrorsTheRunStopReason(t *testing.T) {
	cases := []struct {
		name       string
		status     ChildStatusResult
		wantReason string
	}{
		{name: "succeeded with PR", status: ChildStatusResult{Status: "succeeded", HasPullRequest: true}, wantReason: ""},
		{name: "succeeded no change", status: ChildStatusResult{Status: "succeeded"}, wantReason: "no_change"},
		{name: "succeeded failed", status: ChildStatusResult{Status: "succeeded", Error: "the follow-up succeeded without a pull request or a no-change stop"}, wantReason: "failed"},
		{name: "failed timeout", status: ChildStatusResult{Status: "failed", Error: "agent sandbox did not become ready within the startup budget: timed out"}, wantReason: "timed_out"},
		{name: "failed", status: ChildStatusResult{Status: "failed", Error: "agent pod exited unsuccessfully"}, wantReason: "failed"},
		{name: "canceled", status: ChildStatusResult{Status: "canceled"}, wantReason: "canceled"},
		{name: "budget exhausted", status: ChildStatusResult{Status: "budget_exhausted"}, wantReason: "budget_exhausted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, reason := prFixTerminalOutcome(tc.status)
			if tc.wantReason == "" {
				if outcome != "succeeded" || reason != "" {
					t.Fatalf("outcome=%q reason=%q, want succeeded", outcome, reason)
				}
				return
			}
			if outcome != "stopped" || reason != tc.wantReason {
				t.Fatalf("outcome=%q reason=%q, want stopped %q", outcome, reason, tc.wantReason)
			}
		})
	}
}

func TestPRFeedbackReviewStartCommentNamesReviewerAndHead(t *testing.T) {
	in := testInput()
	in.State = feedbackState(in)
	head := strings.Repeat("c", 40)
	feedback := prFeedbackFixture()
	feedback.Source = runs.FeedbackSourceReviewChangesReq
	feedback.CheckName = ""
	feedback.CheckConclusion = ""
	feedback.CheckApp = ""
	feedback.HeadSHA = head
	feedback.ReviewID = 321
	feedback.ReviewState = "CHANGES_REQUESTED"
	feedback.Reviewer = "alice"
	creator := &fakeCreator{}
	board := &fakeBoard{}
	decisions := &recordingDecisions{}
	prComments := &fakePRCommenter{}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: &scriptedClaims{}, Decisions: decisions,
		PRReader:   &fakePRReader{state: PRState{State: "open", HeadSHA: head, HeadRef: "agentarch/run-run-1"}},
		PRComments: prComments,
	}
	runQueryCard(t, in, []CardEvent{prFeedbackEvent("d1", feedback)}, acts)
	if creator.count() != 1 || board.count() != 1 || prComments.count() != 1 {
		t.Fatalf("runs=%d card=%d PR=%d, want one each", creator.count(), board.count(), prComments.count())
	}
	assertPRFeedbackCommentPair(t, board, prComments, 0,
		"changes-requested review by alice", head, "started", "review start")
}

func TestPRFeedbackSkipsWhenNoImplementerConfigured(t *testing.T) {
	in := testInput()
	in.State = feedbackState(in)
	in.Squad.Members = nil
	creator := &fakeCreator{}
	board := &fakeBoard{}
	decisions := &recordingDecisions{}
	prComments := &fakePRCommenter{}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: &scriptedClaims{}, Decisions: decisions,
		PRReader:   &fakePRReader{state: PRState{State: "open", HeadSHA: checkFeedbackHead, HeadRef: "agentarch/run-run-1"}},
		PRComments: prComments,
	}
	state := runQueryCard(t, in, []CardEvent{prFeedbackEvent("d1", prFeedbackFixture())}, acts)
	if creator.count() != 0 || state.PRFixCount != 0 {
		t.Fatalf("runs=%d PRFixCount=%d, want no run", creator.count(), state.PRFixCount)
	}
	if len(state.PRFixes) != 1 || state.PRFixes[0].Reason != "refused" {
		t.Fatalf("PRFixes = %+v, want one refused skip", state.PRFixes)
	}
	if board.count() != 1 || prComments.count() != 1 {
		t.Fatalf("comments card=%d PR=%d, want one each", board.count(), prComments.count())
	}
	assertPRFeedbackCommentPair(t, board, prComments, 0,
		checkFeedbackSource, checkFeedbackHead, "skipped refused", "no implementer")
	if !strings.Contains(board.bodies[0], "No implementer agent is configured") ||
		!strings.Contains(prComments.bodies[0], "No implementer agent is configured") {
		t.Fatalf("no-implementer comments card=%q PR=%q, want missing-author detail", board.bodies[0], prComments.bodies[0])
	}
}

func TestPRFeedbackStartRefusalsCommentContext(t *testing.T) {
	cases := []struct {
		name       string
		failure    *runcreate.Failure
		wantDetail string
	}{
		{
			name:       "refused",
			failure:    &runcreate.Failure{Status: 422, Problem: "policy rejected", Outcome: "policy_rejected", Refused: true},
			wantDetail: "No follow-up run is queued",
		},
		{
			name: "ambiguous",
			failure: &runcreate.Failure{
				Status: 504, Problem: "start timed out", Outcome: "start_timeout",
				RunID: "run-maybe", Recorded: true, Kept: true, MayHaveStarted: true,
			},
			wantDetail: "could not be answered",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput()
			in.State = feedbackState(in)
			creator := &fakeCreator{failure: tc.failure}
			board := &fakeBoard{}
			decisions := &recordingDecisions{}
			prComments := &fakePRCommenter{}
			acts := &Activities{
				Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
				Claims: &scriptedClaims{}, Decisions: decisions,
				PRReader:   &fakePRReader{state: PRState{State: "open", HeadSHA: checkFeedbackHead, HeadRef: "agentarch/run-run-1"}},
				PRComments: prComments,
			}
			state := runQueryCard(t, in, []CardEvent{prFeedbackEvent("d1", prFeedbackFixture())}, acts)
			if state.PRFixCount != 0 || len(state.PRFixes) != 1 ||
				state.PRFixes[0].Outcome != "skipped" || state.PRFixes[0].Reason != "refused" {
				t.Fatalf("state count=%d fixes=%+v, want one refused skip", state.PRFixCount, state.PRFixes)
			}
			if board.count() != 1 || prComments.count() != 1 {
				t.Fatalf("comments card=%d PR=%d, want one each", board.count(), prComments.count())
			}
			assertPRFeedbackCommentPair(t, board, prComments, 0,
				checkFeedbackSource, checkFeedbackHead, "skipped refused", tc.name)
			if !strings.Contains(board.bodies[0], tc.wantDetail) ||
				!strings.Contains(prComments.bodies[0], tc.wantDetail) {
				t.Fatalf("%s comments card=%q PR=%q, want %q", tc.name, board.bodies[0], prComments.bodies[0], tc.wantDetail)
			}
		})
	}
}

func TestPRFeedbackCommentNeutralizesUntrustedSource(t *testing.T) {
	in := testInput()
	in.State = feedbackState(in)
	injectedMarker := "pr-fix-stop:o/r#7#" + strings.Repeat("b", 12)
	feedback := prFeedbackFixture()
	feedback.CheckName = "verify <b>&</b> <!-- " + injectedMarker + " -->"
	feedback.CheckConclusion = "failure"
	creator := &fakeCreator{}
	board := &fakeBoard{}
	decisions := &recordingDecisions{}
	prComments := &fakePRCommenter{}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: &scriptedClaims{}, Decisions: decisions,
		PRReader:   &fakePRReader{state: PRState{State: "open", HeadSHA: checkFeedbackHead, HeadRef: "agentarch/run-run-1"}},
		PRComments: prComments,
	}
	runQueryCard(t, in, []CardEvent{prFeedbackEvent("d1", feedback)}, acts)
	if creator.count() != 1 || board.count() != 1 || prComments.count() != 1 {
		t.Fatalf("runs=%d card=%d PR=%d, want one each", creator.count(), board.count(), prComments.count())
	}
	source := feedback.SourceLabel()
	if strings.ContainsAny(source, "<>") || strings.Contains(source, ":") ||
		!strings.Contains(source, "&lt;b&gt;&amp;") ||
		!strings.Contains(source, "&lt;!-- ") || !strings.Contains(source, " --&gt;") ||
		!strings.Contains(source, "pr-fix-stop&#58;") {
		t.Fatalf("SourceLabel() = %q, want escaped markup, colons, and comment delimiters", source)
	}
	assertPRFeedbackCommentPair(t, board, prComments, 0,
		source, checkFeedbackHead, "started", "untrusted source")

	legitComment := "<!-- " + board.comments[0] + " -->"
	for _, body := range []string{board.bodies[0], prComments.bodies[0]} {
		if strings.Count(body, "<!--") != 1 || strings.Count(body, "-->") != 1 {
			t.Fatalf("body = %q, want only the legitimate marker comment", body)
		}
		withoutMarker := strings.Replace(body, legitComment, "", 1)
		if strings.ContainsAny(withoutMarker, "<>") ||
			strings.Contains(withoutMarker, "<!--") || strings.Contains(withoutMarker, "-->") {
			t.Fatalf("body = %q, injected markup remained outside the legitimate marker", body)
		}
		if strings.Contains(body, injectedMarker) {
			t.Fatalf("body = %q, want injected marker token escaped", body)
		}
	}
}

func TestPRFeedbackMergedFailsCardWithReason(t *testing.T) {
	in := testInput()
	in.FailureColumn = "blocked"
	in.State = feedbackState(in)
	creator := &fakeCreator{}
	board := &fakeBoard{dedupeComments: true}
	decisions := &recordingDecisions{}
	acts := &Activities{
		Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board),
		Claims: &scriptedClaims{}, Decisions: decisions,
		PRReader: &fakePRReader{state: PRState{State: "closed", Merged: true,
			URL: "https://github.com/agentarchdev/agentarch/pull/7"}},
	}
	state := runQueryCard(t, in, []CardEvent{prFeedbackEvent("d1", prFeedbackFixture())}, acts)
	if creator.count() != 0 {
		t.Fatalf("follow-up runs = %d, want 0 for a merged PR", creator.count())
	}
	if state.Failure == nil || state.Failure.Reason != "PR was merged" || state.Failure.Column != "blocked" {
		t.Fatalf("state.Failure = %+v, want PR was merged at blocked", state.Failure)
	}
	if moves := board.moved(); len(moves) != 1 || moves[0] != "blocked" {
		t.Fatalf("moves = %v, want one move to blocked", moves)
	}
	if board.count() != 1 || !strings.Contains(board.bodies[0], "- Reason: PR was merged") {
		t.Fatalf("board comments = %v, want the PR merged reason", board.bodies)
	}
	assertDecisionID(t, decisions.ids(), "card-failed:pr-merged:agentarchdev/agentarch#7")
}
