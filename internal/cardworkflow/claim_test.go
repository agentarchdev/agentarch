package cardworkflow

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/testsuite"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/delivery"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// scriptedClaims is a test claim store that records the order of claim calls
// and can hold a card for a configured number of acquire attempts.
type scriptedClaims struct {
	mu          sync.Mutex
	order       *[]string
	held        int
	now         time.Time
	acquires    int
	renews      int
	releases    int
	verifies    int
	stale       bool
	issueLinks  []string
	prLinks     int
	releaseKeys []string
	requesters  []cardclaim.Requester
	verifyReqs  []cardclaim.VerifyRequest
}

func (f *scriptedClaims) note(s string) {
	if f.order != nil {
		*f.order = append(*f.order, s)
	}
}

func (f *scriptedClaims) Acquire(_ context.Context, req cardclaim.AcquireRequest) (cardclaim.Claim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquires++
	f.requesters = append(f.requesters, req.Requester)
	f.note("acquire")
	if req.IssueNodeID != "" {
		f.issueLinks = append(f.issueLinks, req.IssueNodeID)
	}
	if f.held > 0 {
		f.held--
		return cardclaim.Claim{}, cardclaim.HeldError{Claim: cardclaim.Claim{
			CardKey: req.Card.Key(), ClaimID: req.ClaimID,
			Holder: cardclaim.Holder{Kind: "card", ID: "other"},
			State:  cardclaim.StateActive,
		}}
	}
	now := f.now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return cardclaim.Claim{
		CardKey: req.Card.Key(), ClaimID: req.ClaimID,
		Holder: req.Holder, FencingToken: 7, State: cardclaim.StateActive,
		AcquiredAt: now, RenewedAt: now, ExpiresAt: now.Add(time.Minute),
	}, nil
}

func (f *scriptedClaims) Renew(_ context.Context, req cardclaim.RenewRequest) (cardclaim.Claim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renews++
	f.note("renew")
	return cardclaim.Claim{
		CardKey: req.CardKey, ClaimID: req.ClaimID,
		Holder: req.Holder, FencingToken: req.FencingToken, State: cardclaim.StateActive,
	}, nil
}

func (f *scriptedClaims) Release(_ context.Context, req cardclaim.ReleaseRequest) (cardclaim.Claim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases++
	f.releaseKeys = append(f.releaseKeys, req.CardKey)
	f.note("release")
	return cardclaim.Claim{CardKey: req.CardKey, ClaimID: req.ClaimID, State: cardclaim.StateReleased}, nil
}

func (f *scriptedClaims) Verify(_ context.Context, req cardclaim.VerifyRequest) (cardclaim.Claim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verifies++
	f.verifyReqs = append(f.verifyReqs, req)
	f.note("verify")
	if req.FencingToken <= 0 {
		return cardclaim.Claim{}, cardclaim.ErrInvalid
	}
	if f.stale {
		return cardclaim.Claim{}, cardclaim.ErrStale
	}
	return cardclaim.Claim{FencingToken: req.FencingToken, State: cardclaim.StateActive}, nil
}

func (f *scriptedClaims) releaseCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.releases
}

func (f *scriptedClaims) LinkRun(context.Context, cardclaim.RunLink, int) (cardclaim.Claim, error) {
	f.note("link-run")
	return cardclaim.Claim{FencingToken: 7}, nil
}

func (f *scriptedClaims) EndRun(context.Context, string) error {
	f.note("end-run")
	return nil
}

func (f *scriptedClaims) LinkPullRequest(context.Context, cardclaim.PullRequestLink) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prLinks++
	f.note("link-pr")
	return nil
}

func (f *scriptedClaims) LiveRuns(context.Context, string) (int, error) { return 0, nil }

func (f *scriptedClaims) LinkIssue(_ context.Context, req cardclaim.IssueLink) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issueLinks = append(f.issueLinks, req.IssueNodeID)
	f.note("link-issue")
	return nil
}

