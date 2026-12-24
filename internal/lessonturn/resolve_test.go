package lessonturn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/prread"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runmeta"
)

func resolveHarness(t *testing.T, signal rejection.Signal, meta runmeta.Record, snapshot *factorySnapshot) (*Activities, *fakePR) {
	t.Helper()
	store := newMemRejections()
	store.putSignal(signal)
	metaStore := newFakeRunMeta(meta)
	factoryStore := newFakeFactory()
	if snapshot != nil {
		factoryStore.snapshots[testWorkspace+"@"+snapshot.version] = snapshot.snapshot
	}
	pr := newFakePR()
	acts := &Activities{
		Rejections:  store,
		RunMeta:     metaStore,
		Factory:     factoryStore,
		PRRead:      pr,
		BoardLogins: []string{"agentarch-board"},
		Now:         func() time.Time { return testNow },
	}
	return acts, pr
}

type factorySnapshot struct {
	version  string
	snapshot factory.Snapshot
}

func snapshotFor(version string) *factorySnapshot {
	return &factorySnapshot{version: version, snapshot: testSnapshot(version)}
}

func TestResolveReviewReasonHasBodyFirstThenHumanComments(t *testing.T) {
	signal := testReviewSignal()
	meta := testMeta(testConfigVer)
	acts, pr := resolveHarness(t, signal, meta, snapshotFor(testConfigVer))
	review := testReview()
	review.Body = "The main review body."
	pr.reviews = []prread.Review{review}
	pr.reviewComments[testReviewID] = []prread.ReviewComment{
		{ID: 1, Body: "first inline", HTMLURL: "https://github.com/agentarchdev/agentarch/pull/123#discussion_r1", User: prread.User{Login: "bob", Type: "User"}},
		{ID: 2, Body: "bot inline", HTMLURL: "https://github.com/agentarchdev/agentarch/pull/123#discussion_r2", User: prread.User{Login: "review-bot[bot]", Type: "User"}},
		{ID: 3, Body: "board inline", HTMLURL: "https://github.com/agentarchdev/agentarch/pull/123#discussion_r3", User: prread.User{Login: "agentarch-board", Type: "User"}},
		{ID: 4, Body: "typed bot", HTMLURL: "https://github.com/agentarchdev/agentarch/pull/123#discussion_r4", User: prread.User{Login: "helper", Type: "Bot"}},
		{ID: 5, Body: "", HTMLURL: "https://github.com/agentarchdev/agentarch/pull/123#discussion_r5", User: prread.User{Login: "carol", Type: "User"}},
		{ID: 6, Body: "second inline", HTMLURL: "https://github.com/agentarchdev/agentarch/pull/123#discussion_r6", User: prread.User{Login: "dave", Type: "User"}},
	}
	result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
	if err != nil {
		t.Fatalf("ResolveRejection() error: %v", err)
	}
	if result.Status != rejection.StatusRecorded {
		t.Fatalf("status = %q, want recorded; record=%+v", result.Status, result.Record)
	}
	record := result.Record
	if !record.ReasonPresent || !strings.HasPrefix(record.Reason, "The main review body.") {
		t.Fatalf("reason = %q, want body first", record.Reason)
	}
	if !strings.Contains(record.Reason, "comment by bob (https://github.com/agentarchdev/agentarch/pull/123#discussion_r1):\nfirst inline") ||
		!strings.Contains(record.Reason, "comment by dave (https://github.com/agentarchdev/agentarch/pull/123#discussion_r6):\nsecond inline") {
		t.Fatalf("reason missing human comments with author/url: %q", record.Reason)
	}
	for _, excluded := range []string{"bot inline", "board inline", "typed bot"} {
		if strings.Contains(record.Reason, excluded) {
			t.Fatalf("reason includes non-human text %q: %q", excluded, record.Reason)
		}
	}
	if record.ReviewedBy != "alice" || record.ReviewID != testReviewID ||
		record.ReviewURL != review.HTMLURL || record.Role != "writer" ||
		record.ReviewedAt.Format(time.RFC3339) != "2026-12-13T15:20:00Z" {
		t.Fatalf("review metadata = %+v", record)
	}
	if err := record.Validate(); err != nil {
		t.Fatalf("record.Validate() = %v", err)
	}
}

