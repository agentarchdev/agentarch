package factory

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Specialist workflow bounds. A workflow is a small bounded set of read-only
// verify agents; it is not a general orchestration graph.
const (
	MaxWorkflowAgents           = 4
	MaxStageWorkflows           = 4
	MaxWorkflowTriggers         = 4
	MaxWorkflowTriggerKeyLength = 128
	MaxWorkflowDescriptionBytes = 1024

	// WorkflowTriggerColumn fires when a card enters or parks at a squad
	// column.
	WorkflowTriggerColumn = "column"
	// WorkflowTriggerModeAdvisory records and comments on a workflow result
	// without moving the card or blocking the stage.
	WorkflowTriggerModeAdvisory = "advisory"
	// WorkflowTriggerPullRequest fires on a pull_request webhook action.
	WorkflowTriggerPullRequest = "pull_request"
	// WorkflowTriggerManual allows an authenticated on-request start.
	WorkflowTriggerManual = "manual"
	// WorkflowTriggerSchedule fires on a deterministic time slot.
	WorkflowTriggerSchedule = "schedule"

	MinWorkflowScheduleInterval = time.Hour
	MaxWorkflowScheduleInterval = 7 * 24 * time.Hour
)

var (
	// DefaultPullRequestTriggerActions fire when no actions are named.
	DefaultPullRequestTriggerActions = []string{"opened", "synchronize"}
	// AllowedPullRequestTriggerActions are the bounded GitHub pull_request
	// actions a workflow trigger may name.
	AllowedPullRequestTriggerActions = map[string]bool{
		"opened": true, "synchronize": true, "reopened": true, "ready_for_review": true,
	}
)

// workflowFile is the strict on-disk shape of workflows/<name>.yaml.
type workflowFile struct {
	Name        string                `yaml:"name"`
	Description string                `yaml:"description"`
	Agents      []string              `yaml:"agents"`
	Limits      workflowLimitsFile    `yaml:"limits"`
	Outputs     workflowOutputsFile   `yaml:"outputs"`
	Triggers    []workflowTriggerFile `yaml:"triggers"`
}

type workflowTriggerFile struct {
	On         string   `yaml:"on"`
	Column     string   `yaml:"column"`
	Mode       string   `yaml:"mode"`
	Actions    []string `yaml:"actions"`
	Every      string   `yaml:"every"`
	Repository string   `yaml:"repository"`
	Ref        string   `yaml:"ref"`
}

type workflowLimitsFile struct {
	TimeoutSeconds int     `yaml:"timeout_seconds"`
	BudgetUSD      float64 `yaml:"budget_usd"`
}

type workflowOutputsFile struct {
	CardComment   bool `yaml:"card_comment"`
	PRComment     bool `yaml:"pr_comment"`
	GateEvidence  bool `yaml:"gate_evidence"`
	RequestRework bool `yaml:"request_rework"`
}

// Workflow is one validated specialist workflow definition. It travels in the
// snapshot so a trigger pins the definition version it started with.
type Workflow struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Agents      []string          `json:"agents"`
	Limits      WorkflowLimits    `json:"limits"`
	Outputs     WorkflowOutputs   `json:"outputs"`
	Triggers    []WorkflowTrigger `json:"triggers,omitempty"`
}

// WorkflowTrigger names one event that starts a specialist workflow without
// changing the card's stage policy.
type WorkflowTrigger struct {
	On         string   `json:"on"`
	Column     string   `json:"column,omitempty"`
	Mode       string   `json:"mode"`
	Actions    []string `json:"actions,omitempty"`
	Every      string   `json:"every,omitempty"`
	Repository string   `json:"repository,omitempty"`
	Ref        string   `json:"ref,omitempty"`
}

// ScheduleTriggers returns the workflow's schedule triggers.
func (w Workflow) ScheduleTriggers() []WorkflowTrigger {
	var out []WorkflowTrigger
	for _, trigger := range w.Triggers {
		if trigger.On == WorkflowTriggerSchedule {
			out = append(out, trigger)
		}
	}
	return out
}

// TriggersManually reports whether this workflow allows an on-request start.
func (w Workflow) TriggersManually() bool {
	for _, trigger := range w.Triggers {
		if trigger.On == WorkflowTriggerManual {
			return true
		}
	}
	return false
}

// TriggersPullRequest reports whether this workflow fires for a pull_request
// webhook action.
func (w Workflow) TriggersPullRequest(action string) bool {
	action = strings.ToLower(strings.TrimSpace(action))
	if action == "" {
		return false
	}
	for _, trigger := range w.Triggers {
		if trigger.On != WorkflowTriggerPullRequest {
			continue
		}
		for _, allowed := range trigger.Actions {
			if allowed == action {
				return true
			}
		}
	}
	return false
}

