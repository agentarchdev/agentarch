package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Config is the pod contract rendered into a run. Every value is injected by
// the platform adapter; none is read from the checkout.
type Config struct {
	RunID        string
	Workspace    string
	Agent        string
	Repository   string
	CardTitle    string
	CardBody     string
	CardURL      string
	Instructions string
	SkillsDir    string
	// SkillNames are the skills the agent selected. The mounted volume holds
	// an index and content blobs; the wrapper materializes only these.
	SkillNames    []string
	SkillsRoot    string
	MCPConfig     string
	Model         string
	OpenAIBaseURL string
	OpenAIAPIKey  string
	GitToken      string
	Home          string

	// WorkDir holds the clone. The pod mounts its emptyDir here.
	WorkDir string
	// RepoDir is WorkDir/repo; the checkout the harness sees.
	RepoDir string
	// BaseBranch is the branch the run branches from and the pull request
	// targets. main is protected on both repositories.
	BaseBranch string
	// GitHubAPI is the REST base for the pull request.
	GitHubAPI string
	// CloneURLOverride lets a test clone a local bare repository. Production
	// leaves it empty and clones from github.com.
	CloneURLOverride string

	// HarnessBin and HarnessArgs run the harness non-interactively. A test
	// replaces them with a script.
	HarnessBin  string
	HarnessArgs []string
	// HarnessCommand, when set, replaces the harness program and arguments
	// entirely. Tests use it; production leaves it empty.
	HarnessCommand []string
	// GateCommands run with sh -c in the checkout after the harness exits.
	GateCommands []string
	// BakedCharts is the directory whose .tgz files are copied into
	// deploy/charts before the gate, because the repository does not commit
	// them and the pod has no Helm repository access.
	BakedCharts string
	// HarnessTimeout bounds the whole wrapper: clone, harness, gate, push.
	HarnessTimeout time.Duration
	// HTTP is the client for the GitHub API. Nil uses http.DefaultClient.
	HTTP *http.Client
	// Log receives the harness's own output. Nil discards it.
	Log io.Writer
}

const (
	defaultWorkDir   = "/workspace"
	defaultBase      = "main"
	defaultGitHubAPI = "https://api.github.com"
	// defaultHarnessTimeout leaves room inside the 2400 s execution cap for
	// the gate and the push after the model stops.
	defaultHarnessTimeout = 45 * time.Minute
	// defaultBakedCharts is where the image stores the resolved chart
	// dependencies. The wrapper copies them after the clone.
	defaultBakedCharts = "/opt/agentarch/charts"
)

// ConfigFromEnv reads the pod contract. A missing required value names the
// variable, so the pod log says what the platform failed to inject.
func ConfigFromEnv(get func(string) string, log io.Writer) (Config, error) {
	cfg := Config{
		RunID:          strings.TrimSpace(get("AGENTARCH_RUN_ID")),
		Workspace:      strings.TrimSpace(get("AGENTARCH_WORKSPACE")),
		Agent:          strings.TrimSpace(get("AGENTARCH_AGENT")),
		Repository:     strings.TrimSpace(get("AGENTARCH_REPOSITORY")),
		CardTitle:      get("AGENTARCH_CARD_TITLE"),
		CardBody:       get("AGENTARCH_TASK"),
		CardURL:        strings.TrimSpace(get("AGENTARCH_CARD_URL")),
		Instructions:   get("AGENTARCH_INSTRUCTIONS"),
		SkillsDir:      strings.TrimSpace(get("AGENTARCH_SKILLS_DIR")),
		SkillNames:     splitList(get("AGENTARCH_SKILLS")),
		MCPConfig:      strings.TrimSpace(get("AGENTARCH_MCP_CONFIG")),
		Model:          strings.TrimSpace(get("AGENTARCH_MODEL")),
		OpenAIBaseURL:  strings.TrimSpace(get("OPENAI_BASE_URL")),
		OpenAIAPIKey:   strings.TrimSpace(get("OPENAI_API_KEY")),
		GitToken:       strings.TrimSpace(get("GIT_TOKEN")),
		Home:           strings.TrimSpace(get("HOME")),
		WorkDir:        defaultWorkDir,
		BaseBranch:     defaultBase,
		GitHubAPI:      defaultGitHubAPI,
		HarnessBin:     "opencode",
		HarnessArgs:    []string{"--standalone", "run"},
		GateCommands:   []string{"go build ./...", "make verify"},
		BakedCharts:    defaultBakedCharts,
		HarnessTimeout: defaultHarnessTimeout,
		HTTP:           http.DefaultClient,
		Log:            log,
	}
	if cfg.Home == "" {
		cfg.Home = "/home/agent"
	}
	cfg.RepoDir = cfg.WorkDir + "/repo"

	switch {
	case cfg.RunID == "":
		return Config{}, fmt.Errorf("AGENTARCH_RUN_ID is not set; the run has no id")
	case cfg.Workspace == "":
		return Config{}, fmt.Errorf("AGENTARCH_WORKSPACE is not set; the run has no workspace")
	case cfg.Repository == "":
		return Config{}, fmt.Errorf("AGENTARCH_REPOSITORY is not set; the run has no repository")
	case cfg.Model == "":
		return Config{}, fmt.Errorf("AGENTARCH_MODEL is not set; the run has no model")
	case cfg.OpenAIBaseURL == "":
		return Config{}, fmt.Errorf("OPENAI_BASE_URL is not set; the run has no model gateway")
	case cfg.OpenAIAPIKey == "":
		return Config{}, fmt.Errorf("OPENAI_API_KEY is not set; the run has no model key")
	case cfg.GitToken == "":
		return Config{}, fmt.Errorf("GIT_TOKEN is not set; the run has no repository credential")
	case strings.TrimSpace(cfg.CardTitle) == "" && strings.TrimSpace(cfg.CardBody) == "":
		return Config{}, fmt.Errorf("AGENTARCH_TASK is not set; the run has no card body")
	}
	if _, _, ok := splitRepository(cfg.Repository); !ok {
		return Config{}, fmt.Errorf("AGENTARCH_REPOSITORY %q is not owner/name", cfg.Repository)
	}
	return cfg, nil
}

// splitList parses a comma-separated environment value into the names it
// holds, dropping blanks and duplicates so a doubled name is one skill.
func splitList(raw string) []string {
	var names []string
	seen := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

// splitRepository separates owner/name and rejects a malformed value.
func splitRepository(repository string) (owner, name string, ok bool) {
	parts := strings.Split(strings.TrimSpace(repository), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// BranchName is the one branch a run may push. It embeds the run id, so two
// runs can never race on it.
func (c Config) BranchName() string {
	return "agentarch/run-" + c.RunID
}

// CloneURL is where the wrapper clones from. Tests point it at a local path.
func (c Config) CloneURL() string {
	if c.CloneURLOverride != "" {
		return c.CloneURLOverride
	}
	if url := os.Getenv("AGENTARCH_CLONE_URL"); url != "" {
		return url
	}
	return "https://github.com/" + c.Repository + ".git"
}

// HarnessTimeoutEnv lets the operator shorten the whole-run bound; the default
// is inside the bundle's execution cap.
func (c Config) DefaultTimeout() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("AGENTARCH_HARNESS_TIMEOUT")); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
			return parsed
		}
	}
	return c.HarnessTimeout
}
