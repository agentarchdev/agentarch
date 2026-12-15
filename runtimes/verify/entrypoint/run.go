package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Verification markers parsed by the platform from the pod log.
const (
	VerificationPassPrefix     = "agentarch-run: verification-pass"
	VerificationFailPrefix     = "agentarch-run: verification-fail"
	VerificationFindingsPrefix = "agentarch-run: verification-findings "
	HeadCommitPrefix           = "agentarch-run: head-commit "
	ResultPrefix               = "agentarch-run: result "
	maxFindingsBytes           = 4096
	maxOutputExcerpt           = 600
)

// CheckResult is one configured check's bounded outcome.
type CheckResult struct {
	Command string `json:"command"`
	Passed  bool   `json:"passed"`
	Output  string `json:"output,omitempty"`
}

// Findings is the bounded JSON emitted after the pass/fail marker.
type Findings struct {
	Checks []CheckResult `json:"checks,omitempty"`
	Review string        `json:"review,omitempty"`
	Issues []string      `json:"issues,omitempty"`
}

// Result is what the verifier reports. HeadCommit is the exact checked commit.
type Result struct {
	Passed     bool
	HeadCommit string
	Findings   Findings
}

// Run checks out the exact target commit, runs the configured checks, asks the
// verifier model for an independent review, and returns the structured result.
// It never edits, commits, pushes or opens a pull request.
func Run(ctx context.Context, cfg Config) (Result, error) {
	if cfg.HTTP == nil {
		cfg.HTTP = http.DefaultClient
	}
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if cfg.Home == "" {
		cfg.Home = defaultHome
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = defaultWorkDir
	}
	if cfg.RepoDir == "" {
		cfg.RepoDir = cfg.WorkDir + "/repo"
	}
	if len(cfg.Checks) == 0 {
		return Result{}, fmt.Errorf("no verify checks are configured")
	}
	if err := writeGitIdentity(cfg); err != nil {
		return Result{}, err
	}
	head, err := checkoutExact(ctx, cfg)
	if err != nil {
		return Result{}, err
	}
	result := Result{Passed: true, HeadCommit: head}
	if !strings.EqualFold(strings.TrimSpace(head), strings.TrimSpace(cfg.TargetCommit)) {
		result.Passed = false
		result.Findings.Issues = append(result.Findings.Issues,
			fmt.Sprintf("checked commit %s does not match target commit %s", head, cfg.TargetCommit))
	}
	if err := runChecks(ctx, cfg, &result); err != nil {
		return Result{}, err
	}
	review, err := reviewWithModel(ctx, cfg, head, result.Findings)
	if err != nil {
		result.Passed = false
		result.Findings.Issues = append(result.Findings.Issues, "model review failed: "+err.Error())
	} else {
		result.Findings.Review = review
	}
	if len(result.Findings.Issues) > 0 {
		result.Passed = false
	}
	return result, nil
}

// writeGitIdentity writes a credential helper that reads GIT_TOKEN at call
// time, so the token is never stored in the checkout's git config.
func writeGitIdentity(cfg Config) error {
	if err := os.MkdirAll(cfg.Home, 0o755); err != nil {
		return fmt.Errorf("create HOME %s: %w", cfg.Home, err)
	}
	helper := filepath.Join(cfg.Home, ".git-credential-agentarch")
	script := "#!/bin/sh\necho username=x-access-token\necho \"password=${GIT_TOKEN}\"\n"
	if err := os.WriteFile(helper, []byte(script), 0o700); err != nil {
		return fmt.Errorf("write git credential helper: %w", err)
	}
	gitconfig := fmt.Sprintf(`[credential]
	helper = %s
[safe]
	directory = *
`, helper)
	if err := os.WriteFile(filepath.Join(cfg.Home, ".gitconfig"), []byte(gitconfig), 0o600); err != nil {
		return fmt.Errorf("write git config: %w", err)
	}
	return nil
}

