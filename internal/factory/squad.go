package factory

import (
	"fmt"
	"sort"
	"strings"
)

// Stage actions. A column names exactly one actor.
const (
	// SquadActionLeader hands the stage to a leader turn.
	SquadActionLeader = "leader"
	// SquadActionAgent starts one run for the stage's role.
	SquadActionAgent = "agent"
	// SquadActionVerify starts a read-only verification run for the stage's
	// role.
	SquadActionVerify = "verify"
	// SquadActionWorkflow starts one or more blocking specialist workflows for
	// the stage and routes the card when all their results are in.
	SquadActionWorkflow = "workflow"
	// SquadActionHuman parks the card until a person moves it.
	SquadActionHuman = "human"
	// SquadActionNone does nothing with the column.
	SquadActionNone = "none"
)

// squadFile is the strict on-disk shape of squad.yaml. It is unexported so a
// caller cannot construct one that skipped validation.
//
// A squad references agent definitions; it does not add a role to one. The
// same agent may hold a different role in another squad, because the binding
// belongs here.
type squadFile struct {
	Leader   string       `yaml:"leader"`
	Members  []memberFile `yaml:"members"`
	Stages   []stageFile  `yaml:"stages"`
	Limits   limitsFile   `yaml:"limits"`
	Children childrenFile `yaml:"children"`
}

type childrenFile struct {
	Enabled bool `yaml:"enabled"`
}

type memberFile struct {
	Role  string `yaml:"role"`
	Agent string `yaml:"agent"`
}

type stageFile struct {
	Column    string   `yaml:"column"`
	Action    string   `yaml:"action"`
	Role      string   `yaml:"role"`
	Workflow  string   `yaml:"workflow"`
	Workflows []string `yaml:"workflows"`
	Approvers []string `yaml:"approvers"`
	Priority  int      `yaml:"priority"`
	OnFailure string   `yaml:"on_failure"`
	OnSuccess string   `yaml:"on_success"`
	// Reviewers optionally names a deterministic advisory reviewer source for
	// a human stage: "members" or "codeowners". It never changes who may
	// approve; Approvers alone decides that.
	Reviewers string `yaml:"reviewers"`
	// ReviewerPaths are the paths resolved against CODEOWNERS when Reviewers
	// is "codeowners". Empty defaults to "*".
	ReviewerPaths []string `yaml:"reviewer_paths"`
	// Escalation names bounded contacts named in the second reminder.
	Escalation []string `yaml:"escalation"`
}

type limitsFile struct {
	MaxConcurrency      int     `yaml:"max_concurrency"`
	MaxChildren         int     `yaml:"max_children"`
	MaxDepth            int     `yaml:"max_depth"`
	BudgetUSD           float64 `yaml:"budget_usd"`
	HumanTimeoutSeconds int     `yaml:"human_timeout_seconds"`
	// HumanEscalationSeconds is the second reminder delay from park time. Zero
	// keeps the single reminder; positive must exceed human_timeout_seconds.
	HumanEscalationSeconds int `yaml:"human_escalation_seconds"`
	MaxAttempts            int `yaml:"max_attempts"`
}

// Squad is one workspace's validated roster, stages and limits. It travels in
// the snapshot, so a card workflow pins the version it started with.
type Squad struct {
	// Leader is the agent a leader stage calls.
	Leader string `json:"leader"`
	// Members binds a role name to an agent definition.
	Members []SquadMember `json:"members,omitempty"`
	// Stages are sorted by column and priority, so the JSON form is
	// deterministic and two loaders produce one digest.
	Stages []SquadStage `json:"stages"`
	Limits SquadLimits  `json:"limits,omitempty"`
	// Children is what a leader plan's tasks may do. It is off unless the
	// workspace asks for it: a publish that turns a plan into cards and runs on
	// a board nobody expected is the failure mode this default prevents. It is
	// a pointer so a squad that says nothing keeps the JSON form it had, and a
	// published snapshot's digest does not move.
	Children *SquadChildren `json:"children,omitempty"`
}

