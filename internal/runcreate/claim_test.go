package runcreate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/cardref"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type fakeClaims struct {
	acquireErr   error
	acquireToken int64
	verifyErr    error
	linkRunErr   error
	acquires     []cardclaim.AcquireRequest
	verifies     []cardclaim.VerifyRequest
	links        []cardclaim.RunLink
	releases     []cardclaim.ReleaseRequest
	endRuns      []string
}

func (f *fakeClaims) Acquire(_ context.Context, req cardclaim.AcquireRequest) (cardclaim.Claim, error) {
	f.acquires = append(f.acquires, req)
	if f.acquireErr != nil {
		return cardclaim.Claim{}, f.acquireErr
	}
	token := f.acquireToken
	if token == 0 {
		token = 3
	}
	return cardclaim.Claim{
		CardKey: req.Card.Key(), ClaimID: req.ClaimID, Holder: req.Holder,
		FencingToken: token, State: cardclaim.StateActive,
	}, nil
}

func (f *fakeClaims) Verify(_ context.Context, req cardclaim.VerifyRequest) (cardclaim.Claim, error) {
	f.verifies = append(f.verifies, req)
	if f.verifyErr != nil {
		return cardclaim.Claim{}, f.verifyErr
	}
	return cardclaim.Claim{CardKey: req.CardKey, ClaimID: req.ClaimID, FencingToken: req.FencingToken, State: cardclaim.StateActive}, nil
}

func (f *fakeClaims) LinkRun(_ context.Context, req cardclaim.RunLink, _ int) (cardclaim.Claim, error) {
	f.links = append(f.links, req)
	if f.linkRunErr != nil {
		return cardclaim.Claim{}, f.linkRunErr
	}
	return cardclaim.Claim{CardKey: req.CardKey, ClaimID: req.ClaimID, FencingToken: req.FencingToken}, nil
}

func (f *fakeClaims) Release(_ context.Context, req cardclaim.ReleaseRequest) (cardclaim.Claim, error) {
	f.releases = append(f.releases, req)
	return cardclaim.Claim{CardKey: req.CardKey, ClaimID: req.ClaimID}, nil
}

func (f *fakeClaims) EndRun(_ context.Context, runID string) error {
	f.endRuns = append(f.endRuns, runID)
	return nil
}

func (f *fakeClaims) Renew(context.Context, cardclaim.RenewRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{State: cardclaim.StateActive}, nil
}

func (f *fakeClaims) LinkPullRequest(context.Context, cardclaim.PullRequestLink) error { return nil }
func (f *fakeClaims) LiveRuns(context.Context, string) (int, error)                    { return 0, nil }
func (f *fakeClaims) LinkIssue(context.Context, cardclaim.IssueLink) error             { return nil }
func (f *fakeClaims) LookupIssue(context.Context, string) (cardclaim.IssueLink, bool, error) {
	return cardclaim.IssueLink{}, false, nil
}

type fakeDecisions struct {
	entries []ledger.Entry
	err     error
	calls   int
}

func (f *fakeDecisions) Append(_ context.Context, entry ledger.Entry) (ledger.AppendResult, error) {
	f.calls++
	if f.err != nil {
		return ledger.AppendResult{}, f.err
	}
	for _, existing := range f.entries {
		if existing.ID == entry.ID {
			return ledger.AppendResult{Duplicate: true}, nil
		}
	}
	f.entries = append(f.entries, entry)
	return ledger.AppendResult{}, nil
}

func externalRef() *runs.ExternalRef {
	return &runs.ExternalRef{Provider: "github", Board: "7", Item: "PVTI_1"}
}

func externalSnapshot() factory.Snapshot {
	snapshot := testSnapshot(factory.KindShell)
	snapshot.Settings.Board = &factory.BoardSettings{Provider: "github", ProjectNumber: "7"}
	return snapshot
}

