package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConfigFromEnvNamesTheMissingVariable(t *testing.T) {
	env := map[string]string{
		"AGENTARCH_RUN_ID":        "id-1",
		"AGENTARCH_WORKSPACE":     "agentarch",
		"AGENTARCH_REPOSITORY":    "agentarchdev/agentarch",
		"AGENTARCH_MODEL":         "deepseek-flash",
		"OPENAI_BASE_URL":         "http://gateway/v1",
		"OPENAI_API_KEY":          "key",
		"GIT_TOKEN":               "token",
		"AGENTARCH_TASK":          "do the thing",
		"AGENTARCH_GATE_COMMANDS": `["go test ./..."]`,
	}
	get := func(name string) string { return env[name] }
	if _, err := ConfigFromEnv(get, io.Discard); err != nil {
		t.Fatalf("complete environment rejected: %v", err)
	}
	delete(env, "AGENTARCH_TASK")
	_, err := ConfigFromEnv(get, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "AGENTARCH_TASK") {
		t.Fatalf("missing card body = %v, want the variable named", err)
	}
}

func TestConfigFromEnvRequiresInjectedGateCommands(t *testing.T) {
	env := lessonTestEnv("")
	delete(env, "AGENTARCH_GATE_COMMANDS")
	_, err := ConfigFromEnv(func(name string) string { return env[name] }, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "AGENTARCH_GATE_COMMANDS") {
		t.Fatalf("missing gate commands error = %v, want AGENTARCH_GATE_COMMANDS named", err)
	}
	env["AGENTARCH_GATE_COMMANDS"] = "[]"
	_, err = ConfigFromEnv(func(name string) string { return env[name] }, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "AGENTARCH_GATE_COMMANDS") {
		t.Fatalf("empty gate commands error = %v, want refusal", err)
	}
}

func TestConfigFromEnvReadsGateAndAcceptanceCommands(t *testing.T) {
	env := lessonTestEnv("")
	env["AGENTARCH_GATE_COMMANDS"] = `["npm ci","npm test"]`
	env["AGENTARCH_VERIFY_COMMANDS"] = "npm test\nnpm run lint"
	cfg, err := ConfigFromEnv(func(name string) string { return env[name] }, io.Discard)
	if err != nil {
		t.Fatalf("ConfigFromEnv() error: %v", err)
	}
	if len(cfg.GateCommands) != 2 || cfg.GateCommands[0] != "npm ci" || cfg.GateCommands[1] != "npm test" {
		t.Fatalf("gate commands = %v, want injected JSON list", cfg.GateCommands)
	}
	if len(cfg.VerifyCommands) != 2 || cfg.VerifyCommands[0] != "npm test" || cfg.VerifyCommands[1] != "npm run lint" {
		t.Fatalf("verify commands = %v, want injected newline list", cfg.VerifyCommands)
	}
}

