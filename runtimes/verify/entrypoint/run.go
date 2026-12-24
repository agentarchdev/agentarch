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
	"unicode/utf8"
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
	// Review prompt bounds. The task and change summary are short; the diff
	// tries to carry the whole patch, and every truncated section carries an
	// explicit marker so the model knows context is missing.
	maxPromptTaskBytes    = 4000
	maxPromptSummaryBytes = 4000
	maxPromptDiffBytes    = 16000
)

// CheckResult is one configured check's bounded outcome.
type CheckResult struct {
	Command string `json:"command"`
	Passed  bool   `json:"passed"`
	Output  string `json:"output,omitempty"`
}

// IssueFinding is one model-reported issue with bounded location and evidence.
type IssueFinding struct {
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Evidence string `json:"evidence,omitempty"`
	Message  string `json:"message"`
}

// Findings is the bounded JSON emitted after the pass/fail marker. Issues
// keeps the check/harness failures; Findings is the structured model rubric,
// with explicit checked-and-fine and not-sure lists. Truncated records that a
// model-rubric bound had to be applied and must fail closed; it is not set for
// bounded check-output excerpts.
type Findings struct {
	Rubric         string         `json:"rubric,omitempty"`
	Checks         []CheckResult  `json:"checks,omitempty"`
	Review         string         `json:"review,omitempty"`
	Issues         []string       `json:"issues,omitempty"`
	Findings       []IssueFinding `json:"findings,omitempty"`
	CheckedAndFine []string       `json:"checked_and_fine,omitempty"`
	NotSure        []string       `json:"not_sure,omitempty"`
	Truncated      bool           `json:"truncated,omitempty"`
}