func TestDirectAPIRunAcquiresCardClaimAsRunHolder(t *testing.T) {
	store := runs.NewMemoryStore()
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	claims := &fakeClaims{}
	decisions := &fakeDecisions{}
	svc := newService(store, keys, starter, externalSnapshot())
	svc.deps.Claims = claims
	svc.deps.Decisions = decisions
	svc.deps.Repositories = map[string][]string{"ws": {"agentarchdev/agentarch"}}

	req := Request{WorkspaceID: "ws", Agent: "coder", ExternalRef: externalRef()}
	result, err := svc.Create(context.Background(), req, "k-direct", "h-direct")
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	if len(claims.acquires) != 1 {
		t.Fatalf("acquire calls = %d, want one", len(claims.acquires))
	}
	acq := claims.acquires[0]
	wantKey := cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_1"}.Key()
	if acq.Card.Key() != wantKey || acq.ClaimID != wantKey {
		t.Fatalf("acquire card/claim = %q/%q, want %q", acq.Card.Key(), acq.ClaimID, wantKey)
	}
	if acq.Holder.Kind != "run" || acq.Holder.ID != result.Creation.Run.ID {
		t.Fatalf("acquire holder = %+v, want run:%s", acq.Holder, result.Creation.Run.ID)
	}
	if result.Creation.Run.ClaimID != wantKey {
		t.Fatalf("created run claim_id = %q, want %q", result.Creation.Run.ClaimID, wantKey)
	}
	if len(claims.links) != 1 || claims.links[0].FencingToken != 3 ||
		claims.links[0].RunID != result.Creation.Run.ID || claims.links[0].ClaimID != wantKey {
		t.Fatalf("link run = %+v, want token 3 and claim %q for the created run", claims.links, wantKey)
	}
	if got := starter.starts; len(got) != 1 || got[0].CardKey != wantKey ||
		got[0].FencingToken != 3 || got[0].Run.ClaimID != wantKey {
		t.Fatalf("start request = %+v, want claim %q and card fence token 3", got, wantKey)
	}

	// Retrying the same idempotency key replays and does not append a second
	// decision or start a second workflow.
	before := len(decisions.entries)
	replayed, err := svc.Create(context.Background(), req, "k-direct", "h-direct")
	if err != nil {
		t.Fatalf("Create() replay unexpected error: %v", err)
	}
	if replayed.Outcome != "replayed" {
		t.Fatalf("replay outcome = %q", replayed.Outcome)
	}
	if len(decisions.entries) != before {
		t.Fatalf("decisions after replay = %d, want %d", len(decisions.entries), before)
	}
	if len(starter.starts) != 1 {
		t.Fatalf("workflow starts after replay = %d, want one", len(starter.starts))
	}
	for _, entry := range decisions.entries {
		if entry.Kind == "run_started" {
			return
		}
	}
	t.Fatalf("decisions = %+v, want run_started", decisions.entries)
}

func TestDirectAPIRunHeldCardRefusedWithHolderAndNoSideEffects(t *testing.T) {
	store := newFaultStore()
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	claims := &fakeClaims{acquireErr: cardclaim.HeldError{Claim: cardclaim.Claim{
		CardKey: cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_1"}.Key(),
		Holder:  cardclaim.Holder{Kind: "run", ID: "other-run"},
		State:   cardclaim.StateActive,
	}}}
	svc := newService(store, keys, starter, externalSnapshot())
	svc.deps.Claims = claims

	_, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", ExternalRef: externalRef(),
	}, "k-held", "h-held")
	var failure *Failure
	if !errors.As(err, &failure) || failure.Status != 409 || failure.Outcome != "card_claimed" {
		t.Fatalf("Create() error = %v, want 409 card_claimed", err)
	}
	if !strings.Contains(failure.Problem, "run:other-run") {
		t.Fatalf("problem = %q, want holder named", failure.Problem)
	}
	if keys.generated != 0 {
		t.Fatalf("keys minted = %d, want none", keys.generated)
	}
	if len(starter.starts) != 0 {
		t.Fatalf("workflow starts = %d, want none", len(starter.starts))
	}
	all, _ := store.All(context.Background())
	if len(all) != 0 {
		t.Fatalf("stored runs = %d, want none", len(all))
	}
}

func TestCardStartedRunWithStaleTokenRefusedBeforeCreate(t *testing.T) {
	store := newFaultStore()
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	claims := &fakeClaims{verifyErr: cardclaim.ErrStale}
	svc := newService(store, keys, starter, externalSnapshot())
	svc.deps.Claims = claims
	cardKey := cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_1"}.Key()

	_, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", Stage: "development", Role: "writer",
		CardKey: cardKey, ClaimID: cardKey, FencingToken: 4, ExternalRef: externalRef(),
	}, "k-stale", "h-stale")
	var failure *Failure
	if !errors.As(err, &failure) || failure.Status != 409 || failure.Outcome != "card_claim_stale" {
		t.Fatalf("Create() error = %v, want 409 card_claim_stale", err)
	}
	if len(claims.verifies) != 1 {
		t.Fatalf("verify calls = %d, want one", len(claims.verifies))
	}
	if keys.generated != 0 {
		t.Fatalf("keys minted = %d, want none", keys.generated)
	}
	if len(starter.starts) != 0 {
		t.Fatalf("workflow starts = %d, want none", len(starter.starts))
	}
	all, _ := store.All(context.Background())
	if len(all) != 0 {
		t.Fatalf("stored runs = %d, want none", len(all))
	}
}

