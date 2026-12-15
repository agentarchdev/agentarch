package leaderturn

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Decision kinds. An unknown kind is refused rather than half-applied.
const (
	// KindPlan replaces the card's plan with the one the decision carries.
	KindPlan = "plan"
	// KindNoop records that the leader chose to do nothing, with a reason.
	KindNoop = "noop"
	// KindAsk asks one bounded question with ordered options. The card parks
	// until a signed comment answers it.
	KindAsk = "ask"
)

// Question is one bounded leader question. The platform assigns ID from the
// turn number, so a retried turn produces the same id and comment marker.
type Question struct {
	ID         string   `json:"id"`
	Prompt     string   `json:"prompt"`
	Options    []Option `json:"options"`
	AllowOther bool     `json:"allow_other,omitempty"`
}

// Option is one answer a person may choose.
type Option struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Detail string `json:"detail,omitempty"`
}

// TaskBudgetDefaultUSD is what a task that names no budget is judged on and
// what the card commits for it. The validator and the card use one number, so a
// plan is accepted on what it will actually cost.
const TaskBudgetDefaultUSD = 0.10

// Task statuses. A planned task exists only in workflow state in this slice.
const (
	// StatusPlanned is a task the leader proposed and the platform accepted.
	StatusPlanned = "planned"
)

// Task is one unit of work in a plan. The key is stable within the parent card
// and becomes the child-card marker in the next slice, so it is the one field
// validation refuses to rewrite beyond its cap.
type Task struct {
	Key        string   `json:"key"`
	Title      string   `json:"title"`
	Body       string   `json:"body,omitempty"`
	Role       string   `json:"role"`
	Acceptance string   `json:"acceptance,omitempty"`
	DependsOn  []string `json:"depends_on,omitempty"`
	// Depth is the platform's calculation, not the model's: 1 for a root task,
	// one more than its deepest dependency otherwise.
	Depth     int     `json:"depth"`
	BudgetUSD float64 `json:"budget_usd,omitempty"`
	// Stage is the column a child card would land in. Empty means the card's
	// current stage.
	Stage  string `json:"stage,omitempty"`
	Status string `json:"status"`
}

// Plan is the card's plan. The workflow owns it; a card comment is a mirror.
type Plan struct {
	ID         string `json:"id"`
	Version    int    `json:"version"`
	SourceTurn string `json:"source_turn,omitempty"`
	Summary    string `json:"summary,omitempty"`
	Tasks      []Task `json:"tasks,omitempty"`
}

// Decision is what one leader turn returns. The shape is deliberately small:
// the model fills it, the workflow validates it, and anything it does not
// understand is a refused turn.
type Decision struct {
	Kind     string    `json:"kind"`
	Reason   string    `json:"reason,omitempty"`
	Plan     *Plan     `json:"plan,omitempty"`
	Question *Question `json:"question,omitempty"`
}

// Policy is what a decision is judged against: the squad pinned on the card,
// the columns that squad configured, and the card's remaining budget.
type Policy struct {
	Roster []Role
	// Columns is every column the squad configures.
	Columns map[string]bool
	// Actions maps a column to the actor it hands the card to: leader, agent,
	// human or none. A plan task may only name a column an agent serves,
	// because a child run is what carries the task out.
	Actions map[string]string
	Limits  Limits
	Budget  Budget
}

// EffectiveLimits applies the platform ceiling to the workspace's declared
// limits. A workspace may tighten a cap; it cannot raise it.
func EffectiveLimits(limits Limits) Limits {
	out := limits
	if out.MaxChildren <= 0 || out.MaxChildren > MaxPlanTasks {
		out.MaxChildren = MaxPlanTasks
	}
	if out.MaxDepth <= 0 || out.MaxDepth > MaxPlanDepth {
		out.MaxDepth = MaxPlanDepth
	}
	return out
}