// WorkflowLimits bound one specialist workflow's execution and spend.
type WorkflowLimits struct {
	TimeoutSeconds int     `json:"timeout_seconds"`
	BudgetUSD      float64 `json:"budget_usd"`
}

// WorkflowOutputs name where a specialist workflow may publish its result. A
// result is always stored and appended to the ledger; these gates control the
// card comment, the linked pull-request comment and gate evidence.
type WorkflowOutputs struct {
	CardComment   bool `json:"card_comment,omitempty"`
	PRComment     bool `json:"pr_comment,omitempty"`
	GateEvidence  bool `json:"gate_evidence,omitempty"`
	RequestRework bool `json:"request_rework,omitempty"`
}

// loadWorkflows reads the optional workflows/ directory of one workspace. One
// YAML file holds one workflow named after its file. Every finding names the
// file and field.
func loadWorkflows(dir string, agents []Agent, squad *Squad, opts LoadOptions) (map[string]Workflow, []error) {
	workflowsDir := filepath.Join(dir, "workflows")
	entries, err := os.ReadDir(workflowsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []error{fieldError(workflowsDir, "", "%v", err)}
	}
	kinds := make(map[string]string, len(agents))
	for _, agent := range agents {
		kind := agent.Kind
		if kind == "" {
			kind = KindShell
		}
		kinds[agent.Name] = kind
	}
	var (
		errs   []error
		loaded []Workflow
		seen   = make(map[string]string)
	)
	for _, entry := range entries {
		path := filepath.Join(workflowsDir, entry.Name())
		if entry.IsDir() {
			errs = append(errs, fieldError(path, "", "must be a YAML workflow file, found a directory"))
			continue
		}
		extension := strings.ToLower(filepath.Ext(entry.Name()))
		if extension != ".yaml" && extension != ".yml" {
			errs = append(errs, fieldError(path, "", "must be a YAML workflow file (.yaml or .yml)"))
			continue
		}
		base := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		var raw workflowFile
		if err := decodeYAML(path, &raw); err != nil {
			errs = append(errs, err)
			continue
		}
		workflow, workflowErrs := validateWorkflow(path, base, raw, kinds, squad, opts)
		if raw.Name != "" {
			if first, ok := seen[raw.Name]; ok {
				errs = append(errs, fieldError(path, "name",
					"workflow %q is also defined in %s", raw.Name, first))
				continue
			}
			seen[raw.Name] = path
		}
		errs = append(errs, workflowErrs...)
		if len(workflowErrs) == 0 {
			loaded = append(loaded, workflow)
		}
	}
	if len(errs) > 0 {
		return nil, errs
	}
	if len(loaded) == 0 {
		return nil, nil
	}
	result := make(map[string]Workflow, len(loaded))
	for _, workflow := range loaded {
		result[workflow.Name] = workflow
	}
	return result, nil
}