func (f *scriptedClaims) LookupIssue(context.Context, string) (cardclaim.IssueLink, bool, error) {
	return cardclaim.IssueLink{}, false, nil
}

type recordingDecisions struct {
	mu      sync.Mutex
	entries []ledger.Entry
	digests map[string]string
}

func (f *recordingDecisions) Append(_ context.Context, entry ledger.Entry) (ledger.AppendResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	digest, err := ledger.Digest(entry)
	if err != nil {
		return ledger.AppendResult{}, err
	}
	if f.digests == nil {
		f.digests = map[string]string{}
		for _, existing := range f.entries {
			if existingDigest, digestErr := ledger.Digest(existing); digestErr == nil {
				f.digests[existing.ID] = existingDigest
			}
		}
	}
	for _, existing := range f.entries {
		if existing.ID == entry.ID {
			if f.digests[entry.ID] != digest {
				return ledger.AppendResult{}, ledger.ErrConflict
			}
			return ledger.AppendResult{Duplicate: true}, nil
		}
	}
	f.entries = append(f.entries, entry)
	f.digests[entry.ID] = digest
	return ledger.AppendResult{}, nil
}

func (f *recordingDecisions) ids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.entries))
	for _, e := range f.entries {
		out = append(out, e.ID)
	}
	return out
}

type orderedRecorder struct {
	fakeRecorder
	order *[]string
}

func (f *orderedRecorder) Record(ctx context.Context, id string) (bool, error) {
	*f.order = append(*f.order, "record-delivery")
	return f.fakeRecorder.Record(ctx, id)
}

func (f *orderedRecorder) RecordIntake(ctx context.Context, intake delivery.Intake) (bool, error) {
	*f.order = append(*f.order, "record-delivery")
	return f.fakeRecorder.RecordIntake(ctx, intake)
}

func TestClaimAcquiredBeforeDeliveryAndDuplicateDeliveryRecordsOneDecision(t *testing.T) {
	var order []string
	claims := &scriptedClaims{order: &order}
	decisions := &recordingDecisions{}
	creator := &fakeCreator{}
	recorder := &orderedRecorder{order: &order}
	acts := &Activities{
		Creator: creator, Deliveries: recorder,
		Boards: boardFor(&fakeBoard{}), Claims: claims, Decisions: decisions,
	}
	events := []CardEvent{event("d1", "development"), event("d1", "development")}
	if err := run(t, testInput(), events, acts); err != nil {
		t.Fatalf("CardWorkflow() unexpected error: %v", err)
	}
	if len(order) < 2 || order[0] != "acquire" || order[1] != "record-delivery" {
		t.Fatalf("side-effect order = %v, want acquire before delivery", order)
	}
	count := 0
	for _, id := range decisions.ids() {
		if strings.HasPrefix(id, "intake:") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("intake decisions = %v, want one", decisions.ids())
	}
}

func TestHeldClaimLeavesEventPendingUntilRetryAcquires(t *testing.T) {
	var order []string
	claims := &scriptedClaims{order: &order, held: 1}
	creator := &fakeCreator{}
	recorder := &fakeRecorder{}
	acts := &Activities{
		Creator: creator, Deliveries: recorder,
		Boards: boardFor(&fakeBoard{}), Claims: claims,
	}
	// The held attempt retries on a one-second workflow timer, then applies.
	runQueryCardUntil(t, testInput(), []CardEvent{event("d1", "development")}, acts, 5*time.Second, 8*time.Second)
	if claims.acquires < 2 {
		t.Fatalf("acquire calls = %d, want a retry after the held attempt", claims.acquires)
	}
	if recorder.count() != 1 || creator.count() != 1 {
		t.Fatalf("delivery calls = %d, run creates = %d, want one of each after acquiring", recorder.count(), creator.count())
	}
}