const (
	rubricVersion     = "v1"
	maxRubricFindings = 20
	maxRubricChecked  = 20
	maxRubricNotSure  = 20
	maxRubricMessage  = 300
	maxRubricFile     = 300
	maxRubricEvidence = 1000
	maxRubricLine     = 1000000
	maxReviewBytes    = 4000
)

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
	if ctxErr := ctx.Err(); ctxErr != nil {
		result.Passed = false
		result.Findings.Issues = append(result.Findings.Issues, "model review skipped: "+contextIssue(ctxErr))
	} else if rubric, err := reviewWithModel(ctx, cfg, head, result.Findings); err != nil {
		result.Passed = false
		result.Findings.Issues = append(result.Findings.Issues, "model review failed: "+err.Error())
	} else {
		result.Findings.Review = rubric.Review
		if rubric.Structured {
			result.Findings.Rubric = rubricVersion
			result.Findings.Findings = rubric.Findings
			result.Findings.CheckedAndFine = rubric.CheckedAndFine
			result.Findings.NotSure = rubric.NotSure
			for _, finding := range rubric.Findings {
				result.Findings.Issues = append(result.Findings.Issues, finding.Message)
			}
			for _, unsure := range rubric.NotSure {
				result.Findings.Issues = append(result.Findings.Issues, "verifier is not sure: "+unsure)
			}
			if strings.TrimSpace(rubric.Review) == "" {
				result.Findings.Issues = append(result.Findings.Issues, "model review summary is missing from rubric")
			}
			if len(rubric.CheckedAndFine) == 0 {
				result.Findings.Issues = append(result.Findings.Issues, "model review rubric is missing checked_and_fine")
			}
		}
	}
	if len(result.Findings.Issues) > 0 {
		result.Passed = false
	}
	result.Findings = BoundFindings(result.Findings)
	if result.Findings.Truncated {
		result.Passed = false
		result.Findings.Issues = append(result.Findings.Issues, "verification findings were truncated")
		result.Findings = BoundFindings(result.Findings)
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
	if strings.TrimSpace(cfg.GitTokenFile) != "" {
		script = "#!/bin/sh\necho username=x-access-token\n" +
			"if [ -r \"${AGENTARCH_GIT_TOKEN_FILE}\" ]; then\n" +
			"  printf 'password=%s\\n' \"$(cat \"${AGENTARCH_GIT_TOKEN_FILE}\")\"\n" +
			"else\n" +
			"  echo \"password=${GIT_TOKEN}\"\n" +
			"fi\n"
	}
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
// --detach, rev-parse, rev-list, diff and show. The fetch includes the target
// commit's direct parent(s), and changeContext fetches the injected PR base
// when needed, so the change summary and diff cover the full pull request
// instead of treating a shallow commit as a root. No branch, commit, tag or
// push is issued.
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
		{"fetch", "--depth=2", "origin", cfg.TargetCommit},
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

// resolveChangeBase returns the commit the target is compared against and a
// human-readable basis label. When the platform injected the PR base commit,
// it is fetched read-only and used (preferring the merge-base with head, which
// may require bounded deepening of the shallow clone) so a multi-commit PR is
// reviewed as the full PR change rather than only the head commit. Without a
// usable PR base, a root commit has no base (root is true) and a merge commit
// is compared with its first parent. A missing parent object is fetched
// read-only; HEAD and every branch stay untouched.
func resolveChangeBase(ctx context.Context, cfg Config, head string) (base string, root bool, basis string, err error) {
	targetBase := strings.TrimSpace(cfg.TargetBaseCommit)
	if targetBase != "" && !strings.EqualFold(targetBase, head) {
		if err := ensureGitCommit(ctx, cfg, targetBase); err == nil {
			if mergeBase := findMergeBase(ctx, cfg, targetBase, head); mergeBase != "" {
				return mergeBase, false, fmt.Sprintf(
					"PR base %s (merge-base %s) -> head %s",
					shortCommit(targetBase), shortCommit(mergeBase), shortCommit(head),
				), nil
			}
			return targetBase, false, fmt.Sprintf(
				"PR base %s -> head %s", shortCommit(targetBase), shortCommit(head),
			), nil
		}
	}
	out, err := runGit(ctx, cfg, "rev-list", "--parents", "-n", "1", head)
	if err != nil {
		return "", false, "", fmt.Errorf("git rev-list parents: %w", err)
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return "", false, "", errors.New("git rev-list returned no commit")
	}
	if len(fields) == 1 {
		return "", true, fmt.Sprintf("root commit %s; diff against the empty tree", shortCommit(head)), nil
	}
	base = fields[1]
	if err := ensureGitCommit(ctx, cfg, base); err != nil {
		return "", false, "", err
	}
	label := "parent"
	if len(fields) > 2 {
		label = "first parent of merge"
	}
	return base, false, fmt.Sprintf("%s %s -> head %s", label, shortCommit(base), shortCommit(head)), nil
}

// ensureGitCommit makes sure a commit object needed for the diff is present
// locally, fetching only that commit when the shallow fetch did not include it.
func ensureGitCommit(ctx context.Context, cfg Config, commit string) error {
	if out, err := runGit(ctx, cfg, "rev-parse", "--verify", "--quiet", commit+"^{commit}"); err == nil &&
		strings.TrimSpace(out) != "" {
		return nil
	}
	if _, err := runGit(ctx, cfg, "fetch", "--depth=1", "origin", commit); err != nil {
		return fmt.Errorf("fetch base commit %s: %w", commit, err)
	}
	return nil
}

// findMergeBase locates the common ancestor of the PR base and head. A shallow
// clone fetched only the commits themselves, so history is deepened in bounded
// increments with read-only fetches until merge-base succeeds or history is
// complete. An empty result leaves the caller to diff against the PR base.
func findMergeBase(ctx context.Context, cfg Config, base, head string) string {
	if mergeBase, ok := localMergeBase(ctx, cfg, base, head); ok {
		return mergeBase
	}
	for attempt := 0; attempt < 6; attempt++ {
		shallow, err := runGit(ctx, cfg, "rev-parse", "--is-shallow-repository")
		if err != nil || strings.TrimSpace(shallow) != "true" {
			return ""
		}
		depth := 64 << attempt
		if _, err := runGit(ctx, cfg, "fetch", fmt.Sprintf("--deepen=%d", depth), "origin", base, head); err != nil {
			return ""
		}
		if mergeBase, ok := localMergeBase(ctx, cfg, base, head); ok {
			return mergeBase
		}
	}
	return ""
}

func localMergeBase(ctx context.Context, cfg Config, base, head string) (string, bool) {
	out, err := runGit(ctx, cfg, "merge-base", base, head)
	if err != nil {
		return "", false
	}
	mergeBase := strings.TrimSpace(out)
	return mergeBase, mergeBase != ""
}

// changeContext computes the commit's real stat summary and unified diff. A
// root commit is diffed against the empty tree with --root; every other
// commit is diffed against the PR base from resolveChangeBase (or its parent
// or first merge parent when no PR base was injected).
func changeContext(ctx context.Context, cfg Config, head string) (summary, diff, basis string, err error) {
	base, root, basis, err := resolveChangeBase(ctx, cfg, head)
	if err != nil {
		return "", "", "", err
	}
	if root {
		summaryOut, err := runGit(ctx, cfg, "show", "--stat", "--oneline", "--no-renames", "--root", head)
		if err != nil {
			return "", "", "", fmt.Errorf("git show root summary: %w", err)
		}
		diffOut, err := runGit(ctx, cfg, "show", "--format=", "--no-renames", "--patch", "--root", head)
		if err != nil {
			return "", "", "", fmt.Errorf("git show root diff: %w", err)
		}
		return strings.TrimSpace(summaryOut), strings.TrimSpace(diffOut), basis, nil
	}
	subjectOut, err := runGit(ctx, cfg, "log", "-1", "--format=%h %s", head)
	if err != nil {
		return "", "", "", fmt.Errorf("git log subject: %w", err)
	}
	statOut, err := runGit(ctx, cfg, "diff", "--stat", "--no-renames", base, head)
	if err != nil {
		return "", "", "", fmt.Errorf("git diff summary: %w", err)
	}
	patchOut, err := runGit(ctx, cfg, "diff", "--no-renames", "--patch", base, head)
	if err != nil {
		return "", "", "", fmt.Errorf("git diff patch: %w", err)
	}
	summary = strings.TrimSpace(strings.TrimSpace(subjectOut) + "\n" + statOut)
	return summary, strings.TrimSpace(patchOut), basis, nil
}

func shortCommit(commit string) string {
	if len(commit) > 12 {
		return commit[:12]
	}
	return commit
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
	// repository code: it gets no repository or model credential in its
	// environment.
	checkEnv := []string{"HOME=" + cfg.Home, "CI=true"}
	unsetEnv := []string{"GIT_TOKEN", "AGENTARCH_GIT_TOKEN_FILE", "OPENAI_API_KEY", "AGENTARCH_CLAIMS_JWT"}
	for _, command := range cfg.Checks {
		if ctxErr := ctx.Err(); ctxErr != nil {
			result.Passed = false
			result.Findings.Issues = append(result.Findings.Issues,
				"verification stopped: "+contextIssue(ctxErr))
			return nil
		}
		output, err := execCommand(ctx, cfg, cfg.RepoDir, checkEnv, unsetEnv, "sh", "-c", command)
		passed := err == nil
		check := CheckResult{Command: command, Passed: passed, Output: excerpt(output)}
		result.Findings.Checks = append(result.Findings.Checks, check)
		if !passed {
			result.Passed = false
			result.Findings.Issues = append(result.Findings.Issues,
				fmt.Sprintf("check %q failed", command))
			if ctxErr := ctx.Err(); ctxErr != nil {
				result.Findings.Issues = append(result.Findings.Issues,
					"verification stopped: "+contextIssue(ctxErr))
				return nil
			}
		}
	}
	return nil
}

func contextIssue(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out"
	}
	return "canceled"
}

