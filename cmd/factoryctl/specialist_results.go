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

	"github.com/agentarchdev/agentarch/internal/specialist"
)

// runSpecialistResults reads stored specialist workflow results through the
// control-plane HTTP API for one card or one repository/PR/head.
func runSpecialistResults(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("specialist-results", flag.ContinueOnError)
	flags.SetOutput(stderr)
	card := flags.String("card", "", "card key to list results for")
	repository := flags.String("repository", "", "repository owner/name for a cardless head lookup")
	pullRequest := flags.Int("pull-request", 0, "pull request number for a cardless head lookup")
	head := flags.String("head", "", "head commit SHA for a cardless head lookup")
	recent := flags.Bool("recent", false, "list recent results across cards and pull requests")
	workspace := flags.String("workspace", "", "workspace filter for the recent view")
	since := flags.String("since", "", "recent window start as RFC 3339 (default: seven days ago)")
	limit := flags.Int("limit", 50, "maximum results (1-200)")
	baseURL := flags.String("url", "http://127.0.0.1:8080", "control-plane base URL")
	tokenEnv := flags.String("token-env", "CONTROL_PLANE_DEV_AUTH_TOKEN", "environment variable holding the developer bearer")
	asJSON := flags.Bool("json", false, "print the raw API JSON response")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	cardValue := strings.TrimSpace(*card)
	repoValue := strings.ToLower(strings.TrimSpace(*repository))
	headValue := strings.ToLower(strings.TrimSpace(*head))
	workspaceValue := strings.TrimSpace(*workspace)
	sinceValue := strings.TrimSpace(*since)
	recentMode := *recent || workspaceValue != "" || sinceValue != ""
	if recentMode {
		if cardValue != "" || repoValue != "" || *pullRequest > 0 || headValue != "" {
			fmt.Fprintln(stderr, "factoryctl specialist-results: use either recent/workspace/since or --card and head filters, not both")
			return 2
		}
	} else {
		if cardValue == "" && (repoValue == "" || *pullRequest <= 0 || headValue == "") {
			fmt.Fprintln(stderr, "factoryctl specialist-results: --card, --recent, or --repository with --pull-request and --head, is required")
			return 2
		}
		if cardValue != "" && (repoValue != "" || *pullRequest > 0 || headValue != "") {
			fmt.Fprintln(stderr, "factoryctl specialist-results: use either --card or repository/pull-request/head, not both")
			return 2
		}
	}
	if *limit < 1 || *limit > 200 {
		fmt.Fprintln(stderr, "factoryctl specialist-results: --limit must be between 1 and 200")
		return 2
	}
	if strings.TrimSpace(*tokenEnv) == "" || strings.TrimSpace(*baseURL) == "" {
		fmt.Fprintln(stderr, "factoryctl specialist-results: --url and --token-env are required")
		return 2
	}
	token := os.Getenv(*tokenEnv)
	if token == "" {
		fmt.Fprintf(stderr, "factoryctl specialist-results: token environment variable %q is empty\n", *tokenEnv)
		return 1
	}
	endpoint, err := url.Parse(strings.TrimRight(strings.TrimSpace(*baseURL), "/") + "/v1/specialist-results")
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl specialist-results: invalid --url: %v\n", err)
		return 2
	}
	query := endpoint.Query()
	switch {
	case recentMode:
		query.Set("recent", "true")
		if workspaceValue != "" {
			query.Set("workspace", workspaceValue)
		}
		if sinceValue != "" {
			query.Set("since", sinceValue)
		}
	case cardValue != "":
		query.Set("card", cardValue)
	default:
		query.Set("repository", repoValue)
		query.Set("pull_request", strconv.Itoa(*pullRequest))
		query.Set("head", headValue)
	}
	query.Set("limit", strconv.Itoa(*limit))
	endpoint.RawQuery = query.Encode()
	request, err := http.NewRequest(http.MethodGet, endpoint.String(), nil)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl specialist-results: %v\n", err)
		return 1
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl specialist-results: request failed: %v\n", err)
		return 1
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl specialist-results: read response: %v\n", err)
		return 1
	}
	if response.StatusCode != http.StatusOK {
		var problem struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		}
		if json.Unmarshal(body, &problem) == nil && (problem.Detail != "" || problem.Title != "") {
			fmt.Fprintf(stderr, "factoryctl specialist-results: %d %s: %s\n", response.StatusCode, problem.Title, problem.Detail)
		} else {
			fmt.Fprintf(stderr, "factoryctl specialist-results: %d %s\n", response.StatusCode, http.StatusText(response.StatusCode))
		}
		return 1
	}
	if *asJSON {
		fmt.Fprintln(stdout, strings.TrimSpace(string(body)))
		return 0
	}
	var payload struct {
		Results []specialist.Record `json:"results"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		fmt.Fprintf(stderr, "factoryctl specialist-results: decode response: %v\n", err)
		return 1
	}
	for _, record := range payload.Results {
		fmt.Fprintf(stdout, "%s workflow=%s version=%s trigger=%s trigger_key=%s status=%s created=%s",
			record.ID, record.Workflow, record.WorkflowVersion, record.Trigger, record.TriggerKey,
			record.Status, record.CreatedAt.UTC().Format(time.RFC3339),
		)
		if record.Repository != "" {
			fmt.Fprintf(stdout, " repository=%s", record.Repository)
		}
		if record.PullRequestNumber > 0 {
			fmt.Fprintf(stdout, " pull_request=%d", record.PullRequestNumber)
		}
		if record.HeadSHA != "" {
			fmt.Fprintf(stdout, " head=%s", record.HeadSHA)
		}
		for _, step := range record.Result.Steps {
			fmt.Fprintf(stdout, " step=%s:%s(%s)", step.Agent, step.Result, step.RunID)
		}
		fmt.Fprintln(stdout)
	}
	return 0
}