func TestResolveReviewReasonCapsInlineCommentsAtTwenty(t *testing.T) {
	signal := testReviewSignal()
	acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
	review := testReview()
	review.Body = "body"
	pr.reviews = []prread.Review{review}
	comments := make([]prread.ReviewComment, 0, 25)
	for i := 1; i <= 25; i++ {
		comments = append(comments, prread.ReviewComment{
			ID:      int64(i),
			Body:    fmt.Sprintf("comment-%02d", i),
			HTMLURL: fmt.Sprintf("https://github.com/agentarchdev/agentarch/pull/123#discussion_r%d", i),
			User:    prread.User{Login: fmt.Sprintf("user%d", i), Type: "User"},
		})
	}
	pr.reviewComments[testReviewID] = comments

	result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
	if err != nil {
		t.Fatalf("ResolveRejection() error: %v", err)
	}
	if result.Status != rejection.StatusRecorded {
		t.Fatalf("status = %q, want recorded", result.Status)
	}
	reason := result.Record.Reason
	if !strings.Contains(reason, "comment-20") {
		t.Fatalf("reason does not include the 20th comment: %q", reason)
	}
	if strings.Contains(reason, "comment-21") || strings.Contains(reason, "comment-25") {
		t.Fatalf("reason includes more than 20 comments: %q", reason)
	}
	if got := strings.Count(reason, "comment by "); got != MaxReviewComments {
		t.Fatalf("comment count = %d, want %d", got, MaxReviewComments)
	}
	if utf8.RuneCountInString(reason) > rejection.MaxReasonChars {
		t.Fatalf("reason length = %d, want <= %d", utf8.RuneCountInString(reason), rejection.MaxReasonChars)
	}
}

func TestResolveReviewReasonTruncationMarksTheCap(t *testing.T) {
	signal := testReviewSignal()
	acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
	review := testReview()
	review.Body = "BODY-FIRST:" + strings.Repeat("b", rejection.MaxReasonChars-20)
	pr.reviews = []prread.Review{review}
	pr.reviewComments[testReviewID] = []prread.ReviewComment{
		{ID: 1, Body: "tail comment", HTMLURL: "https://example.invalid/c1", User: prread.User{Login: "bob", Type: "User"}},
	}
	result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
	if err != nil {
		t.Fatalf("ResolveRejection() error: %v", err)
	}
	reason := result.Record.Reason
	if utf8.RuneCountInString(reason) > rejection.MaxReasonChars {
		t.Fatalf("reason length = %d, want <= %d", utf8.RuneCountInString(reason), rejection.MaxReasonChars)
	}
	if !strings.HasPrefix(reason, "BODY-FIRST:") {
		t.Fatalf("reason body was not preserved first: %q", reason[:min(len(reason), 40)])
	}
	if !strings.HasSuffix(reason, ReasonTruncatedMarker) {
		t.Fatalf("reason does not end with the full truncation marker: %q", reason[max(0, len(reason)-80):])
	}
}

func TestJoinReasonAlwaysKeepsTheFullMarker(t *testing.T) {
	parts := []string{strings.Repeat("x", rejection.MaxReasonChars-1), "tail"}
	got := joinReason(parts)
	if utf8.RuneCountInString(got) > rejection.MaxReasonChars {
		t.Fatalf("length = %d, want <= %d", utf8.RuneCountInString(got), rejection.MaxReasonChars)
	}
	if !strings.HasSuffix(got, ReasonTruncatedMarker) {
		t.Fatalf("reason lacks full marker: %q", got[max(0, len(got)-80):])
	}
	if got := joinReason([]string{"one", "two"}); got != "one\n\ntwo" {
		t.Fatalf("joinReason without truncation = %q", got)
	}
}

func TestResolveReviewWithoutHumanTextIsReasonless(t *testing.T) {
	signal := testReviewSignal()
	acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
	review := testReview()
	review.Body = ""
	pr.reviews = []prread.Review{review}
	pr.reviewComments[testReviewID] = []prread.ReviewComment{
		{ID: 1, Body: "bot only", User: prread.User{Login: "agentarch-board", Type: "User"}},
	}
	result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
	if err != nil {
		t.Fatalf("ResolveRejection() error: %v", err)
	}
	if result.Status != rejection.StatusReasonless || result.Record.ReasonPresent || result.Record.Reason != "" {
		t.Fatalf("result = %+v, want reasonless with no reason", result.Record)
	}
}

func TestResolveReviewRedactsCredentialShapedReason(t *testing.T) {
	signal := testReviewSignal()
	acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
	secret := "ghp_" + strings.Repeat("a", 36)
	review := testReview()
	review.Body = "please remove " + secret + " from the diff"
	pr.reviews = []prread.Review{review}
	result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
	if err != nil {
		t.Fatalf("ResolveRejection() error: %v", err)
	}
	if result.Status != rejection.StatusRecorded {
		t.Fatalf("status = %q, want recorded", result.Status)
	}
	if strings.Contains(result.Record.Reason, secret) || !strings.Contains(result.Record.Reason, "[redacted]") {
		t.Fatalf("reason = %q, want credential redacted", result.Record.Reason)
	}
	if err := result.Record.Validate(); err != nil {
		t.Fatalf("record.Validate() = %v", err)
	}
}

