package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factoryreport"
)

// runStats reads the factory outcome scoreboard through the control-plane
// HTTP API. It never connects to Postgres and never prints the bearer token.
func runStats(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("stats", flag.ContinueOnError)
	flags.SetOutput(stderr)
	workspace := flags.String("workspace", "", "workspace id to report (default: all workspaces)")
	since := flags.String("since", "", "window start: RFC 3339 or a positive duration like 24h or 7d")
	until := flags.String("until", "", "window end as an RFC 3339 timestamp (default: now)")
	baseURL := flags.String("url", "http://127.0.0.1:8080", "control-plane base URL")
	tokenEnv := flags.String("token-env", "CONTROL_PLANE_DEV_AUTH_TOKEN", "environment variable holding the developer bearer")
	asJSON := flags.Bool("json", false, "print the raw API JSON response")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*tokenEnv) == "" {
		fmt.Fprintln(stderr, "factoryctl stats: --token-env is required")
		return 2
	}
	if strings.TrimSpace(*baseURL) == "" {
		fmt.Fprintln(stderr, "factoryctl stats: --url is required")
		return 2
	}
	now := time.Now().UTC()
	var sinceTime, untilTime time.Time
	if strings.TrimSpace(*since) != "" {
		parsed, err := parseStatsSince(*since, now)
		if err != nil {
			fmt.Fprintf(stderr, "factoryctl stats: --since %v\n", err)
			return 2
		}
		sinceTime = parsed
	}
	if strings.TrimSpace(*until) != "" {
		parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(*until))
		if err != nil {
			fmt.Fprintln(stderr, "factoryctl stats: --until must be an RFC 3339 timestamp")
			return 2
		}
		untilTime = parsed
	}
	token := os.Getenv(*tokenEnv)
	if token == "" {
		fmt.Fprintf(stderr, "factoryctl stats: token environment variable %q is empty\n", *tokenEnv)
		return 1
	}

	endpoint, err := url.Parse(strings.TrimRight(strings.TrimSpace(*baseURL), "/") + "/v1/reports/factory")
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl stats: invalid --url: %v\n", err)
		return 2
	}
	query := endpoint.Query()
	if value := strings.TrimSpace(*workspace); value != "" {
		query.Set("workspace", value)
	}
	if !sinceTime.IsZero() {
		query.Set("since", sinceTime.UTC().Format(time.RFC3339))
	}
	if !untilTime.IsZero() {
		query.Set("until", untilTime.UTC().Format(time.RFC3339))
	}
	endpoint.RawQuery = query.Encode()

	request, err := http.NewRequest(http.MethodGet, endpoint.String(), nil)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl stats: %v\n", err)
		return 1
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl stats: request failed: %v\n", err)
		return 1
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl stats: read response: %v\n", err)
		return 1
	}
	if response.StatusCode != http.StatusOK {
		var problem struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		}
		if json.Unmarshal(body, &problem) == nil && (problem.Detail != "" || problem.Title != "") {
			fmt.Fprintf(stderr, "factoryctl stats: %d %s: %s\n", response.StatusCode, problem.Title, problem.Detail)
		} else {
			fmt.Fprintf(stderr, "factoryctl stats: %d %s\n", response.StatusCode, http.StatusText(response.StatusCode))
		}
		return 1
	}
	if *asJSON {
		fmt.Fprintln(stdout, strings.TrimSpace(string(body)))
		return 0
	}
	var report factoryreport.Report
	if err := json.Unmarshal(body, &report); err != nil {
		fmt.Fprintf(stderr, "factoryctl stats: decode response: %v\n", err)
		return 1
	}
	printFactoryReport(stdout, report)
	return 0
}

func parseStatsSince(raw string, now time.Time) (time.Time, error) {
	value := strings.TrimSpace(raw)
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed, nil
	}
	duration := 0 * time.Hour
	if strings.HasSuffix(value, "d") {
		days, err := strconv.Atoi(strings.TrimSuffix(value, "d"))
		if err != nil || days <= 0 {
			return time.Time{}, fmt.Errorf("must be an RFC 3339 timestamp or a positive duration like 24h or 7d")
		}
		duration = time.Duration(days) * 24 * time.Hour
	} else {
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed <= 0 {
			return time.Time{}, fmt.Errorf("must be an RFC 3339 timestamp or a positive duration like 24h or 7d")
		}
		duration = parsed
	}
	return now.Add(-duration), nil
}

