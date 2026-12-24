package handoff

import (
	"context"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/checkstatus"
)

type fakeCheckReader struct {
	checks  []checkstatus.Check
	err     error
	gotRepo string
	gotHead string
}

func (f *fakeCheckReader) List(_ context.Context, repository, headSHA string) ([]checkstatus.Check, error) {
	f.gotRepo = repository
	f.gotHead = headSHA
	if f.err != nil {
		return nil, f.err
	}
	return f.checks, nil
}

func TestHandoffBodyRendersRequiredCheckReadiness(t *testing.T) {
	req := request()
	req.RequiredChecksReadiness = &checkstatus.Readiness{Ready: true, Required: []string{"unit"}}
	body := Body(req)
	if !strings.Contains(body, "- Required checks: **ready**") {
		t.Fatalf("body missing ready line:\n%s", body)
	}

	notReady := checkstatus.Evaluate(
		[]string{"unit", "lint", "verify", "e2e", "missing"},
		[]checkstatus.Check{
			{Name: "unit", Status: "completed", Conclusion: "success"},
			{Name: "lint", Status: "completed", Conclusion: "skipped"},
			{Name: "verify", Status: "completed", Conclusion: "failure"},
			{Name: "e2e", Status: "in_progress"},
		},
	)
	req.RequiredChecksReadiness = &notReady
	body = Body(req)
	for _, want := range []string{
		"- Required checks: **not ready** — ",
		"missing: missing",
		"pending: e2e",
		"skipped: lint",
		"failed: verify",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
}

func TestHandoffEvaluatesRequiredChecksAgainstTargetPullRequest(t *testing.T) {
	reader := &fakeCheckReader{checks: []checkstatus.Check{
		{Name: "unit", Status: "completed", Conclusion: "success"},
	}}
	svc := &Service{Checks: reader}
	req := Request{
		RequiredChecks: []string{"unit"},
		Repository:     "owner/repo",
		TargetPullRequest: &PullRequest{
			URL:        "https://github.com/owner/repo/pull/7",
			HeadCommit: "ABCDEF",
		},
		TargetCommit: "abcdef",
	}
	readiness := svc.evaluateRequiredChecks(context.Background(), req)
	if readiness == nil || !readiness.Ready {
		t.Fatalf("readiness = %+v, want ready", readiness)
	}
	if reader.gotRepo != "owner/repo" || reader.gotHead != "abcdef" {
		t.Fatalf("reader got repo=%q head=%q", reader.gotRepo, reader.gotHead)
	}

	// A missing store fails closed and explains why.
	noStore := (&Service{}).evaluateRequiredChecks(context.Background(), req)
	if noStore == nil || noStore.Ready || noStore.Note == "" || len(noStore.Missing) != 1 {
		t.Fatalf("no-store readiness = %+v, want not ready with note", noStore)
	}

	reader.err = context.DeadlineExceeded
	lookupErr := svc.evaluateRequiredChecks(context.Background(), req)
	if lookupErr == nil || lookupErr.Ready || lookupErr.Note != "check status lookup unavailable" {
		t.Fatalf("lookup-error readiness = %+v", lookupErr)
	}
}

func TestHandoffRoutesVerifyByEvidenceToFailureColumn(t *testing.T) {
	t.Run("required checks not ready", func(t *testing.T) {
		b := &fakeBoard{item: board.Item{Column: "In Progress"}}
		svc := service(&fakeProvider{ws: workspace()}, &fakeTokens{token: "tok"}, b)
		svc.Checks = &fakeCheckReader{checks: []checkstatus.Check{
			{Name: "unit", Status: "completed", Conclusion: "failure"},
		}}
		req := request()
		req.Verification = &Verification{Result: "pass"}
		req.TargetRunID = "target-run"
		req.TargetCommit = "abcdef"
		req.TargetPullRequest = &PullRequest{
			URL: "https://github.com/owner/repo/pull/7", Number: 7, HeadCommit: "abcdef",
		}
		req.RequiredChecks = []string{"unit"}
		outcome, err := svc.Handoff(context.Background(), req)
		if err != nil {
			t.Fatalf("Handoff: %v", err)
		}
		if outcome.Column != "Blocked" || len(b.moves) != 1 || b.moves[0] != "Blocked" {
			t.Fatalf("outcome = %+v moves = %v, want routed to Blocked", outcome, b.moves)
		}
		if len(b.comments) != 1 ||
			!strings.Contains(b.comments[0], `Evidence routing: routed to "Blocked" because required checks are not ready`) ||
			!strings.Contains(b.comments[0], "Required checks: **not ready**") {
			t.Fatalf("comments = %v, want evidence routing and readiness", b.comments)
		}
	})
	t.Run("verification failed", func(t *testing.T) {
		b := &fakeBoard{item: board.Item{Column: "In Progress"}}
		svc := service(&fakeProvider{ws: workspace()}, &fakeTokens{token: "tok"}, b)
		req := request()
		req.Verification = &Verification{Result: "fail"}
		req.TargetRunID = "target-run"
		outcome, err := svc.Handoff(context.Background(), req)
		if err != nil {
			t.Fatalf("Handoff: %v", err)
		}
		if outcome.Column != "Blocked" || len(b.moves) != 1 || b.moves[0] != "Blocked" {
			t.Fatalf("outcome = %+v moves = %v, want routed to Blocked", outcome, b.moves)
		}
		if len(b.comments) != 1 || !strings.Contains(b.comments[0], `verification result is "fail"`) {
			t.Fatalf("comments = %v, want verification failure routing", b.comments)
		}
	})
}

func TestHandoffCommentIncludesRequiredCheckLine(t *testing.T) {
	provider := &fakeProvider{ws: workspace()}
	b := &fakeBoard{item: board.Item{Column: "Todo"}}
	svc := service(provider, &fakeTokens{token: "tok"}, b)
	svc.Checks = &fakeCheckReader{checks: []checkstatus.Check{
		{Name: "unit", Status: "completed", Conclusion: "success"},
		{Name: "lint", Status: "completed", Conclusion: "skipped"},
	}}
	req := request()
	req.PullRequest = &PullRequest{
		URL:        "https://github.com/owner/repo/pull/7",
		Number:     7,
		HeadCommit: "abcdef",
	}
	req.RequiredChecks = []string{"unit", "lint"}
	if _, err := svc.Handoff(context.Background(), req); err != nil {
		t.Fatalf("Handoff: %v", err)
	}
	if len(b.comments) != 1 {
		t.Fatalf("comments = %d, want 1", len(b.comments))
	}
	if !strings.Contains(b.comments[0], "- Required checks: **not ready** — skipped: lint") {
		t.Fatalf("comment missing readiness:\n%s", b.comments[0])
	}
}
