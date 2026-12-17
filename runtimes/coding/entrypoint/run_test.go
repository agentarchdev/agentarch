package main

import (
	"context"
	"encoding/json"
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
		"AGENTARCH_RUN_ID":     "id-1",
		"AGENTARCH_WORKSPACE":  "agentarch",
		"AGENTARCH_REPOSITORY": "agentarchdev/agentarch",
		"AGENTARCH_MODEL":      "deepseek-flash",
		"OPENAI_BASE_URL":      "http://gateway/v1",
		"OPENAI_API_KEY":       "key",
		"GIT_TOKEN":            "token",
		"AGENTARCH_TASK":       "do the thing",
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
	t.Setenv("AGENTARCH_CLAIMS_JWT", "also-secret")
	t.Setenv("GOMODCACHE", "/home/agent/go/pkg/mod")
	t.Setenv("GOPROXY", "file:///opt/agentarch/gomodcache/cache/download,https://proxy.golang.org|direct")
	env := harnessEnv(Config{Home: "/home/agent", Model: "deepseek-flash"}, "/tmp/config.json")
	preserved := map[string]bool{}
	for _, entry := range env {
		if strings.HasPrefix(entry, "GIT_TOKEN=") || strings.HasPrefix(entry, "AGENTARCH_CLAIMS_JWT=") {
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

func TestRunPushesOneBranchAndOpensADraftPullRequest(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	fake := &fakeGitHub{}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	// The harness writes a change and fails if the token leaked into it.
	cfg.HarnessCommand = []string{"sh", "-c", `test -z "$GIT_TOKEN" && echo change > change.txt`}
	cfg.GateCommands = nil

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
	cfg.GateCommands = nil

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
	cfg.GateCommands = nil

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
	cfg.GateCommands = nil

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
	cfg.GateCommands = nil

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
	cfg.GateCommands = nil

	_, err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "credential") {
		t.Fatalf("Run() = %v, want the credential refusal", err)
	}
}

func bakedChartsDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agent-sandbox-0.1.6.tgz"), []byte("chart archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRunNonAgentArchRepoNeverCommitsBakedCharts(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	server := httptest.NewServer((&fakeGitHub{}).handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	cfg.Repository = "repocompanion/companion"
	cfg.BakedCharts = bakedChartsDir(t)
	cfg.HarnessCommand = []string{"sh", "-c", `echo "updated" >> README.md`}
	cfg.GateCommands = []string{"test ! -e deploy/charts/agent-sandbox-0.1.6.tgz"}

	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	names := lines([]byte(git(t, bare, "show", "--name-only", "--format=", cfg.BranchName())))
	if len(names) != 1 || names[0] != "README.md" {
		t.Fatalf("branch files = %v, want only README.md (no injected chart archives)", names)
	}
	if _, err := os.Stat(filepath.Join(cfg.RepoDir, "deploy", "charts", "agent-sandbox-0.1.6.tgz")); !os.IsNotExist(err) {
		t.Fatalf("target checkout retained injected chart archive: %v", err)
	}
}

func TestRunAgentArchGateSeesBakedChartsButCommitExcludesThem(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	server := httptest.NewServer((&fakeGitHub{}).handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	cfg.BakedCharts = bakedChartsDir(t)
	cfg.HarnessCommand = []string{"sh", "-c", `echo "updated" >> README.md`}
	// The offline AgentArch gate still sees the baked archives.
	cfg.GateCommands = []string{"test -f deploy/charts/agent-sandbox-0.1.6.tgz"}

	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	names := lines([]byte(git(t, bare, "show", "--name-only", "--format=", cfg.BranchName())))
	if len(names) != 1 || names[0] != "README.md" {
		t.Fatalf("branch files = %v, want only README.md (no injected chart archives)", names)
	}
	if _, err := os.Stat(filepath.Join(cfg.RepoDir, "deploy", "charts", "agent-sandbox-0.1.6.tgz")); !os.IsNotExist(err) {
		t.Fatalf("AgentArch checkout retained injected chart archive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.RepoDir, "deploy")); !os.IsNotExist(err) {
		t.Fatalf("AgentArch checkout retained temporary deploy directory: %v", err)
	}
}

func TestRunAgentArchGateRestoresCommittedChartArchive(t *testing.T) {
	requireGit(t)
	bare, seed := seedRemote(t)
	committed := []byte("committed chart bytes\n")
	committedPath := filepath.Join("deploy", "charts", "agent-sandbox-0.1.6.tgz")
	fullPath := filepath.Join(seed, committedPath)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, committed, 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-m", "commit chart archive")
	git(t, seed, "push", "origin", "main")
	server := httptest.NewServer((&fakeGitHub{}).handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	cfg.BakedCharts = bakedChartsDir(t)
	cfg.HarnessCommand = []string{"sh", "-c", `echo "updated" >> README.md`}
	cfg.GateCommands = []string{"grep -qx 'chart archive' deploy/charts/agent-sandbox-0.1.6.tgz"}

	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	names := lines([]byte(git(t, bare, "show", "--name-only", "--format=", cfg.BranchName())))
	if len(names) != 1 || names[0] != "README.md" {
		t.Fatalf("branch files = %v, want only README.md after restoring the committed chart", names)
	}
	if got := git(t, bare, "show", cfg.BranchName()+":"+filepath.ToSlash(committedPath)); got != strings.TrimSpace(string(committed)) {
		t.Fatalf("branch chart bytes = %q, want the committed bytes", got)
	}
	if got, err := os.ReadFile(filepath.Join(cfg.RepoDir, committedPath)); err != nil || string(got) != string(committed) {
		t.Fatalf("checkout chart = %q, %v; want restored committed bytes", got, err)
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
	cfg.GateCommands = nil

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
