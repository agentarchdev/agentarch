package handoff

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/boardconfig"
	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/ledger"
)

type verifyClaims struct {
	err      error
	verifies []cardclaim.VerifyRequest
}

func (f *verifyClaims) Acquire(context.Context, cardclaim.AcquireRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, nil
}
func (f *verifyClaims) Renew(context.Context, cardclaim.RenewRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, nil
}
func (f *verifyClaims) Release(context.Context, cardclaim.ReleaseRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, nil
}
func (f *verifyClaims) Verify(_ context.Context, req cardclaim.VerifyRequest) (cardclaim.Claim, error) {
	f.verifies = append(f.verifies, req)
	if f.err != nil {
		return cardclaim.Claim{}, f.err
	}
	return cardclaim.Claim{CardKey: req.CardKey, ClaimID: req.ClaimID, FencingToken: req.FencingToken, State: cardclaim.StateActive}, nil
}
func (f *verifyClaims) LinkRun(context.Context, cardclaim.RunLink, int) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, nil
}
func (f *verifyClaims) EndRun(context.Context, string) error                             { return nil }
func (f *verifyClaims) LinkPullRequest(context.Context, cardclaim.PullRequestLink) error { return nil }
func (f *verifyClaims) LiveRuns(context.Context, string) (int, error)                    { return 0, nil }
func (f *verifyClaims) LinkIssue(context.Context, cardclaim.IssueLink) error             { return nil }
func (f *verifyClaims) LookupIssue(context.Context, string) (cardclaim.IssueLink, bool, error) {
	return cardclaim.IssueLink{}, false, nil
}

type handoffDecisions struct {
	entries []ledger.Entry
	err     error
}

func (f *handoffDecisions) Append(_ context.Context, entry ledger.Entry) (ledger.AppendResult, error) {
	if f.err != nil {
		return ledger.AppendResult{}, f.err
	}
	f.entries = append(f.entries, entry)
	return ledger.AppendResult{}, nil
}

func boardItem(column string) board.Item {
	return board.Item{Column: column}
}

func wsCredentials() boardconfig.Credentials {
	return boardconfig.Credentials{Token: "static"}
}

func fencedRequest() Request {
	req := pinnedRequest()
	req.CardKey = "card-ws-1-7-PVTI_1"
	req.ClaimID = req.CardKey
	req.FencingToken = 7
	req.Coding = true
	req.OccurredAt = time.Date(2026, 12, 13, 15, 10, 0, 0, time.UTC)
	req.PullRequest = &PullRequest{
		URL:        "https://github.com/agentarchdev/agentarch/pull/42",
		Number:     42,
		HeadCommit: "abcdef0123456789abcdef0123456789abcdef01",
	}
	return req
}

func TestHandoffStaleClaimRefusesMoveCommentAndDecision(t *testing.T) {
	b := &fakeBoard{item: boardItem("In Progress")}
	claims := &verifyClaims{err: cardclaim.ErrStale}
	decisions := &handoffDecisions{}
	svc := &Service{
		Secrets: &fakeCredentials{creds: wsCredentials()},
		Tokens:  &fakeTokens{token: "tok"},
		NewBoard: func(boardconfig.Workspace, string) board.Board {
			return b
		},
		Claims: claims, Decisions: decisions,
	}
	_, err := svc.Handoff(context.Background(), fencedRequest())
	if err == nil {
		t.Fatal("Handoff with stale claim succeeded")
	}
	if !errors.Is(err, ErrPermanent) {
		t.Fatalf("error = %v, want permanent stale refusal", err)
	}
	if len(b.moves) != 0 || len(b.comments) != 0 {
		t.Fatalf("moves = %v comments = %v, want no side effects after stale fence", b.moves, b.comments)
	}
	if len(decisions.entries) != 0 {
		t.Fatalf("decisions = %+v, want none", decisions.entries)
	}
	if len(claims.verifies) == 0 {
		t.Fatal("claim was never verified")
	}
}

func TestHandoffRecordsDecisionWithPullRequestHeadCommit(t *testing.T) {
	b := &fakeBoard{item: boardItem("In Progress")}
	claims := &verifyClaims{}
	decisions := &handoffDecisions{}
	svc := &Service{
		Secrets: &fakeCredentials{creds: wsCredentials()},
		Tokens:  &fakeTokens{token: "tok"},
		NewBoard: func(boardconfig.Workspace, string) board.Board {
			return b
		},
		Claims: claims, Decisions: decisions,
	}
	if _, err := svc.Handoff(context.Background(), fencedRequest()); err != nil {
		t.Fatalf("Handoff() unexpected error: %v", err)
	}
	if len(decisions.entries) != 1 {
		t.Fatalf("decisions = %+v, want one handoff_recorded", decisions.entries)
	}
	entry := decisions.entries[0]
	if entry.Kind != "handoff_recorded" || entry.CardKey != "card-ws-1-7-PVTI_1" {
		t.Fatalf("entry = %+v, want handoff_recorded for the card", entry)
	}
	if entry.PullRequestRepo != "agentarchdev/agentarch" || entry.PullRequestNumber != 42 ||
		entry.PullRequestURL != "https://github.com/agentarchdev/agentarch/pull/42" {
		t.Fatalf("entry PR = %q #%d %q", entry.PullRequestRepo, entry.PullRequestNumber, entry.PullRequestURL)
	}
	if !entry.OccurredAt.Equal(time.Date(2026, 12, 13, 15, 10, 0, 0, time.UTC)) {
		t.Fatalf("occurred_at = %s, want the request's deterministic time", entry.OccurredAt)
	}
	outcome, _ := entry.Outcome.(map[string]any)
	if outcome["head_commit"] != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("outcome = %+v, want the head commit", entry.Outcome)
	}
}

// A handoff whose ledger append fails must not report success: the decision
// entry is part of the handoff, not an optional side note.
func TestHandoffPropagatesDecisionAppendFailure(t *testing.T) {
	b := &fakeBoard{item: boardItem("In Progress")}
	decisions := &handoffDecisions{err: errors.New("ledger unavailable")}
	svc := &Service{
		Secrets: &fakeCredentials{creds: wsCredentials()},
		Tokens:  &fakeTokens{token: "tok"},
		NewBoard: func(boardconfig.Workspace, string) board.Board {
			return b
		},
		Decisions: decisions,
	}
	_, err := svc.Handoff(context.Background(), fencedRequest())
	if err == nil || !strings.Contains(err.Error(), "record handoff decision") {
		t.Fatalf("Handoff() error = %v, want the decision append failure", err)
	}
	if len(b.comments) != 1 {
		t.Fatalf("comments = %v, want the board work that preceded the ledger write", b.comments)
	}
}
