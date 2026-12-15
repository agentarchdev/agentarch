package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/ledger"
)

// decisionList mirrors the GET /v1/decisions response.
type decisionList struct {
	Entries    []ledger.Entry `json:"entries"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

// runLedger reads one decision-ledger view through the control-plane HTTP API.
// It never connects to Postgres and never prints the bearer token.
func runLedger(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("ledger", flag.ContinueOnError)
	flags.SetOutput(stderr)
	card := flags.String("card", "", "card key to list decisions for")
	runID := flags.String("run", "", "run id to list decisions for")
	pr := flags.String("pr", "", "pull request owner/repo#number to list decisions for")
	baseURL := flags.String("url", "http://127.0.0.1:8080", "control-plane base URL")
	tokenEnv := flags.String("token-env", "CONTROL_PLANE_DEV_AUTH_TOKEN", "environment variable holding the developer bearer")
	limit := flags.Int("limit", 0, "maximum entries per page (default 50, max 200)")
	cursor := flags.String("cursor", "", "opaque cursor from a previous page")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	set := 0
	for _, value := range []string{*card, *runID, *pr} {
		if strings.TrimSpace(value) != "" {
			set++
		}
	}
	if set != 1 {
		fmt.Fprintln(stderr, "factoryctl ledger: exactly one of --card, --run, or --pr is required")
		return 2
	}
	if *limit != 0 && (*limit < 1 || *limit > 200) {
		fmt.Fprintln(stderr, "factoryctl ledger: --limit must be between 1 and 200")
		return 2
	}
	if strings.TrimSpace(*tokenEnv) == "" {
		fmt.Fprintln(stderr, "factoryctl ledger: --token-env is required")
		return 2
	}
	token := os.Getenv(*tokenEnv)
	if token == "" {
		fmt.Fprintf(stderr, "factoryctl ledger: token environment variable %q is empty\n", *tokenEnv)
		return 1
	}
	if strings.TrimSpace(*baseURL) == "" {
		fmt.Fprintln(stderr, "factoryctl ledger: --url is required")
		return 2
	}

	endpoint, err := url.Parse(strings.TrimRight(strings.TrimSpace(*baseURL), "/") + "/v1/decisions")
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl ledger: invalid --url: %v\n", err)
		return 2
	}
	query := endpoint.Query()
	switch {
	case strings.TrimSpace(*card) != "":
		query.Set("card", strings.TrimSpace(*card))
	case strings.TrimSpace(*runID) != "":
		query.Set("run", strings.TrimSpace(*runID))
	default:
		query.Set("pull_request", strings.TrimSpace(*pr))
	}
	if *limit > 0 {
		query.Set("limit", strconv.Itoa(*limit))
	}
	if strings.TrimSpace(*cursor) != "" {
		query.Set("cursor", strings.TrimSpace(*cursor))
	}
	endpoint.RawQuery = query.Encode()

	request, err := http.NewRequest(http.MethodGet, endpoint.String(), nil)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl ledger: %v\n", err)
		return 1
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl ledger: request failed: %v\n", err)
		return 1
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl ledger: read response: %v\n", err)
		return 1
	}
	if response.StatusCode != http.StatusOK {
		var problem struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		}
		if json.Unmarshal(body, &problem) == nil && (problem.Detail != "" || problem.Title != "") {
			fmt.Fprintf(stderr, "factoryctl ledger: %d %s: %s\n", response.StatusCode, problem.Title, problem.Detail)
		} else {
			fmt.Fprintf(stderr, "factoryctl ledger: %d %s\n", response.StatusCode, http.StatusText(response.StatusCode))
		}
		return 1
	}
	var list decisionList
	if err := json.Unmarshal(body, &list); err != nil {
		fmt.Fprintf(stderr, "factoryctl ledger: decode response: %v\n", err)
		return 1
	}
	for _, entry := range list.Entries {
		fmt.Fprintln(stdout, formatDecisionLine(entry))
	}
	if strings.TrimSpace(list.NextCursor) != "" {
		fmt.Fprintln(stdout, "next_cursor="+list.NextCursor)
	}
	return 0
}

// formatDecisionLine renders one entry as a readable line carrying timestamp,
// kind, actor, links, outcome, and why.
func formatDecisionLine(entry ledger.Entry) string {
	parts := []string{entry.OccurredAt.UTC().Format(time.RFC3339), entry.Kind}
	if actor := formatDecisionActor(entry); actor != "" {
		parts = append(parts, "actor="+actor)
	}
	var links []string
	if entry.CardKey != "" {
		links = append(links, "card="+entry.CardKey)
	}
	if entry.RunID != "" {
		links = append(links, "run="+entry.RunID)
	}
	if entry.PullRequestRepo != "" || entry.PullRequestNumber != 0 {
		pr := entry.PullRequestRepo + "#" + strconv.FormatInt(entry.PullRequestNumber, 10)
		links = append(links, "pr="+pr)
	}
	if len(links) > 0 {
		parts = append(parts, "links="+strings.Join(links, ","))
	}
	if entry.Outcome != nil {
		if encoded, err := json.Marshal(entry.Outcome); err == nil {
			parts = append(parts, "outcome="+string(encoded))
		}
	}
	if entry.Why != "" {
		parts = append(parts, "why="+strings.ReplaceAll(entry.Why, "\n", " "))
	}
	return strings.Join(parts, " ")
}

func formatDecisionActor(entry ledger.Entry) string {
	var pieces []string
	if entry.ActorKind != "" {
		pieces = append(pieces, entry.ActorKind)
	}
	if entry.ActorID != "" {
		pieces = append(pieces, entry.ActorID)
	}
	if entry.ActorLogin != "" {
		pieces = append(pieces, entry.ActorLogin)
	}
	return strings.Join(pieces, ":")
}