// SquadChildren says whether a leader plan's tasks become cards and runs.
type SquadChildren struct {
	// Enabled turns materialization on. Off means the plan stays in the card's
	// state and its comment, and no issue, item or run is created.
	Enabled bool `json:"enabled,omitempty"`
}

// ChildrenEnabled reports whether the squad asked for children.
func (s Squad) ChildrenEnabled() bool {
	return s.Children != nil && s.Children.Enabled
}

// SquadMember binds one role to one agent.
type SquadMember struct {
	Role  string `json:"role"`
	Agent string `json:"agent"`
}

// SquadStage is one column's actor policy. Column is the board's display name;
// the card workflow resolves it to the provider's option id on the first event
// and pins that id, so a rename that keeps the option id stays safe.
type SquadStage struct {
	Column string `json:"column"`
	Action string `json:"action"`
	Role   string `json:"role,omitempty"`
	// Workflow names one blocking specialist workflow; Workflows names
	// several whose results join before the stage routes the card.
	Workflow  string   `json:"workflow,omitempty"`
	Workflows []string `json:"workflows,omitempty"`
	Approvers []string `json:"approvers,omitempty"`
	Priority  int      `json:"priority,omitempty"`
	// OnFailure names the column a failed stage sends the card back to. Every
	// edge must point at a configured column, and the edges must not cycle.
	OnFailure string `json:"on_failure,omitempty"`
	// OnSuccess names the column a successful stage sends the card to. Omitted
	// keeps the workspace board's success column.
	OnSuccess string `json:"on_success,omitempty"`
	// Reviewers is the optional advisory reviewer source ("members" or
	// "codeowners") for a human stage.
	Reviewers string `json:"reviewers,omitempty"`
	// ReviewerPaths are CODEOWNERS lookup paths. Empty defaults to "*".
	ReviewerPaths []string `json:"reviewer_paths,omitempty"`
	// Escalation names bounded contacts for the second gate reminder.
	Escalation []string `json:"escalation,omitempty"`
}

// SquadLimits bound one card. A zero limit means the workspace declares no
// bound for it; a negative one is a configuration error.
type SquadLimits struct {
	MaxConcurrency         int     `json:"max_concurrency,omitempty"`
	MaxChildren            int     `json:"max_children,omitempty"`
	MaxDepth               int     `json:"max_depth,omitempty"`
	BudgetUSD              float64 `json:"budget_usd,omitempty"`
	HumanTimeoutSeconds    int     `json:"human_timeout_seconds,omitempty"`
	HumanEscalationSeconds int     `json:"human_escalation_seconds,omitempty"`
	MaxAttempts            int     `json:"max_attempts,omitempty"`
}

// Rework attempts per card. A card's attempt is the number of times its work
// has been started: 1 is the first pass, so a cap of 3 allows two reworks.
const (
	// MaxAttemptsDefault is the cap a squad that declares none gets. It is
	// low on purpose: a card that has been sent back twice needs a person to
	// read it, not a third round trip.
	MaxAttemptsDefault = 3
	// MaxAttemptsCeiling is the platform ceiling. A squad may lower the cap
	// but not raise it past this, so one card can never loop unbounded.
	MaxAttemptsCeiling = 8
)

// Reviewer source names accepted on a human stage.
const (
	ReviewerSourceMembers    = "members"
	ReviewerSourceCodeowners = "codeowners"
)

// MaxGateReminderSeconds bounds the first reminder and escalation delays to
// 30 days: a squad cannot arm a timer longer than the lesson retention window.
const MaxGateReminderSeconds = 30 * 24 * 60 * 60

// AttemptCap is the effective rework cap: the declared limit, the platform
// default when none is declared, and never more than the ceiling.
func (l SquadLimits) AttemptCap() int {
	capAttempts := l.MaxAttempts
	if capAttempts <= 0 {
		capAttempts = MaxAttemptsDefault
	}
	if capAttempts > MaxAttemptsCeiling {
		capAttempts = MaxAttemptsCeiling
	}
	return capAttempts
}