func printFactoryReport(w io.Writer, report factoryreport.Report) {
	workspace := strings.TrimSpace(report.Workspace)
	if workspace == "" {
		workspace = "all"
	}
	fmt.Fprintf(w, "window: %s .. %s\n", report.Since.UTC().Format(time.RFC3339), report.Until.UTC().Format(time.RFC3339))
	fmt.Fprintf(w, "workspace: %s\n", workspace)
	fmt.Fprintf(w, "runs: total=%d coding_first_try=%d/%d (%.1f%%) follow_ups=%d\n",
		report.Runs.Total,
		report.Runs.CodingFirstTrySucceeded, report.Runs.CodingFirstTryTotal,
		report.Runs.CodingFirstTrySuccessRate*100,
		report.Runs.FollowUpRuns,
	)
	fmt.Fprintf(w, "runs_by_kind: %s\n", formatCountMap(report.Runs.ByKind))
	fmt.Fprintf(w, "runs_by_status: %s\n", formatCountMap(report.Runs.ByStatus))
	fmt.Fprintf(w, "cards: started=%d with_rework=%d rework_rate=%.1f%% mean_attempts=%.2f rework_events=%d rework_stops=%d\n",
		report.Cards.Started, report.Cards.WithRework,
		report.Cards.ReworkRate*100, report.Cards.MeanAttempts,
		report.Cards.ReworkEvents, report.Cards.ReworkStops,
	)
	fmt.Fprintf(w, "verify: passed=%d failed=%d pending=%d pass_rate=%.1f%% first_try=%d/%d (%.1f%%)\n",
		report.Verification.Passed, report.Verification.Failed, report.Verification.Pending,
		report.Verification.PassRate*100,
		report.Verification.FirstTryPassed, report.Verification.FirstTryTotal,
		report.Verification.FirstTryPassRate*100,
	)
	fmt.Fprintf(w, "pull_requests: opened=%d merged=%d median_open_to_merge=%s\n",
		report.PullRequests.Opened, report.PullRequests.Merged,
		formatOptionalSeconds(report.PullRequests.MedianOpenToMergeSeconds),
	)
	fmt.Fprintf(w, "human_gates: approvals=%d refusals=%d escalations=%d pending=%d median_wait=%s median_pending_wait=%s\n",
		report.HumanGates.Approvals, report.HumanGates.Refusals,
		report.HumanGates.Escalations, report.HumanGates.Pending,
		formatOptionalSeconds(report.HumanGates.MedianWaitSeconds),
		formatOptionalSeconds(report.HumanGates.MedianPendingWaitSeconds),
	)
	fmt.Fprintf(w, "lessons: cited_runs=%d citations=%d unique=%d near_expiry=%d expired=%d uncited=%d recurrence_events=%d\n",
		report.Lessons.CitedRuns, report.Lessons.Citations, report.Lessons.Unique,
		report.Lessons.NearExpiry, report.Lessons.Expired, report.Lessons.Uncited, report.Lessons.RecurrenceEvents,
	)
	fmt.Fprintf(w, "queue: queued=%d dispatched=%d median_wait=%s oldest_queued=%s\n",
		report.Queue.Queued, report.Queue.Dispatched,
		formatOptionalSeconds(report.Queue.MedianWaitSeconds),
		formatOptionalSeconds(report.Queue.OldestQueuedSeconds),
	)
	fmt.Fprintf(w, "specialists: total=%d passed=%d failed=%d pass_rate=%.1f%% recorded_usd=%.4f unknown_spend=%d\n",
		report.Specialists.Total, report.Specialists.Passed, report.Specialists.Failed,
		report.Specialists.PassRate*100, report.Specialists.RecordedUSD, report.Specialists.UnknownSpend,
	)
	workflowNames := make([]string, 0, len(report.Specialists.ByWorkflow))
	for name := range report.Specialists.ByWorkflow {
		workflowNames = append(workflowNames, name)
	}
	sort.Strings(workflowNames)
	for _, name := range workflowNames {
		item := report.Specialists.ByWorkflow[name]
		fmt.Fprintf(w, "specialist_workflow: name=%s total=%d passed=%d failed=%d pass_rate=%.1f%% spend_usd=%.4f spend_known=%t\n",
			name, item.Total, item.Passed, item.Failed, item.PassRate*100, item.SpendUSD, item.SpendKnown,
		)
	}
	if len(report.Lessons.ByLesson) > 0 {
		fmt.Fprintf(w, "lessons_by_id: %s\n", formatCountMap(report.Lessons.ByLesson))
	}
	fmt.Fprintf(w, "cost: recorded_usd=%.4f budgeted_usd=%.4f known_runs=%d not_reported_runs=%d known_leader_turns=%d not_reported_leader_turns=%d cost_per_merged_pr=%s\n",
		report.Cost.RecordedUSD, report.Cost.BudgetedUSD,
		report.Cost.KnownRuns, report.Cost.NotReportedRuns,
		report.Cost.KnownLeaderTurns, report.Cost.NotReportedLeaderTurns,
		formatOptionalUSD(report.Cost.CostPerMergedPRUSD),
	)
	for _, row := range report.Cost.SpendNotReported {
		fmt.Fprintf(w, "spend_not_reported: kind=%s run=%s card=%s stage=%s turn=%d note=%s\n",
			row.Kind, blankDash(row.RunID), blankDash(row.CardKey), blankDash(row.Stage), row.Turn, row.Note,
		)
	}
}

func formatCountMap(values map[string]int) string {
	if len(values) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", key, values[key]))
	}
	return strings.Join(parts, " ")
}

func formatOptionalSeconds(seconds *float64) string {
	if seconds == nil {
		return "-"
	}
	return (time.Duration(*seconds * float64(time.Second))).Round(time.Second).String()
}

func formatOptionalUSD(usd *float64) string {
	if usd == nil {
		return "-"
	}
	return fmt.Sprintf("$%.4f", *usd)
}

func blankDash(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return value
}
