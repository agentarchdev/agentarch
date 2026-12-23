// Command agentarch-verify is the ENTRYPOINT of the read-only verification image.
//
// It reads the pod contract, checks out the exact target commit without
// editing, committing, pushing or opening a pull request, runs the configured
// checks, asks the verifier model for an independent review, and prints
// structured markers the platform parses.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	envRunID            = "AGENTARCH_RUN_ID"
	envWorkspace        = "AGENTARCH_WORKSPACE"
	envAgent            = "AGENTARCH_AGENT"
	envRepository       = "AGENTARCH_REPOSITORY"
	envTargetRunID      = "AGENTARCH_TARGET_RUN_ID"
	envTargetCommit     = "AGENTARCH_TARGET_COMMIT"
	envTargetPRURL      = "AGENTARCH_TARGET_PR_URL"
	envTargetPRNum      = "AGENTARCH_TARGET_PR_NUMBER"
	envTargetBaseCommit = "AGENTARCH_TARGET_BASE_COMMIT"
	envTask             = "AGENTARCH_TASK"
	envCardTitle        = "AGENTARCH_CARD_TITLE"
	envCardURL          = "AGENTARCH_CARD_URL"
	envModel            = "AGENTARCH_MODEL"
	envOpenAIBase       = "OPENAI_BASE_URL"
	envOpenAIKey        = "OPENAI_API_KEY"
	envGitToken         = "GIT_TOKEN"
	envGitTokenFile     = "AGENTARCH_GIT_TOKEN_FILE"
	envHome             = "HOME"
	envChecks           = "AGENTARCH_VERIFY_COMMANDS"
	envCloneURL         = "AGENTARCH_CLONE_URL"

	defaultWorkDir = "/workspace"
	defaultHome    = "/home/agent"
	// defaultTimeout bounds checkout, checks and model review.
	defaultTimeout = 40 * time.Minute
)

// Config is the pod contract rendered into a verify run.
type Config struct {
	RunID            string
	Workspace        string
	Agent            string
	Repository       string
	TargetRunID      string
	TargetCommit     string
	TargetPRURL      string
	TargetPRNumber   string
	TargetBaseCommit string
	Task             string
	CardTitle        string
	CardURL          string
	Model            string
	OpenAIBaseURL    string
	OpenAIAPIKey     string
	GitToken         string
	GitTokenFile     string
	Home             string
	WorkDir          string
	RepoDir          string
	// CloneURL overrides the https://github.com/<repository>.git clone URL.
	// Tests point it at a local bare repository.
	CloneURL string
	// Checks are the platform-configured commands run in the checkout.
	Checks []string
	// Timeout bounds the whole wrapper.
	Timeout time.Duration
	// HTTP is the model gateway client. Nil uses http.DefaultClient.
	HTTP *http.Client
	// Log receives command output. Nil discards it.
	Log io.Writer
	// Exec overrides command execution in tests. Nil uses os/exec. env is the
	// complete child environment; an empty entry means the command inherits
	// the runner's environment unchanged.
	Exec func(ctx context.Context, dir string, env []string, name string, args ...string) (string, error)
}

// ConfigFromEnv reads and validates the pod contract. Missing required values
// name the environment variable so the pod log says what the platform failed
// to inject.
func ConfigFromEnv(get func(string) string, log io.Writer) (Config, error) {
	cfg := Config{
		RunID:            strings.TrimSpace(get(envRunID)),
		Workspace:        strings.TrimSpace(get(envWorkspace)),
		Agent:            strings.TrimSpace(get(envAgent)),
		Repository:       strings.TrimSpace(get(envRepository)),
		TargetRunID:      strings.TrimSpace(get(envTargetRunID)),
		TargetCommit:     strings.TrimSpace(get(envTargetCommit)),
		TargetPRURL:      strings.TrimSpace(get(envTargetPRURL)),
		TargetPRNumber:   strings.TrimSpace(get(envTargetPRNum)),
		TargetBaseCommit: strings.TrimSpace(get(envTargetBaseCommit)),
		Task:             get(envTask),
		CardTitle:        get(envCardTitle),
		CardURL:          strings.TrimSpace(get(envCardURL)),
		Model:            strings.TrimSpace(get(envModel)),
		OpenAIBaseURL:    strings.TrimSpace(get(envOpenAIBase)),
		OpenAIAPIKey:     strings.TrimSpace(get(envOpenAIKey)),
		GitToken:         strings.TrimSpace(get(envGitToken)),
		GitTokenFile:     strings.TrimSpace(get(envGitTokenFile)),
		Home:             strings.TrimSpace(get(envHome)),
		WorkDir:          defaultWorkDir,
		Timeout:          defaultTimeout,
		HTTP:             http.DefaultClient,
		Log:              log,
	}
	if cfg.Home == "" {
		cfg.Home = defaultHome
	}
	if override := strings.TrimSpace(get(envCloneURL)); override != "" {
		cfg.CloneURL = override
	}
	checks, err := parseChecks(get(envChecks))
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", envChecks, err)
	}
	cfg.Checks = checks

	required := []struct {
		name  string
		value string
		what  string
	}{
		{envRunID, cfg.RunID, "the run has no id"},
		{envWorkspace, cfg.Workspace, "the run has no workspace"},
		{envAgent, cfg.Agent, "the run has no verifier agent"},
		{envRepository, cfg.Repository, "the run has no repository"},
		{envTargetRunID, cfg.TargetRunID, "the run has no target run id"},
		{envTargetCommit, cfg.TargetCommit, "the run has no target commit"},
		{envModel, cfg.Model, "the run has no model"},
		{envOpenAIBase, cfg.OpenAIBaseURL, "the run has no model gateway"},
		{envOpenAIKey, cfg.OpenAIAPIKey, "the run has no model key"},
	}
	if cfg.GitToken == "" && cfg.GitTokenFile == "" {
		return Config{}, fmt.Errorf("%s is not set; the run has no repository credential", envGitToken)
	}
	for _, field := range required {
		if field.value == "" {
			return Config{}, fmt.Errorf("%s is not set; %s", field.name, field.what)
		}
	}
	if _, _, ok := splitRepository(cfg.Repository); !ok {
		return Config{}, fmt.Errorf("%s %q is not owner/name", envRepository, cfg.Repository)
	}
	cfg.RepoDir = cfg.WorkDir + "/repo"
	return cfg, nil
}

// parseChecks reads AGENTARCH_VERIFY_COMMANDS as a JSON list or newline
// separated commands. The platform bundle must supply at least one check; a
// missing or empty value is an error rather than a guessed repository command.
func parseChecks(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("at least one check is required")
	}
	var list []string
	if strings.HasPrefix(raw, "[") {
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return nil, fmt.Errorf("must be a JSON list of commands or newline-separated commands: %w", err)
		}
	} else {
		list = strings.Split(raw, "\n")
	}
	checks := make([]string, 0, len(list))
	for _, item := range list {
		if command := strings.TrimSpace(item); command != "" {
			checks = append(checks, command)
		}
	}
	if len(checks) == 0 {
		return nil, fmt.Errorf("at least one check is required")
	}
	return checks, nil
}

func splitRepository(repo string) (string, string, bool) {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// DefaultTimeout returns the configured timeout or the default.
func (c Config) DefaultTimeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return defaultTimeout
}
