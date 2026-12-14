package lessonturn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