func excerpt(text string) string {
	text = strings.TrimSpace(text)
	if len(text) <= maxOutputExcerpt {
		return text
	}
	return text[:maxOutputExcerpt] + "…"
}

// reviewWithModel asks the verifier's configured model for an independent
// review of the exact commit through the model gateway. The prompt carries
// the task, a bounded change summary, a bounded unified diff (against the
// real parent/base, or the empty tree for a root commit), and the check
// outcomes. Any truncated section ends with an explicit marker.
type modelRubric struct {
	Review         string         `json:"review"`
	Findings       []IssueFinding `json:"findings"`
	CheckedAndFine []string       `json:"checked_and_fine"`
	NotSure        []string       `json:"not_sure"`
	Structured     bool           `json:"-"`
}

func reviewWithModel(ctx context.Context, cfg Config, head string, findings Findings) (modelRubric, error) {
	summary, diff, basis, err := changeContext(ctx, cfg, head)
	if err != nil {
		return modelRubric{}, err
	}
	if diff == "" {
		diff = "(no diff)"
	}
	prompt := fmt.Sprintf(
		"You are an independent verifier. Review repository %s at exact commit %s "+
			"(target run %s, pull request %s, card %q). Do not modify anything. "+
			"The platform already ran the checks listed below; use the supplied task, diff, and check results as your evidence. "+
			"Return only one JSON object with keys: review (short summary), "+
			"findings (list of {file, line, evidence, message} for concrete correctness or security issues; empty if none), "+
			"checked_and_fine (list of checks/areas you verified), not_sure (list of concrete uncertainties about the correctness or security of this change; "+
			"leave empty if none; do not include generic caveats about lacking shell access, not re-running the listed checks, or not seeing the full repository).\n\nTask:\n%s\n\nChange summary (%s):\n%s\n\nDiff:\n%s\n\nChecks:\n%s",
		cfg.Repository, head, cfg.TargetRunID, cfg.TargetPRURL, cfg.CardTitle,
		boundedPromptText(cfg.Task, maxPromptTaskBytes, "task"),
		basis,
		boundedPromptText(summary, maxPromptSummaryBytes, "change summary"),
		boundedPromptText(diff, maxPromptDiffBytes, "diff"),
		summarizeChecks(findings.Checks),
	)
	body := map[string]any{
		"model": cfg.Model,
		"messages": []map[string]string{
			{"role": "user", "content": prompt},
		},
		"response_format": map[string]any{"type": "json_object"},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return modelRubric{}, err
	}
	endpoint := strings.TrimRight(cfg.OpenAIBaseURL, "/") + "/chat/completions"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return modelRubric{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+cfg.OpenAIAPIKey)
	response, err := cfg.HTTP.Do(request)
	if err != nil {
		return modelRubric{}, err
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return modelRubric{}, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return modelRubric{}, fmt.Errorf("gateway answered %d: %s", response.StatusCode, excerpt(string(payload)))
	}
	var completion struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(payload, &completion); err != nil {
		return modelRubric{}, fmt.Errorf("decode gateway response: %w", err)
	}
	if len(completion.Choices) == 0 {
		return modelRubric{}, errors.New("gateway returned no choices")
	}
	content := strings.TrimSpace(completion.Choices[0].Message.Content)
	if content == "" {
		return modelRubric{}, errors.New("gateway returned an empty review")
	}
	return parseModelRubric(content)
}