func TestClaimRenewedWhileStageRunLiveAndReleasedOnCancellation(t *testing.T) {
	claims := &scriptedClaims{}
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
		Boards: boardFor(&fakeBoard{}), Claims: claims,
	}
	in := testInput()
	in.State = &CardState{
		Card:       in.Card,
		ClaimID:    in.Card.Key(),
		ClaimPatch: 1,
		Stage:      "development",
		Lease: &ClaimLease{
			ClaimID: in.Card.Key(), FencingToken: 7,
			ExpiresAt: time.Now().Add(10 * time.Second),
		},
	}
	// No events: the card is live in an agent stage. The renewal timer should
	// fire before the scheduled cancellation and the cancellation should
	// release the held claim.
	runQueryCardUntil(t, in, nil, acts, 5*time.Second, 25*time.Second)
	if claims.renews == 0 {
		t.Fatal("claim was not renewed while the stage was live")
	}
	if claims.releases == 0 {
		t.Fatal("claim was not released on cancellation")
	}
}

func TestClaimReleasedAtRestOnNoneColumn(t *testing.T) {
	claims := &scriptedClaims{}
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
		Boards: boardFor(&fakeBoard{}), Claims: claims,
	}
	state := runQueryCard(t, testInput(), []CardEvent{event("d1", "done")}, acts)
	if claims.releases == 0 {
		t.Fatalf("released claims = %d, want release at rest; stage=%q", claims.releases, state.Stage)
	}
}

func TestStaleTokenRefusesBoardWriteAndRunCreate(t *testing.T) {
	claims := &scriptedClaims{stale: true}
	board := &fakeBoard{}
	creator := &fakeCreator{}
	acts := &Activities{Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(board), Claims: claims}
	in := testInput()
	if err := acts.CommentNoStage(context.Background(), UnconfiguredStageRequest{
		Card: in.Card, Column: "nowhere", ClaimID: in.Card.Key(), FencingToken: 7,
	}); err == nil {
		t.Fatal("CommentNoStage with stale token succeeded")
	}
	if board.count() != 0 {
		t.Fatalf("board comments = %d, want none after stale fence", board.count())
	}
	if _, err := acts.StartRun(context.Background(), StartRunRequest{
		Card: in.Card, Stage: "development", Role: "writer", Agent: "coder",
		ClaimID: in.Card.Key(), CardKey: in.Card.Key(), FencingToken: 7,
	}); err == nil {
		t.Fatal("StartRun with stale token succeeded")
	}
	if creator.count() != 0 {
		t.Fatalf("run creates = %d, want none after stale fence", creator.count())
	}
}

func TestChildStartRunVerifiesParentClaim(t *testing.T) {
	claims := &scriptedClaims{}
	creator := &fakeCreator{}
	acts := &Activities{Creator: creator, Claims: claims}
	parent := CardRef{Workspace: "ws", Project: "7", Item: "PVTI_parent"}
	child := CardRef{Workspace: "ws", Project: "7", Item: "PVTI_child"}
	if _, err := acts.StartRun(context.Background(), StartRunRequest{
		Card: child, Stage: "Todo", Role: "writer", Agent: "coder",
		ClaimID: parent.Key(), CardKey: parent.Key(), FencingToken: 7,
		Parent: parent.Key(), TaskKey: "impl",
	}); err != nil {
		t.Fatalf("StartRun for a child card under the parent claim: %v", err)
	}
	if len(claims.verifyReqs) != 1 {
		t.Fatalf("verify calls = %d, want 1", len(claims.verifyReqs))
	}
	req := claims.verifyReqs[0]
	if req.CardKey != parent.Key() || req.ClaimID != parent.Key() {
		t.Fatalf("verify request = %+v, want the parent card key and claim id", req)
	}
	if req.Holder == nil || req.Holder.Kind != "card" || req.Holder.ID != parent.Key() {
		t.Fatalf("verify holder = %+v, want the parent card holder", req.Holder)
	}
	if creator.count() != 1 {
		t.Fatalf("run creates = %d, want 1", creator.count())
	}
}