func TestResolveReviewDirectionAndStateChecks(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*fakePR)
		want   string
	}{
		{"stale commit", func(p *fakePR) {
			review := testReview()
			review.CommitID = "0000000000000000000000000000000000000000"
			p.reviews = []prread.Review{review}
		}, rejection.StatusStale},
		{"approved review", func(p *fakePR) {
			review := testReview()
			review.State = "APPROVED"
			p.reviews = []prread.Review{review}
		}, rejection.StatusStale},
		{"dismissed review", func(p *fakePR) {
			review := testReview()
			review.State = "DISMISSED"
			p.reviews = []prread.Review{review}
		}, rejection.StatusDismissed},
		{"merged pull request", func(p *fakePR) { p.pr.Merged = true }, rejection.StatusStale},
		{"merged_at present", func(p *fakePR) {
			mergedAt := "2026-12-13T15:25:00Z"
			p.pr.MergedAt = &mergedAt
		}, rejection.StatusStale},
		{"review missing", func(p *fakePR) { p.reviews = nil }, rejection.StatusStale},
		{"non-human review author", func(p *fakePR) {
			review := testReview()
			review.User = prread.User{Login: "agentarch-board", Type: "User"}
			p.reviews = []prread.Review{review}
		}, rejection.StatusStale},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			signal := testReviewSignal()
			acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
			tt.mutate(pr)
			result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
			if err != nil {
				t.Fatalf("ResolveRejection() error: %v", err)
			}
			if result.Status != tt.want {
				t.Fatalf("status = %q, want %q; record=%+v", result.Status, tt.want, result.Record)
			}
			if result.Record.ReasonPresent != false || result.Record.Reason != "" {
				t.Fatalf("non-recorded result carries a reason: %+v", result.Record)
			}
		})
	}
}

func TestResolveTerminalSignalDispositionsSkipGitHub(t *testing.T) {
	for _, tt := range []struct {
		disposition string
		want        string
	}{
		{rejection.DispositionStale, rejection.StatusStale},
		{rejection.DispositionReviewDismissed, rejection.StatusDismissed},
	} {
		t.Run(tt.disposition, func(t *testing.T) {
			signal := testReviewSignal()
			signal.Disposition = tt.disposition
			acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
			result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
			if err != nil {
				t.Fatalf("ResolveRejection() error: %v", err)
			}
			if result.Status != tt.want {
				t.Fatalf("status = %q, want %q", result.Status, tt.want)
			}
			if len(pr.calls) != 0 {
				t.Fatalf("terminal disposition called GitHub: %v", pr.calls)
			}
		})
	}
}

func TestResolveCloseReasonUsesLatestHumanText(t *testing.T) {
	basePR := testPullRequest()
	basePR.State = "closed"
	basePR.Body = "Card: https://github.com/agentarchdev/agentarch/issues/99"
	closedSignal := testCloseSignal()
	closedSignal.PullRequestURL = "https://github.com/agentarchdev/agentarch/pull/123"

	build := func(t *testing.T, mutate func(*fakePR)) (*Activities, *fakePR) {
		t.Helper()
		acts, pr := resolveHarness(t, closedSignal, testMeta(testConfigVer), snapshotFor(testConfigVer))
		pr.pr = basePR
		pr.issueComments[testPullNumber] = []prread.IssueComment{
			{ID: 10, Body: "issue comment", HTMLURL: "https://github.com/agentarchdev/agentarch/pull/123#issuecomment-10",
				CreatedAt: "2026-12-13T15:10:00Z", User: prread.User{Login: "alice", Type: "User"}},
		}
		review := testReview()
		review.Body = "review body"
		review.SubmittedAt = "2026-12-13T15:20:00Z"
		pr.reviews = []prread.Review{review}
		pr.reviewComments[testReviewID] = []prread.ReviewComment{
			{ID: 20, Body: "review comment", HTMLURL: "https://github.com/agentarchdev/agentarch/pull/123#discussion_r20",
				CreatedAt: "2026-12-13T15:30:00Z", PullRequestReviewID: testReviewID,
				User: prread.User{Login: "bob", Type: "User"}},
		}
		pr.issueComments[99] = []prread.IssueComment{
			{ID: 30, Body: "linked card comment", HTMLURL: "https://github.com/agentarchdev/agentarch/issues/99#issuecomment-30",
				CreatedAt: "2026-12-13T15:40:00Z", User: prread.User{Login: "carol", Type: "User"}},
			{ID: 31, Body: "bot linked comment", HTMLURL: "https://github.com/agentarchdev/agentarch/issues/99#issuecomment-31",
				CreatedAt: "2026-12-13T15:50:00Z", User: prread.User{Login: "agentarch-board", Type: "User"}},
		}
		if mutate != nil {
			mutate(pr)
		}
		return acts, pr
	}

	cases := []struct {
		name         string
		mutate       func(*fakePR)
		wantReason   string
		wantAuthor   string
		wantComment  int64
		wantReviewID int64
	}{
		{
			name:        "linked card issue comment wins",
			wantReason:  "linked card comment",
			wantAuthor:  "carol",
			wantComment: 30,
		},
		{
			name: "review comment wins",
			mutate: func(p *fakePR) {
				p.pr.Body = ""
			},
			wantReason:   "review comment",
			wantAuthor:   "bob",
			wantComment:  20,
			wantReviewID: testReviewID,
		},
		{
			name: "review body wins",
			mutate: func(p *fakePR) {
				p.pr.Body = ""
				p.reviewComments[testReviewID] = nil
				review := testReview()
				review.Body = "review body"
				review.SubmittedAt = "2026-12-13T15:35:00Z"
				p.reviews = []prread.Review{review}
			},
			wantReason:   "review body",
			wantAuthor:   "alice",
			wantReviewID: testReviewID,
		},
		{
			name: "issue comment wins",
			mutate: func(p *fakePR) {
				p.pr.Body = ""
				p.reviews = nil
				p.reviewComments[testReviewID] = nil
			},
			wantReason:  "issue comment",
			wantAuthor:  "alice",
			wantComment: 10,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			acts, _ := build(t, tt.mutate)
			result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: closedSignal.RejectionID})
			if err != nil {
				t.Fatalf("ResolveRejection() error: %v", err)
			}
			if result.Status != rejection.StatusRecorded {
				t.Fatalf("status = %q, want recorded; record=%+v", result.Status, result.Record)
			}
			record := result.Record
			if record.Reason != tt.wantReason {
				t.Fatalf("reason = %q, want %q", record.Reason, tt.wantReason)
			}
			if record.ReviewedBy != tt.wantAuthor || record.Trigger != rejection.TriggerPRClosedUnmerged {
				t.Fatalf("record = %+v", record)
			}
			if record.CommentID != tt.wantComment {
				t.Fatalf("comment id = %d, want %d", record.CommentID, tt.wantComment)
			}
			if record.ReviewID != tt.wantReviewID {
				t.Fatalf("review id = %d, want %d", record.ReviewID, tt.wantReviewID)
			}
			if err := record.Validate(); err != nil {
				t.Fatalf("record.Validate() = %v", err)
			}
		})
	}
}

