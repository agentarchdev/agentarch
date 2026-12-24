package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/factoryreport"
)

func TestStatsCommandRequestsReportAndPrintsSummary(t *testing.T) {
	const token = "super-secret-stats-token"
	var gotAuth, gotPath string
	var gotQuery url.Values
	median := 90.0
	wait := 60.0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(factoryreport.Report{
			Workspace: "ws-1",
			Since:     time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
			Until:     time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC),
			Runs: factoryreport.RunSummary{
				Total: 4, ByKind: map[string]int{"coding": 3, "verify": 1},
				ByStatus:            map[string]int{"succeeded": 3, "failed": 1},
				CodingFirstTryTotal: 2, CodingFirstTrySucceeded: 1, CodingFirstTrySuccessRate: 0.5,
				FollowUpRuns: 1,
			},
			Cards: factoryreport.CardSummary{
				Started: 2, WithRework: 1, ReworkRate: 0.5, MeanAttempts: 1.5,
				ReworkEvents: 1, ReworkStops: 1,
			},
			Verification: factoryreport.VerificationSummary{
				Total: 2, Passed: 1, Failed: 1, PassRate: 0.5,
				FirstTryTotal: 1, FirstTryPassed: 1, FirstTryPassRate: 1,
			},
			PullRequests: factoryreport.PullRequestSummary{Opened: 2, Merged: 1, MedianOpenToMergeSeconds: &median},
			HumanGates:   factoryreport.HumanGateSummary{Approvals: 1, Refusals: 1, MedianWaitSeconds: &wait},
			Lessons:      factoryreport.LessonSummary{CitedRuns: 1, Citations: 2, Unique: 1, ByLesson: map[string]int{"L-2": 2, "L-1": 1}},
			Queue:        factoryreport.QueueSummary{Queued: 1, Dispatched: 2, MedianWaitSeconds: &wait, OldestQueuedSeconds: &median},
			Cost: factoryreport.CostSummary{
				RecordedUSD: 0.65, BudgetedUSD: 5.5, KnownRuns: 2, NotReportedRuns: 1,
				KnownLeaderTurns: 1, NotReportedLeaderTurns: 1, CostPerMergedPRUSD: &median,
				SpendNotReported: []factoryreport.SpendNotReported{{
					Kind: "run", RunID: "run-9", CardKey: "card-a", Note: "spend not yet reported",
				}},
			},
		})
	}))
	defer server.Close()
	t.Setenv("TEST_STATS_TOKEN", token)

	var stdout, stderr bytes.Buffer
	code := run([]string{
		"stats", "--url", server.URL, "--token-env", "TEST_STATS_TOKEN",
		"--workspace", "ws-1", "--since", "2026-04-01T00:00:00Z", "--until", "2026-04-02T00:00:00Z",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("stats = %d; stderr %s", code, stderr.String())
	}
	if gotPath != "/v1/reports/factory" || gotAuth != "Bearer "+token {
		t.Fatalf("path=%q auth=%q", gotPath, gotAuth)
	}
	if gotQuery.Get("workspace") != "ws-1" ||
		gotQuery.Get("since") != "2026-04-01T00:00:00Z" ||
		gotQuery.Get("until") != "2026-04-02T00:00:00Z" {
		t.Fatalf("query = %v", gotQuery)
	}
	out := stdout.String()
	for _, want := range []string{
		"workspace: ws-1",
		"runs: total=4 coding_first_try=1/2 (50.0%) follow_ups=1",
		"runs_by_kind: coding=3 verify=1",
		"runs_by_status: failed=1 succeeded=3",
		"cards: started=2 with_rework=1 rework_rate=50.0% mean_attempts=1.50 rework_events=1 rework_stops=1",
		"verify: passed=1 failed=1 pending=0 pass_rate=50.0% first_try=1/1 (100.0%)",
		"pull_requests: opened=2 merged=1 median_open_to_merge=1m30s",
		"human_gates: approvals=1 refusals=1 escalations=0 pending=0 median_wait=1m0s median_pending_wait=-",
		"lessons: cited_runs=1 citations=2 unique=1 near_expiry=0 expired=0 uncited=0 recurrence_events=0",
		"lessons_by_id: L-1=1 L-2=2",
		"queue: queued=1 dispatched=2 median_wait=1m0s oldest_queued=1m30s",
		"cost: recorded_usd=0.6500 budgeted_usd=5.5000 known_runs=2 not_reported_runs=1 known_leader_turns=1 not_reported_leader_turns=1 cost_per_merged_pr=$90.0000",
		"spend_not_reported: kind=run run=run-9 card=card-a stage=- turn=0 note=spend not yet reported",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, token) || strings.Contains(stderr.String(), token) {
		t.Fatal("token was printed to the terminal")
	}
}

func TestStatsCommandAcceptsRelativeSinceAndJSONOutput(t *testing.T) {
	var gotQuery url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"runs":{"total":1}}`))
	}))
	defer server.Close()
	t.Setenv("TEST_STATS_TOKEN", "token")

	var stdout, stderr bytes.Buffer
	code := run([]string{
		"stats", "--url", server.URL, "--token-env", "TEST_STATS_TOKEN",
		"--since", "7d", "--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("stats = %d; stderr %s", code, stderr.String())
	}
	if stdout.String() != "{\"runs\":{\"total\":1}}\n" {
		t.Fatalf("json stdout = %q", stdout.String())
	}
	if gotQuery.Get("workspace") != "" || gotQuery.Get("until") != "" {
		t.Fatalf("query unexpectedly set workspace/until: %v", gotQuery)
	}
	since, err := time.Parse(time.RFC3339, gotQuery.Get("since"))
	if err != nil {
		t.Fatalf("since = %q: %v", gotQuery.Get("since"), err)
	}
	if delta := time.Since(since); delta < 7*24*time.Hour-time.Minute || delta > 7*24*time.Hour+time.Minute {
		t.Fatalf("since delta = %s, want about 7d", delta)
	}
}

func TestStatsCommandValidationAndErrorResponses(t *testing.T) {
	var stdout, stderr bytes.Buffer
	cases := []struct {
		args []string
		want int
	}{
		{[]string{"stats", "--since", "not-a-time"}, 2},
		{[]string{"stats", "--since", "-1d"}, 2},
		{[]string{"stats", "--since", "0d"}, 2},
		{[]string{"stats", "--until", "not-a-time"}, 2},
		{[]string{"stats", "--token-env", ""}, 2},
	}
	for _, tc := range cases {
		if code := run(tc.args, &stdout, &stderr); code != tc.want {
			t.Fatalf("run(%v) = %d, want %d; stderr %s", tc.args, code, tc.want, stderr.String())
		}
	}
	t.Setenv("EMPTY_STATS_TOKEN", "")
	if code := run([]string{"stats", "--token-env", "EMPTY_STATS_TOKEN"}, &stdout, &stderr); code != 1 {
		t.Fatalf("empty token code = %d, want 1", code)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"title":"Bad Request","detail":"since must be before until"}`))
	}))
	defer server.Close()
	t.Setenv("TEST_STATS_TOKEN", "token")
	stderr.Reset()
	if code := run([]string{"stats", "--url", server.URL, "--token-env", "TEST_STATS_TOKEN"}, &stdout, &stderr); code != 1 {
		t.Fatalf("error response code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "since must be before until") {
		t.Fatalf("stderr = %q, want the API detail", stderr.String())
	}
}