func TestLinkIssueRecordedOnFirstClaimFromContentNode(t *testing.T) {
	claims := &scriptedClaims{}
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
		Boards: boardFor(&fakeBoard{}), Claims: claims,
	}
	ev := event("d1", "done")
	ev.ContentNodeID = "I_kwDOtest"
	if err := run(t, testInput(), []CardEvent{ev}, acts); err != nil {
		t.Fatalf("CardWorkflow() unexpected error: %v", err)
	}
	if len(claims.issueLinks) != 1 || claims.issueLinks[0] != "I_kwDOtest" {
		t.Fatalf("issue links = %v, want the content node mapped", claims.issueLinks)
	}
}

func TestDecisionActivityRefusesStaleToken(t *testing.T) {
	claims := &scriptedClaims{stale: true}
	decisions := &recordingDecisions{}
	acts := &Activities{Claims: claims, Decisions: decisions}
	err := acts.RecordCardDecision(context.Background(), RecordDecisionRequest{
		ID: "x", Kind: "gate_refused", Card: CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"},
		CardKey: "card-ws-7-PVTI_1", FencingToken: 7,
	})
	if err == nil {
		t.Fatal("RecordCardDecision with stale token succeeded")
	}
	if len(decisions.entries) != 0 {
		t.Fatalf("decisions written = %d, want none", len(decisions.entries))
	}
}

func TestCarryKeepsLeaseAndClaimPatch(t *testing.T) {
	in := leaderInput()
	state := newState(in)
	state.ClaimPatch = 1
	state.Lease = &ClaimLease{ClaimID: state.ClaimID, FencingToken: 9, ExpiresAt: time.Now().UTC().Add(time.Minute)}
	next := carryInput(in, state)
	if next.State == nil || next.State.ClaimPatch != 1 || next.State.Lease == nil || next.State.Lease.FencingToken != 9 {
		t.Fatalf("carried state = %+v, want lease and claim patch forward", next.State)
	}
}

// A gate approval whose destination is a stage this attempt already ran is
// both an approval and a rework. Both decisions have to land: one deterministic
// id per decision kind, never one id shared by different entries.
func TestGateApprovalFollowedByReworkRecordsBothDecisions(t *testing.T) {
	claims := &scriptedClaims{}
	decisions := &recordingDecisions{}
	card := newGateBoard()
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
		Boards: boardFor(card), Claims: claims, Decisions: decisions,
	}
	in := gateInput()
	events := []CardEvent{
		gateEvent("d1", "intake", "development", "pm", "User"),
		gateEvent("d2", "development", "review", "pm", "User"),
		gateEvent("d3", "review", "development", "alice", "User"),
	}
	state := runQueryCard(t, in, events, acts)
	if state.Attempt != 2 {
		t.Fatalf("attempt = %d, want the approved rework at attempt 2", state.Attempt)
	}
	if len(state.Approvals) != 1 || state.Approvals[0].By != "alice" {
		t.Fatalf("approvals = %+v, want alice's approval", state.Approvals)
	}
	if len(state.Reworks) != 1 || state.Reworks[0].From != "review" || state.Reworks[0].To != "development" {
		t.Fatalf("reworks = %+v, want the approved rework into development", state.Reworks)
	}
	kinds := map[string]int{}
	for _, kind := range decisions.kinds() {
		kinds[kind]++
	}
	if kinds["approval_recorded"] != 1 || kinds["rework_recorded"] != 1 {
		t.Fatalf("decision kinds = %v, want one approval_recorded and one rework_recorded", kinds)
	}
}

func (f *recordingDecisions) kinds() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.entries))
	for _, e := range f.entries {
		out = append(out, e.Kind)
	}
	return out
}