func TestResolveCloseWithoutHumanTextIsReasonless(t *testing.T) {
	signal := testCloseSignal()
	acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
	pr.pr.State = "closed"
	pr.issueComments[testPullNumber] = []prread.IssueComment{
		{ID: 1, Body: "bot comment", CreatedAt: "2026-12-13T15:10:00Z", User: prread.User{Login: "agentarch-board", Type: "User"}},
		{ID: 2, Body: "", CreatedAt: "2026-12-13T15:11:00Z", User: prread.User{Login: "alice", Type: "User"}},
	}
	pr.reviews = nil
	result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
	if err != nil {
		t.Fatalf("ResolveRejection() error: %v", err)
	}
	if result.Status != rejection.StatusReasonless || result.Record.ReasonPresent || result.Record.Reason != "" {
		t.Fatalf("result = %+v, want reasonless", result.Record)
	}
}

func TestResolveCloseStateMustBeClosedUnmerged(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*prread.PullRequest)
	}{
		{"open", func(p *prread.PullRequest) { p.State = "open" }},
		{"merged flag", func(p *prread.PullRequest) { p.State = "closed"; p.Merged = true }},
		{"merged_at", func(p *prread.PullRequest) {
			p.State = "closed"
			mergedAt := "2026-12-13T15:25:00Z"
			p.MergedAt = &mergedAt
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			signal := testCloseSignal()
			acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
			pr.pr.State = "closed"
			tt.mutate(&pr.pr)
			result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
			if err != nil {
				t.Fatalf("ResolveRejection() error: %v", err)
			}
			if result.Status != rejection.StatusStale {
				t.Fatalf("status = %q, want stale", result.Status)
			}
		})
	}
}

func TestResolveAPIErrorsProduceReasonUnavailable(t *testing.T) {
	apiErr := &prread.APIError{StatusCode: 403, Path: "/repos/agentarchdev/agentarch/pulls/123"}
	cases := []struct {
		name   string
		source rejection.Signal
		mutate func(*fakePR)
	}{
		{"review pull request 403", testReviewSignal(), func(p *fakePR) { p.pullErr = apiErr }},
		{"review list error", testReviewSignal(), func(p *fakePR) { p.reviewsErr = apiErr }},
		{"review comments error", testReviewSignal(), func(p *fakePR) { p.reviewCommentsErr = apiErr }},
		{"close issue comments error", testCloseSignal(), func(p *fakePR) {
			p.pr.State = "closed"
			p.issueCommentsErr = apiErr
		}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			signal := tt.source
			acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
			tt.mutate(pr)
			result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
			if err != nil {
				t.Fatalf("ResolveRejection() error: %v", err)
			}
			if result.Status != rejection.StatusReasonUnavailable {
				t.Fatalf("status = %q, want reason_unavailable", result.Status)
			}
			if result.Record.ReasonPresent || result.Record.Reason != "" {
				t.Fatalf("reason_unavailable carries a reason: %+v", result.Record)
			}
		})
	}
}

