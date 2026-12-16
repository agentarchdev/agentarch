package workflow

import (
	"context"
	"testing"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/ledger"
)

type workflowCardClaims struct {
	verifyErr error
	order     *[]string
	links     []cardclaim.PullRequestLink
	verifies  []cardclaim.VerifyRequest
}

func (f *workflowCardClaims) note(s string) {
	if f.order != nil {
		*f.order = append(*f.order, s)
	}
}
func (f *workflowCardClaims) Acquire(context.Context, cardclaim.AcquireRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, nil
}
func (f *workflowCardClaims) Renew(context.Context, cardclaim.RenewRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, nil
}
func (f *workflowCardClaims) Release(context.Context, cardclaim.ReleaseRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, nil
}
func (f *workflowCardClaims) Verify(_ context.Context, req cardclaim.VerifyRequest) (cardclaim.Claim, error) {
	f.verifies = append(f.verifies, req)
	f.note("verify")
	if f.verifyErr != nil {
		return cardclaim.Claim{}, f.verifyErr
	}
	return cardclaim.Claim{CardKey: req.CardKey, ClaimID: req.ClaimID, FencingToken: req.FencingToken, State: cardclaim.StateActive}, nil
}
func (f *workflowCardClaims) LinkRun(context.Context, cardclaim.RunLink, int) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, nil
}
func (f *workflowCardClaims) EndRun(context.Context, string) error { return nil }
func (f *workflowCardClaims) LinkPullRequest(_ context.Context, req cardclaim.PullRequestLink) error {
	f.links = append(f.links, req)
	f.note("link")
	return nil
}
func (f *workflowCardClaims) LiveRuns(context.Context, string) (int, error) { return 0, nil }
func (f *workflowCardClaims) LinkIssue(context.Context, cardclaim.IssueLink) error {
	return nil
}
func (f *workflowCardClaims) LookupIssue(context.Context, string) (cardclaim.IssueLink, bool, error) {
	return cardclaim.IssueLink{}, false, nil
}

type workflowDecisions struct {
	entries []ledger.Entry
	err     error
	calls   int
}

func (f *workflowDecisions) Append(_ context.Context, entry ledger.Entry) (ledger.AppendResult, error) {
	f.calls++
	if f.err != nil {
		return ledger.AppendResult{}, f.err
	}
	f.entries = append(f.entries, entry)
	return ledger.AppendResult{}, nil
}

func TestLinkPullRequestVerifiesBeforeInsertAndCarriesHeadCommit(t *testing.T) {
	var order []string
	claims := &workflowCardClaims{order: &order}
	acts := &Activities{CardClaims: claims}
	err := acts.LinkPullRequest(context.Background(), LinkPullRequestRequest{
		RunID: "run-1", CardKey: "card-ws-1-7-PVTI_1", ClaimID: "card-ws-1-7-PVTI_1",
		FencingToken: 5, Repo: "agentarchdev/agentarch", Number: 42,
		URL:           "https://github.com/agentarchdev/agentarch/pull/42",
		HeadCommit:    "abcdef0123456789abcdef0123456789abcdef01",
		Branch:        "agentarch/run-run-1",
		OriginalRunID: "run-1",
		FollowUp:      true,
	})
	if err != nil {
		t.Fatalf("LinkPullRequest() unexpected error: %v", err)
	}
	if len(order) < 2 || order[0] != "verify" || order[1] != "link" {
		t.Fatalf("order = %v, want verify before insert", order)
	}
	if len(claims.links) != 1 || claims.links[0].HeadCommit != "abcdef0123456789abcdef0123456789abcdef01" ||
		claims.links[0].Branch != "agentarch/run-run-1" || claims.links[0].OriginalRunID != "run-1" ||
		!claims.links[0].FollowUp {
		t.Fatalf("links = %+v, want head commit, branch, original run and follow-up carried", claims.links)
	}
}

func TestLinkPullRequestStaleTokenRefusesInsert(t *testing.T) {
	claims := &workflowCardClaims{verifyErr: cardclaim.ErrStale}
	acts := &Activities{CardClaims: claims}
	err := acts.LinkPullRequest(context.Background(), LinkPullRequestRequest{
		RunID: "run-1", CardKey: "card-ws-1-7-PVTI_1", ClaimID: "card-ws-1-7-PVTI_1",
		FencingToken: 4, Repo: "agentarchdev/agentarch", Number: 42,
		URL: "https://github.com/agentarchdev/agentarch/pull/42",
	})
	if err == nil {
		t.Fatal("LinkPullRequest with stale token succeeded")
	}
	if len(claims.links) != 0 {
		t.Fatalf("links = %+v, want no insert after stale fence", claims.links)
	}
}

func TestRecordDecisionVerifiesFenceBeforeAppend(t *testing.T) {
	claims := &workflowCardClaims{verifyErr: cardclaim.ErrStale}
	decisions := &workflowDecisions{}
	acts := &Activities{CardClaims: claims, Decisions: decisions}
	err := acts.RecordDecision(context.Background(), RecordDecisionRequest{
		ID: "run:run-1:finished", Kind: "run_finished",
		CardKey: "card-ws-1-7-PVTI_1", ClaimID: "card-ws-1-7-PVTI_1", FencingToken: 4,
		RunID: "run-1",
	})
	if err == nil {
		t.Fatal("RecordDecision with stale token succeeded")
	}
	if len(decisions.entries) != 0 {
		t.Fatalf("decisions = %+v, want none after stale fence", decisions.entries)
	}
}
