package httpapi_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

type stubDecisions struct {
	filter         ledger.Filter
	entries        []ledger.Entry
	next           string
	calls          int
	questions      []ledger.Question
	questionFilter ledger.QuestionFilter
	questionErr    error
}

func (s *stubDecisions) Append(context.Context, ledger.Entry) (ledger.AppendResult, error) {
	return ledger.AppendResult{}, nil
}

func (s *stubDecisions) List(_ context.Context, filter ledger.Filter) ([]ledger.Entry, string, error) {
	s.calls++
	s.filter = filter
	return s.entries, s.next, nil
}

func (s *stubDecisions) ListQuestions(_ context.Context, filter ledger.QuestionFilter) ([]ledger.Question, error) {
	s.questionFilter = filter
	if s.questionErr != nil {
		return nil, s.questionErr
	}
	return s.questions, nil
}

func TestDecisionsRouteMapsFiltersAndRejectsInvalidRequests(t *testing.T) {
	store := &stubDecisions{
		entries: []ledger.Entry{{ID: "e1", Kind: "intake_resolved", CardKey: "card-ws-1-7-PVTI_1"}},
		next:    "next-token",
	}
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) { d.Decisions = store })

	cases := []struct {
		path string
		want ledger.Filter
	}{
		{"/v1/decisions?card=card-ws-1-7-PVTI_1&limit=2", ledger.Filter{CardKey: "card-ws-1-7-PVTI_1", Limit: 2}},
		{"/v1/decisions?run=run-1", ledger.Filter{RunID: "run-1"}},
		{"/v1/decisions?pull_request=owner/repo%2342", ledger.Filter{PullRequestRepo: "owner/repo", PullRequestNumber: 42}},
	}
	for _, tc := range cases {
		rec := h.do(t, "GET", tc.path, userToken, "", "")
		if rec.Code != 200 {
			t.Fatalf("%s status = %d, want 200: %s", tc.path, rec.Code, rec.Body.String())
		}
		body := decode(t, rec)
		if body["next_cursor"] != "next-token" {
			t.Fatalf("%s next_cursor = %v", tc.path, body["next_cursor"])
		}
		entries, ok := body["entries"].([]any)
		if !ok || len(entries) != 1 {
			t.Fatalf("%s entries = %v, want one", tc.path, body["entries"])
		}
		if store.filter.CardKey != tc.want.CardKey || store.filter.RunID != tc.want.RunID ||
			store.filter.PullRequestRepo != tc.want.PullRequestRepo ||
			store.filter.PullRequestNumber != tc.want.PullRequestNumber ||
			store.filter.Limit != tc.want.Limit {
			t.Fatalf("%s filter = %+v, want %+v", tc.path, store.filter, tc.want)
		}
	}

	invalid := []string{
		"/v1/decisions",
		"/v1/decisions?card=a&run=b",
		"/v1/decisions?pull_request=bad",
		"/v1/decisions?pull_request=o/r%23x",
		"/v1/decisions?card=a&limit=0",
		"/v1/decisions?card=a&limit=201",
		"/v1/decisions?card=a&limit=x",
		"/v1/decisions?card=a&cursor=bogus",
	}
	for _, path := range invalid {
		rec := h.do(t, "GET", path, userToken, "", "")
		if rec.Code != 400 {
			t.Fatalf("%s status = %d, want 400: %s", path, rec.Code, rec.Body.String())
		}
	}
	rec := h.do(t, "GET", "/v1/decisions?card=a", "", "", "")
	if rec.Code != 401 {
		t.Fatalf("missing bearer status = %d, want 401", rec.Code)
	}
	if rec := h.do(t, "GET", "/v1/decisions?card=a", "bogus", "", ""); rec.Code != 401 {
		t.Fatalf("invalid bearer status = %d, want 401", rec.Code)
	}
}