// checkoutExact fetches and checks out exactly cfg.TargetCommit. It performs
// only local read-only history operations: init, remote add, fetch, checkout
// --detach and rev-parse. No branch, commit, tag or push is issued.
func checkoutExact(ctx context.Context, cfg Config) (string, error) {
	if err := os.MkdirAll(cfg.RepoDir, 0o755); err != nil {
		return "", fmt.Errorf("create checkout dir %s: %w", cfg.RepoDir, err)
	}
	url := cfg.CloneURL
	if url == "" {
		url = "https://github.com/" + cfg.Repository + ".git"
	}
	steps := [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", url},
		{"fetch", "--depth=1", "origin", cfg.TargetCommit},
		{"checkout", "--detach", "-q", "FETCH_HEAD"},
	}
	for _, args := range steps {
		if _, err := runGit(ctx, cfg, args...); err != nil {
			return "", fmt.Errorf("git %s: %w", strings.Join(args[:1], " "), err)
		}
	}
	head, err := runGit(ctx, cfg, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	head = strings.TrimSpace(head)
	if head == "" {
		return "", errors.New("git rev-parse HEAD returned no commit")
	}
	return head, nil
}

func runGit(ctx context.Context, cfg Config, args ...string) (string, error) {
	return execCommand(ctx, cfg, cfg.RepoDir, nil, nil, "git", args...)
}

// execCommand runs one command with a child environment built from the
// runner's own environment, extra entries, and names to remove. Removing a
// name matters for check commands: they must not inherit GIT_TOKEN.
func execCommand(
	ctx context.Context, cfg Config, dir string, extraEnv, unsetEnv []string, name string, args ...string,
) (string, error) {
	env := mergeEnv(os.Environ(), extraEnv, unsetEnv)
	if cfg.Exec != nil {
		return cfg.Exec(ctx, dir, env, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	text := out.String()
	if cfg.Log != nil && text != "" {
		_, _ = io.WriteString(cfg.Log, text)
	}
	if err != nil {
		return text, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return text, nil
}

// mergeEnv returns base with unset names removed and extra entries appended.
func mergeEnv(base, extra, unset []string) []string {
	dropped := make(map[string]bool, len(unset))
	for _, name := range unset {
		dropped[name] = true
	}
	env := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		if dropped[name] {
			continue
		}
		env = append(env, entry)
	}
	return append(env, extra...)
}

// runChecks runs each configured command in the checkout and records bounded
// results. A failing check marks the result failed; an execution error that is
// not a command exit fails the runner.
func runChecks(ctx context.Context, cfg Config, result *Result) error {
	// The runner keeps GIT_TOKEN for its own read-only fetch, but a check is
	// repository code: it gets no repository credential in its environment.
	checkEnv := []string{"HOME=" + cfg.Home, "CI=true"}
	unsetEnv := []string{"GIT_TOKEN"}
	for _, command := range cfg.Checks {
		output, err := execCommand(ctx, cfg, cfg.RepoDir, checkEnv, unsetEnv, "sh", "-c", command)
		passed := err == nil
		check := CheckResult{Command: command, Passed: passed, Output: excerpt(output)}
		result.Findings.Checks = append(result.Findings.Checks, check)
		if !passed {
			result.Passed = false
			result.Findings.Issues = append(result.Findings.Issues,
				fmt.Sprintf("check %q failed", command))
		}
	}
	return nil
}

func excerpt(text string) string {
	text = strings.TrimSpace(text)
	if len(text) <= maxOutputExcerpt {
		return text
	}
	return text[:maxOutputExcerpt] + "…"
}

// reviewWithModel asks the verifier's configured model for an independent
// review of the exact commit through the model gateway.
func reviewWithModel(ctx context.Context, cfg Config, head string, findings Findings) (string, error) {
	diff, _ := runGit(ctx, cfg, "show", "--stat", "--oneline", "--no-renames", head)
	prompt := fmt.Sprintf(
		"You are an independent verifier. Review repository %s at exact commit %s "+
			"(target run %s, pull request %s, card %q). Do not modify anything. "+
			"Report correctness or security issues, or say no issues found.\n\nTask:\n%s\n\nChange summary:\n%s\n\nChecks:\n%s",
		cfg.Repository, head, cfg.TargetRunID, cfg.TargetPRURL, cfg.CardTitle,
		truncate(cfg.Task, 4000), truncate(diff, 4000), summarizeChecks(findings.Checks),
	)
	body := map[string]any{
		"model": cfg.Model,
		"messages": []map[string]string{
			{"role": "user", "content": prompt},
		},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	endpoint := strings.TrimRight(cfg.OpenAIBaseURL, "/") + "/chat/completions"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+cfg.OpenAIAPIKey)
	response, err := cfg.HTTP.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", fmt.Errorf("gateway answered %d: %s", response.StatusCode, excerpt(string(payload)))
	}
	var completion struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(payload, &completion); err != nil {
		return "", fmt.Errorf("decode gateway response: %w", err)
	}
	if len(completion.Choices) == 0 {
		return "", errors.New("gateway returned no choices")
	}
	return strings.TrimSpace(completion.Choices[0].Message.Content), nil
}

func summarizeChecks(checks []CheckResult) string {
	if len(checks) == 0 {
		return "none"
	}
	var b strings.Builder
	for _, check := range checks {
		status := "failed"
		if check.Passed {
			status = "passed"
		}
		fmt.Fprintf(&b, "- %s: %s\n", check.Command, status)
	}
	return strings.TrimSpace(b.String())
}

func truncate(text string, max int) string {
	if len(text) <= max {
		return text
	}
	return text[:max]
}

// WriteMarkers prints the structured markers the platform parses.
func WriteMarkers(w io.Writer, result Result) {
	if result.Passed {
		fmt.Fprintln(w, VerificationPassPrefix)
	} else {
		fmt.Fprintln(w, VerificationFailPrefix)
	}
	if result.HeadCommit != "" {
		fmt.Fprintf(w, "%s%s\n", HeadCommitPrefix, result.HeadCommit)
	}
	findings := BoundFindings(result.Findings)
	if raw, err := json.Marshal(findings); err == nil {
		fmt.Fprintf(w, "%s%s\n", VerificationFindingsPrefix, raw)
	}
	if result.Passed {
		fmt.Fprintf(w, "%sverification passed at %s\n", ResultPrefix, result.HeadCommit)
	} else {
		fmt.Fprintf(w, "%sverification failed at %s\n", ResultPrefix, result.HeadCommit)
	}
}

// BoundFindings trims optional text until the JSON fits the platform bound.
func BoundFindings(findings Findings) Findings {
	bound := findings
	bound.Checks = append([]CheckResult(nil), findings.Checks...)
	for i := range bound.Checks {
		bound.Checks[i].Output = truncate(bound.Checks[i].Output, 240)
	}
	bound.Issues = append([]string(nil), findings.Issues...)
	for {
		raw, _ := json.Marshal(bound)
		if len(raw) <= maxFindingsBytes {
			return bound
		}
		switch {
		case len(bound.Review) > 200:
			bound.Review = bound.Review[:len(bound.Review)/2]
		case len(bound.Issues) > 1:
			bound.Issues = bound.Issues[:len(bound.Issues)-1]
		case len(bound.Checks) > 1:
			bound.Checks = bound.Checks[:len(bound.Checks)-1]
		default:
			bound.Review = ""
			for i := range bound.Checks {
				bound.Checks[i].Output = ""
			}
			raw, _ = json.Marshal(bound)
			if len(raw) > maxFindingsBytes {
				bound.Issues = nil
			}
			return bound
		}
	}
}