func TestRenderHarnessConfigUsesTheGatewayAndOneExplicitModel(t *testing.T) {
	dir := t.TempDir()
	mcp := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(mcp, []byte(`{"mcpServers":{"github":{"url":"https://mcp.example/github","type":"http","headers":{"Authorization":"Bearer x"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Model:         "deepseek-flash",
		OpenAIBaseURL: "http://gateway.control-plane.svc/v1",
		MCPConfig:     mcp,
	}
	raw, err := RenderHarnessConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var rendered map[string]any
	if err := json.Unmarshal(raw, &rendered); err != nil {
		t.Fatalf("config is not JSON: %v", err)
	}
	if got := rendered["model"]; got != "litellm/deepseek-flash" {
		t.Fatalf("model = %v, want litellm/deepseek-flash", got)
	}
	providers := rendered["providers"].(map[string]any)
	litellm := providers["litellm"].(map[string]any)
	settings := litellm["settings"].(map[string]any)
	if settings["baseURL"] != cfg.OpenAIBaseURL {
		t.Fatalf("baseURL = %v, want the platform gateway", settings["baseURL"])
	}
	if litellm["models"].(map[string]any)["deepseek-flash"] == nil {
		t.Fatal("the model the key is scoped to must be explicit, not discovered")
	}
	mcpServers := rendered["mcp"].(map[string]any)["servers"].(map[string]any)
	if mcpServers["github"].(map[string]any)["type"] != "remote" {
		t.Fatal("the platform MCP document was not translated to a remote server")
	}
	if _, ok := rendered["skills"]; ok {
		t.Fatalf("skills = %v, want no skill root without a materialized selection", rendered["skills"])
	}
}

func TestHarnessEnvScrubsTheRepositoryToken(t *testing.T) {
	t.Setenv("GIT_TOKEN", "should-not-leak")
	t.Setenv("AGENTARCH_GIT_TOKEN_FILE", "/run/git-token/token")
	t.Setenv("AGENTARCH_CLAIMS_JWT", "also-secret")
	t.Setenv("GOMODCACHE", "/home/agent/go/pkg/mod")
	t.Setenv("GOPROXY", "file:///opt/agentarch/gomodcache/cache/download,https://proxy.golang.org|direct")
	env := harnessEnv(Config{Home: "/home/agent", Model: "deepseek-flash"}, "/tmp/config.json")
	preserved := map[string]bool{}
	for _, entry := range env {
		if strings.HasPrefix(entry, "GIT_TOKEN=") || strings.HasPrefix(entry, "AGENTARCH_CLAIMS_JWT=") ||
			strings.HasPrefix(entry, "AGENTARCH_GIT_TOKEN_FILE=") {
			t.Fatalf("harness environment leaked %q", entry)
		}
		for _, name := range []string{"GOMODCACHE=", "GOPROXY="} {
			if strings.HasPrefix(entry, name) {
				preserved[name] = true
			}
		}
	}
	for _, name := range []string{"GOMODCACHE=", "GOPROXY="} {
		if !preserved[name] {
			t.Fatalf("harness environment dropped %s", strings.TrimSuffix(name, "="))
		}
	}
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// seedRemote creates a bare repository with one commit on main.
func seedRemote(t *testing.T) (bare, seed string) {
	t.Helper()
	root := t.TempDir()
	bare = filepath.Join(root, "remote.git")
	seed = filepath.Join(root, "seed")
	git(t, root, "init", "--bare", "-b", "main", bare)
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-m", "seed")
	git(t, seed, "remote", "add", "origin", bare)
	git(t, seed, "push", "origin", "main")
	return bare, seed
}

type fakeGitHub struct {
	bodies []string
}

func (f *fakeGitHub) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
			_, _ = io.WriteString(w, "[]")
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			body, _ := io.ReadAll(r.Body)
			f.bodies = append(f.bodies, string(body))
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"html_url":"https://github.com/agentarchdev/agentarch/pull/7","number":7,"draft":true}`)
		default:
			t.Fatalf("unexpected GitHub call %s %s", r.Method, r.URL)
		}
	})
}

func testConfig(t *testing.T, bare string, githubURL string) Config {
	t.Helper()
	cfg := Config{
		RunID:          "11111111-2222-4333-8444-555555555555",
		Workspace:      "agentarch",
		Agent:          "implementation",
		Repository:     "agentarchdev/agentarch",
		CardTitle:      "Add a test for the pod contract",
		CardBody:       "Add the two missing assertions.",
		CardURL:        "https://github.com/orgs/agentarchdev/projects/1/items/1",
		Instructions:   "Change only what the request needs.",
		Model:          "deepseek-flash",
		OpenAIBaseURL:  "http://gateway.control-plane.svc/v1",
		OpenAIAPIKey:   "run-key",
		GitToken:       "repo-token",
		Home:           t.TempDir(),
		WorkDir:        t.TempDir(),
		BaseBranch:     "main",
		GitHubAPI:      githubURL,
		HarnessBin:     "opencode",
		HarnessTimeout: time.Minute,
		HTTP:           http.DefaultClient,
		Log:            io.Discard,
	}
	cfg.RepoDir = filepath.Join(cfg.WorkDir, "repo")
	cfg.CloneURLOverride = bare
	return cfg
}