func TestResolveRoleResolution(t *testing.T) {
	t.Run("metadata role wins without reading pinned config", func(t *testing.T) {
		signal := testReviewSignal()
		acts, _ := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
		acts.Factory = nil
		result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
		if err != nil {
			t.Fatalf("ResolveRejection() error: %v", err)
		}
		if result.Status != rejection.StatusRecorded || result.Record.Role != "writer" {
			t.Fatalf("result = %+v, want recorded role writer", result.Record)
		}
	})

	t.Run("pinned squad unique member resolves role", func(t *testing.T) {
		signal := testReviewSignal()
		meta := testMeta(testConfigVer)
		meta.Role = ""
		snap := snapshotFor(testConfigVer)
		acts, _ := resolveHarness(t, signal, meta, snap)
		result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
		if err != nil {
			t.Fatalf("ResolveRejection() error: %v", err)
		}
		if result.Status != rejection.StatusRecorded || result.Record.Role != "writer" {
			t.Fatalf("result = %+v, want recorded role writer", result.Record)
		}
	})

	t.Run("two squad roles name the agent", func(t *testing.T) {
		signal := testReviewSignal()
		meta := testMeta(testConfigVer)
		meta.Role = ""
		snap := snapshotFor(testConfigVer)
		snap.snapshot.Squad.Members = append(snap.snapshot.Squad.Members, factory.SquadMember{Role: "reviewer", Agent: "coder"})
		acts, pr := resolveHarness(t, signal, meta, snap)
		result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
		if err != nil {
			t.Fatalf("ResolveRejection() error: %v", err)
		}
		if result.Status != rejection.StatusRoleUnresolved {
			t.Fatalf("status = %q, want role_unresolved", result.Status)
		}
		if len(pr.calls) != 0 {
			t.Fatalf("role_unresolved called GitHub: %v", pr.calls)
		}
	})

	t.Run("no matching squad member", func(t *testing.T) {
		signal := testReviewSignal()
		meta := testMeta(testConfigVer)
		meta.Role = ""
		meta.Agent = "someone-else"
		acts, _ := resolveHarness(t, signal, meta, snapshotFor(testConfigVer))
		result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
		if err != nil {
			t.Fatalf("ResolveRejection() error: %v", err)
		}
		if result.Status != rejection.StatusRoleUnresolved {
			t.Fatalf("status = %q, want role_unresolved", result.Status)
		}
	})

	t.Run("pinned config missing", func(t *testing.T) {
		signal := testReviewSignal()
		meta := testMeta(testConfigVer)
		meta.Role = ""
		acts, pr := resolveHarness(t, signal, meta, nil)
		result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
		if err != nil {
			t.Fatalf("ResolveRejection() error: %v", err)
		}
		if result.Status != rejection.StatusPinnedConfigMissing {
			t.Fatalf("status = %q, want pinned_config_missing", result.Status)
		}
		if len(pr.calls) != 0 {
			t.Fatalf("pinned_config_missing called GitHub: %v", pr.calls)
		}
	})
}

func TestResolveMetadataMissingOrMismatchedIsConservative(t *testing.T) {
	t.Run("missing metadata", func(t *testing.T) {
		signal := testReviewSignal()
		acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
		acts.RunMeta = newFakeRunMeta()
		result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
		if err != nil {
			t.Fatalf("ResolveRejection() error: %v", err)
		}
		if result.Status != rejection.StatusEvidenceUnavailable {
			t.Fatalf("status = %q, want evidence_unavailable", result.Status)
		}
		if len(pr.calls) != 0 {
			t.Fatalf("missing metadata called GitHub: %v", pr.calls)
		}
	})

	t.Run("mismatched repository", func(t *testing.T) {
		signal := testReviewSignal()
		meta := testMeta(testConfigVer)
		meta.Repository = "other/repo"
		acts, pr := resolveHarness(t, signal, meta, snapshotFor(testConfigVer))
		result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
		if err != nil {
			t.Fatalf("ResolveRejection() error: %v", err)
		}
		if result.Status != rejection.StatusEvidenceUnavailable {
			t.Fatalf("status = %q, want evidence_unavailable", result.Status)
		}
		if len(pr.calls) != 0 {
			t.Fatalf("mismatched metadata called GitHub: %v", pr.calls)
		}
	})

	t.Run("metadata read failure is retryable", func(t *testing.T) {
		signal := testReviewSignal()
		acts, _ := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
		metaStore := newFakeRunMeta(testMeta(testConfigVer))
		metaStore.err = errors.New("apiserver down")
		acts.RunMeta = metaStore
		if _, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID}); err == nil {
			t.Fatal("ResolveRejection() swallowed a transient metadata read failure")
		}
	})
}