// validateSquad resolves one squad.yaml against the workspace's agents. It
// returns every finding it can, naming the file and the field.
func validateSquad(file string, raw squadFile, agents map[string]string, workflows map[string]bool) (*Squad, []error) {
	var errs []error

	leader := strings.TrimSpace(raw.Leader)
	switch {
	case leader == "":
		errs = append(errs, fieldError(file, "leader", "is required: name the agent a leader stage calls"))
	case agents[leader] == "":
		errs = append(errs, fieldError(file, "leader",
			"agent %q is not defined in this workspace's agents/", leader))
	case agents[leader] == KindVerify:
		errs = append(errs, fieldError(file, "leader",
			"agent %q runs a verify bundle and cannot lead a non-verify stage", leader))
	}

	members, memberErrs := validateSquadMembers(file, raw.Members, agents)
	errs = append(errs, memberErrs...)

	stages, stageErrs := validateSquadStages(file, raw.Stages, members, agents, workflows)
	errs = append(errs, stageErrs...)

	limits, limitErrs := validateSquadLimits(file, raw.Limits)
	errs = append(errs, limitErrs...)

	if len(errs) > 0 {
		return nil, errs
	}
	squad := &Squad{Leader: leader, Members: members, Stages: stages, Limits: limits}
	if raw.Children.Enabled {
		squad.Children = &SquadChildren{Enabled: true}
	}
	return squad, nil
}

func validateSquadMembers(file string, raw []memberFile, agents map[string]string) ([]SquadMember, []error) {
	var errs []error
	byRole := make(map[string]bool, len(raw))
	members := make([]SquadMember, 0, len(raw))
	for index, member := range raw {
		field := fmt.Sprintf("members[%d]", index)
		role := strings.TrimSpace(member.Role)
		agent := strings.TrimSpace(member.Agent)
		valid := true
		if role == "" {
			errs = append(errs, fieldError(file, field+".role", "is required"))
			valid = false
		} else if byRole[role] {
			errs = append(errs, fieldError(file, field+".role", "role %q is declared twice", role))
			valid = false
		} else {
			byRole[role] = true
		}
		switch {
		case agent == "":
			errs = append(errs, fieldError(file, field+".agent", "is required"))
			valid = false
		case agents[agent] == "":
			errs = append(errs, fieldError(file, field+".agent",
				"agent %q is not defined in this workspace's agents/", agent))
			valid = false
		}
		if valid {
			members = append(members, SquadMember{Role: role, Agent: agent})
		}
	}
	sort.Slice(members, func(i, j int) bool { return members[i].Role < members[j].Role })
	return members, errs
}