func validateWorkflow(file, base string, raw workflowFile, agentKinds map[string]string, squad *Squad, opts LoadOptions) (Workflow, []error) {
	var errs []error
	valid := true
	if err := validateName(file, "name", raw.Name); err != nil {
		errs = append(errs, err)
		valid = false
	} else if raw.Name != base {
		errs = append(errs, fieldError(file, "name",
			"must match the file name %q", base))
		valid = false
	}
	description := strings.TrimSpace(raw.Description)
	if len(description) > MaxWorkflowDescriptionBytes {
		errs = append(errs, fieldError(file, "description",
			"must be at most %d bytes, got %d", MaxWorkflowDescriptionBytes, len(description)))
		valid = false
	}
	if len(raw.Agents) == 0 {
		errs = append(errs, fieldError(file, "agents",
			"at least one verify agent is required"))
		valid = false
	}
	if len(raw.Agents) > MaxWorkflowAgents {
		errs = append(errs, fieldError(file, "agents",
			"must list at most %d agents, got %d", MaxWorkflowAgents, len(raw.Agents)))
		valid = false
	}
	agents := make([]string, 0, len(raw.Agents))
	seenAgents := make(map[string]bool, len(raw.Agents))
	for i, name := range raw.Agents {
		field := "agents[" + strconv.Itoa(i) + "]"
		name = strings.TrimSpace(name)
		if name == "" {
			errs = append(errs, fieldError(file, field, "must not be empty"))
			valid = false
			continue
		}
		if seenAgents[name] {
			errs = append(errs, fieldError(file, field,
				"repeats agent %q", name))
			valid = false
			continue
		}
		seenAgents[name] = true
		kind, ok := agentKinds[name]
		switch {
		case !ok:
			errs = append(errs, fieldError(file, field,
				"unknown agent %q: define it under agents/ in this workspace", name))
			valid = false
		case kind != KindVerify:
			errs = append(errs, fieldError(file, field,
				"agent %q has kind %q: a specialist workflow is read-only and binds a verify agent", name, kind))
			valid = false
		}
		agents = append(agents, name)
	}
	if raw.Limits.TimeoutSeconds <= 0 {
		errs = append(errs, fieldError(file, "limits.timeout_seconds",
			"must be a positive number of seconds"))
		valid = false
	} else if ceiling := opts.maxTimeoutSeconds(); raw.Limits.TimeoutSeconds > ceiling {
		errs = append(errs, fieldError(file, "limits.timeout_seconds",
			"must be at most the platform ceiling %d, got %d", ceiling, raw.Limits.TimeoutSeconds))
		valid = false
	}
	if math.IsNaN(raw.Limits.BudgetUSD) || math.IsInf(raw.Limits.BudgetUSD, 0) || raw.Limits.BudgetUSD <= 0 {
		errs = append(errs, fieldError(file, "limits.budget_usd",
			"must be a positive dollar amount"))
		valid = false
	} else if ceiling := opts.maxBudgetUSD(); raw.Limits.BudgetUSD > ceiling {
		errs = append(errs, fieldError(file, "limits.budget_usd",
			"must be at most the platform ceiling $%.2f, got $%.2f", ceiling, raw.Limits.BudgetUSD))
		valid = false
	}
	if !raw.Outputs.CardComment && !raw.Outputs.PRComment && !raw.Outputs.GateEvidence && !raw.Outputs.RequestRework {
		errs = append(errs, fieldError(file, "outputs",
			"must enable at least one of card_comment, pr_comment, gate_evidence or request_rework"))
		valid = false
	}
	columns := make(map[string]bool)
	if squad != nil {
		for _, stage := range squad.Stages {
			columns[stage.Column] = true
		}
	}
	if len(raw.Triggers) > MaxWorkflowTriggers {
		errs = append(errs, fieldError(file, "triggers",
			"must list at most %d triggers, got %d", MaxWorkflowTriggers, len(raw.Triggers)))
		valid = false
	}
	triggers := make([]WorkflowTrigger, 0, len(raw.Triggers))
	seenColumns := make(map[string]bool, len(raw.Triggers))
	seenPullActions := make(map[string]bool, len(raw.Triggers))
	for i, trigger := range raw.Triggers {
		field := "triggers[" + strconv.Itoa(i) + "]"
		on := strings.TrimSpace(trigger.On)
		mode := strings.TrimSpace(trigger.Mode)
		if mode == "" {
			mode = WorkflowTriggerModeAdvisory
		}
		if mode != WorkflowTriggerModeAdvisory {
			errs = append(errs, fieldError(file, field+".mode",
				"must be %q in this slice", WorkflowTriggerModeAdvisory))
			valid = false
		}
		column := strings.TrimSpace(trigger.Column)
		var actions []string
		every := strings.TrimSpace(trigger.Every)
		repository := strings.TrimSpace(trigger.Repository)
		ref := strings.TrimSpace(trigger.Ref)
		switch on {
		case WorkflowTriggerColumn:
			if len(trigger.Actions) > 0 {
				errs = append(errs, fieldError(file, field+".actions",
					"is only for a pull_request trigger"))
				valid = false
			}
			switch {
			case column == "":
				errs = append(errs, fieldError(file, field+".column", "is required"))
				valid = false
			case len(column) > MaxWorkflowTriggerKeyLength:
				errs = append(errs, fieldError(file, field+".column",
					"must be at most %d characters, got %d", MaxWorkflowTriggerKeyLength, len(column)))
				valid = false
			case !columns[column]:
				errs = append(errs, fieldError(file, field+".column",
					"column %q is not a configured squad stage", column))
				valid = false
			case seenColumns[column]:
				errs = append(errs, fieldError(file, field+".column",
					"repeats column %q", column))
				valid = false
			default:
				seenColumns[column] = true
			}
		case WorkflowTriggerPullRequest:
			if column != "" {
				errs = append(errs, fieldError(file, field+".column",
					"is only for a column trigger"))
				valid = false
			}
			if len(trigger.Actions) == 0 {
				actions = append([]string(nil), DefaultPullRequestTriggerActions...)
			} else {
				if len(trigger.Actions) > len(AllowedPullRequestTriggerActions) {
					errs = append(errs, fieldError(file, field+".actions",
						"must list at most %d pull_request actions", len(AllowedPullRequestTriggerActions)))
					valid = false
				}
				for j, rawAction := range trigger.Actions {
					actionField := field + ".actions[" + strconv.Itoa(j) + "]"
					action := strings.ToLower(strings.TrimSpace(rawAction))
					switch {
					case action == "":
						errs = append(errs, fieldError(file, actionField, "must not be empty"))
						valid = false
					case !AllowedPullRequestTriggerActions[action]:
						errs = append(errs, fieldError(file, actionField,
							"unknown pull_request action %q", rawAction))
						valid = false
					case seenPullActions[action]:
						errs = append(errs, fieldError(file, actionField,
							"repeats pull_request action %q", action))
						valid = false
					default:
						seenPullActions[action] = true
						actions = append(actions, action)
					}
				}
			}
		case WorkflowTriggerManual:
			if column != "" {
				errs = append(errs, fieldError(file, field+".column",
					"is only for a column trigger"))
				valid = false
			}
			if len(trigger.Actions) > 0 {
				errs = append(errs, fieldError(file, field+".actions",
					"is only for a pull_request trigger"))
				valid = false
			}
			if every != "" || repository != "" || ref != "" {
				errs = append(errs, fieldError(file, field,
					"every, repository and ref are only for a schedule trigger"))
				valid = false
			}
		case WorkflowTriggerSchedule:
			if column != "" {
				errs = append(errs, fieldError(file, field+".column",
					"is only for a column trigger"))
				valid = false
			}
			if len(trigger.Actions) > 0 {
				errs = append(errs, fieldError(file, field+".actions",
					"is only for a pull_request trigger"))
				valid = false
			}
			parsed, err := time.ParseDuration(every)
			switch {
			case every == "":
				errs = append(errs, fieldError(file, field+".every", "is required for a schedule trigger"))
				valid = false
			case err != nil || parsed < MinWorkflowScheduleInterval || parsed > MaxWorkflowScheduleInterval:
				errs = append(errs, fieldError(file, field+".every",
					"must be a duration between %s and %s, got %q", MinWorkflowScheduleInterval, MaxWorkflowScheduleInterval, every))
				valid = false
			}
			switch {
			case repository == "":
				errs = append(errs, fieldError(file, field+".repository", "is required for a schedule trigger"))
				valid = false
			case !workflowRepositoryPattern.MatchString(repository):
				errs = append(errs, fieldError(file, field+".repository", "must be owner/name"))
				valid = false
			}
			if ref == "" {
				ref = "main"
			}
			if len(ref) > 256 || strings.ContainsAny(ref, " \t\r\n") {
				errs = append(errs, fieldError(file, field+".ref", "must be a ref of at most 256 characters with no whitespace"))
				valid = false
			}
		default:
			errs = append(errs, fieldError(file, field+".on",
				"must be %q, %q, %q or %q", WorkflowTriggerColumn, WorkflowTriggerPullRequest, WorkflowTriggerManual, WorkflowTriggerSchedule))
			valid = false
		}
		triggers = append(triggers, WorkflowTrigger{
			On: on, Column: column, Mode: mode, Actions: actions,
			Every: every, Repository: repository, Ref: ref,
		})
	}
	if !valid {
		return Workflow{}, errs
	}
	return Workflow{
		Name:        raw.Name,
		Description: description,
		Agents:      agents,
		Limits: WorkflowLimits{
			TimeoutSeconds: raw.Limits.TimeoutSeconds,
			BudgetUSD:      raw.Limits.BudgetUSD,
		},
		Outputs: WorkflowOutputs{
			CardComment:   raw.Outputs.CardComment,
			PRComment:     raw.Outputs.PRComment,
			GateEvidence:  raw.Outputs.GateEvidence,
			RequestRework: raw.Outputs.RequestRework,
		},
		Triggers: triggers,
	}, nil
}

// snapshotWorkflows returns nil when the workspace declares no workflows, so
// an untouched tree keeps its existing digest.
func snapshotWorkflows(workflows map[string]Workflow) map[string]Workflow {
	if len(workflows) == 0 {
		return nil
	}
	result := make(map[string]Workflow, len(workflows))
	for name, workflow := range workflows {
		copied := workflow
		copied.Agents = append([]string(nil), workflow.Agents...)
		result[name] = copied
	}
	return result
}

// workflowNamesIn lists the valid workflow names a workspace's workflows/
// directory could define. The loader needs the names before it validates
// squad.yaml (whose workflow stages reference them); the full workflow files
// are validated afterwards.
func workflowNamesIn(dir string) map[string]bool {
	names := make(map[string]bool)
	entries, err := os.ReadDir(filepath.Join(dir, "workflows"))
	if err != nil {
		return names
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		extension := strings.ToLower(filepath.Ext(entry.Name()))
		if extension != ".yaml" && extension != ".yml" {
			continue
		}
		base := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if base != "" && len(base) <= MaxNameLength && namePattern.MatchString(base) {
			names[base] = true
		}
	}
	return names
}

var workflowRepositoryPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