func TestResolveRejectionDismissalWinsOverLatestSubmittedSignal(t *testing.T) {
	submittedAt := time.Date(2026, 12, 13, 15, 20, 0, 0, time.UTC)
	dismissedAt := time.Date(2026, 12, 13, 15, 30, 0, 0, time.UTC)

	cases := []struct {
		name        string
		putSubmit   bool
		putDismiss  bool
		submitAt    time.Time
		dismissedAt time.Time
		want        string
	}{
		{
			name: "dismissal only", putDismiss: true, dismissedAt: dismissedAt,
			want: rejection.StatusDismissed,
		},
		{
			name: "dismissal first then submitted latest", putSubmit: true, putDismiss: true,
			submitAt: submittedAt.Add(10 * time.Minute), dismissedAt: submittedAt,
			want: rejection.StatusDismissed,
		},
		{
			name: "submitted then dismissal latest", putSubmit: true, putDismiss: true,
			submitAt: submittedAt.Add(-10 * time.Minute), dismissedAt: dismissedAt,
			want: rejection.StatusDismissed,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			submitted := testReviewSignal()
			submitted.ReceivedAt = tt.submitAt
			dismissed := submitted
			dismissed.Disposition = rejection.DispositionReviewDismissed
			dismissed.DeliveryID = "delivery-dismissed"
			dismissed.ReceivedAt = tt.dismissedAt

			store := newMemRejections()
			if tt.putSubmit {
				store.putSignal(submitted)
			}
			if tt.putDismiss {
				store.putSignal(dismissed)
			}
			pr := newFakePR()
			acts := &Activities{
				Rejections: store,
				RunMeta:    newFakeRunMeta(testMeta(testConfigVer)),
				Factory:    newFakeFactory(testSnapshot(testConfigVer)),
				PRRead:     pr,
				Now:        func() time.Time { return testNow },
			}
			rejectionID := submitted.RejectionID
			if !tt.putSubmit {
				rejectionID = dismissed.RejectionID
			}
			result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: rejectionID})
			if err != nil {
				t.Fatalf("ResolveRejection() error: %v", err)
			}
			if result.Status != tt.want {
				t.Fatalf("status = %q, want %q; record=%+v", result.Status, tt.want, result.Record)
			}
			if result.Record.ReasonPresent || result.Record.Reason != "" {
				t.Fatalf("dismissed result carries a reason: %+v", result.Record)
			}
			if len(pr.calls) != 0 {
				t.Fatalf("dismissed result called GitHub: %v", pr.calls)
			}
			if tt.putDismiss && result.Record.DeliveryID != "delivery-dismissed" {
				t.Fatalf("dismissed record delivery = %q, want the dismissal signal", result.Record.DeliveryID)
			}
		})
	}
}

func TestResolveCloseReasonFindsLatestCommentOnOlderReview(t *testing.T) {
	signal := testCloseSignal()
	acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
	pr.pr.State = "closed"
	pr.pr.Body = ""
	pr.issueComments[testPullNumber] = []prread.IssueComment{
		{ID: 10, Body: "older issue comment", HTMLURL: "https://github.com/agentarchdev/agentarch/pull/123#issuecomment-10",
			CreatedAt: "2026-12-13T15:00:00Z", User: prread.User{Login: "alice", Type: "User"}},
	}
	reviews := make([]prread.Review, 0, 21)
	reviews = append(reviews, prread.Review{
		ID: 100, State: "COMMENTED", Body: "", HTMLURL: "https://github.com/agentarchdev/agentarch/pull/123#pullrequestreview-100",
		SubmittedAt: "2026-12-13T14:00:00Z", User: prread.User{Login: "alice", Type: "User"},
	})
	for i := 0; i < 20; i++ {
		id := int64(200 + i)
		reviews = append(reviews, prread.Review{
			ID: id, State: "COMMENTED", Body: "",
			HTMLURL:     fmt.Sprintf("https://github.com/agentarchdev/agentarch/pull/123#pullrequestreview-%d", id),
			SubmittedAt: "2026-12-13T16:00:00Z", User: prread.User{Login: "alice", Type: "User"},
		})
	}
	pr.reviews = reviews
	pr.pullReviewComments = []prread.ReviewComment{
		{ID: 50, Body: "latest human reply on older review",
			HTMLURL:   "https://github.com/agentarchdev/agentarch/pull/123#discussion_r50",
			CreatedAt: "2026-12-13T15:50:00Z", PullRequestReviewID: 100,
			User: prread.User{Login: "bob", Type: "User"}},
	}

	result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
	if err != nil {
		t.Fatalf("ResolveRejection() error: %v", err)
	}
	if result.Status != rejection.StatusRecorded {
		t.Fatalf("status = %q, want recorded; record=%+v", result.Status, result.Record)
	}
	record := result.Record
	if record.Reason != "latest human reply on older review" || record.ReviewedBy != "bob" ||
		record.CommentID != 50 || record.ReviewID != 100 {
		t.Fatalf("record = %+v, want the latest comment on older review 100", record)
	}
	wantReviewURL := "https://github.com/agentarchdev/agentarch/pull/123#pullrequestreview-100"
	if record.ReviewURL != wantReviewURL {
		t.Fatalf("review url = %q, want %q", record.ReviewURL, wantReviewURL)
	}
	if !pr.called("PullRequestReviewComments") {
		t.Fatalf("close reason did not use the pull-request-wide review comments: %v", pr.calls)
	}
	if err := record.Validate(); err != nil {
		t.Fatalf("record.Validate() = %v", err)
	}
}

