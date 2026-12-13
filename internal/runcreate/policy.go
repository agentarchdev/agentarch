package runcreate

import (
	"fmt"
	"strconv"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// policyCeilings are the platform's absolute limits on an effective run
// value. A zero field means the platform default applies.
type policyCeilings struct {
	// TimeoutSeconds caps the effective execution window.
	TimeoutSeconds int
	// BudgetUSD caps the effective budget.
	BudgetUSD float64
}

// policyPlan is what create computed from the workspace's policy: the values
// that go on the run, into the start request, and into the key's cap.
type policyPlan struct {
	Timeout         time.Duration
	TimeoutSeconds  int
	BudgetUSD       float64
	ApprovalTimeout time.Duration
}

// policyRefusal is a create refused by the workspace's policy. It carries the
// parts the log line needs, separately from the client-facing message.
type policyRefusal struct {
	field     string
	requested string
	allowed   string
	problem   string
}

func (r *policyRefusal) Error() string { return r.problem }

// computePolicy resolves a create request against the workspace's policy.
//
// An omitted timeout_seconds takes timeout.default_seconds and an omitted
// budget_usd takes budget.default; with neither declared, today's behaviour
// applies (RUN_KEY_TTL for the timeout, no cap for the budget). A supplied
// value above the workspace's max is refused, never clamped: a caller that
// asked for two hours and silently got one has been lied to. The max also
// binds the effective value whatever produced it, so an older snapshot with a
// max but no default cannot run over the team's ceiling (and a max without a
// default budget cannot hand out an uncapped key). The effective value is
// checked against the platform ceilings too, including a value that came from
// the platform's own default, so no snapshot can grant an unbounded run.
func computePolicy(
	workspace string,
	policy *factory.Policy,
	req Request,
	fallbackTimeout time.Duration,
	ceilings policyCeilings,
	bundleCap int,
) (policyPlan, error) {
	maxTimeout := ceilings.TimeoutSeconds
	if maxTimeout <= 0 {
		maxTimeout = factory.DefaultPolicyMaxTimeoutSeconds
	}
	maxBudget := ceilings.BudgetUSD
	if maxBudget <= 0 {
		maxBudget = factory.DefaultPolicyMaxBudgetUSD
	}

	var (
		teamMaxTimeout     int
		teamDefaultTimeout int
		teamMaxBudget      float64
		teamDefaultBudget  float64
	)
	if policy != nil {
		if policy.Timeout != nil {
			if policy.Timeout.MaxSeconds != nil {
				teamMaxTimeout = *policy.Timeout.MaxSeconds
			}
			if policy.Timeout.DefaultSeconds != nil {
				teamDefaultTimeout = *policy.Timeout.DefaultSeconds
			}
		}
		if policy.BudgetUSD != nil {
			if policy.BudgetUSD.Max != nil {
				teamMaxBudget = *policy.BudgetUSD.Max
			}
			if policy.BudgetUSD.Default != nil {
				teamDefaultBudget = *policy.BudgetUSD.Default
			}
		}
	}

	plan := policyPlan{}
	switch {
	case req.TimeoutSeconds != nil:
		plan.TimeoutSeconds = *req.TimeoutSeconds
	case teamDefaultTimeout > 0:
		plan.TimeoutSeconds = teamDefaultTimeout
	case fallbackTimeout > 0:
		plan.TimeoutSeconds = secondsCeil(fallbackTimeout)
	default:
		plan.TimeoutSeconds = secondsCeil(24 * time.Hour)
	}
	// A coding workspace that declares no policy still needs a window inside
	// the bundle's cap. The platform fallback is the key's lifetime, which is
	// far longer than a coding run may last, so bound it here. A value the
	// caller requested, or a team default, is still refused below rather than
	// silently shortened.
	if bundleCap > 0 && req.TimeoutSeconds == nil && teamDefaultTimeout == 0 &&
		plan.TimeoutSeconds > bundleCap {
		plan.TimeoutSeconds = bundleCap
	}
	// The max binds the effective value whatever produced it. Publish now
	// requires a default beside a max, but an older or hand-written snapshot
	// may not have one, and the platform fallback can exceed the team's own
	// ceiling.
	// A coding bundle's cap is the platform's bound on the run shape. It
	// applies before the team maximum, so a request past both names the cap
	// the operator can act on.
	if bundleCap > 0 && plan.TimeoutSeconds > bundleCap {
		return policyPlan{}, &policyRefusal{
			field:     "timeout_seconds",
			requested: strconv.Itoa(plan.TimeoutSeconds),
			allowed:   strconv.Itoa(bundleCap),
			problem: fmt.Sprintf(
				"timeout_seconds %d exceeds the coding bundle cap %d",
				plan.TimeoutSeconds, bundleCap,
			),
		}
	}
	if teamMaxTimeout > 0 && plan.TimeoutSeconds > teamMaxTimeout {
		return policyPlan{}, &policyRefusal{
			field:     "timeout_seconds",
			requested: strconv.Itoa(plan.TimeoutSeconds),
			allowed:   strconv.Itoa(teamMaxTimeout),
			problem: fmt.Sprintf(
				"timeout_seconds %d exceeds workspace %q policy max_seconds %d",
				plan.TimeoutSeconds, workspace, teamMaxTimeout,
			),
		}
	}
	if plan.TimeoutSeconds > maxTimeout {
		return policyPlan{}, &policyRefusal{
			field:     "timeout_seconds",
			requested: strconv.Itoa(plan.TimeoutSeconds),
			allowed:   strconv.Itoa(maxTimeout),
			problem: fmt.Sprintf(
				"timeout_seconds %d exceeds the platform ceiling %d",
				plan.TimeoutSeconds, maxTimeout,
			),
		}
	}
	plan.Timeout = time.Duration(plan.TimeoutSeconds) * time.Second

	switch {
	case req.BudgetUSD != nil:
		plan.BudgetUSD = *req.BudgetUSD
	case teamDefaultBudget > 0:
		plan.BudgetUSD = teamDefaultBudget
	}
	if teamMaxBudget > 0 {
		switch {
		case plan.BudgetUSD == 0:
			// Zero means no cap. An older snapshot with a max but no
			// default would otherwise hand the run an unbounded key, which
			// is the opposite of the team's ceiling. Refuse rather than
			// invent a cap or clamp one.
			return policyPlan{}, &policyRefusal{
				field:     "budget_usd",
				requested: "unset",
				allowed:   formatUSD(teamMaxBudget),
				problem: fmt.Sprintf(
					"budget_usd is required by workspace %q policy max %s; set budget_usd or add budget_usd.default to factory.yaml",
					workspace, formatUSD(teamMaxBudget),
				),
			}
		case plan.BudgetUSD > teamMaxBudget:
			return policyPlan{}, &policyRefusal{
				field:     "budget_usd",
				requested: formatUSD(plan.BudgetUSD),
				allowed:   formatUSD(teamMaxBudget),
				problem: fmt.Sprintf(
					"budget_usd %s exceeds workspace %q policy max %s",
					formatUSD(plan.BudgetUSD), workspace, formatUSD(teamMaxBudget),
				),
			}
		}
	}
	if plan.BudgetUSD > maxBudget {
		return policyPlan{}, &policyRefusal{
			field:     "budget_usd",
			requested: formatUSD(plan.BudgetUSD),
			allowed:   formatUSD(maxBudget),
			problem: fmt.Sprintf(
				"budget_usd %s exceeds the platform ceiling %s",
				formatUSD(plan.BudgetUSD), formatUSD(maxBudget),
			),
		}
	}

	if policy != nil && policy.Approval != nil &&
		policy.Approval.Required != nil && *policy.Approval.Required {
		if policy.Approval.TimeoutSeconds == nil || *policy.Approval.TimeoutSeconds <= 0 {
			// Publish validates this, so a snapshot that reaches here is
			// malformed or predates that check. A required gate with no
			// window must not silently run unapproved.
			return policyPlan{}, &policyRefusal{
				field:     "policy.approval.timeout_seconds",
				requested: "unset",
				allowed:   "a positive approval.timeout_seconds",
				problem: fmt.Sprintf(
					"workspace %q requires approval but defines no approval.timeout_seconds",
					workspace,
				),
			}
		}
		approval := time.Duration(*policy.Approval.TimeoutSeconds) * time.Second
		// A snapshot published before the ceiling existed can still name a
		// longer wait. The wait is part of the run's lifespan and the card's
		// reclaim bound, so it is clamped here as well as refused at publish.
		if limit := time.Duration(factory.MaxApprovalTimeoutSeconds) * time.Second; approval > limit {
			approval = limit
		}
		plan.ApprovalTimeout = approval
	}

	return plan, nil
}

// secondsCeil rounds a duration up to whole seconds, so a sub-second platform
// default cannot record timeout_seconds 0.
func secondsCeil(d time.Duration) int {
	seconds := int(d / time.Second)
	if d%time.Second != 0 {
		seconds++
	}
	return seconds
}

// formatUSD renders a budget without trailing zeros, matching the loader's
// messages.
func formatUSD(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

// configSource copies a snapshot's provenance onto the run. A snapshot
// published before provenance existed has none, and the field is omitted
// rather than filled with invented values.
func configSource(provenance factory.Provenance) *runs.ConfigSource {
	if !provenance.Known() {
		return nil
	}
	return &runs.ConfigSource{
		Repository: provenance.Repository,
		Commit:     provenance.Commit,
	}
}
