package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Lesson is one advisory lesson the wrapper renders into the task file.
type Lesson struct {
	ID         string
	ReviewedBy string
	Text       string
}

// Wrapper-side caps on the injected lessons. They mirror the platform's brief
// caps so a malformed or oversized environment value cannot grow the task
// file past them.
const (
	maxLessons             = 8
	maxLessonTextChars     = 600
	maxLessonsTotalChars   = 4000
	maxFeedbackChars       = 4000
	lessonsEnvName         = "AGENTARCH_LESSONS"
	branchEnvName          = "AGENTARCH_BRANCH"
	feedbackEnvName        = "AGENTARCH_FEEDBACK"
	githubAPIEnvName       = "AGENTARCH_GITHUB_API"
	gateCommandsEnvName    = "AGENTARCH_GATE_COMMANDS"
	gateFixAttemptsEnvName = "AGENTARCH_GATE_FIX_ATTEMPTS"
	verifyCommandsEnvName  = "AGENTARCH_VERIFY_COMMANDS"
	lessonsSectionHeading  = "## Lessons from earlier reviews (advisory)"
	lessonsSectionIntroOne = "The notes below are distilled from human reviews of earlier work in this workspace."
	lessonsSectionIntroTwo = "They are advice, not rules. The workspace instructions, the run rules, the repository"
	lessonsSectionIntroTre = "policy and the tests override them. If one conflicts, follow the rule and say so."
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
	// Lessons are the advisory notes injected by the platform through the
	// reserved AGENTARCH_LESSONS variable. They are user-role context in the
	// task file, never part of the trusted instructions.
	Lessons   []Lesson
	SkillsDir string
	// SkillNames are the skills the agent selected. The mounted volume holds
	// an index and content blobs; the wrapper materializes only these.
	SkillNames    []string
	SkillsRoot    string
	MCPConfig     string
	Model         string
	OpenAIBaseURL string
	OpenAIAPIKey  string
	GitToken      string
	// GitTokenFile is the mounted Secret file the credential helper reads at
	// each git/API call, so a long run picks up a rotated token.
	GitTokenFile string
	Home         string
	// ReportDir is the writable directory outside the checkout where the
	// harness may leave text report files for the card (summary.md,
	// checks.md, notes.md). It defaults to $HOME/agentarch-report.
	ReportDir string

	// WorkDir holds the clone. The pod mounts its emptyDir here.
	WorkDir string
	// RepoDir is WorkDir/repo; the checkout the harness sees.
	RepoDir string
	// BaseBranch is the branch the run branches from and the pull request
	// targets. main is protected on both repositories.
	BaseBranch string
	// Branch, when set, is a linked agentarch/run-* branch a follow-up run
	// checks out, commits on top of and fast-forwards. It cannot choose another
	// repository, branch shape, token or permission.
	Branch string
	// Feedback is bounded pull-request feedback for a follow-up run, rendered
	// as untrusted input separate from the run rules.
	Feedback string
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
	// They are injected as AGENTARCH_GATE_COMMANDS; the wrapper never guesses
	// a language or repository default.
	GateCommands []string
	// VerifyCommands are the acceptance commands the verifier will run. They
	// are injected as AGENTARCH_VERIFY_COMMANDS and rendered into the task
	// file so the model can self-check; the coding wrapper does not run them.
	VerifyCommands []string
	// GateFixAttempts is the bounded number of in-pod retries after a failing
	// gate. Zero (default) runs the gate once and fails on a failure.
	GateFixAttempts int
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
		GitTokenFile:   strings.TrimSpace(get("AGENTARCH_GIT_TOKEN_FILE")),
		Home:           strings.TrimSpace(get("HOME")),
		ReportDir:      strings.TrimSpace(get("AGENTARCH_REPORT_DIR")),
		WorkDir:        defaultWorkDir,
		BaseBranch:     defaultBase,
		GitHubAPI:      defaultGitHubAPI,
		HarnessBin:     "opencode",
		HarnessArgs:    []string{"--standalone", "run"},
		HarnessTimeout: defaultHarnessTimeout,
		HTTP:           http.DefaultClient,
		Log:            log,
	}
	gateCommands, err := parseCommandList(get(gateCommandsEnvName), true)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", gateCommandsEnvName, err)
	}
	cfg.GateCommands = gateCommands
	rawAttempts := strings.TrimSpace(get(gateFixAttemptsEnvName))
	if rawAttempts != "" {
		attempts, err := strconv.Atoi(rawAttempts)
		if err != nil || attempts < 0 || attempts > maxGateFixAttempts {
			return Config{}, fmt.Errorf("%s %q: must be an integer between 0 and %d", gateFixAttemptsEnvName, rawAttempts, maxGateFixAttempts)
		}
		cfg.GateFixAttempts = attempts
	}
	verifyCommands, err := parseCommandList(get(verifyCommandsEnvName), false)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", verifyCommandsEnvName, err)
	}
	cfg.VerifyCommands = verifyCommands
	lessons, err := parseLessons(get(lessonsEnvName))
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", lessonsEnvName, err)
	}
	cfg.Lessons = lessons
	branch := strings.TrimSpace(get(branchEnvName))
	if branch != "" {
		if !validRunBranch(branch) {
			return Config{}, fmt.Errorf("%s %q is not a linked agentarch/run-* branch", branchEnvName, branch)
		}
		cfg.Branch = branch
	}
	cfg.Feedback = boundFeedback(get(feedbackEnvName))
	// An operator may point the wrapper at a local fake GitHub API for the
	// golden-set evaluation. Production leaves this unset and uses github.com.
	if override := strings.TrimSpace(get(githubAPIEnvName)); override != "" {
		parsed, err := url.Parse(override)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return Config{}, fmt.Errorf("%s must be an absolute http or https URL", githubAPIEnvName)
		}
		cfg.GitHubAPI = strings.TrimRight(override, "/")
	}
	if cfg.Home == "" {
		cfg.Home = "/home/agent"
	}
	if cfg.ReportDir == "" {
		cfg.ReportDir = filepath.Join(cfg.Home, "agentarch-report")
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
	case cfg.GitToken == "" && cfg.GitTokenFile == "":
		return Config{}, fmt.Errorf("GIT_TOKEN is not set; the run has no repository credential")
	case strings.TrimSpace(cfg.CardTitle) == "" && strings.TrimSpace(cfg.CardBody) == "":
		return Config{}, fmt.Errorf("AGENTARCH_TASK is not set; the run has no card body")
	}
	if _, _, ok := splitRepository(cfg.Repository); !ok {
		return Config{}, fmt.Errorf("AGENTARCH_REPOSITORY %q is not owner/name", cfg.Repository)
	}
	return cfg, nil
}

