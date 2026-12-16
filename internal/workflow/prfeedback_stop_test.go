package workflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/prmarker"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type captureDecisions struct {
	entries []ledger.Entry
}

func (c *captureDecisions) Append(_ context.Context, entry ledger.Entry) (ledger.AppendResult, error) {
	c.entries = append(c.entries, entry)
	return ledger.AppendResult{Entry: entry}, nil
}

type captureStops struct {
	cardBodies []string
	prBodies   []string
	markers    []string
}

func (c *captureStops) CommentCard(_ context.Context, _, _, _, body, marker string) error {
	c.cardBodies = append(c.cardBodies, body)
	c.markers = append(c.markers, marker)
	return nil
}

func (c *captureStops) CommentPR(_ context.Context, _, _ string, _ int, body, marker string) error {
	c.prBodies = append(c.prBodies, body)
	c.markers = append(c.markers, marker)
	return nil
}

func assertStopCommentContext(t *testing.T, body, source, head, disposition, label string) {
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

func TestRecordPRFeedbackStopRecordsLedgerAndMarkedComments(t *testing.T) {
	decisions := &captureDecisions{}
	stops := &captureStops{}
	acts := &Activities{Decisions: decisions, PRStops: stops}
	req := PRFeedbackStopRequest{
		RunID: "run-followup", CardKey: "card-key", ClaimID: "card-key", FencingToken: 0,
		Workspace: "ws", Project: "7", Item: "PVTI_1",
		Feedback: runs.PRFeedback{
			Source: runs.FeedbackSourceCheckRun, Repository: "o/r", PullRequestNumber: 7,
			HeadSHA: strings.Repeat("a", 40), Branch: "agentarch/run-run-1",
			CheckName: "verify", CheckConclusion: "failure", CheckApp: "ci",
		},
		RequestedBy: principal.Principal{
			Kind: principal.KindMember, ID: "alice", Login: "alice",
			ActorType: "User", Resolution: principal.ResolutionMemberLogin,
		},
		OccurredAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
	}
	if err := acts.RecordPRFeedbackStop(context.Background(), req); err != nil {
		t.Fatalf("RecordPRFeedbackStop: %v", err)
	}
	if len(decisions.entries) != 1 {
		t.Fatalf("ledger entries = %d, want 1", len(decisions.entries))
	}
	e := decisions.entries[0]
	if e.Kind != "pr_fix_stopped" || e.ID != "pr-fix:o/r#7#"+strings.Repeat("a", 40)+":stopped" {
		t.Fatalf("entry id=%q kind=%q", e.ID, e.Kind)
	}
	outcome, ok := e.Outcome.(map[string]any)
	if !ok || outcome["stop_reason"] != "no_change" {
		t.Fatalf("outcome = %#v, want stop_reason no_change", e.Outcome)
	}
	if e.ActorLogin != "alice" || e.PullRequestRepo != "o/r" || e.PullRequestNumber != 7 {
		t.Fatalf("entry actor/pr = %+v", e)
	}
	if len(stops.cardBodies) != 1 || len(stops.prBodies) != 1 {
		t.Fatalf("comments card=%d pr=%d, want one each", len(stops.cardBodies), len(stops.prBodies))
	}
	if !strings.Contains(stops.cardBodies[0], stops.markers[0]) {
		t.Fatalf("card body lacks marker: %q marker %q", stops.cardBodies[0], stops.markers[0])
	}
	assertStopCommentContext(t, stops.cardBodies[0], "failed check verify (failure)",
		strings.Repeat("a", 40), "stopped no_change", "card")
	assertStopCommentContext(t, stops.prBodies[0], "failed check verify (failure)",
		strings.Repeat("a", 40), "stopped no_change", "PR")
}

func TestPRFollowUpStopReasonClassifiesTerminalOutcomes(t *testing.T) {
	errText := func(s string) *string { return &s }
	cases := []struct {
		name          string
		status        runs.Status
		run           runs.Run
		artifact      handoff.Artifact
		workflowError bool
		wantReason    string
		wantDetail    string
	}{
		{name: "running is not classified", status: runs.StatusRunning, wantReason: ""},
		{name: "succeeded with PR", status: runs.StatusSucceeded, run: runs.Run{PullRequest: &runs.PullRequest{URL: "https://github.com/o/r/pull/7"}}, wantReason: ""},
		{name: "succeeded without marker", status: runs.StatusSucceeded, wantReason: "failed", wantDetail: "the follow-up succeeded without a pull request or a no-change stop"},
		{name: "succeeded wrong marker", status: runs.StatusSucceeded, artifact: handoff.Artifact{Stopped: "failed"}, wantReason: "failed", wantDetail: "the follow-up succeeded without a pull request or a no-change stop"},
		{name: "succeeded no_change", status: runs.StatusSucceeded, artifact: handoff.Artifact{Stopped: "no_change"}, wantReason: "no_change"},
		{name: "succeeded no_change same commits", status: runs.StatusSucceeded,
			artifact: handoff.Artifact{Stopped: "no_change", BaseCommit: "abc", HeadCommit: "ABC"}, wantReason: "no_change"},
		{name: "succeeded no_change new head", status: runs.StatusSucceeded,
			artifact:   handoff.Artifact{Stopped: "no_change", BaseCommit: "abc", HeadCommit: "def"},
			wantReason: "failed", wantDetail: "the follow-up reported no_change after a new head commit"},
		{name: "canceled", status: runs.StatusCanceled, run: runs.Run{Error: errText("card moved")}, wantReason: "canceled", wantDetail: "card moved"},
		{name: "budget exhausted", status: runs.StatusBudgetExhausted, wantReason: "budget_exhausted"},
		{name: "failed timed out", status: runs.StatusFailed, run: runs.Run{Error: errText("agent sandbox timed out after 20m")}, wantReason: "timed_out", wantDetail: "agent sandbox timed out after 20m"},
		{name: "failed generic", status: runs.StatusFailed, run: runs.Run{Error: errText("pod exited 1")}, wantReason: "failed", wantDetail: "pod exited 1"},
		{name: "workflow error", status: runs.StatusFailed, run: runs.Run{Error: errText("boom")}, workflowError: true, wantReason: "workflow_error", wantDetail: "boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, detail := prFollowUpStopReason(tc.status, tc.run, tc.artifact, tc.workflowError)
			if reason != tc.wantReason || detail != tc.wantDetail {
				t.Fatalf("reason=%q detail=%q, want %q %q", reason, detail, tc.wantReason, tc.wantDetail)
			}
		})
	}
}