func TestCardConcurrencyLimitRefusedAndCleanedUp(t *testing.T) {
	store := newFaultStore()
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	claims := &fakeClaims{linkRunErr: cardclaim.ErrConcurrency}
	svc := newService(store, keys, starter, externalSnapshot())
	svc.deps.Claims = claims
	cardKey := cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_1"}.Key()

	_, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", Stage: "development", Role: "writer",
		CardKey: cardKey, ClaimID: cardKey, FencingToken: 4, ExternalRef: externalRef(),
	}, "k-limit", "h-limit")
	var failure *Failure
	if !errors.As(err, &failure) || failure.Status != 409 || failure.Outcome != "card_concurrency_limit" {
		t.Fatalf("Create() error = %v, want 409 card_concurrency_limit", err)
	}
	if store.discarded != 1 {
		t.Fatalf("discarded = %d, want the failed run cleaned up", store.discarded)
	}
	if len(starter.starts) != 0 {
		t.Fatalf("workflow starts = %d, want none", len(starter.starts))
	}
}

// A create whose ledger append fails must fail and clean up the stored run
// instead of returning a created run with no durable start decision.
func TestCreatePropagatesLedgerFailureAndCleansUp(t *testing.T) {
	store := runs.NewMemoryStore()
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	claims := &fakeClaims{}
	decisions := &fakeDecisions{err: errors.New("ledger unavailable")}
	svc := newService(store, keys, starter, externalSnapshot())
	svc.deps.Claims = claims
	svc.deps.Decisions = decisions
	svc.deps.Repositories = map[string][]string{"ws": {"agentarchdev/agentarch"}}

	_, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", ExternalRef: externalRef(),
	}, "k-ledger-fail", "h-ledger-fail")
	var failure *Failure
	if !errors.As(err, &failure) || failure.Status != 500 || failure.Outcome != "start_failed" {
		t.Fatalf("Create() error = %v, want 500 start_failed", err)
	}
	if decisions.calls == 0 {
		t.Fatal("ledger append was never attempted")
	}
	if len(starter.starts) != 0 {
		t.Fatalf("workflow starts = %+v, want none after a failed start decision", starter.starts)
	}
	if keys.deleted == 0 {
		t.Fatal("minted key was not revoked after the failed start")
	}
	all, err := store.All(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Fatalf("stored runs = %+v, want the failed run cleaned up", all)
	}
}

// A card concurrency refusal after the run was queued must discard the queued
// record and its idempotency outcome; there is no key to revoke.
func TestQueuedRunCardConcurrencyRefusalCleansUpQueuedRecord(t *testing.T) {
	store := newFaultStore()
	store.createErr = &runs.ConcurrencyLimitError{
		Scope: runs.ConcurrencyScopeWorkspace, Live: 1, Limit: 1, Kind: "shell",
	}
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	claims := &fakeClaims{linkRunErr: cardclaim.ErrConcurrency}
	svc := newService(store, keys, starter, externalSnapshot())
	svc.deps.Claims = claims
	cardKey := cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_1"}.Key()

	_, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", Stage: "development", Role: "writer",
		CardKey: cardKey, ClaimID: cardKey, FencingToken: 4, ExternalRef: externalRef(),
	}, "k-queue-card-limit", "h-queue-card-limit")
	var failure *Failure
	if !errors.As(err, &failure) || failure.Status != 409 || failure.Outcome != "card_concurrency_limit" {
		t.Fatalf("Create() error = %v, want 409 card_concurrency_limit", err)
	}
	if store.discarded != 1 {
		t.Fatalf("discarded = %d, want the queued run cleaned up", store.discarded)
	}
	if len(starter.starts) != 0 {
		t.Fatalf("workflow starts = %d, want none", len(starter.starts))
	}
	if _, found, err := store.Replay(context.Background(), "k-queue-card-limit", "h-queue-card-limit"); err != nil || found {
		t.Fatalf("Replay after queued cleanup found=%v err=%v, want no stored outcome", found, err)
	}
}