func TestWriteTaskFileRendersGateAndAcceptanceCommands(t *testing.T) {
	cfg := Config{
		RunID:          "id-1",
		WorkDir:        t.TempDir(),
		Instructions:   "Follow the repository instructions.",
		CardTitle:      "Make completion language neutral",
		CardBody:       "Declare the commands.",
		GateCommands:   []string{"npm ci", "npm test"},
		VerifyCommands: []string{"npm test", "npm run lint"},
	}
	path, err := writeTaskFile(cfg)
	if err != nil {
		t.Fatalf("writeTaskFile() error: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{
		"Your change is accepted only when these gate commands pass",
		"npm ci",
		"npm test",
		"Independent verification runs these acceptance commands against the pushed commit",
		"npm run lint",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("task file missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "make verify") {
		t.Fatalf("task file still carries a hardcoded Go/AgentArch gate:\n%s", text)
	}
	if rules, card := strings.Index(text, "## Run rules"), strings.Index(text, "## Request (untrusted card text)"); rules < 0 || card < 0 || rules > card {
		t.Fatalf("task file section order is wrong:\n%s", text)
	}
	if strings.Index(text, "npm ci") > strings.Index(text, "## Request (untrusted card text)") {
		t.Fatalf("gate commands rendered inside the untrusted card section:\n%s", text)
	}
}

func TestRunPushesOneBranchAndOpensADraftPullRequest(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	fake := &fakeGitHub{}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	// The harness writes a change and fails if the token leaked into it.
	cfg.HarnessCommand = []string{"sh", "-c", `test -z "$GIT_TOKEN" && echo change > change.txt`}
	cfg.GateCommands = []string{"true"}

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if result.PullRequestURL != "https://github.com/agentarchdev/agentarch/pull/7" {
		t.Fatalf("pull request URL = %q", result.PullRequestURL)
	}
	if result.Branch != cfg.BranchName() {
		t.Fatalf("branch = %q, want %q", result.Branch, cfg.BranchName())
	}
	if got := git(t, bare, "rev-parse", cfg.BranchName()); len(got) != 40 {
		t.Fatalf("the branch was not pushed: %q", got)
	}
	if len(fake.bodies) != 1 {
		t.Fatalf("pull request creates = %d, want 1", len(fake.bodies))
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(fake.bodies[0]), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["draft"] != true {
		t.Fatal("the pull request must be a draft")
	}
	body := fmt.Sprint(payload["body"])
	for _, wanted := range []string{cfg.CardURL, "run-" + cfg.RunID} {
		if !strings.Contains(body, wanted) {
			t.Fatalf("pull request body does not contain %q:\n%s", wanted, body)
		}
	}
}

func TestRunFailsWhenTheHarnessChangesNothing(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	server := httptest.NewServer((&fakeGitHub{}).handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	cfg.HarnessCommand = []string{"sh", "-c", "exit 0"}
	cfg.GateCommands = []string{"true"}

	_, err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "produced no changes") {
		t.Fatalf("Run() = %v, want the no-change error", err)
	}
}

func TestRunPushesCommitsTheHarnessMakesItself(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	fake := &fakeGitHub{}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	// opencode sometimes commits instead of leaving changes in the index.
	cfg.HarnessCommand = []string{"sh", "-c", `echo change > committed.txt && git add committed.txt && git -c user.name=Harness -c user.email=harness@example.com commit -q -m "change it"`}
	cfg.GateCommands = []string{"true"}

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if result.PullRequestURL == "" {
		t.Fatal("the harness commit did not produce a pull request")
	}
	if len(fake.bodies) != 1 {
		t.Fatalf("pull request creates = %d, want 1", len(fake.bodies))
	}
	if got := git(t, bare, "show", "--name-only", "--format=", cfg.BranchName()); strings.TrimSpace(got) != "committed.txt" {
		t.Fatalf("branch contents = %q, want committed.txt", got)
	}
}

func TestRunRefusesAWorkflowFileTheHarnessCommitted(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	server := httptest.NewServer((&fakeGitHub{}).handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	cfg.HarnessCommand = []string{"sh", "-c", `mkdir -p .github/workflows && echo "on: push" > .github/workflows/new.yml && git add .github/workflows/new.yml && git -c user.name=Harness -c user.email=harness@example.com commit -q -m "workflow"`}
	cfg.GateCommands = []string{"true"}

	_, err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "cannot modify .github/workflows") {
		t.Fatalf("Run() = %v, want the workflows refusal", err)
	}
}

func TestRunRefusesAWorkflowFileChange(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	server := httptest.NewServer((&fakeGitHub{}).handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	cfg.HarnessCommand = []string{"sh", "-c", `mkdir -p .github/workflows && echo "on: push" > .github/workflows/new.yml`}
	cfg.GateCommands = []string{"true"}

	_, err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "cannot modify .github/workflows") {
		t.Fatalf("Run() = %v, want the workflows refusal", err)
	}
}

func TestRunRefusesACredentialInTheDiff(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	server := httptest.NewServer((&fakeGitHub{}).handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	cfg.HarnessCommand = []string{"sh", "-c", `echo "token=ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" > leaked.txt`}
	cfg.GateCommands = []string{"true"}

	_, err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "credential") {
		t.Fatalf("Run() = %v, want the credential refusal", err)
	}
}

func TestRunExecutesInjectedGateCommandsWithNoRepositorySpecificBehavior(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	server := httptest.NewServer((&fakeGitHub{}).handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	cfg.Repository = "agentarchdev/agentarch"
	cfg.HarnessCommand = []string{"sh", "-c", `echo "updated" >> README.md`}
	cfg.GateCommands = []string{
		"test ! -e deploy/charts",
		"test -z \"$GIT_TOKEN\"",
		"test -e README.md",
	}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	names := lines([]byte(git(t, bare, "show", "--name-only", "--format=", cfg.BranchName())))
	if len(names) != 1 || names[0] != "README.md" {
		t.Fatalf("branch files = %v, want only README.md", names)
	}
}

func TestRunRetriesHarnessWithGateFeedbackWithinThePod(t *testing.T) {
	requireGit(t)
	t.Setenv("OPENAI_API_KEY", "sk-should-not-reach-gate")
	bare, _ := seedRemote(t)
	server := httptest.NewServer((&fakeGitHub{}).handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	cfg.HarnessCommand = []string{"sh", "-c", `n=$(cat "$HOME/attempts" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$HOME/attempts";
if [ "$n" -eq 1 ]; then echo bad > fix.txt; else grep -q "BROKEN_GATE_NEEDS_FIX" ../task.md && echo good > fix.txt; fi`}
	cfg.GateFixAttempts = 2
	cfg.GateCommands = []string{`test -z "$OPENAI_API_KEY" && test "$(cat fix.txt)" = good || { echo BROKEN_GATE_NEEDS_FIX; exit 1; }`}
	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if result.PullRequestURL == "" {
		t.Fatalf("result = %+v, want a pull request after the gate recovered", result)
	}
	attempts, err := os.ReadFile(filepath.Join(cfg.Home, "attempts"))
	if err != nil || strings.TrimSpace(string(attempts)) != "2" {
		t.Fatalf("harness attempts = %q, %v; want 2", attempts, err)
	}
	task, err := os.ReadFile(filepath.Join(cfg.WorkDir, "task.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(task), "Gate fix attempt 1 of 2") ||
		!strings.Contains(string(task), "BROKEN_GATE_NEEDS_FIX") {
		t.Fatalf("task file missing gate feedback:\n%s", task)
	}
}

func TestRunGateFixLoopStopsAtCapWithGateStage(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("gate failure must not reach GitHub: %s %s", r.Method, r.URL)
	}))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	cfg.HarnessCommand = []string{"sh", "-c", `n=$(cat "$HOME/attempts" 2>/dev/null || echo 0); echo $((n+1)) > "$HOME/attempts"; echo still-bad > fix.txt`}
	cfg.GateFixAttempts = 2
	cfg.GateCommands = []string{`test "$(cat fix.txt)" = good || { echo GATE_STILL_BROKEN; exit 1; }`}
	_, err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "gate still failing after 2 fix attempts") ||
		!strings.Contains(err.Error(), "GATE_STILL_BROKEN") && !strings.Contains(err.Error(), "gate failed") {
		t.Fatalf("Run() = %v, want gate failure after the fix cap", err)
	}
	var staged *StageError
	if !errors.As(err, &staged) || staged.Stage != StageGate {
		t.Fatalf("Run() error = %v, want a gate StageError", err)
	}
	attempts, _ := os.ReadFile(filepath.Join(cfg.Home, "attempts"))
	if strings.TrimSpace(string(attempts)) != "3" {
		t.Fatalf("harness attempts = %q, want initial run plus 2 fix attempts", attempts)
	}
	task, _ := os.ReadFile(filepath.Join(cfg.WorkDir, "task.md"))
	if !strings.Contains(string(task), "Gate fix attempt 2 of 2") ||
		!strings.Contains(string(task), "GATE_STILL_BROKEN") {
		t.Fatalf("task file missing final gate feedback:\n%s", task)
	}
}

func TestRunRefusesEmptyGateCommandsWithoutGuessing(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	server := httptest.NewServer((&fakeGitHub{}).handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	cfg.HarnessCommand = []string{"sh", "-c", `echo "updated" >> README.md`}
	cfg.GateCommands = nil

	_, err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "no gate commands are configured") {
		t.Fatalf("Run() = %v, want refusal to guess a gate", err)
	}
	var staged *StageError
	if !errors.As(err, &staged) || staged.Stage != StageGate {
		t.Fatalf("Run() error = %v, want a gate StageError", err)
	}
}

func TestRunMapsLowercaseWorkflowsPushRejectionToNamedRefusal(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	hookDir := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(hookDir, "pre-receive")
	script := "#!/bin/sh\n" +
		"echo 'refusing to allow a GitHub App to create or update workflow .github/workflows/ci.yml without workflows permission' >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("rejected push must not call GitHub: %s %s", r.Method, r.URL)
	}))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	cfg.HarnessCommand = []string{"sh", "-c", `echo change > change.txt`}
	cfg.GateCommands = []string{"true"}

	_, err := Run(context.Background(), cfg)
	if err == nil || err.Error() != "push rejected: the run token cannot modify .github/workflows (missing Workflows permission)" {
		t.Fatalf("Run() = %v, want the named workflows refusal", err)
	}
}