func validateSquadStages(file string, raw []stageFile, members []SquadMember, agents map[string]string, workflows map[string]bool) ([]SquadStage, []error) {
	var errs []error
	roles := make(map[string]bool, len(members))
	roleAgent := make(map[string]string, len(members))
	for _, member := range members {
		roles[member.Role] = true
		roleAgent[member.Role] = member.Agent
	}

	if len(raw) == 0 {
		errs = append(errs, fieldError(file, "stages",
			"is required: a squad with no stages does nothing with a card"))
		return nil, errs
	}

	columns := make(map[string]bool, len(raw))
	actions := make(map[string]string, len(raw))
	for _, stage := range raw {
		column := strings.TrimSpace(stage.Column)
		if column == "" {
			continue
		}
		columns[column] = true
		if _, seen := actions[column]; !seen {
			actions[column] = strings.TrimSpace(stage.Action)
		}
	}

	seen := make(map[string]bool, len(raw))
	stages := make([]SquadStage, 0, len(raw))
	for index, stage := range raw {
		field := fmt.Sprintf("stages[%d]", index)
		column := strings.TrimSpace(stage.Column)
		action := strings.TrimSpace(stage.Action)
		valid := true

		switch {
		case column == "":
			errs = append(errs, fieldError(file, field+".column", "is required"))
			valid = false
		case strings.Contains(column, "/"):
			// Every per-attempt record is keyed "<column>/<attempt>", so a
			// column that itself contains a slash is read as another column's
			// attempt: stage "Review/2" at attempt 1 and stage "Review" at
			// attempt 2 would share one key, and one of them would read the
			// other's run as its own.
			errs = append(errs, fieldError(file, field+".column",
				"must not contain %q: attempt keys are written \"<column>/<attempt>\"", "/"))
			valid = false
		case stage.Priority < 0:
			errs = append(errs, fieldError(file, field+".priority",
				"must be zero or positive, got %d", stage.Priority))
			valid = false
		}

		// An approvers list on anything but a human stage is a list nobody
		// reads. Refusing it keeps a gate from being configured in a place that
		// silently has none.
		if len(stage.Approvers) > 0 && action != SquadActionHuman {
			errs = append(errs, fieldError(file, field+".approvers",
				"is only for a human stage; action %q starts work instead of waiting for a person", action))
			valid = false
		}

		if action != SquadActionHuman && (stage.Reviewers != "" || len(stage.ReviewerPaths) > 0 || len(stage.Escalation) > 0) {
			errs = append(errs, fieldError(file, field+".reviewers",
				"reviewers, reviewer_paths, and escalation are only for a human stage"))
			valid = false
		}
		if stage.Reviewers != "" {
			switch stage.Reviewers {
			case ReviewerSourceMembers, ReviewerSourceCodeowners:
			default:
				errs = append(errs, fieldError(file, field+".reviewers",
					"must be %q or %q, got %q", ReviewerSourceMembers, ReviewerSourceCodeowners, stage.Reviewers))
				valid = false
			}
		}
		if len(stage.ReviewerPaths) > 0 && stage.Reviewers != ReviewerSourceCodeowners {
			errs = append(errs, fieldError(file, field+".reviewer_paths",
				"requires reviewers: %s", ReviewerSourceCodeowners))
			valid = false
		}
		if len(stage.ReviewerPaths) > 10 {
			errs = append(errs, fieldError(file, field+".reviewer_paths", "must list at most 10 paths, got %d", len(stage.ReviewerPaths)))
			valid = false
		}
		for pathIndex, path := range stage.ReviewerPaths {
			if trimmed := strings.TrimSpace(path); trimmed == "" || len([]rune(trimmed)) > 256 {
				errs = append(errs, fieldError(file, fmt.Sprintf("%s.reviewer_paths[%d]", field, pathIndex),
					"must be a non-empty path of at most 256 characters"))
				valid = false
			}
		}
		if len(stage.Escalation) > 20 {
			errs = append(errs, fieldError(file, field+".escalation", "must list at most 20 contacts, got %d", len(stage.Escalation)))
			valid = false
		}
		for contactIndex, contact := range stage.Escalation {
			if strings.TrimSpace(contact) == "" {
				errs = append(errs, fieldError(file, fmt.Sprintf("%s.escalation[%d]", field, contactIndex), "must not be empty"))
				valid = false
			}
		}

		switch action {
		case SquadActionLeader, SquadActionNone:
			if stage.Role != "" {
				errs = append(errs, fieldError(file, field+".role",
					"is only for an agent stage; action %q takes no role", action))
				valid = false
			}
		case SquadActionAgent:
			switch {
			case stage.Role == "":
				errs = append(errs, fieldError(file, field+".role",
					"is required for an agent stage"))
				valid = false
			case !roles[stage.Role]:
				errs = append(errs, fieldError(file, field+".role",
					"role %q is not declared in members", stage.Role))
				valid = false
			case agents[roleAgent[stage.Role]] == KindVerify:
				errs = append(errs, fieldError(file, field+".role",
					"role %q binds verify agent %q, which only a verify stage may start",
					stage.Role, roleAgent[stage.Role]))
				valid = false
			}
		case SquadActionVerify:
			switch {
			case stage.Role == "":
				errs = append(errs, fieldError(file, field+".role",
					"is required for a verify stage"))
				valid = false
			case !roles[stage.Role]:
				errs = append(errs, fieldError(file, field+".role",
					"role %q is not declared in members", stage.Role))
				valid = false
			case agents[roleAgent[stage.Role]] != KindVerify:
				errs = append(errs, fieldError(file, field+".role",
					"role %q binds agent %q, which is not a verify bundle", stage.Role, roleAgent[stage.Role]))
				valid = false
			}
		case SquadActionWorkflow:
			if stage.Role != "" {
				errs = append(errs, fieldError(file, field+".role",
					"is only for an agent or verify stage; action %q takes no role", action))
				valid = false
			}
			names := make([]string, 0, 1+len(stage.Workflows))
			single := strings.TrimSpace(stage.Workflow)
			if single != "" && len(stage.Workflows) > 0 {
				errs = append(errs, fieldError(file, field+".workflows",
					"use either workflow or workflows, not both"))
				valid = false
			} else if single != "" {
				names = append(names, single)
			} else {
				names = append(names, trimAll(stage.Workflows)...)
			}
			if len(names) == 0 {
				errs = append(errs, fieldError(file, field+".workflow",
					"is required for a workflow stage: name a workflow defined under workflows/"))
				valid = false
			}
			if len(names) > MaxStageWorkflows {
				errs = append(errs, fieldError(file, field+".workflows",
					"must list at most %d workflows, got %d", MaxStageWorkflows, len(names)))
				valid = false
			}
			seenWorkflows := make(map[string]bool, len(names))
			for index, name := range names {
				wfField := field + ".workflow"
				if single == "" {
					wfField = fmt.Sprintf("%s.workflows[%d]", field, index)
				}
				switch {
				case name == "":
					errs = append(errs, fieldError(file, wfField, "must not be empty"))
					valid = false
				case seenWorkflows[name]:
					errs = append(errs, fieldError(file, wfField,
						"repeats workflow %q", name))
					valid = false
				case !workflows[name]:
					errs = append(errs, fieldError(file, wfField,
						"workflow %q is not defined in this workspace's workflows/", name))
					valid = false
				}
				seenWorkflows[name] = true
			}
		case SquadActionHuman:
			names := make(map[string]int, len(stage.Approvers))
			for approverIndex, approver := range stage.Approvers {
				name := strings.TrimSpace(approver)
				if name == "" {
					errs = append(errs, fieldError(file,
						fmt.Sprintf("%s.approvers[%d]", field, approverIndex), "must not be empty"))
					valid = false
					continue
				}
				// Two entries that differ only in case are one approver. Refuse
				// the duplicate rather than keeping one of them: the file said
				// the same thing twice, and the digest should say it once.
				if first, ok := names[strings.ToLower(name)]; ok {
					errs = append(errs, fieldError(file,
						fmt.Sprintf("%s.approvers[%d]", field, approverIndex),
						"repeats approvers[%d] (%q); names are compared without case", first, name))
					valid = false
					continue
				}
				names[strings.ToLower(name)] = approverIndex
			}
		case "":
			errs = append(errs, fieldError(file, field+".action",
				"is required: one of %s, %s, %s, %s, %s or %s",
				SquadActionLeader, SquadActionAgent, SquadActionVerify, SquadActionWorkflow, SquadActionHuman, SquadActionNone))
			valid = false
		default:
			errs = append(errs, fieldError(file, field+".action",
				"unknown action %q: one of %s, %s, %s, %s, %s or %s",
				action, SquadActionLeader, SquadActionAgent, SquadActionVerify, SquadActionWorkflow, SquadActionHuman, SquadActionNone))
			valid = false
		}

		if action != SquadActionWorkflow && (strings.TrimSpace(stage.Workflow) != "" || len(stage.Workflows) > 0) {
			errs = append(errs, fieldError(file, field+".workflow",
				"is only for a workflow stage; action %q starts no workflow", action))
			valid = false
		}
		startsWork := action == SquadActionAgent || action == SquadActionLeader ||
			action == SquadActionVerify || action == SquadActionWorkflow
		if stage.OnFailure != "" {
			edge := strings.TrimSpace(stage.OnFailure)
			switch {
			case !columns[edge]:
				errs = append(errs, fieldError(file, field+".on_failure",
					"column %q is not a configured stage", edge))
				valid = false
			case action != SquadActionAgent && action != SquadActionLeader &&
				action != SquadActionVerify && action != SquadActionWorkflow:
				// A gate or a none column has no run to fail, so an edge from
				// it describes nothing. A gate's rejection is a person moving
				// the card, which the card classifies on its own.
				errs = append(errs, fieldError(file, field+".on_failure",
					"is only for an agent or leader stage, verify stage or workflow stage; action %q cannot fail", action))
				valid = false
			case edge == column:
				// A stage that fails into itself moves nothing: the card is
				// already there, so no delivery follows and the rework never
				// starts.
				errs = append(errs, fieldError(file, field+".on_failure",
					"names this stage's own column %q, which moves nothing", edge))
				valid = false
			case actions[edge] != SquadActionAgent && actions[edge] != SquadActionLeader &&
				actions[edge] != SquadActionVerify && actions[edge] != SquadActionWorkflow:
				// A failure lands the card on the target column, and only a
				// stage that starts work can pick it up again. Anything else
				// parks the card with nothing to do and no explanation.
				errs = append(errs, fieldError(file, field+".on_failure",
					"column %q does not start work (action %q)", edge, actions[edge]))
				valid = false
			}
		}
		if stage.OnSuccess != "" {
			edge := strings.TrimSpace(stage.OnSuccess)
			switch {
			case !columns[edge]:
				errs = append(errs, fieldError(file, field+".on_success",
					"column %q is not a configured stage", edge))
				valid = false
			case !startsWork:
				errs = append(errs, fieldError(file, field+".on_success",
					"is only for an agent, verify, leader or workflow stage; action %q starts no work", action))
				valid = false
			case edge == column:
				errs = append(errs, fieldError(file, field+".on_success",
					"names this stage's own column %q, which moves nothing", edge))
				valid = false
			default:
				targetAction := actions[edge]
				if targetAction != SquadActionAgent && targetAction != SquadActionLeader &&
					targetAction != SquadActionVerify && targetAction != SquadActionWorkflow &&
					targetAction != SquadActionHuman {
					errs = append(errs, fieldError(file, field+".on_success",
						"column %q neither starts work nor waits for a person (action %q)", edge, targetAction))
					valid = false
				}
			}
		}

		// One column may hold several stages only when their priority orders
		// them; two at the same priority cannot be chosen between.
		key := fmt.Sprintf("%s/%d", column, stage.Priority)
		if column != "" && seen[key] {
			errs = append(errs, fieldError(file, field+".priority",
				"column %q already has a stage at priority %d", column, stage.Priority))
			valid = false
		}
		seen[key] = true

		if valid {
			stages = append(stages, SquadStage{
				Column:        column,
				Action:        action,
				Role:          strings.TrimSpace(stage.Role),
				Workflow:      strings.TrimSpace(stage.Workflow),
				Workflows:     trimAll(stage.Workflows),
				Approvers:     trimAll(stage.Approvers),
				Priority:      stage.Priority,
				OnFailure:     strings.TrimSpace(stage.OnFailure),
				OnSuccess:     strings.TrimSpace(stage.OnSuccess),
				Reviewers:     strings.TrimSpace(stage.Reviewers),
				ReviewerPaths: trimAll(stage.ReviewerPaths),
				Escalation:    trimAll(stage.Escalation),
			})
		}
	}

	if len(errs) == 0 {
		errs = append(errs, squadCycleError(file, stages)...)
	}
	sort.Slice(stages, func(i, j int) bool {
		if stages[i].Column != stages[j].Column {
			return stages[i].Column < stages[j].Column
		}
		return stages[i].Priority < stages[j].Priority
	})
	return stages, errs
}

