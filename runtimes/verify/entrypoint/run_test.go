package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

type recordingExec struct {
	mu    sync.Mutex
	calls [][]string
	t     *testing.T
}

func (r *recordingExec) exec(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	if name == "git" && len(args) > 0 {
		if err := forbiddenGit(args[0]); err != nil {
			r.t.Errorf("forbidden mutating git call: %v", err)
			return "", err
		}
	}
	r.mu.Lock()
	r.calls = append(r.calls, append([]string{name}, args...))
	r.mu.Unlock()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func forbiddenGit(sub string) error {
	switch sub {
	case "commit", "push", "tag", "branch", "merge", "rebase", "reset", "apply", "config":
		return &forbiddenError{sub: sub}
	}
	return nil
}

type forbiddenError struct{ sub string }

func (e *forbiddenError) Error() string { return e.sub }

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func testRepo(t *testing.T) (bare, first, second string) {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, work, "init", "-q")
	git(t, work, "config", "user.email", "test@example.com")
	git(t, work, "config", "user.name", "Test")
	git(t, work, "checkout", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "file.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "first")
	first = git(t, work, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(work, "file.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "second")
	second = git(t, work, "rev-parse", "HEAD")
	bare = filepath.Join(root, "remote.git")
	git(t, root, "clone", "-q", "--bare", work, bare)
	return bare, first, second
}

func reviewServer(t *testing.T, status int, content string) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var requests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer sk-test" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		requests = append(requests, body)
		mu.Unlock()
		if status != http.StatusOK {
			http.Error(w, "gateway down", status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func TestRunChecksOutExactCommitReadOnlyAndEmitsMarkers(t *testing.T) {
	bare, first, _ := testRepo(t)
	server, requests := reviewServer(t, http.StatusOK, "no issues found")
	cfg := Config{
		RunID:         "verify-1",
		Workspace:     "ws",
		Agent:         "verifier",
		Repository:    "org/repo",
		TargetRunID:   "impl-1",
		TargetCommit:  first,
		TargetPRURL:   "https://github.com/org/repo/pull/7",
		Model:         "review-model",
		OpenAIBaseURL: server.URL + "/v1",
		OpenAIAPIKey:  "sk-test",
		GitToken:      "ghs_test",
		Home:          filepath.Join(t.TempDir(), "home"),
		WorkDir:       t.TempDir(),
		CloneURL:      bare,
		Checks:        []string{"git rev-parse HEAD"},
		HTTP:          server.Client(),
		Log:           io.Discard,
	}
	rec := &recordingExec{t: t}
	cfg.Exec = rec.exec
	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if !result.Passed || result.HeadCommit != first {
		t.Fatalf("result = %+v, want pass at exact first commit %s", result, first)
	}
	if len(*requests) != 1 || (*requests)[0]["model"] != "review-model" {
		t.Fatalf("review requests = %+v, want one verifier model call", *requests)
	}
	if format, ok := (*requests)[0]["response_format"].(map[string]any); !ok || format["type"] != "json_object" {
		t.Fatalf("review response_format = %#v, want json_object", (*requests)[0]["response_format"])
	}
	var out bytes.Buffer
	WriteMarkers(&out, result)
	text := out.String()
	for _, want := range []string{
		VerificationPassPrefix,
		HeadCommitPrefix + first,
		VerificationFindingsPrefix,
		`"checks"`,
		`"review":"no issues found"`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("markers = %q, want %q", text, want)
		}
	}
	if strings.Contains(text, VerificationFailPrefix) {
		t.Fatalf("markers contain fail: %q", text)
	}
	// The checkout contains the first commit, not the newer second commit.
	content, err := os.ReadFile(filepath.Join(cfg.WorkDir, "repo", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "one\n" {
		t.Fatalf("checked out content = %q, want first commit", content)
	}
	for _, call := range rec.calls {
		if len(call) > 1 && call[0] == "git" {
			if err := forbiddenGit(call[1]); err != nil {
				t.Fatalf("mutating git call recorded: %v", call)
			}
		}
	}
}

func TestRunFailedCheckEmitsFailAndFindings(t *testing.T) {
	bare, first, _ := testRepo(t)
	server, _ := reviewServer(t, http.StatusOK, "review text")
	cfg := Config{
		RunID:         "verify-2",
		Workspace:     "ws",
		Agent:         "verifier",
		Repository:    "org/repo",
		TargetRunID:   "impl-1",
		TargetCommit:  first,
		Model:         "review-model",
		OpenAIBaseURL: server.URL + "/v1",
		OpenAIAPIKey:  "sk-test",
		GitToken:      "ghs_test",
		Home:          filepath.Join(t.TempDir(), "home"),
		WorkDir:       t.TempDir(),
		CloneURL:      bare,
		Checks:        []string{"exit 3"},
		HTTP:          server.Client(),
		Log:           io.Discard,
	}
	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if result.Passed {
		t.Fatal("Run() passed with a failing check")
	}
	var out bytes.Buffer
	WriteMarkers(&out, result)
	text := out.String()
	if !strings.Contains(text, VerificationFailPrefix) || !strings.Contains(text, `"passed":false`) {
		t.Fatalf("markers = %q, want fail and failing check findings", text)
	}
	if !strings.Contains(text, HeadCommitPrefix+first) {
		t.Fatalf("markers = %q, want checked head commit", text)
	}
}

func TestRunModelReviewFailureFailsVerification(t *testing.T) {
	bare, first, _ := testRepo(t)
	server, _ := reviewServer(t, http.StatusBadGateway, "")
	cfg := Config{
		RunID:         "verify-3",
		Workspace:     "ws",
		Agent:         "verifier",
		Repository:    "org/repo",
		TargetRunID:   "impl-1",
		TargetCommit:  first,
		Model:         "review-model",
		OpenAIBaseURL: server.URL + "/v1",
		OpenAIAPIKey:  "sk-test",
		GitToken:      "ghs_test",
		Home:          filepath.Join(t.TempDir(), "home"),
		WorkDir:       t.TempDir(),
		CloneURL:      bare,
		Checks:        []string{"true"},
		HTTP:          server.Client(),
		Log:           io.Discard,
	}
	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if result.Passed {
		t.Fatal("Run() passed when model review failed")
	}
	var out bytes.Buffer
	WriteMarkers(&out, result)
	text := out.String()
	if !strings.Contains(text, VerificationFailPrefix) ||
		!strings.Contains(text, "model review failed") ||
		!strings.Contains(text, HeadCommitPrefix+first) {
		t.Fatalf("markers = %q, want model failure, findings and head commit", text)
	}
}

func TestRunEmptyModelReviewFailsVerification(t *testing.T) {
	bare, first, _ := testRepo(t)
	server, _ := reviewServer(t, http.StatusOK, "   \n")
	cfg := verifyConfig(t, bare, first, server.URL, []string{"true"})
	cfg.HTTP = server.Client()
	cfg.Log = io.Discard
	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if result.Passed {
		t.Fatal("Run() passed with an empty model review")
	}
	var out bytes.Buffer
	WriteMarkers(&out, result)
	if !strings.Contains(out.String(), "gateway returned an empty review") ||
		!strings.Contains(out.String(), VerificationFailPrefix) {
		t.Fatalf("markers = %q, want empty-review failure", out.String())
	}
}

func TestRunChecksStopsAfterContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	cfg := Config{
		Home: t.TempDir(),
		Exec: func(ctx context.Context, _ string, _ []string, name string, args ...string) (string, error) {
			calls++
			if calls == 1 {
				cancel()
				return "", ctx.Err()
			}
			return "", nil
		},
		Checks: []string{"first", "second"},
		Log:    io.Discard,
	}
	result := Result{Passed: true}
	if err := runChecks(ctx, cfg, &result); err != nil {
		t.Fatalf("runChecks() error: %v", err)
	}
	if calls != 1 || len(result.Findings.Checks) != 1 || result.Passed {
		t.Fatalf("calls=%d checks=%d passed=%v, want one stopped failed check", calls, len(result.Findings.Checks), result.Passed)
	}
	joined := strings.Join(result.Findings.Issues, " | ")
	if !strings.Contains(joined, "verification stopped: canceled") {
		t.Fatalf("issues = %v, want cancellation issue", result.Findings.Issues)
	}
}

func TestConfigFromEnvRequiresTargetAndParsesChecks(t *testing.T) {
	values := map[string]string{
		envRunID:            "run-1",
		envWorkspace:        "ws",
		envAgent:            "verifier",
		envRepository:       "org/repo",
		envTargetRunID:      "impl-1",
		envTargetCommit:     "abc123",
		envTargetBaseCommit: "base456",
		envModel:            "review-model",
		envOpenAIBase:       "http://gateway/v1",
		envOpenAIKey:        "sk-test",
		envGitToken:         "ghs_test",
		envChecks:           `["make verify","go test ./..."]`,
	}
	cfg, err := ConfigFromEnv(func(k string) string { return values[k] }, io.Discard)
	if err != nil {
		t.Fatalf("ConfigFromEnv() unexpected error: %v", err)
	}
	if len(cfg.Checks) != 2 || cfg.Checks[0] != "make verify" {
		t.Fatalf("checks = %v, want the configured commands", cfg.Checks)
	}
	if cfg.TargetBaseCommit != "base456" {
		t.Fatalf("TargetBaseCommit = %q, want base456", cfg.TargetBaseCommit)
	}
	delete(values, envTargetCommit)
	if _, err := ConfigFromEnv(func(k string) string { return values[k] }, io.Discard); err == nil ||
		!strings.Contains(err.Error(), envTargetCommit) {
		t.Fatalf("ConfigFromEnv() error = %v, want missing target commit named", err)
	}
	values[envTargetCommit] = "abc123"
	delete(values, envChecks)
	if _, err := ConfigFromEnv(func(k string) string { return values[k] }, io.Discard); err == nil ||
		!strings.Contains(err.Error(), envChecks) {
		t.Fatalf("ConfigFromEnv() error = %v, want missing verify checks named", err)
	}
	values[envChecks] = `["  "]`
	if _, err := ConfigFromEnv(func(k string) string { return values[k] }, io.Discard); err == nil ||
		!strings.Contains(err.Error(), envChecks) {
		t.Fatalf("ConfigFromEnv() error = %v, want empty verify checks named", err)
	}
	if _, err := Run(context.Background(), Config{}); err == nil ||
		!strings.Contains(err.Error(), "no verify checks") {
		t.Fatalf("Run() error = %v, want missing checks refused, not a guessed command", err)
	}
}

var _ = io.Discard

// Checks are repository code and must not see the runner's repository
// credential, whether it is configured on the runner process or the Config.
func TestChecksDoNotReceiveGitToken(t *testing.T) {
	t.Setenv("GIT_TOKEN", "ghs_inherited_secret")
	t.Setenv("AGENTARCH_GIT_TOKEN_FILE", "/run/git-token/token")
	t.Setenv("OPENAI_API_KEY", "sk-inherited-model-secret")
	t.Setenv("AGENTARCH_CLAIMS_JWT", "claims-secret")
	bare, first, _ := testRepo(t)
	server, _ := reviewServer(t, http.StatusOK, "no issues found")
	cfg := Config{
		RunID:         "verify-token",
		Workspace:     "ws",
		Agent:         "verifier",
		Repository:    "org/repo",
		TargetRunID:   "impl-1",
		TargetCommit:  first,
		Model:         "review-model",
		OpenAIBaseURL: server.URL + "/v1",
		OpenAIAPIKey:  "sk-test",
		GitToken:      "ghs_inherited_secret",
		Home:          filepath.Join(t.TempDir(), "home"),
		WorkDir:       t.TempDir(),
		CloneURL:      bare,
		Checks: []string{`test -z "${GIT_TOKEN+x}" && test -z "${AGENTARCH_GIT_TOKEN_FILE+x}" && ` +
			`test -z "${OPENAI_API_KEY+x}" && test -z "${AGENTARCH_CLAIMS_JWT+x}"`},
		HTTP: server.Client(),
		Log:  io.Discard,
	}
	cfg.Exec = (&recordingExec{t: t}).exec
	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if !result.Passed || len(result.Findings.Checks) != 1 || !result.Findings.Checks[0].Passed {
		t.Fatalf("result = %+v, want the check to run without GIT_TOKEN in its environment", result)
	}
}

func writeAndCommit(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "update "+name)
	return git(t, dir, "rev-parse", "HEAD")
}

func initRepo(t *testing.T, root string) string {
	t.Helper()
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, work, "init", "-q")
	git(t, work, "config", "user.email", "test@example.com")
	git(t, work, "config", "user.name", "Test")
	git(t, work, "checkout", "-q", "-b", "main")
	return work
}

func bareClone(t *testing.T, root, work string) string {
	t.Helper()
	bare := filepath.Join(root, "remote.git")
	git(t, root, "clone", "-q", "--bare", work, bare)
	return bare
}

func verifyConfig(t *testing.T, bare, target, serverURL string, checks []string) Config {
	t.Helper()
	return Config{
		RunID:         "verify-1",
		Workspace:     "ws",
		Agent:         "verifier",
		Repository:    "org/repo",
		TargetRunID:   "impl-1",
		TargetCommit:  target,
		TargetPRURL:   "https://github.com/org/repo/pull/7",
		Model:         "review-model",
		OpenAIBaseURL: serverURL + "/v1",
		OpenAIAPIKey:  "sk-test",
		GitToken:      "ghs_test",
		Home:          filepath.Join(t.TempDir(), "home"),
		WorkDir:       t.TempDir(),
		CloneURL:      bare,
		Checks:        checks,
		Log:           io.Discard,
	}
}

func reviewPrompt(t *testing.T, requests []map[string]any) string {
	t.Helper()
	if len(requests) == 0 {
		t.Fatal("no review request recorded")
	}
	messages, ok := requests[0]["messages"].([]any)
	if !ok || len(messages) == 0 {
		t.Fatalf("review messages = %#v", requests[0]["messages"])
	}
	message, ok := messages[0].(map[string]any)
	if !ok {
		t.Fatalf("review message = %#v", messages[0])
	}
	prompt, _ := message["content"].(string)
	if prompt == "" {
		t.Fatal("review prompt is empty")
	}
	return prompt
}

func TestShallowFetchIncludesParentAndReviewPromptHasRealDiff(t *testing.T) {
	root := t.TempDir()
	work := initRepo(t, root)
	writeAndCommit(t, work, "base.txt", "base only\n")
	target := writeAndCommit(t, work, "feature.go", "package feature\n\nconst answer = 42\n")
	bare := bareClone(t, root, work)
	server, requests := reviewServer(t, http.StatusOK, "no issues found")
	cfg := verifyConfig(t, bare, target, server.URL, []string{"true"})
	cfg.HTTP = server.Client()
	cfg.Task = "Implement the feature request"
	rec := &recordingExec{t: t}
	cfg.Exec = rec.exec

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if !result.Passed || result.HeadCommit != target {
		t.Fatalf("result = %+v, want pass at exact target %s", result, target)
	}
	prompt := reviewPrompt(t, *requests)
	for _, want := range []string{
		"Implement the feature request",
		"feature.go",
		"+package feature",
		"+const answer = 42",
		"parent ",
		"-> head ",
		"- true: passed",
		target,
		"https://github.com/org/repo/pull/7",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "base.txt") {
		t.Fatalf("prompt treats the change as a root commit and leaks base.txt:\n%s", prompt)
	}
	fetched := false
	for _, call := range rec.calls {
		if len(call) < 2 || call[0] != "git" || call[1] != "fetch" {
			continue
		}
		fetched = true
		if strings.Contains(strings.Join(call, " "), "--depth=1") {
			t.Fatalf("shallow fetch still used: %v", call)
		}
	}
	if !fetched {
		t.Fatal("no git fetch recorded")
	}
}

func TestReviewPromptUsesInjectedPRBaseForMultiCommitPR(t *testing.T) {
	root := t.TempDir()
	work := initRepo(t, root)
	base := writeAndCommit(t, work, "base.txt", "base only\n")
	writeAndCommit(t, work, "README.md", "docs\nadd make verify note\n")
	target := writeAndCommit(t, work, "feature.go", "package feature\n\nconst answer = 42\n")
	bare := bareClone(t, root, work)
	server, requests := reviewServer(t, http.StatusOK, "no issues found")
	cfg := verifyConfig(t, bare, target, server.URL, []string{"true"})
	cfg.HTTP = server.Client()
	cfg.TargetBaseCommit = base
	cfg.Task = "Document make verify and implement the feature"
	rec := &recordingExec{t: t}
	cfg.Exec = rec.exec

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if !result.Passed || result.HeadCommit != target {
		t.Fatalf("result = %+v, want pass at exact target %s", result, target)
	}
	prompt := reviewPrompt(t, *requests)
	for _, want := range []string{
		"Document make verify and implement the feature",
		"PR base ",
		"README.md",
		"+add make verify note",
		"feature.go",
		"+const answer = 42",
		"-> head ",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("multi-commit prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "base.txt") {
		t.Fatalf("multi-commit PR prompt includes base-only file:\n%s", prompt)
	}
	fetchedBase := false
	for _, call := range rec.calls {
		if len(call) >= 2 && call[0] == "git" && call[1] == "fetch" && strings.Contains(strings.Join(call, " "), base) {
			fetchedBase = true
		}
	}
	if !fetchedBase {
		t.Fatalf("git fetch of injected PR base %s recorded in %v", base, rec.calls)
	}
}

func TestReviewPromptUsesMergeBaseForAdvancedPRBase(t *testing.T) {
	root := t.TempDir()
	work := initRepo(t, root)
	writeAndCommit(t, work, "base.txt", "base only\n")
	git(t, work, "checkout", "-q", "-b", "feature")
	writeAndCommit(t, work, "README.md", "docs\nadd make verify note\n")
	target := writeAndCommit(t, work, "feature.go", "package feature\n\nconst answer = 42\n")
	git(t, work, "checkout", "-q", "main")
	advancedBase := writeAndCommit(t, work, "main-later.txt", "base branch advanced\n")
	bare := bareClone(t, root, work)
	server, requests := reviewServer(t, http.StatusOK, "no issues found")
	cfg := verifyConfig(t, bare, target, server.URL, []string{"true"})
	cfg.HTTP = server.Client()
	cfg.TargetBaseCommit = advancedBase
	cfg.Task = "Document make verify and implement the feature"
	cfg.Exec = (&recordingExec{t: t}).exec

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if !result.Passed || result.HeadCommit != target {
		t.Fatalf("result = %+v, want pass at exact target %s", result, target)
	}
	prompt := reviewPrompt(t, *requests)
	for _, want := range []string{
		"merge-base ",
		"README.md",
		"+add make verify note",
		"feature.go",
		"+const answer = 42",
		"-> head ",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("advanced-base prompt missing %q:\n%s", want, prompt)
		}
	}
	for _, notWant := range []string{"base.txt", "main-later.txt"} {
		if strings.Contains(prompt, notWant) {
			t.Fatalf("advanced-base prompt includes base-only file %q:\n%s", notWant, prompt)
		}
	}
}

func TestReviewPromptFallsBackToParentWhenInjectedBaseUnavailable(t *testing.T) {
	root := t.TempDir()
	work := initRepo(t, root)
	writeAndCommit(t, work, "base.txt", "base only\n")
	target := writeAndCommit(t, work, "feature.go", "package feature\n\nconst answer = 42\n")
	bare := bareClone(t, root, work)
	server, requests := reviewServer(t, http.StatusOK, "no issues found")
	cfg := verifyConfig(t, bare, target, server.URL, []string{"true"})
	cfg.HTTP = server.Client()
	cfg.TargetBaseCommit = strings.Repeat("a", 40)
	cfg.Task = "Implement the feature request"
	cfg.Exec = (&recordingExec{t: t}).exec

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if !result.Passed || result.HeadCommit != target {
		t.Fatalf("result = %+v, want pass at exact target %s", result, target)
	}
	prompt := reviewPrompt(t, *requests)
	for _, want := range []string{
		"parent ",
		"feature.go",
		"+const answer = 42",
		"-> head ",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("fallback prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "base.txt") {
		t.Fatalf("fallback prompt leaks base.txt:\n%s", prompt)
	}
}

func TestRootCommitFallbackDiffsAgainstEmptyTree(t *testing.T) {
	root := t.TempDir()
	work := initRepo(t, root)
	rootCommit := writeAndCommit(t, work, "rootfile.txt", "root content\n")
	bare := bareClone(t, root, work)
	server, requests := reviewServer(t, http.StatusOK, "no issues found")
	cfg := verifyConfig(t, bare, rootCommit, server.URL, []string{"true"})
	cfg.HTTP = server.Client()
	cfg.Exec = (&recordingExec{t: t}).exec

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if !result.Passed || result.HeadCommit != rootCommit {
		t.Fatalf("result = %+v, want pass at root %s", result, rootCommit)
	}
	prompt := reviewPrompt(t, *requests)
	for _, want := range []string{
		"root commit ",
		"diff against the empty tree",
		"rootfile.txt",
		"+root content",
		"new file mode",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("root prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestMergeCommitReviewUsesFirstParent(t *testing.T) {
	root := t.TempDir()
	work := initRepo(t, root)
	writeAndCommit(t, work, "base.txt", "base\n")
	git(t, work, "checkout", "-q", "-b", "feature")
	writeAndCommit(t, work, "feature.txt", "feature change\n")
	git(t, work, "checkout", "-q", "main")
	writeAndCommit(t, work, "main-only.txt", "main branch change\n")
	git(t, work, "merge", "-q", "--no-ff", "feature", "-m", "merge feature")
	merge := git(t, work, "rev-parse", "HEAD")
	bare := bareClone(t, root, work)
	server, requests := reviewServer(t, http.StatusOK, "no issues found")
	cfg := verifyConfig(t, bare, merge, server.URL, []string{"true"})
	cfg.HTTP = server.Client()
	cfg.Exec = (&recordingExec{t: t}).exec

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if !result.Passed || result.HeadCommit != merge {
		t.Fatalf("result = %+v, want pass at merge %s", result, merge)
	}
	prompt := reviewPrompt(t, *requests)
	for _, want := range []string{
		"first parent of merge",
		"feature.txt",
		"+feature change",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("merge prompt missing %q:\n%s", want, prompt)
		}
	}
	for _, notWant := range []string{"main-only.txt", "base.txt"} {
		if strings.Contains(prompt, notWant) {
			t.Fatalf("merge prompt includes first-parent-only file %q:\n%s", notWant, prompt)
		}
	}
}

func TestReviewPromptTruncatesLargeTaskAndDiffWithMarker(t *testing.T) {
	root := t.TempDir()
	work := initRepo(t, root)
	writeAndCommit(t, work, "base.txt", "base\n")
	hugeLine := "line of code that pads the diff significantly\n"
	target := writeAndCommit(t, work, "huge.txt", strings.Repeat(hugeLine, 2000))
	bare := bareClone(t, root, work)
	server, requests := reviewServer(t, http.StatusOK, "no issues found")
	cfg := verifyConfig(t, bare, target, server.URL, []string{"true"})
	cfg.HTTP = server.Client()
	cfg.Task = strings.Repeat("task detail ", 1000)
	cfg.Exec = (&recordingExec{t: t}).exec

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if !result.Passed {
		t.Fatalf("result = %+v, want pass", result)
	}
	prompt := reviewPrompt(t, *requests)
	if len(prompt) > 25000 {
		t.Fatalf("prompt length = %d, want bounded prompt (<= 25000 bytes)", len(prompt))
	}
	for _, want := range []string{
		"[task truncated:",
		"[diff truncated:",
		"bytes omitted]",
		"huge.txt",
		"line of code that pads the diff",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt[:min(len(prompt), 500)])
		}
	}
	if strings.Count(prompt, hugeLine) >= 500 {
		t.Fatal("prompt includes an unbounded number of diff lines")
	}
}

func TestBoundedPromptTextStaysWithinBoundAndValidUTF8(t *testing.T) {
	text := strings.Repeat("😀", 200) + "\nend\n"
	out := boundedPromptText(text, 101, "diff")
	if len(out) > 101 {
		t.Fatalf("bounded prompt length = %d, want <= 101", len(out))
	}
	if !utf8.ValidString(out) {
		t.Fatalf("bounded prompt is not valid UTF-8: %q", out)
	}
	if !strings.Contains(out, "[diff truncated:") || !strings.Contains(out, "bytes omitted]") {
		t.Fatalf("bounded prompt has no truncation marker: %q", out)
	}
}