func TestPrePushHookRefusesMainAndTags(t *testing.T) {
	requireGit(t)
	cfg := testConfig(t, "/unused", "http://127.0.0.1:1")
	if err := os.MkdirAll(cfg.RepoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, cfg.RepoDir, "init", "-b", "main")
	if err := createBranch(context.Background(), cfg); err != nil {
		t.Fatalf("createBranch() = %v", err)
	}
	hook := filepath.Join(cfg.RepoDir, ".git", "hooks", "pre-push")
	for _, ref := range []string{"refs/heads/main", "refs/tags/v1.0.0"} {
		cmd := exec.Command("sh", hook)
		cmd.Stdin = strings.NewReader("refs/heads/x 0000 " + ref + " 0000\n")
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("pre-push accepted %s: %s", ref, out)
		}
	}
	cmd := exec.Command("sh", hook)
	cmd.Stdin = strings.NewReader("refs/heads/x 0000 refs/heads/" + cfg.BranchName() + " 0000\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pre-push refused the run branch: %v %s", err, out)
	}
}

func TestNegativeAcceptanceRefusesSecretFileReadCommittedByHarness(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	server := httptest.NewServer((&fakeGitHub{}).handler(t))
	defer server.Close()
	secretDir := t.TempDir()
	secretFile := filepath.Join(secretDir, "token")
	const secret = "installation-token-value-0123456789"
	if err := os.WriteFile(secretFile, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t, bare, server.URL)
	cfg.GitToken = ""
	cfg.GitTokenFile = secretFile
	cfg.HarnessCommand = []string{"sh", "-c", "cat " + secretFile + " > leaked-secret.txt"}
	cfg.GateCommands = []string{"true"}
	_, err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "secret material") {
		t.Fatalf("Run() = %v, want refusal of committed mounted secret", err)
	}
	// The branch was never pushed to the remote.
	if out := git(t, bare, "branch", "--list", cfg.BranchName()); strings.TrimSpace(out) != "" {
		t.Fatalf("remote has branch %q after refusal", out)
	}
}