// parseModelRubric accepts the strict JSON rubric, or a plain legacy review
// string when the model did not return JSON. A JSON object that fails to parse
// or violates the bounds fails closed.
func parseModelRubric(content string) (modelRubric, error) {
	trimmed := strings.TrimSpace(strings.TrimPrefix(content, "\ufeff"))
	if fenced := fencedJSON(trimmed); fenced != "" {
		trimmed = fenced
	}
	if !strings.HasPrefix(trimmed, "{") {
		if candidate, ok := embeddedJSONObject(trimmed); ok {
			trimmed = candidate
		}
	}
	if !strings.HasPrefix(trimmed, "{") {
		if utf8.RuneCountInString(content) > maxReviewBytes {
			return modelRubric{}, errors.New("model review exceeds the bound")
		}
		return modelRubric{Review: content}, nil
	}
	var rubric modelRubric
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&rubric); err != nil {
		return modelRubric{}, fmt.Errorf("decode review rubric: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return modelRubric{}, errors.New("review rubric has trailing content")
	}
	if err := validateModelRubric(rubric); err != nil {
		return modelRubric{}, err
	}
	rubric.Structured = true
	return rubric, nil
}

// fencedJSON returns the body of the first fenced code block that looks like
// a JSON object. Models sometimes wrap an otherwise strict object in a fence
// with a language tag or around a short preamble; the object is still decoded
// with unknown fields rejected and the same field bounds.
func fencedJSON(content string) string {
	for rest := content; ; {
		start := strings.Index(rest, "```")
		if start < 0 {
			return ""
		}
		block := rest[start+3:]
		end := strings.Index(block, "```")
		if end < 0 {
			return ""
		}
		body := strings.TrimSpace(block[:end])
		firstLine, after, hasNewline := strings.Cut(body, "\n")
		if hasNewline {
			lang := strings.ToLower(strings.TrimSpace(firstLine))
			if lang == "" || lang == "json" || lang == "jsonc" {
				if candidate := strings.TrimSpace(after); strings.HasPrefix(candidate, "{") {
					return candidate
				}
			}
		}
		if strings.HasPrefix(body, "{") {
			return body
		}
		rest = block[end+3:]
	}
}

