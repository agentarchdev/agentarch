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

func TestConfigFromEnvRequiresTargetAndParsesChecks(t *testing.T) {
	values := map[string]string{
		envRunID:        "run-1",
		envWorkspace:    "ws",
		envAgent:        "verifier",
		envRepository:   "org/repo",
		envTargetRunID:  "impl-1",
		envTargetCommit: "abc123",
		envModel:        "review-model",
		envOpenAIBase:   "http://gateway/v1",
		envOpenAIKey:    "sk-test",
		envGitToken:     "ghs_test",
		envChecks:       `["make verify","go test ./..."]`,
	}
	cfg, err := ConfigFromEnv(func(k string) string { return values[k] }, io.Discard)
	if err != nil {
		t.Fatalf("ConfigFromEnv() unexpected error: %v", err)
	}
	if len(cfg.Checks) != 2 || cfg.Checks[0] != "make verify" {
		t.Fatalf("checks = %v, want the configured commands", cfg.Checks)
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
		Checks:        []string{`test -z "${GIT_TOKEN+x}"`},
		HTTP:          server.Client(),
		Log:           io.Discard,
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