func TestRecordPRFeedbackStopCarriesReasonDetailAndAppFacts(t *testing.T) {
	decisions := &captureDecisions{}
	stops := &captureStops{}
	acts := &Activities{Decisions: decisions, PRStops: stops}
	longDetail := strings.Repeat("x", 350)
	key := "o/r#7#" + strings.Repeat("a", 40)
	err := acts.RecordPRFeedbackStop(context.Background(), PRFeedbackStopRequest{
		RunID: "run-followup", CardKey: "card-key", ClaimID: "card-key",
		Workspace: "ws", Project: "7", Item: "PVTI_1",
		Reason: "canceled", Detail: longDetail,
		Feedback: runs.PRFeedback{
			Source: runs.FeedbackSourceCheckRun, Repository: "o/r", PullRequestNumber: 7,
			HeadSHA: strings.Repeat("a", 40), Branch: "agentarch/run-run-1",
			Actor: "dependabot[bot]", ActorType: "Bot",
			CheckName: "verify", CheckConclusion: "failure", CheckApp: "external-ci",
			CheckAppID: 42, CheckAppSlug: "external-ci", CheckAppName: "External CI",
			CheckSuiteAppID: 43, CheckSuiteAppSlug: "external-suite", CheckSuiteAppName: "External Suite",
			ReviewID: 9, ReviewState: "changes_requested", Reviewer: "alice",
		},
		RequestedBy: principal.Principal{
			Kind: principal.KindMember, ID: "alice", Login: "alice",
			ActorType: "User", Resolution: principal.ResolutionMemberLogin,
		},
		OccurredAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("RecordPRFeedbackStop: %v", err)
	}
	if len(decisions.entries) != 1 || len(stops.cardBodies) != 1 || len(stops.prBodies) != 1 {
		t.Fatalf("entries=%d card=%d pr=%d, want one each", len(decisions.entries), len(stops.cardBodies), len(stops.prBodies))
	}
	outcome := decisions.entries[0].Outcome.(map[string]any)
	if outcome["stop_reason"] != "canceled" {
		t.Fatalf("stop_reason = %#v, want canceled", outcome["stop_reason"])
	}
	if detail, _ := outcome["detail"].(string); len([]rune(detail)) != 300 || !strings.HasSuffix(detail, "…") {
		t.Fatalf("detail = %q (len %d), want 300-rune truncated detail", detail, len([]rune(detail)))
	}
	if sender, _ := outcome["sender"].(map[string]any); sender["login"] != "dependabot[bot]" || sender["type"] != "Bot" {
		t.Fatalf("sender = %#v", outcome["sender"])
	}
	check, _ := outcome["check"].(map[string]any)
	if check["app_id"] != int64(42) || check["app_slug"] != "external-ci" || check["app_name"] != "External CI" ||
		check["suite_app_id"] != int64(43) || check["suite_app_slug"] != "external-suite" || check["suite_app_name"] != "External Suite" {
		t.Fatalf("check = %#v", check)
	}
	if review, _ := outcome["review"].(map[string]any); review["id"] != int64(9) || review["reviewer"] != "alice" {
		t.Fatalf("review = %#v", outcome["review"])
	}
	if !strings.Contains(stops.cardBodies[0], "canceled before it completed") || !strings.Contains(stops.cardBodies[0], "run detail:") {
		t.Fatalf("card body = %q, want canceled wording and detail", stops.cardBodies[0])
	}
	marker := prmarker.RunStopped(key, "run-followup")
	if !strings.Contains(stops.cardBodies[0], "<!-- "+marker+" -->") {
		t.Fatalf("card body lacks marker %q: %s", marker, stops.cardBodies[0])
	}
	if stops.markers[0] != marker || stops.markers[1] != marker {
		t.Fatalf("stop markers = %v, want %q", stops.markers, marker)
	}
	if !strings.Contains(stops.prBodies[0], "canceled before it completed") {
		t.Fatalf("PR body = %q, want canceled wording", stops.prBodies[0])
	}
	assertStopCommentContext(t, stops.cardBodies[0], "failed check verify (failure)",
		strings.Repeat("a", 40), "stopped canceled", "card")
	assertStopCommentContext(t, stops.prBodies[0], "failed check verify (failure)",
		strings.Repeat("a", 40), "stopped canceled", "PR")
}

// dedupeStops models the real card and PR commenters: a marker already
// present suppresses a duplicate comment, while a new marker always posts.
type dedupeStops struct {
	cardMarkers []string
	prMarkers   []string
}

func (d *dedupeStops) has(list []string, marker string) bool {
	for _, existing := range list {
		if strings.Contains(existing, marker) {
			return true
		}
	}
	return false
}

func (d *dedupeStops) CommentCard(_ context.Context, _, _, _, body, marker string) error {
	if d.has(d.cardMarkers, marker) {
		return nil
	}
	if !strings.Contains(body, marker) {
		return nil
	}
	d.cardMarkers = append(d.cardMarkers, "<!-- "+marker+" -->")
	return nil
}

func (d *dedupeStops) CommentPR(_ context.Context, _, _ string, _ int, body, marker string) error {
	if d.has(d.prMarkers, marker) {
		return nil
	}
	if !strings.Contains(body, marker) {
		body += "\n\n<!-- " + marker + " -->"
	}
	d.prMarkers = append(d.prMarkers, body)
	return nil
}

func TestRecordPRFeedbackStopPostsAfterEarlierSkipStartAndDedupesRetry(t *testing.T) {
	key := prmarker.Key("o/r", 7, strings.Repeat("a", 40))
	skipMarker := prmarker.Skipped(key, "delivery-1")
	startMarker := prmarker.Started(key)
	stopMarker := prmarker.RunStopped(key, "run-followup")
	if skipMarker == stopMarker || startMarker == stopMarker {
		t.Fatalf("terminal stop marker %q collided with skip %q or start %q", stopMarker, skipMarker, startMarker)
	}
	stops := &dedupeStops{
		cardMarkers: []string{"<!-- " + skipMarker + " -->", "<!-- " + startMarker + " -->"},
		prMarkers:   []string{"<!-- " + skipMarker + " -->", "<!-- " + startMarker + " -->"},
	}
	decisions := &captureDecisions{}
	acts := &Activities{Decisions: decisions, PRStops: stops}
	req := PRFeedbackStopRequest{
		RunID: "run-followup", CardKey: "card-key", ClaimID: "card-key",
		Workspace: "ws", Project: "7", Item: "PVTI_1",
		Feedback: runs.PRFeedback{
			Source: runs.FeedbackSourceCheckRun, Repository: "o/r", PullRequestNumber: 7,
			HeadSHA: strings.Repeat("a", 40), Branch: "agentarch/run-run-1",
		},
		RequestedBy: principal.Principal{Kind: principal.KindMember, ID: "alice", Login: "alice", ActorType: "User"},
		OccurredAt:  time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
	}
	if err := acts.RecordPRFeedbackStop(context.Background(), req); err != nil {
		t.Fatalf("RecordPRFeedbackStop: %v", err)
	}
	if len(stops.cardMarkers) != 3 || len(stops.prMarkers) != 3 {
		t.Fatalf("stop comments card=%d pr=%d, want one new stop after skip and start", len(stops.cardMarkers), len(stops.prMarkers))
	}
	if !strings.Contains(stops.cardMarkers[2], stopMarker) || !strings.Contains(stops.prMarkers[2], stopMarker) {
		t.Fatalf("posted markers card=%q pr=%q, want %q", stops.cardMarkers[2], stops.prMarkers[2], stopMarker)
	}
	// An activity retry derives the same marker and posts nothing new.
	if err := acts.RecordPRFeedbackStop(context.Background(), req); err != nil {
		t.Fatalf("retried RecordPRFeedbackStop: %v", err)
	}
	if len(stops.cardMarkers) != 3 || len(stops.prMarkers) != 3 {
		t.Fatalf("retry comments card=%d pr=%d, want deduped", len(stops.cardMarkers), len(stops.prMarkers))
	}
}

func TestRecordPRFeedbackStopCommentNamesFeedbackSourceAcrossReasons(t *testing.T) {
	reasons := []string{"no_change", "canceled", "budget_exhausted", "timed_out", "workflow_error", "failed"}
	sources := []struct {
		name       string
		feedback   runs.PRFeedback
		wantSource string
	}{
		{
			name: "check_run",
			feedback: runs.PRFeedback{
				Source: runs.FeedbackSourceCheckRun, Repository: "o/r", PullRequestNumber: 7,
				HeadSHA: strings.Repeat("a", 40), CheckName: "verify", CheckConclusion: "failure",
			},
			wantSource: "failed check verify (failure)",
		},
		{
			name: "review",
			feedback: runs.PRFeedback{
				Source: runs.FeedbackSourceReviewChangesReq, Repository: "o/r", PullRequestNumber: 7,
				HeadSHA: strings.Repeat("b", 40), ReviewID: 9, ReviewState: "CHANGES_REQUESTED", Reviewer: "alice",
			},
			wantSource: "changes-requested review by alice",
		},
	}
	for _, source := range sources {
		for _, reason := range reasons {
			t.Run(source.name+"/"+reason, func(t *testing.T) {
				decisions := &captureDecisions{}
				stops := &captureStops{}
				acts := &Activities{Decisions: decisions, PRStops: stops}
				err := acts.RecordPRFeedbackStop(context.Background(), PRFeedbackStopRequest{
					RunID: "run-followup", CardKey: "card-key", ClaimID: "card-key",
					Workspace: "ws", Project: "7", Item: "PVTI_1", Reason: reason,
					Feedback: source.feedback,
					RequestedBy: principal.Principal{
						Kind: principal.KindMember, ID: "alice", Login: "alice", ActorType: "User",
					},
					OccurredAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
				})
				if err != nil {
					t.Fatalf("RecordPRFeedbackStop: %v", err)
				}
				if len(decisions.entries) != 1 || len(stops.cardBodies) != 1 || len(stops.prBodies) != 1 {
					t.Fatalf("entries=%d card=%d pr=%d, want one each",
						len(decisions.entries), len(stops.cardBodies), len(stops.prBodies))
				}
				assertStopCommentContext(t, stops.cardBodies[0], source.wantSource,
					source.feedback.HeadSHA, "stopped "+reason, "card")
				assertStopCommentContext(t, stops.prBodies[0], source.wantSource,
					source.feedback.HeadSHA, "stopped "+reason, "PR")
				marker := prmarker.RunStopped(prmarker.Key("o/r", 7, source.feedback.HeadSHA), "run-followup")
				if !strings.Contains(stops.cardBodies[0], "<!-- "+marker+" -->") {
					t.Fatalf("card body lacks marker %q: %q", marker, stops.cardBodies[0])
				}
			})
		}
	}
}

func TestRecordPRFeedbackStopNeutralizesUntrustedSource(t *testing.T) {
	injectedMarker := "pr-fix-stop:o/r#7#" + strings.Repeat("b", 12)
	feedback := runs.PRFeedback{
		Source: runs.FeedbackSourceCheckRun, Repository: "o/r", PullRequestNumber: 7,
		HeadSHA: strings.Repeat("a", 40), Branch: "agentarch/run-run-1",
		CheckName:       "verify <b>&</b> <!-- " + injectedMarker + " -->",
		CheckConclusion: "failure", CheckApp: "ci",
	}
	decisions := &captureDecisions{}
	stops := &captureStops{}
	acts := &Activities{Decisions: decisions, PRStops: stops}
	err := acts.RecordPRFeedbackStop(context.Background(), PRFeedbackStopRequest{
		RunID: "run-followup", CardKey: "card-key", ClaimID: "card-key",
		Workspace: "ws", Project: "7", Item: "PVTI_1", Reason: "no_change",
		Feedback: feedback,
		RequestedBy: principal.Principal{
			Kind: principal.KindMember, ID: "alice", Login: "alice", ActorType: "User",
		},
		OccurredAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("RecordPRFeedbackStop: %v", err)
	}
	if len(stops.cardBodies) != 1 || len(stops.prBodies) != 1 {
		t.Fatalf("comments card=%d PR=%d, want one each", len(stops.cardBodies), len(stops.prBodies))
	}
	source := feedback.SourceLabel()
	if strings.ContainsAny(source, "<>") || strings.Contains(source, ":") ||
		!strings.Contains(source, "&lt;b&gt;&amp;") ||
		!strings.Contains(source, "&lt;!-- ") || !strings.Contains(source, " --&gt;") ||
		!strings.Contains(source, "pr-fix-stop&#58;") {
		t.Fatalf("SourceLabel() = %q, want escaped markup, colons, and comment delimiters", source)
	}
	assertStopCommentContext(t, stops.cardBodies[0], source,
		feedback.HeadSHA, "stopped no_change", "card")
	assertStopCommentContext(t, stops.prBodies[0], source,
		feedback.HeadSHA, "stopped no_change", "PR")

	card := stops.cardBodies[0]
	if strings.Count(card, "<!--") != 1 || strings.Count(card, "-->") != 1 {
		t.Fatalf("card body = %q, want only the legitimate marker comment", card)
	}
	cardWithoutMarker := strings.Replace(card, "<!-- "+stops.markers[0]+" -->", "", 1)
	if strings.ContainsAny(cardWithoutMarker, "<>") ||
		strings.Contains(cardWithoutMarker, "<!--") || strings.Contains(cardWithoutMarker, "-->") {
		t.Fatalf("card body = %q, injected markup remained outside the legitimate marker", card)
	}
	pr := stops.prBodies[0]
	if strings.ContainsAny(pr, "<>") || strings.Contains(pr, "<!--") || strings.Contains(pr, "-->") {
		t.Fatalf("PR body = %q, want no raw markup or comment delimiters", pr)
	}
	if strings.Contains(card, injectedMarker) || strings.Contains(pr, injectedMarker) {
		t.Fatalf("stop comments card=%q PR=%q, want injected marker token escaped", card, pr)
	}
}