// Validate judges one decision before anything is written. It returns the plan
// to apply (with depth and status filled in) and every finding; a decision with
// any finding is refused whole, because a half-applied plan is the failure this
// check exists to prevent.
func Validate(decision Decision, policy Policy) (Plan, []string) {
	var findings []string
	refuse := func(format string, args ...any) {
		findings = append(findings, fmt.Sprintf(format, args...))
	}

	switch decision.Kind {
	case KindNoop:
		if decision.Question != nil {
			refuse("kind noop must not carry a question")
		}
		return Plan{}, findings
	case KindPlan:
		if decision.Question != nil {
			refuse("kind plan must not carry a question")
		}
	case KindAsk:
		if decision.Plan != nil {
			refuse("kind ask must not carry a plan")
		}
		findings = append(findings, validateQuestion(decision.Question)...)
		return Plan{}, findings
	case "":
		refuse("kind is required: one of %s, %s or %s", KindPlan, KindNoop, KindAsk)
		return Plan{}, findings
	default:
		refuse("kind %q is not one this slice acts on: one of %s, %s or %s", decision.Kind, KindPlan, KindNoop, KindAsk)
		return Plan{}, findings
	}

	if decision.Plan == nil || len(decision.Plan.Tasks) == 0 {
		refuse("kind %s needs a plan with at least one task", KindPlan)
		return Plan{}, findings
	}

	limits := EffectiveLimits(policy.Limits)
	tasks := decision.Plan.Tasks
	if len(tasks) > limits.MaxChildren {
		refuse("the plan has %d tasks, over the fan-out cap of %d", len(tasks), limits.MaxChildren)
	}

	roles := make(map[string]bool, len(policy.Roster))
	for _, role := range policy.Roster {
		roles[role.Role] = true
	}
	if len(roles) == 0 {
		refuse("the squad has no roles, so no task can be assigned")
	}

	// Keys are the plan's identity and the next slice's child marker, so a
	// duplicate or empty key is refused before it can address two tasks.
	index := make(map[string]int, len(tasks))
	seenKey := make(map[string]bool, len(tasks))
	plan := Plan{ID: decision.Plan.ID, Summary: cut(decision.Plan.Summary, MaxSummaryChars)}
	for i, task := range tasks {
		task.Key = cut(task.Key, MaxTaskKeyChars)
		task.Title = cut(task.Title, MaxTaskTitleChars)
		task.Body = cut(task.Body, MaxTaskBodyChars)
		task.Acceptance = cut(task.Acceptance, MaxTaskAcceptanceChars)
		task.Role = cut(task.Role, MaxTaskKeyChars)
		task.Stage = cut(task.Stage, MaxTitleChars)
		task.Status = StatusPlanned

		switch {
		case task.Key == "":
			refuse("task %d has no key", i+1)
		case !safeTaskKey(task.Key):
			refuse("task key %q is not a token: letters, digits, dot, dash and underscore only",
				task.Key)
		case seenKey[task.Key]:
			refuse("task key %q appears twice", task.Key)
		}
		if task.Key != "" {
			seenKey[task.Key] = true
			index[task.Key] = i + 1
		}
		if task.Title == "" {
			refuse("task %q has no title", task.Key)
		}
		if task.Role == "" {
			refuse("task %q has no role", task.Key)
		} else if len(roles) > 0 && !roles[task.Role] {
			refuse("task %q names role %q, which the squad does not declare", task.Key, task.Role)
		}
		if task.Stage != "" {
			if !policy.Columns[task.Stage] {
				refuse("task %q names stage %q, which the squad does not configure", task.Key, task.Stage)
			} else if action, known := policy.Actions[task.Stage]; known &&
				action != "" && action != "agent" {
				// A child run can only carry out a stage an agent serves. A
				// leader or human column would start a run that can never
				// finish the task the way the plan expects.
				refuse("task %q names stage %q, which the squad hands to %q, not to an agent",
					task.Key, task.Stage, action)
			}
		}
		if len(task.DependsOn) > MaxDependsOn {
			refuse("task %q names %d dependencies, over the cap of %d",
				task.Key, len(task.DependsOn), MaxDependsOn)
		}
		if task.BudgetUSD < 0 {
			refuse("task %q has a negative budget", task.Key)
		}
		// Roster order is the brief's order; a task list in model order is
		// fine, but the plan the board shows is sorted by depth then key so
		// two renders of one plan are identical.
		plan.Tasks = append(plan.Tasks, task)
	}

	// Dependencies must name a task in this plan and must not cycle. A model
	// that invents a key or draws a loop is refused, not repaired: the plan is
	// the DAG the next slice materializes.
	for _, task := range plan.Tasks {
		for _, dep := range task.DependsOn {
			if index[dep] == 0 {
				refuse("task %q depends on %q, which is not in the plan", task.Key, dep)
			}
		}
	}
	if depths, ok := taskDepths(plan.Tasks, index); ok {
		for i := range plan.Tasks {
			plan.Tasks[i].Depth = depths[plan.Tasks[i].Key]
			if plan.Tasks[i].Depth > limits.MaxDepth {
				refuse("task %q is at depth %d, over the depth cap of %d",
					plan.Tasks[i].Key, plan.Tasks[i].Depth, limits.MaxDepth)
			}
		}
	} else {
		refuse("the plan's depends_on edges form a cycle")
	}

	planned := 0.0
	for _, task := range plan.Tasks {
		if task.BudgetUSD > 0 {
			planned += task.BudgetUSD
			continue
		}
		// A task that names no budget still commits the default, so the plan
		// is judged on what it will cost rather than on what it spells out.
		planned += TaskBudgetDefaultUSD
	}
	switch {
	case policy.Budget.RemainingUSD <= 0 && planned > 0:
		refuse("the plan asks for $%.2f, and the card has $%.2f left",
			planned, policy.Budget.RemainingUSD)
	case planned > policy.Budget.RemainingUSD:
		refuse("the plan asks for $%.2f, over the $%.2f left on the card",
			planned, policy.Budget.RemainingUSD)
	}

	if len(findings) > 0 {
		return Plan{}, findings
	}
	sort.SliceStable(plan.Tasks, func(i, j int) bool {
		if plan.Tasks[i].Depth != plan.Tasks[j].Depth {
			return plan.Tasks[i].Depth < plan.Tasks[j].Depth
		}
		return plan.Tasks[i].Key < plan.Tasks[j].Key
	})
	return plan, nil
}