// embeddedJSONObject returns the first balanced JSON object candidate in a
// non-JSON response, so a short preamble before the object does not fail a
// valid rubric. The caller still applies strict decoding and validation.
func embeddedJSONObject(content string) (string, bool) {
	for offset := 0; ; {
		start := strings.Index(content[offset:], "{")
		if start < 0 {
			return "", false
		}
		start += offset
		var probe any
		decoder := json.NewDecoder(strings.NewReader(content[start:]))
		if err := decoder.Decode(&probe); err == nil {
			return content[start : start+int(decoder.InputOffset())], true
		}
		offset = start + 1
	}
}

func validateModelRubric(rubric modelRubric) error {
	if strings.TrimSpace(rubric.Review) == "" {
		return errors.New("review rubric is missing review summary")
	}
	if utf8.RuneCountInString(rubric.Review) > maxReviewBytes {
		return fmt.Errorf("review rubric summary exceeds %d characters", maxReviewBytes)
	}
	if len(rubric.Findings) > maxRubricFindings {
		return fmt.Errorf("review rubric has more than %d findings", maxRubricFindings)
	}
	for _, finding := range rubric.Findings {
		if strings.TrimSpace(finding.Message) == "" {
			return errors.New("review rubric finding is missing message")
		}
		if utf8.RuneCountInString(finding.Message) > maxRubricMessage ||
			utf8.RuneCountInString(finding.File) > maxRubricFile ||
			utf8.RuneCountInString(finding.Evidence) > maxRubricEvidence {
			return errors.New("review rubric finding exceeds its field bound")
		}
		if finding.Line < 0 || finding.Line > maxRubricLine {
			return errors.New("review rubric finding line is out of bounds")
		}
	}
	if len(rubric.CheckedAndFine) > maxRubricChecked || len(rubric.NotSure) > maxRubricNotSure {
		return errors.New("review rubric lists exceed the item bound")
	}
	for _, entry := range append(append([]string(nil), rubric.CheckedAndFine...), rubric.NotSure...) {
		if utf8.RuneCountInString(entry) > maxRubricMessage {
			return errors.New("review rubric list entry exceeds the character bound")
		}
	}
	return nil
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

// boundedPromptText keeps at most max bytes of text and appends an explicit
// marker naming the omitted byte count when it truncates. It cuts on a UTF-8
// rune boundary and counts the marker in the max bound.
func boundedPromptText(text string, max int, label string) string {
	if len(text) <= max {
		return text
	}
	for cut := max; cut > 0; cut-- {
		cut = runeStart(text, cut)
		marker := fmt.Sprintf("\n... [%s truncated: %d of %d bytes omitted] ...\n", label, len(text)-cut, len(text))
		if cut+len(marker) <= max {
			return text[:cut] + marker
		}
	}
	return ""
}

// runeStart backs a byte offset up to the start of the UTF-8 rune containing
// it, so a truncated prompt never ends in a partial character.
func runeStart(text string, offset int) int {
	if offset <= 0 {
		return 0
	}
	if offset >= len(text) {
		return len(text)
	}
	for offset > 0 && !utf8.RuneStart(text[offset]) {
		offset--
	}
	return offset
}

// WriteMarkers prints the structured markers the platform parses. The whole
// block is framed with a fresh nonce; success and verification failure both
// carry an outcome marker so the platform can distinguish them from a runner
// that failed before checking the commit.
func WriteMarkers(w io.Writer, result Result) {
	nonce := markerNonce()
	fmt.Fprintf(w, "%s%s\n", MarkerBeginPrefix, nonce)
	if result.Passed {
		fmt.Fprintf(w, "%s%s\n", OutcomePrefix, "succeeded")
		fmt.Fprintln(w, VerificationPassPrefix)
	} else {
		fmt.Fprintf(w, "%s%s\n", OutcomePrefix, FormatFailureOutcome(StageVerify, failureReason(result.Findings)))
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
	fmt.Fprintf(w, "%s%s\n", MarkerEndPrefix, nonce)
}

// BoundFindings bounds every rubric field and sets Truncated when anything was
// cut, so the platform can fail closed instead of trusting a partial result.
func BoundFindings(findings Findings) Findings {
	bound := findings
	bound.Checks = append([]CheckResult(nil), findings.Checks...)
	for i := range bound.Checks {
		if len(bound.Checks[i].Output) > 240 {
			bound.Checks[i].Output = truncate(bound.Checks[i].Output, 240)
		}
	}
	bound.Issues = append([]string(nil), findings.Issues...)
	if len(bound.Issues) > maxRubricFindings {
		bound.Issues = bound.Issues[:maxRubricFindings]
		bound.Truncated = true
	}
	if len(bound.Review) > maxReviewBytes {
		bound.Review = truncate(bound.Review, maxReviewBytes)
		bound.Truncated = true
	}
	bound.Findings = append([]IssueFinding(nil), findings.Findings...)
	if len(bound.Findings) > maxRubricFindings {
		bound.Findings = bound.Findings[:maxRubricFindings]
		bound.Truncated = true
	}
	for i := range bound.Findings {
		if len(bound.Findings[i].Message) > maxRubricMessage {
			bound.Findings[i].Message = truncate(bound.Findings[i].Message, maxRubricMessage)
			bound.Truncated = true
		}
		if len(bound.Findings[i].File) > maxRubricFile {
			bound.Findings[i].File = truncate(bound.Findings[i].File, maxRubricFile)
			bound.Truncated = true
		}
		if len(bound.Findings[i].Evidence) > maxRubricEvidence {
			bound.Findings[i].Evidence = truncate(bound.Findings[i].Evidence, maxRubricEvidence)
			bound.Truncated = true
		}
	}
	bound.CheckedAndFine = boundList(findings.CheckedAndFine, maxRubricChecked, maxRubricMessage, &bound.Truncated)
	bound.NotSure = boundList(findings.NotSure, maxRubricNotSure, maxRubricMessage, &bound.Truncated)
	for {
		raw, _ := json.Marshal(bound)
		if len(raw) <= maxFindingsBytes {
			return bound
		}
		switch {
		case len(bound.Review) > 200:
			bound.Review = bound.Review[:len(bound.Review)/2]
			bound.Truncated = true
		case len(bound.Issues) > 1:
			bound.Issues = bound.Issues[:len(bound.Issues)-1]
			bound.Truncated = true
		case len(bound.Findings) > 1:
			bound.Findings = bound.Findings[:len(bound.Findings)-1]
			bound.Truncated = true
		case len(bound.CheckedAndFine) > 1:
			bound.CheckedAndFine = bound.CheckedAndFine[:len(bound.CheckedAndFine)-1]
			bound.Truncated = true
		case len(bound.NotSure) > 1:
			bound.NotSure = bound.NotSure[:len(bound.NotSure)-1]
			bound.Truncated = true
		case len(bound.Checks) > 1:
			bound.Checks = bound.Checks[:len(bound.Checks)-1]
		default:
			if len(bound.Review) > 0 {
				bound.Review = truncate(bound.Review, len(bound.Review)/2)
				if len(bound.Review) == 0 {
					bound.Review = ""
				}
				bound.Truncated = true
			}
			for i := range bound.Checks {
				if len(bound.Checks[i].Output) > 0 {
					bound.Checks[i].Output = truncate(bound.Checks[i].Output, len(bound.Checks[i].Output)/2)
				}
			}
			raw, _ = json.Marshal(bound)
			if len(raw) <= maxFindingsBytes {
				return bound
			}
			if len(bound.Issues) > 0 {
				bound.Issues = nil
				bound.Truncated = true
				continue
			}
			if len(bound.Findings) > 0 {
				bound.Findings = nil
				bound.Truncated = true
				continue
			}
			if len(bound.CheckedAndFine) > 0 {
				bound.CheckedAndFine = nil
				bound.Truncated = true
				continue
			}
			if len(bound.NotSure) > 0 {
				bound.NotSure = nil
				bound.Truncated = true
				continue
			}
			bound.Checks = nil
			return bound
		}
	}
}

func boundList(values []string, maxItems, maxLen int, truncated *bool) []string {
	out := append([]string(nil), values...)
	if len(out) > maxItems {
		out = out[:maxItems]
		*truncated = true
	}
	for i := range out {
		if len(out[i]) > maxLen {
			out[i] = truncate(out[i], maxLen)
			*truncated = true
		}
	}
	return out
}
