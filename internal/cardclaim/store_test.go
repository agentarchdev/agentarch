package cardclaim_test

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/cardref"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

func testStore(t *testing.T) (*cardclaim.SQLStore, *ledger.Store) {
	t.Helper()
	db := pgtest.New(t)
	db.Migrate(t)
	decisions := ledger.New(db.Pool)
	return cardclaim.New(db.Pool, decisions), decisions
}

func TestAcquireConflictTakeoverRenewAndStale(t *testing.T) {
	store, decisions := testStore(t)
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	card := cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_1"}
	holderA := cardclaim.Holder{Kind: "card", ID: card.Key()}
	holderB := cardclaim.Holder{Kind: "card", ID: "other-workflow"}
	req := cardclaim.AcquireRequest{
		Card: card, ClaimID: card.Key(), Holder: holderA,
		Requester: cardclaim.Requester{Kind: "user", ID: "u-1", Login: "alice"},
		Lease:     10 * time.Minute, Now: now,
		IssueNodeID: "I_issue_1", IssueRepo: "o/r", IssueURL: "https://example.test/i/1",
	}
	first, err := store.Acquire(ctx, req)
	if err != nil {
		t.Fatalf("Acquire first: %v", err)
	}
	if first.FencingToken != 1 || first.State != cardclaim.StateActive || !first.Active(now) {
		t.Fatalf("first claim = %+v", first)
	}
	same, err := store.Acquire(ctx, req)
	if err != nil {
		t.Fatalf("Acquire same holder: %v", err)
	}
	if same.FencingToken != 1 {
		t.Fatalf("same holder token = %d, want 1", same.FencingToken)
	}

	conflict := req
	conflict.Holder = holderB
	_, err = store.Acquire(ctx, conflict)
	var held cardclaim.HeldError
	if !errors.As(err, &held) || !errors.Is(err, cardclaim.ErrHeld) {
		t.Fatalf("Acquire conflicting error = %v, want HeldError", err)
	}
	if held.Claim.Holder.Kind != holderA.Kind || held.Claim.Holder.ID != holderA.ID {
		t.Fatalf("held claim holder = %+v, want %+v", held.Claim.Holder, holderA)
	}

	if _, err := store.Renew(ctx, cardclaim.RenewRequest{
		CardKey: card.Key(), ClaimID: card.Key(), Holder: holderB,
		FencingToken: 1, Lease: 10 * time.Minute, Now: now.Add(time.Minute),
	}); !errors.Is(err, cardclaim.ErrStale) {
		t.Fatalf("Renew wrong holder error = %v, want ErrStale", err)
	}
	if _, err := store.Renew(ctx, cardclaim.RenewRequest{
		CardKey: card.Key(), ClaimID: card.Key(), Holder: holderA,
		FencingToken: 99, Lease: 10 * time.Minute, Now: now.Add(time.Minute),
	}); !errors.Is(err, cardclaim.ErrStale) {
		t.Fatalf("Renew wrong token error = %v, want ErrStale", err)
	}
	renewed, err := store.Renew(ctx, cardclaim.RenewRequest{
		CardKey: card.Key(), ClaimID: card.Key(), Holder: holderA,
		FencingToken: 1, Lease: 10 * time.Minute, Now: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("Renew valid: %v", err)
	}
	if !renewed.ExpiresAt.Equal(now.Add(11 * time.Minute)) {
		t.Fatalf("renewed expires = %s", renewed.ExpiresAt)
	}
	if _, err := store.Verify(ctx, cardclaim.VerifyRequest{CardKey: card.Key(), FencingToken: 1, Now: now.Add(2 * time.Minute)}); err != nil {
		t.Fatalf("Verify valid: %v", err)
	}
	if _, err := store.Verify(ctx, cardclaim.VerifyRequest{CardKey: card.Key(), FencingToken: 2, Now: now.Add(2 * time.Minute)}); !errors.Is(err, cardclaim.ErrStale) {
		t.Fatalf("Verify wrong token error = %v, want ErrStale", err)
	}

	released, err := store.Release(ctx, cardclaim.ReleaseRequest{
		CardKey: card.Key(), ClaimID: card.Key(), Holder: holderA,
		FencingToken: 1, Now: now.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("Release: %v", err)
	}
	if released.State != cardclaim.StateReleased || released.ReleasedAt == nil {
		t.Fatalf("released claim = %+v", released)
	}
	// Releasing the same holder/token is idempotent.
	again, err := store.Release(ctx, cardclaim.ReleaseRequest{
		CardKey: card.Key(), ClaimID: card.Key(), Holder: holderA,
		FencingToken: 1, Now: now.Add(3 * time.Minute),
	})
	if err != nil || again.State != cardclaim.StateReleased {
		t.Fatalf("second Release = %+v err=%v", again, err)
	}

	takeover, err := store.Acquire(ctx, cardclaim.AcquireRequest{
		Card: card, ClaimID: card.Key(), Holder: holderB,
		Lease: 10 * time.Minute, Now: now.Add(4 * time.Minute),
	})
	if err != nil {
		t.Fatalf("takeover Acquire: %v", err)
	}
	if takeover.FencingToken != 2 {
		t.Fatalf("takeover token = %d, want 2", takeover.FencingToken)
	}
	if _, err := store.Verify(ctx, cardclaim.VerifyRequest{CardKey: card.Key(), FencingToken: 1, Now: now.Add(5 * time.Minute)}); !errors.Is(err, cardclaim.ErrStale) {
		t.Fatalf("stale Verify error = %v, want ErrStale", err)
	}
	if _, err := store.Renew(ctx, cardclaim.RenewRequest{
		CardKey: card.Key(), Holder: holderA, FencingToken: 1,
		Lease: time.Minute, Now: now.Add(5 * time.Minute),
	}); !errors.Is(err, cardclaim.ErrStale) {
		t.Fatalf("stale Renew error = %v, want ErrStale", err)
	}

	// Expiry permits another takeover at a higher token.
	expired, err := store.Acquire(ctx, cardclaim.AcquireRequest{
		Card: card, ClaimID: card.Key(), Holder: cardclaim.Holder{Kind: "run", ID: "run-9"},
		Lease: time.Minute, Now: now.Add(20 * time.Minute),
	})
	if err != nil {
		t.Fatalf("expiry takeover: %v", err)
	}
	if expired.FencingToken != 3 {
		t.Fatalf("expiry takeover token = %d, want 3", expired.FencingToken)
	}
	if _, err := store.Verify(ctx, cardclaim.VerifyRequest{CardKey: card.Key(), FencingToken: 2, Now: now.Add(21 * time.Minute)}); !errors.Is(err, cardclaim.ErrStale) {
		t.Fatalf("expired Verify error = %v, want ErrStale", err)
	}

	link, found, err := store.LookupIssue(ctx, "I_issue_1")
	if err != nil || !found || link.CardKey != card.Key() || link.Repository != "o/r" {
		t.Fatalf("LookupIssue = %+v found=%v err=%v", link, found, err)
	}
	entries, _, err := decisions.List(ctx, ledger.Filter{CardKey: card.Key()})
	if err != nil {
		t.Fatalf("list decisions: %v", err)
	}
	kinds := map[string]int{}
	for _, entry := range entries {
		kinds[entry.Kind]++
	}
	if kinds["claim_acquired"] != 3 || kinds["claim_released"] != 1 {
		t.Fatalf("claim decisions = %+v entries=%+v", kinds, entries)
	}
}

func TestAcquireSameHolderRefreshLinksIssue(t *testing.T) {
	store, _ := testStore(t)
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	card := cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_refresh"}
	holder := cardclaim.Holder{Kind: "card", ID: card.Key()}
	first, err := store.Acquire(ctx, cardclaim.AcquireRequest{
		Card: card, ClaimID: card.Key(), Holder: holder,
		Lease: 10 * time.Minute, Now: now,
	})
	if err != nil {
		t.Fatalf("Acquire first: %v", err)
	}
	if _, found, err := store.LookupIssue(ctx, "I_issue_refresh"); err != nil || found {
		t.Fatalf("LookupIssue before refresh = found=%v err=%v", found, err)
	}
	same, err := store.Acquire(ctx, cardclaim.AcquireRequest{
		Card: card, ClaimID: card.Key(), Holder: holder,
		Lease: 10 * time.Minute, Now: now.Add(time.Minute),
		IssueNodeID: "I_issue_refresh", IssueRepo: "o/r",
		IssueURL: "https://example.test/i/refresh",
	})
	if err != nil {
		t.Fatalf("Acquire same holder refresh: %v", err)
	}
	if same.FencingToken != first.FencingToken {
		t.Fatalf("refresh token = %d, want %d", same.FencingToken, first.FencingToken)
	}
	link, found, err := store.LookupIssue(ctx, "I_issue_refresh")
	if err != nil || !found || link.CardKey != card.Key() || link.Repository != "o/r" ||
		link.IssueURL != "https://example.test/i/refresh" {
		t.Fatalf("LookupIssue after refresh = %+v found=%v err=%v", link, found, err)
	}
	if _, err := store.Acquire(ctx, cardclaim.AcquireRequest{
		Card: card, ClaimID: card.Key(), Holder: holder,
		Lease: 10 * time.Minute, Now: now.Add(2 * time.Minute),
		IssueNodeID: "I_issue_refresh", IssueRepo: "o/r",
	}); err != nil {
		t.Fatalf("Acquire same holder refresh with existing issue: %v", err)
	}
}

func TestLinkPullRequestFollowUpUpdatesSameCardAndRejectsConflicts(t *testing.T) {
	store, _ := testStore(t)
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	card := cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_followup"}
	claim, err := store.Acquire(ctx, cardclaim.AcquireRequest{
		Card: card, ClaimID: card.Key(), Holder: cardclaim.Holder{Kind: "card", ID: card.Key()},
		Lease: 30 * time.Minute, Now: now,
	})
	if err != nil {
		t.Fatalf("Acquire card: %v", err)
	}
	pr := cardclaim.PullRequestLink{
		CardKey: card.Key(), ClaimID: card.Key(), FencingToken: claim.FencingToken,
		RunID: "run-1", Repo: "o/r", Number: 9,
		URL: "https://example.test/o/r/pull/9", HeadCommit: "aaa111",
		Branch: "agentarch/run-run-1", OriginalRunID: "run-1", Now: now,
	}
	if err := store.LinkPullRequest(ctx, pr); err != nil {
		t.Fatalf("LinkPullRequest initial: %v", err)
	}
	followup := pr
	followup.RunID = "run-2"
	followup.HeadCommit = "bbb222"
	followup.URL = "https://example.test/o/r/pull/9#updated"
	followup.FollowUp = true
	followup.Now = now.Add(time.Minute)
	if err := store.LinkPullRequest(ctx, followup); err != nil {
		t.Fatalf("LinkPullRequest follow-up: %v", err)
	}
	record, found, err := store.LookupPullRequest(ctx, "o/r", 9)
	if err != nil || !found || record.CardKey != card.Key() || record.RunID != "run-2" ||
		record.HeadCommit != "bbb222" || record.URL != followup.URL ||
		record.Branch != "agentarch/run-run-1" || record.OriginalRunID != "run-1" {
		t.Fatalf("LookupPullRequest after follow-up = %+v found=%v err=%v", record, found, err)
	}
	// A follow-up may not rewrite the branch or original run identity.
	changedBranch := followup
	changedBranch.RunID = "run-4"
	changedBranch.HeadCommit = "eee555"
	changedBranch.Branch = "agentarch/run-run-4"
	if err := store.LinkPullRequest(ctx, changedBranch); !errors.Is(err, cardclaim.ErrConflict) {
		t.Fatalf("changed branch error = %v, want ErrConflict", err)
	}
	changedOriginal := followup
	changedOriginal.RunID = "run-5"
	changedOriginal.HeadCommit = "fff666"
	changedOriginal.OriginalRunID = "run-99"
	if err := store.LinkPullRequest(ctx, changedOriginal); !errors.Is(err, cardclaim.ErrConflict) {
		t.Fatalf("changed original run error = %v, want ErrConflict", err)
	}
	// The same run may not silently rewrite a different head commit.
	changedHead := followup
	changedHead.FollowUp = false
	changedHead.HeadCommit = "ccc333"
	if err := store.LinkPullRequest(ctx, changedHead); !errors.Is(err, cardclaim.ErrConflict) {
		t.Fatalf("same-run changed head error = %v, want ErrConflict", err)
	}
	// A stale fencing token cannot move the link even with FollowUp set.
	stale := followup
	stale.RunID = "run-3"
	stale.HeadCommit = "ddd444"
	stale.FencingToken = claim.FencingToken + 99
	if err := store.LinkPullRequest(ctx, stale); !errors.Is(err, cardclaim.ErrStale) {
		t.Fatalf("stale follow-up error = %v, want ErrStale", err)
	}
	// Another card's claim cannot take over the pull request link.
	otherCard := cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_other"}
	otherClaim, err := store.Acquire(ctx, cardclaim.AcquireRequest{
		Card: otherCard, ClaimID: otherCard.Key(), Holder: cardclaim.Holder{Kind: "card", ID: otherCard.Key()},
		Lease: 30 * time.Minute, Now: now,
	})
	if err != nil {
		t.Fatalf("Acquire other card: %v", err)
	}
	other := followup
	other.CardKey = otherCard.Key()
	other.ClaimID = otherCard.Key()
	other.FencingToken = otherClaim.FencingToken
	other.RunID = "run-other"
	if err := store.LinkPullRequest(ctx, other); !errors.Is(err, cardclaim.ErrConflict) {
		t.Fatalf("cross-card follow-up error = %v, want ErrConflict", err)
	}
	record, found, err = store.LookupPullRequest(ctx, "o/r", 9)
	if err != nil || !found || record.CardKey != card.Key() || record.RunID != "run-2" {
		t.Fatalf("LookupPullRequest after conflicts = %+v found=%v err=%v", record, found, err)
	}
}

func TestLinkPullRequestDefaultsOriginalRunAndPreservesIdentity(t *testing.T) {
	store, _ := testStore(t)
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	card := cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_link_identity"}
	claim, err := store.Acquire(ctx, cardclaim.AcquireRequest{
		Card: card, ClaimID: card.Key(), Holder: cardclaim.Holder{Kind: "card", ID: card.Key()},
		Lease: 30 * time.Minute, Now: now,
	})
	if err != nil {
		t.Fatalf("Acquire card: %v", err)
	}
	initial := cardclaim.PullRequestLink{
		CardKey: card.Key(), ClaimID: card.Key(), FencingToken: claim.FencingToken,
		RunID: "run-1", Repo: "o/r", Number: 10,
		URL: "https://example.test/o/r/pull/10", HeadCommit: "aaa111", Now: now,
	}
	if err := store.LinkPullRequest(ctx, initial); err != nil {
		t.Fatalf("LinkPullRequest initial: %v", err)
	}
	record, found, err := store.LookupPullRequest(ctx, "o/r", 10)
	if err != nil || !found || record.OriginalRunID != "run-1" || record.Branch != "" {
		t.Fatalf("LookupPullRequest initial = %+v found=%v err=%v, want original run defaulted to run-1", record, found, err)
	}
	followup := initial
	followup.RunID = "run-2"
	followup.Branch = "agentarch/run-run-1"
	followup.OriginalRunID = ""
	followup.HeadCommit = "bbb222"
	followup.FollowUp = true
	followup.Now = now.Add(time.Minute)
	if err := store.LinkPullRequest(ctx, followup); err != nil {
		t.Fatalf("LinkPullRequest follow-up: %v", err)
	}
	record, found, err = store.LookupPullRequest(ctx, "o/r", 10)
	if err != nil || !found || record.RunID != "run-2" || record.OriginalRunID != "run-1" ||
		record.Branch != "agentarch/run-run-1" {
		t.Fatalf("LookupPullRequest follow-up = %+v found=%v err=%v, want original run preserved and branch filled", record, found, err)
	}
}

func TestLinkRunConcurrencyPullRequestAndIssue(t *testing.T) {
	store, _ := testStore(t)
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	card := cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_2"}
	holder := cardclaim.Holder{Kind: "card", ID: card.Key()}
	claim, err := store.Acquire(ctx, cardclaim.AcquireRequest{
		Card: card, ClaimID: card.Key(), Holder: holder,
		Lease: 30 * time.Minute, Now: now,
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	link := func(runID string) error {
		_, err := store.LinkRun(ctx, cardclaim.RunLink{
			RunID: runID, CardKey: card.Key(), ClaimID: card.Key(),
			FencingToken: claim.FencingToken, Stage: "build", Role: "writer", Kind: "coding",
			Now: now,
		}, 2)
		return err
	}
	if err := link("run-1"); err != nil {
		t.Fatalf("LinkRun run-1: %v", err)
	}
	if err := link("run-1"); err != nil {
		t.Fatalf("idempotent LinkRun run-1: %v", err)
	}
	if err := link("run-2"); err != nil {
		t.Fatalf("LinkRun run-2: %v", err)
	}
	if err := link("run-3"); !errors.Is(err, cardclaim.ErrConcurrency) {
		t.Fatalf("LinkRun over limit error = %v, want ErrConcurrency", err)
	}
	live, err := store.LiveRuns(ctx, card.Key())
	if err != nil || live != 2 {
		t.Fatalf("LiveRuns = %d err=%v, want 2", live, err)
	}
	if err := store.EndRun(ctx, "run-1"); err != nil {
		t.Fatalf("EndRun: %v", err)
	}
	if err := store.EndRun(ctx, "run-1"); err != nil {
		t.Fatalf("idempotent EndRun: %v", err)
	}
	if err := link("run-3"); err != nil {
		t.Fatalf("LinkRun after end: %v", err)
	}

	pr := cardclaim.PullRequestLink{
		CardKey: card.Key(), ClaimID: card.Key(), FencingToken: claim.FencingToken,
		RunID: "run-2", Repo: "o/r", Number: 9,
		URL: "https://example.test/o/r/pull/9", HeadCommit: "abc123", Now: now,
	}
	if err := store.LinkPullRequest(ctx, pr); err != nil {
		t.Fatalf("LinkPullRequest: %v", err)
	}
	if err := store.LinkPullRequest(ctx, pr); err != nil {
		t.Fatalf("idempotent LinkPullRequest: %v", err)
	}
	bad := pr
	bad.FencingToken = 99
	if err := store.LinkPullRequest(ctx, bad); !errors.Is(err, cardclaim.ErrStale) {
		t.Fatalf("stale LinkPullRequest error = %v, want ErrStale", err)
	}
	otherRun := pr
	otherRun.RunID = "run-3"
	if err := store.LinkPullRequest(ctx, otherRun); !errors.Is(err, cardclaim.ErrConflict) {
		t.Fatalf("conflicting LinkPullRequest error = %v, want ErrConflict", err)
	}

	issue := cardclaim.IssueLink{
		IssueNodeID: "I_child_1", CardKey: card.Key(), Provider: "github",
		Project: card.Project, Item: card.Item, Repository: "o/r",
		IssueURL: "https://example.test/o/r/issues/1", FencingToken: claim.FencingToken, Now: now,
	}
	if err := store.LinkIssue(ctx, issue); err != nil {
		t.Fatalf("LinkIssue: %v", err)
	}
	if err := store.LinkIssue(ctx, issue); err != nil {
		t.Fatalf("idempotent LinkIssue: %v", err)
	}
	staleIssue := issue
	staleIssue.FencingToken = 99
	if err := store.LinkIssue(ctx, staleIssue); !errors.Is(err, cardclaim.ErrStale) {
		t.Fatalf("stale LinkIssue error = %v, want ErrStale", err)
	}
	linkIssue, found, err := store.LookupIssue(ctx, "I_child_1")
	if err != nil || !found || linkIssue.CardKey != card.Key() {
		t.Fatalf("LookupIssue = %+v found=%v err=%v", linkIssue, found, err)
	}
	if _, found, err := store.LookupIssue(ctx, "missing"); err != nil || found {
		t.Fatalf("LookupIssue missing found=%v err=%v", found, err)
	}
}

func TestLookupCardPullRequestsReturnsNewestFirst(t *testing.T) {
	store, _ := testStore(t)
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	card := cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_multi_pr"}
	claim, err := store.Acquire(ctx, cardclaim.AcquireRequest{
		Card: card, ClaimID: card.Key(), Holder: cardclaim.Holder{Kind: "card", ID: card.Key()},
		Lease: 30 * time.Minute, Now: now,
	})
	if err != nil {
		t.Fatalf("Acquire card: %v", err)
	}
	for i, number := range []int64{9, 10} {
		link := cardclaim.PullRequestLink{
			CardKey: card.Key(), ClaimID: card.Key(), FencingToken: claim.FencingToken,
			RunID: "run-" + strconv.FormatInt(number, 10), Repo: "o/r", Number: number,
			URL:           "https://example.test/o/r/pull/" + strconv.FormatInt(number, 10),
			HeadCommit:    "head-" + strconv.FormatInt(number, 10),
			Branch:        "agentarch/run-run-" + strconv.FormatInt(number, 10),
			OriginalRunID: "run-" + strconv.FormatInt(number, 10),
			Now:           now.Add(time.Duration(i) * time.Minute),
		}
		if err := store.LinkPullRequest(ctx, link); err != nil {
			t.Fatalf("LinkPullRequest(%d): %v", number, err)
		}
	}
	records, err := store.LookupCardPullRequests(ctx, card.Key())
	if err != nil {
		t.Fatalf("LookupCardPullRequests: %v", err)
	}
	if len(records) != 2 || records[0].Number != 10 || records[1].Number != 9 {
		t.Fatalf("records = %+v, want newest PR 10 then 9", records)
	}
}