// validateQuestion judges one ask question and normalizes its bounded text in
// place. The platform assigns the id later from the turn number; a model may
// omit it.
func validateQuestion(question *Question) []string {
	if question == nil {
		return []string{"kind ask needs a question"}
	}
	var findings []string
	refuse := func(format string, args ...any) {
		findings = append(findings, fmt.Sprintf(format, args...))
	}
	question.Prompt = cut(question.Prompt, MaxQuestionPromptChars)
	if question.Prompt == "" {
		refuse("the question needs a prompt")
	}
	if question.ID != "" && !safeTaskKey(question.ID) {
		refuse("question id %q is not a safe token", question.ID)
	}
	if len(question.Options) < MinQuestionOptions || len(question.Options) > MaxQuestionOptions {
		refuse("the question has %d options, need between %d and %d",
			len(question.Options), MinQuestionOptions, MaxQuestionOptions)
	}
	seen := make(map[string]bool, len(question.Options))
	for i := range question.Options {
		option := &question.Options[i]
		option.ID = strings.TrimSpace(option.ID)
		option.Label = cut(option.Label, MaxOptionLabelChars)
		option.Detail = cut(option.Detail, MaxOptionDetailChars)
		switch {
		case option.ID == "":
			refuse("option %d has no id", i+1)
		case !safeTaskKey(option.ID):
			refuse("option id %q is not a safe token: letters, digits, dot, dash and underscore only", option.ID)
		case seen[option.ID]:
			refuse("option id %q appears twice", option.ID)
		}
		if option.ID != "" {
			seen[option.ID] = true
		}
		if option.Label == "" {
			refuse("option %q has no label", option.ID)
		}
	}
	return findings
}

// taskDepths computes each task's depth from the dependency graph. Depth is a
// property of the graph, not a number the model gets to choose. ok is false
// when the edges form a cycle.
func taskDepths(tasks []Task, index map[string]int) (map[string]int, bool) {
	byKey := make(map[string]Task, len(tasks))
	for _, task := range tasks {
		byKey[task.Key] = task
	}
	depths := make(map[string]int, len(tasks))
	visiting := make(map[string]bool, len(tasks))

	var depthOf func(key string) (int, bool)
	depthOf = func(key string) (int, bool) {
		if depth, known := depths[key]; known {
			return depth, true
		}
		if visiting[key] {
			return 0, false
		}
		visiting[key] = true
		depth := 1
		for _, dep := range byKey[key].DependsOn {
			if index[dep] == 0 {
				// A dependency outside the plan is reported by the caller; it
				// cannot contribute depth.
				continue
			}
			parent, ok := depthOf(dep)
			if !ok {
				return 0, false
			}
			if parent+1 > depth {
				depth = parent + 1
			}
		}
		delete(visiting, key)
		depths[key] = depth
		return depth, true
	}

	for _, task := range tasks {
		if _, ok := depthOf(task.Key); !ok {
			return nil, false
		}
	}
	return depths, true
}