// squadCycleError refuses on_failure edges that form a cycle. Two stages that
// point at each other would bounce a card until the budget or the human
// timeout stopped it.
func squadCycleError(file string, stages []SquadStage) []error {
	type edge struct {
		to    string
		field string
	}
	edges := make(map[string][]edge, len(stages))
	for _, stage := range stages {
		if stage.OnFailure != "" {
			edges[stage.Column] = append(edges[stage.Column], edge{stage.OnFailure, "on_failure"})
		}
		if stage.OnSuccess != "" {
			edges[stage.Column] = append(edges[stage.Column], edge{stage.OnSuccess, "on_success"})
		}
	}
	const (
		unvisited = 0
		active    = 1
		done      = 2
	)
	state := make(map[string]int, len(edges))
	var path []string
	var edgeFields []string
	var walk func(string) (bool, string)
	walk = func(column string) (bool, string) {
		switch state[column] {
		case done:
			return false, ""
		case active:
			path = append(path, column)
			return true, "on_failure"
		}
		state[column] = active
		for _, next := range edges[column] {
			if next.to == "" {
				continue
			}
			path = append(path, column)
			edgeFields = append(edgeFields, next.field)
			if found, _ := walk(next.to); found {
				return true, next.field
			}
			path = path[:len(path)-1]
			edgeFields = edgeFields[:len(edgeFields)-1]
		}
		state[column] = done
		return false, ""
	}
	columns := make([]string, 0, len(edges))
	for column := range edges {
		columns = append(columns, column)
	}
	sort.Strings(columns)
	for _, column := range columns {
		path = path[:0]
		edgeFields = edgeFields[:0]
		if found, closing := walk(column); found {
			field := "stages.on_failure"
			if closing == "on_success" && !containsString(edgeFields, "on_failure") {
				field = "stages.on_success"
			}
			return []error{fieldError(file, field,
				"on_success and on_failure edges form a cycle: %s", strings.Join(path, " -> "))}
		}
	}
	return nil
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func validateSquadLimits(file string, raw limitsFile) (SquadLimits, []error) {
	var errs []error
	if raw.MaxConcurrency < 0 {
		errs = append(errs, fieldError(file, "limits.max_concurrency", "must be zero or positive"))
	}
	if raw.MaxChildren < 0 {
		errs = append(errs, fieldError(file, "limits.max_children", "must be zero or positive"))
	}
	if raw.MaxDepth < 0 {
		errs = append(errs, fieldError(file, "limits.max_depth", "must be zero or positive"))
	}
	if raw.BudgetUSD < 0 {
		errs = append(errs, fieldError(file, "limits.budget_usd", "must be zero or positive"))
	}
	if raw.HumanTimeoutSeconds < 0 {
		errs = append(errs, fieldError(file, "limits.human_timeout_seconds", "must be zero or positive"))
	} else if raw.HumanTimeoutSeconds > MaxGateReminderSeconds {
		errs = append(errs, fieldError(file, "limits.human_timeout_seconds",
			"must be at most %d seconds", MaxGateReminderSeconds))
	}
	if raw.HumanEscalationSeconds < 0 {
		errs = append(errs, fieldError(file, "limits.human_escalation_seconds", "must be zero or positive"))
	} else if raw.HumanEscalationSeconds > MaxGateReminderSeconds {
		errs = append(errs, fieldError(file, "limits.human_escalation_seconds",
			"must be at most %d seconds", MaxGateReminderSeconds))
	} else if raw.HumanEscalationSeconds > 0 {
		if raw.HumanTimeoutSeconds <= 0 {
			errs = append(errs, fieldError(file, "limits.human_escalation_seconds",
				"requires limits.human_timeout_seconds to be set"))
		} else if raw.HumanEscalationSeconds <= raw.HumanTimeoutSeconds {
			errs = append(errs, fieldError(file, "limits.human_escalation_seconds",
				"must be greater than limits.human_timeout_seconds %d", raw.HumanTimeoutSeconds))
		}
	}
	if raw.MaxAttempts < 0 {
		errs = append(errs, fieldError(file, "limits.max_attempts", "must be zero or positive"))
	}
	if raw.MaxAttempts > MaxAttemptsCeiling {
		errs = append(errs, fieldError(file, "limits.max_attempts",
			"must be at most %d, the platform ceiling", MaxAttemptsCeiling))
	}
	return SquadLimits{
		MaxConcurrency:         raw.MaxConcurrency,
		MaxChildren:            raw.MaxChildren,
		MaxDepth:               raw.MaxDepth,
		BudgetUSD:              raw.BudgetUSD,
		HumanTimeoutSeconds:    raw.HumanTimeoutSeconds,
		HumanEscalationSeconds: raw.HumanEscalationSeconds,
		MaxAttempts:            raw.MaxAttempts,
	}, errs
}

// trimAll returns a copy with surrounding space removed, so two files that
// differ only in spacing produce one digest.
func trimAll(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	trimmed := make([]string, 0, len(values))
	for _, value := range values {
		trimmed = append(trimmed, strings.TrimSpace(value))
	}
	return trimmed
}