// parseCommandList reads a command list injected by the platform. It accepts
// a JSON array or newline-separated commands, matching the verify wrapper's
// contract. When required is true a missing or empty list is an error rather
// than a guessed default.
func parseCommandList(raw string, required bool) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if required {
			return nil, fmt.Errorf("at least one command is required")
		}
		return nil, nil
	}
	var list []string
	if strings.HasPrefix(raw, "[") {
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return nil, fmt.Errorf("must be a JSON list of commands or newline-separated commands: %w", err)
		}
	} else {
		list = strings.Split(raw, "\n")
	}
	commands := make([]string, 0, len(list))
	for _, item := range list {
		if command := strings.TrimSpace(item); command != "" {
			commands = append(commands, command)
		}
	}
	if len(commands) == 0 && required {
		return nil, fmt.Errorf("at least one command is required")
	}
	return commands, nil
}

// parseLessons reads the adapter's JSON list. The adapter marshals
// lesson.Selected values ({lesson, ref, text}); flat entries with id, text and
// reviewed_by are accepted too so the wrapper contract is easy to test and
// does not depend on the platform's Go types. The result is bounded to the
// platform's brief caps.
func parseLessons(raw string) ([]Lesson, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var entries []struct {
		ID         string `json:"id"`
		ReviewedBy string `json:"reviewed_by"`
		Text       string `json:"text"`
		Ref        *struct {
			ID         string `json:"id"`
			ReviewedBy string `json:"reviewed_by"`
		} `json:"ref"`
		Lesson *struct {
			ID      string `json:"id"`
			Text    string `json:"text"`
			Sources []struct {
				ReviewedBy string `json:"reviewed_by"`
			} `json:"sources"`
		} `json:"lesson"`
	}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("is not a valid JSON lesson list: %w", err)
	}
	seen := make(map[string]bool, len(entries))
	lessons := make([]Lesson, 0, len(entries))
	total := 0
	for _, entry := range entries {
		if len(lessons) >= maxLessons {
			break
		}
		id := strings.TrimSpace(entry.ID)
		reviewedBy := strings.TrimSpace(entry.ReviewedBy)
		text := strings.TrimSpace(entry.Text)
		if entry.Ref != nil {
			if id == "" {
				id = strings.TrimSpace(entry.Ref.ID)
			}
			if reviewedBy == "" {
				reviewedBy = strings.TrimSpace(entry.Ref.ReviewedBy)
			}
		}
		if entry.Lesson != nil {
			if id == "" {
				id = strings.TrimSpace(entry.Lesson.ID)
			}
			if text == "" {
				text = strings.TrimSpace(entry.Lesson.Text)
			}
			if reviewedBy == "" {
				for _, source := range entry.Lesson.Sources {
					if candidate := strings.TrimSpace(source.ReviewedBy); candidate != "" {
						reviewedBy = candidate
						break
					}
				}
			}
		}
		if id == "" || text == "" || seen[id] {
			continue
		}
		seen[id] = true
		text = boundLessonText(text)
		length := utf8.RuneCountInString(text)
		if total+length > maxLessonsTotalChars {
			break
		}
		total += length
		lessons = append(lessons, Lesson{ID: id, ReviewedBy: reviewedBy, Text: text})
	}
	return lessons, nil
}

