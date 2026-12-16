package workflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/principal"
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
}