// Moving a card to a human gate while the stage run it started is still live
// must keep the lease: the run's later fenced handoff has to find a live token.
func TestMovingCardToGateKeepsClaimWhileStageRunLive(t *testing.T) {
	in := gateInput()
	state := newState(in)
	state.Stage = "development"
	state.Attempt = 1
	state.Runs = map[string]string{"development": "run-live"}
	state.Lease = &ClaimLease{
		ClaimID: state.ClaimID, FencingToken: 7,
		ExpiresAt: time.Now().UTC().Add(10 * time.Second),
	}
	in.State = &state
	claims := &scriptedClaims{}
	projection := &fakeRuns{}
	projection.set("run-live", runs.StatusRunning)
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
		Boards: boardFor(newGateBoard()), Claims: claims, Runs: projection,
	}
	releasesAtQuery := -1
	got := runQueryCardUntil(t, in, []CardEvent{
		gateEvent("d1", "development", "review", "pm", "User"),
	}, acts, 2*time.Second, 3*time.Second, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			releasesAtQuery = claims.releaseCount()
		}, 2500*time.Millisecond)
	})
	if got.Gate == nil || got.Gate.Column != "review" {
		t.Fatalf("gate = %+v, want the card parked at review", got.Gate)
	}
	if releasesAtQuery != 0 {
		t.Fatalf("releases before cancellation = %d, want 0 while the stage run is live", releasesAtQuery)
	}
}

// A pull-request follow-up is not recorded in state.Runs, but it still holds
// the card's claim fence. A card parked at a gate must keep the lease while a
// follow-up run is live so its link update and stop record find a live token.
func TestFollowUpRunKeepsClaimWhileParkedAtGate(t *testing.T) {
	in := gateInput()
	state := newState(in)
	state.Stage = "development"
	state.Attempt = 1
	state.PRFixes = []PRFixRecord{{
		Number: 1, Key: "repo#7#aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Outcome: "started", RunID: "run-followup-live",
	}}
	state.Lease = &ClaimLease{
		ClaimID: state.ClaimID, FencingToken: 7,
		ExpiresAt: time.Now().UTC().Add(10 * time.Second),
	}
	in.State = &state
	claims := &scriptedClaims{}
	projection := &fakeRuns{}
	projection.set("run-followup-live", runs.StatusRunning)
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
		Boards: boardFor(newGateBoard()), Claims: claims, Runs: projection,
	}
	releasesAtQuery := -1
	got := runQueryCardUntil(t, in, []CardEvent{
		gateEvent("d1", "development", "review", "pm", "User"),
	}, acts, 2*time.Second, 3*time.Second, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			releasesAtQuery = claims.releaseCount()
		}, 2500*time.Millisecond)
	})
	if got.Gate == nil || got.Gate.Column != "review" {
		t.Fatalf("gate = %+v, want the card parked at review", got.Gate)
	}
	if releasesAtQuery != 0 {
		t.Fatalf("releases before cancellation = %d, want 0 while a follow-up run is live", releasesAtQuery)
	}
}

// A card parked at a gate with a live child holds its lease until the child
// ends. Parking is not proof that no work is left.
func TestLiveChildKeepsClaimWhileParkedAtGate(t *testing.T) {
	in := gateInput()
	state := newState(in)
	state.Stage = "review"
	state.Attempt = 1
	state.Gate = &GateState{Column: "review", Attempt: 1, Since: time.Now().UTC()}
	state.Plan = &leaderturn.Plan{Version: 1, Tasks: []leaderturn.Task{{Key: "child-1", Title: "Work"}}}
	state.Children = []ChildRecord{{
		Key: "child-1", Status: ChildRunning, RunID: "run-child",
		ReservedUSD: 0.1, ReservedAt: time.Now().UTC(),
	}}
	state.Lease = &ClaimLease{
		ClaimID: state.ClaimID, FencingToken: 7,
		ExpiresAt: time.Now().UTC().Add(10 * time.Second),
	}
	in.State = &state
	claims := &scriptedClaims{}
	projection := &fakeRuns{}
	projection.set("run-child", runs.StatusRunning)
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
		Boards: boardFor(newGateBoard()), Claims: claims, Runs: projection,
	}
	releasesAtQuery := -1
	got := runQueryCardUntil(t, in, []CardEvent{
		gateEvent("d1", "review", "review", "pm", "User"),
	}, acts, 2*time.Second, 3*time.Second, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			releasesAtQuery = claims.releaseCount()
		}, 2500*time.Millisecond)
	})
	if got.Gate == nil || len(got.Children) != 1 || got.Children[0].Released {
		t.Fatalf("state = gate %+v children %+v, want the live child still held", got.Gate, got.Children)
	}
	if releasesAtQuery != 0 {
		t.Fatalf("releases before cancellation = %d, want 0 while a child is live", releasesAtQuery)
	}
}