func TestResolveCloseReasonAcrossAllReviewsRemainsReasonless(t *testing.T) {
	signal := testCloseSignal()
	acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
	pr.pr.State = "closed"
	pr.pr.Body = ""
	reviews := make([]prread.Review, 0, 21)
	reviews = append(reviews, prread.Review{
		ID: 100, State: "COMMENTED", SubmittedAt: "2026-12-13T14:00:00Z",
		User: prread.User{Login: "alice", Type: "User"},
	})
	for i := 0; i < 20; i++ {
		reviews = append(reviews, prread.Review{
			ID: int64(200 + i), State: "COMMENTED", SubmittedAt: "2026-12-13T16:00:00Z",
			User: prread.User{Login: "alice", Type: "User"},
		})
	}
	pr.reviews = reviews
	pr.pullReviewComments = []prread.ReviewComment{
		{ID: 51, Body: "bot reply on older review", CreatedAt: "2026-12-13T15:50:00Z",
			PullRequestReviewID: 100, User: prread.User{Login: "agentarch-board", Type: "User"}},
	}

	result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
	if err != nil {
		t.Fatalf("ResolveRejection() error: %v", err)
	}
	if result.Status != rejection.StatusReasonless || result.Record.ReasonPresent || result.Record.Reason != "" {
		t.Fatalf("result = %+v, want reasonless", result.Record)
	}
}

func TestResolveCloseReviewBodyUsesPullURLFallback(t *testing.T) {
	signal := testCloseSignal()
	acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
	pr.pr.State = "closed"
	pr.pr.HTMLURL = "https://github.com/agentarchdev/agentarch/pull/123"
	review := testReview()
	review.Body = "review body without html url"
	review.HTMLURL = ""
	review.SubmittedAt = "2026-12-13T15:35:00Z"
	pr.reviews = []prread.Review{review}

	result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
	if err != nil {
		t.Fatalf("ResolveRejection() error: %v", err)
	}
	if result.Status != rejection.StatusRecorded {
		t.Fatalf("status = %q, want recorded; record=%+v", result.Status, result.Record)
	}
	record := result.Record
	want := "https://github.com/agentarchdev/agentarch/pull/123#pullrequestreview-456"
	if record.ReviewID != testReviewID || record.ReviewURL != want {
		t.Fatalf("record review = id %d url %q, want id %d url %q", record.ReviewID, record.ReviewURL, testReviewID, want)
	}
}

func TestResolveClosePrefersCardIssueOverEarlierUnrelatedLink(t *testing.T) {
	t.Run("wrapper phrasing identifies the card issue", func(t *testing.T) {
		signal := testCloseSignal()
		acts, pr := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
		pr.pr.State = "closed"
		pr.pr.Body = "Related: https://github.com/agentarchdev/agentarch/issues/5\n" +
			"Implements https://github.com/agentarchdev/agentarch/issues/99 for AgentArch run `run-1`.\n"
		pr.issueComments[5] = []prread.IssueComment{
			{ID: 50, Body: "comment on unrelated issue 5", HTMLURL: "https://github.com/agentarchdev/agentarch/issues/5#issuecomment-50",
				CreatedAt: "2026-12-13T16:00:00Z", User: prread.User{Login: "alice", Type: "User"}},
		}
		pr.issueComments[99] = []prread.IssueComment{
			{ID: 990, Body: "comment on card issue 99", HTMLURL: "https://github.com/agentarchdev/agentarch/issues/99#issuecomment-990",
				CreatedAt: "2026-12-13T15:50:00Z", User: prread.User{Login: "carol", Type: "User"}},
		}
		result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
		if err != nil {
			t.Fatalf("ResolveRejection() error: %v", err)
		}
		if result.Status != rejection.StatusRecorded {
			t.Fatalf("status = %q, want recorded; record=%+v", result.Status, result.Record)
		}
		if result.Record.Reason != "comment on card issue 99" || result.Record.CommentID != 990 {
			t.Fatalf("record = %+v, want the card issue 99 comment", result.Record)
		}
	})

	t.Run("resolved card URL identifies its issue among several links", func(t *testing.T) {
		signal := testCloseSignal()
		meta := testMeta(testConfigVer)
		meta.CardURL = "https://github.com/agentarchdev/agentarch/issues/7"
		acts, pr := resolveHarness(t, signal, meta, snapshotFor(testConfigVer))
		pr.pr.State = "closed"
		pr.pr.Body = "Related: https://github.com/agentarchdev/agentarch/issues/5\n" +
			"Also https://github.com/agentarchdev/agentarch/issues/7\n"
		pr.issueComments[5] = []prread.IssueComment{
			{ID: 50, Body: "unrelated issue", CreatedAt: "2026-12-13T16:00:00Z",
				User: prread.User{Login: "alice", Type: "User"}},
		}
		pr.issueComments[7] = []prread.IssueComment{
			{ID: 70, Body: "card issue comment", CreatedAt: "2026-12-13T15:50:00Z",
				User: prread.User{Login: "carol", Type: "User"}},
		}
		result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
		if err != nil {
			t.Fatalf("ResolveRejection() error: %v", err)
		}
		if result.Status != rejection.StatusRecorded || result.Record.Reason != "card issue comment" {
			t.Fatalf("result = %+v, want the card issue comment", result.Record)
		}
	})
}

