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

	"github.com/agentarchdev/agentarch/internal/runs"
)

// runRuns reads stored runs through the control-plane HTTP API. It never
// connects to Postgres and never prints the bearer token.
func runRuns(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "factoryctl runs: use list or get")
		return 2
	}
	switch args[0] {
	case "list":
		return runRunsList(args[1:], stdout, stderr)
	case "get":
		return runRunsGet(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprintln(stdout, "usage: factoryctl runs list [flags] | factoryctl runs get <run-id> [flags]")
		return 0
	default:
		fmt.Fprintf(stderr, "factoryctl runs: unknown subcommand %q\n", args[0])
		return 2
	}
}

func runRunsList(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("runs list", flag.ContinueOnError)
	flags.SetOutput(stderr)
	workspace := flags.String("workspace", "", "workspace id filter")
	status := flags.String("status", "", "run status filter")
	kind := flags.String("kind", "", "agent kind filter")
	repository := flags.String("repository", "", "repository owner/name filter")
	card := flags.String("card", "", "card key filter")
	limit := flags.Int("limit", 50, "maximum runs to return (1-200)")
	baseURL := flags.String("url", "http://127.0.0.1:8080", "control-plane base URL")
	tokenEnv := flags.String("token-env", "CONTROL_PLANE_DEV_AUTH_TOKEN", "environment variable holding the developer bearer")
	asJSON := flags.Bool("json", false, "print the raw API JSON response")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *limit < 1 || *limit > 200 {
		fmt.Fprintln(stderr, "factoryctl runs list: --limit must be between 1 and 200")
		return 2
	}
	query := url.Values{}
	for key, value := range map[string]string{
		"workspace": *workspace, "status": *status, "kind": *kind,
		"repository": *repository, "card": *card,
	} {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			query.Set(key, trimmed)
		}
	}
	query.Set("limit", strconv.Itoa(*limit))
	body, asProblem, code := fetchFactoryAPI(*baseURL, *tokenEnv, "/v1/runs", query)
	if code != 0 {
		return reportFactoryAPIError("runs list", asProblem, code, stderr)
	}
	if *asJSON {
		fmt.Fprintln(stdout, strings.TrimSpace(string(body)))
		return 0
	}
	var payload struct {
		Runs []runs.RunView `json:"runs"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		fmt.Fprintf(stderr, "factoryctl runs list: decode response: %v\n", err)
		return 1
	}
	for _, run := range payload.Runs {
		fmt.Fprintln(stdout, formatRunLine(run))
	}
	return 0
}

func runRunsGet(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "factoryctl runs get: <run-id> is required")
		return 2
	}
	runID := strings.TrimSpace(args[0])
	if runID == "" || strings.HasPrefix(runID, "-") {
		fmt.Fprintln(stderr, "factoryctl runs get: <run-id> is required before flags")
		return 2
	}
	flags := flag.NewFlagSet("runs get", flag.ContinueOnError)
	flags.SetOutput(stderr)
	baseURL := flags.String("url", "http://127.0.0.1:8080", "control-plane base URL")
	tokenEnv := flags.String("token-env", "CONTROL_PLANE_DEV_AUTH_TOKEN", "environment variable holding the developer bearer")
	asJSON := flags.Bool("json", false, "print the raw API JSON response")
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}
	body, asProblem, code := fetchFactoryAPI(*baseURL, *tokenEnv, "/v1/runs/"+url.PathEscape(runID), nil)
	if code != 0 {
		return reportFactoryAPIError("runs get", asProblem, code, stderr)
	}
	if *asJSON {
		fmt.Fprintln(stdout, strings.TrimSpace(string(body)))
		return 0
	}
	var run runs.RunView
	if err := json.Unmarshal(body, &run); err != nil {
		fmt.Fprintf(stderr, "factoryctl runs get: decode response: %v\n", err)
		return 1
	}
	// The public GET /v1/runs/{id} route omits workspace/repository/agent
	// metadata; print the fields it does return in a readable key=value form.
	fmt.Fprintln(stdout, formatRunLine(run))
	fmt.Fprintf(stdout, "updated=%s", run.UpdatedAt.UTC().Format(time.RFC3339))
	if run.KeyAlias != "" {
		fmt.Fprintf(stdout, " key_alias=%s", run.KeyAlias)
	}
	if run.PodName != "" {
		fmt.Fprintf(stdout, " pod=%s", run.PodName)
	}
	if run.BudgetUSD > 0 {
		fmt.Fprintf(stdout, " budget_usd=%g", run.BudgetUSD)
	}
	if run.Error != nil && strings.TrimSpace(*run.Error) != "" {
		fmt.Fprintf(stdout, " error=%q", *run.Error)
	}
	fmt.Fprintln(stdout)
	return 0
}

func formatRunLine(run runs.RunView) string {
	parts := []string{
		run.ID,
		"status=" + string(run.Status),
		"created=" + run.CreatedAt.UTC().Format(time.RFC3339),
	}
	for _, field := range []struct{ key, value string }{
		{"workspace", run.WorkspaceID},
		{"repository", run.Repository},
		{"kind", run.Kind},
		{"agent", run.Agent},
		{"card", run.CardKey},
		{"stage", run.Stage},
		{"role", run.Role},
	} {
		if strings.TrimSpace(field.value) != "" {
			parts = append(parts, field.key+"="+field.value)
		}
	}
	if run.Attempt > 0 {
		parts = append(parts, "attempt="+strconv.Itoa(run.Attempt))
	}
	if run.PullRequest != nil {
		if run.PullRequest.URL != "" {
			parts = append(parts, "pr="+run.PullRequest.URL)
		} else if run.PullRequest.Number > 0 {
			parts = append(parts, "pr=#"+strconv.Itoa(run.PullRequest.Number))
		}
	}
	if run.Error != nil && strings.TrimSpace(*run.Error) != "" {
		parts = append(parts, "error="+strings.ReplaceAll(*run.Error, "\n", " "))
	}
	return strings.Join(parts, " ")
}

// fetchFactoryAPI issues one authenticated GET and returns the body, or the
// exit code and problem detail the command should report.
func fetchFactoryAPI(baseURL, tokenEnv, path string, query url.Values) ([]byte, string, int) {
	if strings.TrimSpace(baseURL) == "" || strings.TrimSpace(tokenEnv) == "" {
		return nil, "--url and --token-env are required", 2
	}
	token := os.Getenv(tokenEnv)
	if token == "" {
		return nil, fmt.Sprintf("token environment variable %q is empty", tokenEnv), 1
	}
	endpoint, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/") + path)
	if err != nil {
		return nil, fmt.Sprintf("invalid --url: %v", err), 2
	}
	if query != nil {
		endpoint.RawQuery = query.Encode()
	}
	request, err := http.NewRequest(http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, fmt.Sprintf("%v", err), 1
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Sprintf("request failed: %v", err), 1
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return nil, fmt.Sprintf("read response: %v", err), 1
	}
	if response.StatusCode != http.StatusOK {
		var problem struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		}
		if json.Unmarshal(body, &problem) == nil && (problem.Detail != "" || problem.Title != "") {
			return body, fmt.Sprintf("%d %s: %s", response.StatusCode, problem.Title, problem.Detail), 1
		}
		return body, fmt.Sprintf("%d %s", response.StatusCode, http.StatusText(response.StatusCode)), 1
	}
	return body, "", 0
}

func reportFactoryAPIError(command, detail string, code int, stderr io.Writer) int {
	fmt.Fprintf(stderr, "factoryctl %s: %s\n", command, detail)
	return code
}