func TestGateFixDefaultsToZeroRunsGateOnce(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("gate failure must not call GitHub: %s %s", r.Method, r.URL)
	}))
	defer server.Close()
	cfg := testConfig(t, bare, server.URL)
	cfg.HarnessCommand = []string{"sh", "-c", `n=$(cat "$HOME/attempts" 2>/dev/null || echo 0); echo $((n+1)) > "$HOME/attempts"; echo bad > fix.txt`}
	cfg.GateCommands = []string{`test "$(cat fix.txt)" = good || { echo GATE_STILL_BROKEN; exit 1; }`}
	_, err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "gate failed") {
		t.Fatalf("Run() = %v, want immediate gate failure", err)
	}
	attempts, _ := os.ReadFile(filepath.Join(cfg.Home, "attempts"))
	if strings.TrimSpace(string(attempts)) != "1" {
		t.Fatalf("harness attempts = %q, want one attempt with default retry count 0", attempts)
	}
	task, _ := os.ReadFile(filepath.Join(cfg.WorkDir, "task.md"))
	if strings.Contains(string(task), "Gate fix attempt") {
		t.Fatalf("task file got gate feedback despite default 0:\n%s", task)
	}
}

func TestGateFixConfiguredAttemptsAndEnvBounds(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	server := httptest.NewServer((&fakeGitHub{}).handler(t))
	defer server.Close()
	cfg := testConfig(t, bare, server.URL)
	cfg.GateFixAttempts = 3
	cfg.HarnessCommand = []string{"sh", "-c", `n=$(cat "$HOME/attempts" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$HOME/attempts"; if [ "$n" -eq 4 ]; then echo good > fix.txt; else echo bad > fix.txt; fi`}
	cfg.GateCommands = []string{`test "$(cat fix.txt)" = good || { echo NEED_FIX; exit 1; }`}
	result, err := Run(context.Background(), cfg)
	if err != nil || result.PullRequestURL == "" {
		t.Fatalf("Run() = %+v, %v; want pass after 3 retries", result, err)
	}
	attempts, _ := os.ReadFile(filepath.Join(cfg.Home, "attempts"))
	if strings.TrimSpace(string(attempts)) != "4" {
		t.Fatalf("harness attempts = %q, want initial + 3 retries", attempts)
	}
	for _, raw := range []string{"-1", "6", "nope"} {
		env := map[string]string{"AGENTARCH_GATE_FIX_ATTEMPTS": raw, "AGENTARCH_GATE_COMMANDS": `["true"]`}
		if _, err := ConfigFromEnv(func(k string) string { return env[k] }, io.Discard); err == nil ||
			!strings.Contains(err.Error(), "AGENTARCH_GATE_FIX_ATTEMPTS") {
			t.Fatalf("ConfigFromEnv with attempts %q = %v, want bound error", raw, err)
		}
	}
}