func TestResolveTerminalRejectionResolvesCardURLFromRefs(t *testing.T) {
	signal := testReviewSignal()
	signal.Disposition = rejection.DispositionStale
	meta := testMeta(testConfigVer)
	meta.CardURL = ""
	acts, pr := resolveHarness(t, signal, meta, snapshotFor(testConfigVer))
	cards := &fakeCards{card: board.Card{URL: "https://github.com/agentarchdev/agentarch/issues/77"}}
	acts.Cards = cardResolverFor(cards, nil)

	result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
	if err != nil {
		t.Fatalf("ResolveRejection() error: %v", err)
	}
	if result.Status != rejection.StatusStale {
		t.Fatalf("status = %q, want stale", result.Status)
	}
	if result.Record.Card != cards.card.URL {
		t.Fatalf("record card = %q, want resolved URL %q", result.Record.Card, cards.card.URL)
	}
	if len(cards.refs) != 1 || cards.refs[0] != (board.ItemRef{Board: "7", Item: "PVTI_1"}) {
		t.Fatalf("card refs read = %+v", cards.refs)
	}
	if len(pr.calls) != 0 {
		t.Fatalf("stale terminal record called GitHub: %v", pr.calls)
	}
	if err := result.Record.Validate(); err != nil {
		t.Fatalf("record.Validate() = %v", err)
	}
}

func TestResolveBoardReviewAndVerifyReasonsFromSignal(t *testing.T) {
	cases := []struct {
		name        string
		source      string
		disposition string
		trigger     string
		reviewer    string
	}{
		{name: "board review", source: rejection.SourceBoardReview,
			disposition: rejection.DispositionBoardReview, trigger: rejection.TriggerBoardRework, reviewer: "alice"},
		{name: "verify failure", source: rejection.SourceVerify,
			disposition: rejection.DispositionVerifyFailed, trigger: rejection.TriggerVerifyFailed, reviewer: "verifier"},
		{name: "merged success", source: rejection.SourcePullRequestMerged,
			disposition: rejection.DispositionPRMerged, trigger: rejection.TriggerPRMerged, reviewer: "alice"},
		{name: "merged revert", source: rejection.SourceRevert,
			disposition: rejection.DispositionPRReverted, trigger: rejection.TriggerPRReverted, reviewer: "alice"},
		{name: "production failure", source: rejection.SourceProduction,
			disposition: rejection.DispositionProductionFailed, trigger: rejection.TriggerProductionFailed, reviewer: "alice"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eventKey := tc.source + "#event-1"
			signal := rejection.Signal{
				RejectionID:      rejection.ID(tc.source, eventKey),
				Source:           tc.source,
				ProviderEventKey: eventKey,
				DeliveryID:       "delivery-1",
				Workspace:        testWorkspace,
				RunID:            testRunID,
				Repository:       testRepository,
				PullRequest:      testPullNumber,
				PullRequestURL:   "https://github.com/agentarchdev/agentarch/pull/123",
				Reviewer:         tc.reviewer,
				ReceivedAt:       time.Date(2026, 12, 13, 15, 30, 0, 0, time.UTC),
				Disposition:      tc.disposition,
				Reason:           "The test failed after the nil check was removed.",
			}
			acts, _ := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
			acts.PRRead = nil
			result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
			if err != nil {
				t.Fatalf("ResolveRejection() error: %v", err)
			}
			if result.Status != rejection.StatusRecorded {
				t.Fatalf("status = %q, want recorded; record=%+v", result.Status, result.Record)
			}
			record := result.Record
			if record.Trigger != tc.trigger || record.Reason != signal.Reason ||
				record.ReviewedBy != tc.reviewer || record.ReviewURL == "" || record.Role != "writer" {
				t.Fatalf("record = %+v, want trigger %q and the stored reason", record, tc.trigger)
			}
			if err := record.Validate(); err != nil {
				t.Fatalf("record.Validate() = %v", err)
			}
		})
	}
}

func TestResolveBoardReviewWithoutReasonIsReasonless(t *testing.T) {
	eventKey := rejection.SourceBoardReview + "#event-empty"
	signal := rejection.Signal{
		RejectionID:      rejection.ID(rejection.SourceBoardReview, eventKey),
		Source:           rejection.SourceBoardReview,
		ProviderEventKey: eventKey,
		DeliveryID:       "delivery-empty",
		Workspace:        testWorkspace,
		RunID:            testRunID,
		Repository:       testRepository,
		PullRequest:      testPullNumber,
		PullRequestURL:   "https://github.com/agentarchdev/agentarch/pull/123",
		Reviewer:         "alice",
		ReceivedAt:       time.Date(2026, 12, 13, 15, 30, 0, 0, time.UTC),
		Disposition:      rejection.DispositionBoardReview,
	}
	acts, _ := resolveHarness(t, signal, testMeta(testConfigVer), snapshotFor(testConfigVer))
	result, err := acts.ResolveRejection(context.Background(), ResolveRequest{RejectionID: signal.RejectionID})
	if err != nil {
		t.Fatalf("ResolveRejection() error: %v", err)
	}
	if result.Status != rejection.StatusReasonless || result.Record.ReasonPresent {
		t.Fatalf("result = %+v, want reasonless", result)
	}
}