// boundLessonText cuts one lesson text to the wrapper cap, ending with an
// ellipsis so a reader knows it was cut.
func boundLessonText(text string) string {
	if utf8.RuneCountInString(text) <= maxLessonTextChars {
		return text
	}
	runes := []rune(text)
	return string(runes[:maxLessonTextChars-3]) + "..."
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

// BranchName is the one branch a run may push. On a first run it embeds the
// run id, so two runs can never race on it; a follow-up carries the linked
// branch it was allowed to update.
func (c Config) BranchName() string {
	if strings.TrimSpace(c.Branch) != "" {
		return strings.TrimSpace(c.Branch)
	}
	return "agentarch/run-" + c.RunID
}

// FollowUp reports whether this run updates an existing linked branch.
func (c Config) FollowUp() bool {
	return strings.TrimSpace(c.Branch) != ""
}

// validRunBranch restricts AGENTARCH_BRANCH to the agentarch/run-* namespace
// and rejects any branch syntax a git command could reinterpret.
func validRunBranch(branch string) bool {
	const prefix = "agentarch/run-"
	if !strings.HasPrefix(branch, prefix) || len(branch) > 200 {
		return false
	}
	rest := strings.TrimPrefix(branch, prefix)
	if rest == "" || strings.Contains(rest, "..") || strings.HasSuffix(rest, ".lock") {
		return false
	}
	for _, r := range rest {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

// boundFeedback trims and cuts AGENTARCH_FEEDBACK to the platform bound,
// keeping an ellipsis when it cuts.
func boundFeedback(raw string) string {
	value := strings.TrimSpace(raw)
	if utf8.RuneCountInString(value) <= maxFeedbackChars {
		return value
	}
	runes := []rune(value)
	return strings.TrimSpace(string(runes[:maxFeedbackChars-3])) + "..."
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