func TestDecisionsRouteSQLFiltersAndPaging(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	store := ledger.New(db.Pool)
	ctx := context.Background()
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	entries := []ledger.Entry{
		{ID: "e1", Kind: "intake_resolved", OccurredAt: base, CardKey: "card-a", RunID: "run-1", PullRequestRepo: "o/r", PullRequestNumber: 4},
		{ID: "e2", Kind: "stage_started", OccurredAt: base.Add(time.Second), CardKey: "card-a", RunID: "run-1"},
		{ID: "e3", Kind: "run_finished", OccurredAt: base.Add(2 * time.Second), CardKey: "card-a", RunID: "run-1", PullRequestRepo: "o/r", PullRequestNumber: 4},
		{ID: "e4", Kind: "run_finished", OccurredAt: base.Add(3 * time.Second), CardKey: "card-b", RunID: "run-2"},
	}
	for _, entry := range entries {
		if _, err := store.Append(ctx, entry); err != nil {
			t.Fatalf("seed %s: %v", entry.ID, err)
		}
	}
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) { d.Decisions = store })

	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		path := "/v1/decisions?card=card-a&limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		rec := h.do(t, "GET", path, userToken, "", "")
		if rec.Code != 200 {
			t.Fatalf("%s status = %d: %s", path, rec.Code, rec.Body.String())
		}
		body := decode(t, rec)
		items, _ := body["entries"].([]any)
		for _, item := range items {
			entry, _ := item.(map[string]any)
			id, _ := entry["id"].(string)
			if seen[id] {
				t.Fatalf("duplicate decision %q across pages", id)
			}
			seen[id] = true
		}
		pages++
		next, _ := body["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
		if pages > 5 {
			t.Fatal("pagination did not terminate")
		}
	}
	if pages != 2 || len(seen) != 3 || !seen["e1"] || !seen["e2"] || !seen["e3"] {
		t.Fatalf("pages = %d, ids = %v, want all three card-a entries across two pages", pages, seen)
	}

	for path, want := range map[string]int{
		"/v1/decisions?run=run-1":            3,
		"/v1/decisions?pull_request=o/r%234": 2,
	} {
		rec := h.do(t, "GET", path, userToken, "", "")
		if rec.Code != 200 {
			t.Fatalf("%s status = %d: %s", path, rec.Code, rec.Body.String())
		}
		body := decode(t, rec)
		if items, _ := body["entries"].([]any); len(items) != want {
			t.Fatalf("%s entries = %v, want %d", path, body["entries"], want)
		}
	}
}

type heldClaims struct{}

func (heldClaims) Acquire(context.Context, cardclaim.AcquireRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, cardclaim.HeldError{Claim: cardclaim.Claim{
		Holder: cardclaim.Holder{Kind: "run", ID: "other-run"},
		State:  cardclaim.StateActive,
	}}
}
func (heldClaims) Renew(context.Context, cardclaim.RenewRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, nil
}
func (heldClaims) Release(context.Context, cardclaim.ReleaseRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, nil
}
func (heldClaims) Verify(context.Context, cardclaim.VerifyRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, nil
}
func (heldClaims) LinkRun(context.Context, cardclaim.RunLink, int) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, nil
}
func (heldClaims) EndRun(context.Context, string) error                             { return nil }
func (heldClaims) LinkPullRequest(context.Context, cardclaim.PullRequestLink) error { return nil }
func (heldClaims) LiveRuns(context.Context, string) (int, error)                    { return 0, nil }
func (heldClaims) LinkIssue(context.Context, cardclaim.IssueLink) error             { return nil }
func (heldClaims) LookupIssue(context.Context, string) (cardclaim.IssueLink, bool, error) {
	return cardclaim.IssueLink{}, false, nil
}

func TestCreateRunHeldCardReturns409WithHolder(t *testing.T) {
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) { d.Claims = heldClaims{} })
	body := validBody[:len(validBody)-1] + `,"external_ref":{"provider":"github","board":"7","item":"PVTI_1"}}`
	rec := h.do(t, "POST", "/v1/runs", userToken, body, "k-held")
	if rec.Code != 409 {
		t.Fatalf("status = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "card_claimed") || !strings.Contains(rec.Body.String(), "run:other-run") {
		t.Fatalf("body = %s, want card_claimed naming the holder", rec.Body.String())
	}
	if generated, _, _ := h.keys.stats(); generated != 0 {
		t.Fatalf("keys minted = %d, want none", generated)
	}
	if starts := h.workflow.started(); len(starts) != 0 {
		t.Fatalf("workflow starts = %d, want none", len(starts))
	}
	all, _ := h.store.All(context.Background())
	if len(all) != 0 {
		t.Fatalf("stored runs = %v, want none", all)
	}
}