// Marker is the board comment marker for one plan version. It contains no
// provider syntax: the adapter looks for it with a substring match, and a retry
// that finds it posts nothing.
func Marker(claimID string, version int) string {
	return "plan:" + claimID + "/v" + strconv.Itoa(version)
}

// Spend is what one turn cost, as the mirror comment reports it.
type Spend struct {
	Model    string
	USD      float64
	Known    bool
	KeyAlias string
	// Tokens are what the provider reported. They are the one cost figure
	// available the moment a call returns, so they are shown when the priced
	// spend is not yet available.
	PromptTokens     int
	CompletionTokens int
}

// RenderPlan renders a plan as a card comment: the readable mirror of what the
// workflow holds. The marker line is the last so the plan reads first.
func RenderPlan(plan Plan, claimID string, spend Spend) string {
	var body strings.Builder
	fmt.Fprintf(&body, "### Plan v%d\n\n", plan.Version)
	if plan.Summary != "" {
		fmt.Fprintf(&body, "%s\n\n", plan.Summary)
	}
	fmt.Fprintf(&body, "| # | Task | Role | Depth | Stage | Budget |\n")
	fmt.Fprintf(&body, "| --- | --- | --- | --- | --- | --- |\n")
	for i, task := range plan.Tasks {
		stage := task.Stage
		if stage == "" {
			stage = "—"
		}
		budget := "—"
		if task.BudgetUSD > 0 {
			budget = fmt.Sprintf("$%.2f", task.BudgetUSD)
		}
		fmt.Fprintf(&body, "| %d | %s | %s | %d | %s | %s |\n",
			i+1, escapeCell(task.Title), escapeCell(task.Role), task.Depth, escapeCell(stage), budget)
	}
	acceptance := make([]string, 0, len(plan.Tasks))
	for _, task := range plan.Tasks {
		if task.Acceptance == "" {
			continue
		}
		acceptance = append(acceptance, fmt.Sprintf("- `%s` — %s", task.Key, task.Acceptance))
	}
	if len(acceptance) > 0 {
		body.WriteString("\n**Acceptance**\n\n")
		for _, line := range acceptance {
			body.WriteString(line + "\n")
		}
	}
	if len(plan.Tasks) > 0 {
		body.WriteString("\n**Tasks**\n\n")
		for _, task := range plan.Tasks {
			fmt.Fprintf(&body, "- `%s` %s\n", task.Key, task.Title)
			if task.Body != "" {
				fmt.Fprintf(&body, "  %s\n", escapeLine(task.Body))
			}
			if len(task.DependsOn) > 0 {
				fmt.Fprintf(&body, "  depends on %s\n", strings.Join(task.DependsOn, ", "))
			}
		}
	}

	cost := "spend not yet reported"
	switch {
	case spend.Known:
		cost = fmt.Sprintf("spend $%.5f", spend.USD)
	case spend.PromptTokens > 0 || spend.CompletionTokens > 0:
		// The proxy prices a call after it completes, so the priced figure is
		// not available yet; the tokens are, and they are not a claim about
		// money.
		cost = fmt.Sprintf("spend not yet priced · %d in / %d out tokens",
			spend.PromptTokens, spend.CompletionTokens)
	}
	fmt.Fprintf(&body, "\n_plan:%s/v%d · leader turn", claimID, plan.Version)
	if spend.Model != "" {
		fmt.Fprintf(&body, " · model %s", spend.Model)
	}
	if spend.KeyAlias != "" {
		fmt.Fprintf(&body, " · key %s", spend.KeyAlias)
	}
	fmt.Fprintf(&body, " · %s_\n", cost)
	return body.String()
}

// escapeCell keeps a table cell on one line and free of the pipe that would
// split it.
func escapeCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

// escapeLine keeps a task body from turning into a second list item.
func escapeLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

// safeTaskKey reports whether a key is a token that can carry into a child
// issue's marker line and the search query built from it: letters, digits, dot,
// dash and underscore. The key is cut to MaxTaskKeyChars before this check, so
// an over-long key is refused on its shortened form.
func safeTaskKey(key string) bool {
	if key == "" || len(key) > MaxTaskKeyChars {
		return false
	}
	for i, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '-', r == '_':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}