// A claim-patched card without a lease must never degrade to token zero:
// zero tells every activity to skip its fence check, so a missing lease uses
// a token the claim store refuses instead.
func TestClaimFencedWithNonZeroSentinelWhenLeaseMissing(t *testing.T) {
	in := testInput()
	state := &CardState{Card: in.Card, ClaimID: in.Card.Key(), ClaimPatch: 1}
	claimID, token := claimFence(state)
	if claimID != in.Card.Key() || token == 0 {
		t.Fatalf("claimFence() = %q, %d, want the card claim and a non-zero sentinel", claimID, token)
	}
	decisions := &recordingDecisions{}
	acts := &Activities{Claims: &scriptedClaims{}, Decisions: decisions}
	err := acts.RecordCardDecision(context.Background(), RecordDecisionRequest{
		ID: "gate_refused:test", Kind: "gate_refused", Card: in.Card,
		CardKey: in.Card.Key(), FencingToken: token,
	})
	if err == nil || !strings.Contains(err.Error(), "ClaimStale") {
		t.Fatalf("RecordCardDecision with sentinel token error = %v, want ClaimStale", err)
	}
	if len(decisions.entries) != 0 {
		t.Fatalf("decisions written = %d, want none without a lease", len(decisions.entries))
	}
}

// Once a follow-up run is terminal the card settles its pr_fixes record and
// releases the lease it held for the fenced stop/link update.
func TestFollowUpSettlementReleasesClaimAndRecordsOutcome(t *testing.T) {
	cases := []struct {
		name        string
		status      runs.Status
		pr          *runs.PullRequest
		wantOutcome string
		wantReason  string
	}{
		{name: "succeeded with pull request", status: runs.StatusSucceeded, pr: &runs.PullRequest{URL: "https://github.com/o/r/pull/7", Number: 7}, wantOutcome: "succeeded"},
		{name: "succeeded no change", status: runs.StatusSucceeded, wantOutcome: "stopped", wantReason: "no_change"},
		{name: "canceled", status: runs.StatusCanceled, wantOutcome: "stopped", wantReason: "canceled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := gateInput()
			state := newState(in)
			state.ClaimPatch = 1
			state.Stage = "development"
			state.Attempt = 1
			state.PRFixes = []PRFixRecord{{
				Number: 1, Key: "repo#7#aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Outcome: "started", RunID: "run-followup-terminal",
			}}
			state.Lease = &ClaimLease{
				ClaimID: state.ClaimID, FencingToken: 7,
				ExpiresAt: time.Now().UTC().Add(10 * time.Second),
			}
			in.State = &state
			claims := &scriptedClaims{}
			projection := &fakeRuns{}
			projection.mu.Lock()
			projection.statuses = map[string]runs.Run{
				"run-followup-terminal": {ID: "run-followup-terminal", Status: tc.status, PullRequest: tc.pr},
			}
			projection.mu.Unlock()
			acts := &Activities{
				Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
				Boards: boardFor(newGateBoard()), Claims: claims, Runs: projection,
			}
			got := runQueryCard(t, in, []CardEvent{
				gateEvent("d1", "development", "review", "pm", "User"),
			}, acts)
			if len(got.PRFixes) != 1 || got.PRFixes[0].Outcome != tc.wantOutcome || got.PRFixes[0].Reason != tc.wantReason {
				t.Fatalf("PRFixes = %+v, want outcome %q reason %q", got.PRFixes, tc.wantOutcome, tc.wantReason)
			}
			if claims.releaseCount() == 0 {
				t.Fatal("claim lease was not released after the follow-up settled")
			}
			if got.Lease != nil {
				t.Fatalf("state lease = %+v, want released", got.Lease)
			}
		})
	}
}
