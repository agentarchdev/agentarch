package factory

import (
	"strconv"

	"github.com/agentarchdev/agentarch/internal/lesson"
)

// LessonPolicy converts the workspace policy into the subset lesson selection
// checks against. A nil policy declares no bounds.
func (p *Policy) LessonPolicy() lesson.Policy {
	var out lesson.Policy
	if p == nil {
		return out
	}
	if p.Timeout != nil {
		out.TimeoutDefaultSeconds = p.Timeout.DefaultSeconds
		out.TimeoutMaxSeconds = p.Timeout.MaxSeconds
	}
	if p.BudgetUSD != nil {
		out.BudgetDefaultUSD = p.BudgetUSD.Default
		out.BudgetMaxUSD = p.BudgetUSD.Max
	}
	return out
}

// Platform ceilings on a workspace's policy. A team cap above these is a
// publish error, so a configuration pull request cannot grant itself an
// unbounded run. The operator may lower them; these are the defaults.
const (
	DefaultPolicyMaxTimeoutSeconds = 86400
	DefaultPolicyMaxBudgetUSD      = 50.0
)

// Policy is one workspace's run policy: timeout, budget, approval gate, and
// concurrency limits. Each block is optional, and a missing block means
// today's behaviour.
type Policy struct {
	Timeout     *TimeoutPolicy     `yaml:"timeout" json:"timeout,omitempty"`
	BudgetUSD   *BudgetPolicy      `yaml:"budget_usd" json:"budget_usd,omitempty"`
	Approval    *ApprovalPolicy    `yaml:"approval" json:"approval,omitempty"`
	Concurrency *ConcurrencyPolicy `yaml:"concurrency" json:"concurrency,omitempty"`
}

// TimeoutPolicy bounds a run's execution window. A default must not exceed the
// max, and the max must not exceed the platform ceiling.
type TimeoutPolicy struct {
	DefaultSeconds *int `yaml:"default_seconds" json:"default_seconds,omitempty"`
	MaxSeconds     *int `yaml:"max_seconds" json:"max_seconds,omitempty"`
}

// BudgetPolicy bounds a run's spend. The same default/max rule applies, and a
// supplied value above the max is refused rather than clamped.
type BudgetPolicy struct {
	Default *float64 `yaml:"default" json:"default,omitempty"`
	Max     *float64 `yaml:"max" json:"max,omitempty"`
}

// MaxApprovalTimeoutSeconds is the longest approval wait a workspace may
// declare. A run's key is minted before it waits, so the wait is part of the
// run's whole lifespan: a workspace that waits longer than an hour is describing
// a stalled process, not an approval. It is checked at publication, which is the
// only place it is used.
const MaxApprovalTimeoutSeconds = 3600

// ApprovalPolicy turns on the approval gate. When required is true the
// approval window must be set: the key's lifetime includes it, and no default
// window is invented here.
type ApprovalPolicy struct {
	Required       *bool `yaml:"required" json:"required,omitempty"`
	TimeoutSeconds *int  `yaml:"timeout_seconds" json:"timeout_seconds,omitempty"`
}

// ConcurrencyPolicy bounds live runs in one workspace and repository.
// Zero keeps the legacy unlimited behavior. ReservedVerifyRuns reserves that
// many workspace slots for verify runs so coding saturation cannot starve the
// checkers; it requires MaxRuns > ReservedVerifyRuns.
type ConcurrencyPolicy struct {
	MaxRuns              int `yaml:"max_runs" json:"max_runs,omitempty"`
	MaxRunsPerRepository int `yaml:"max_runs_per_repository" json:"max_runs_per_repository,omitempty"`
	ReservedVerifyRuns   int `yaml:"reserved_verify_runs" json:"reserved_verify_runs,omitempty"`
}

// Limits returns the concurrency limits in the runtime package's shape, or
// zero limits when the workspace declares no concurrency block.
func (p *Policy) ConcurrencyLimits() (maxRuns, maxPerRepository, reservedVerify int) {
	if p == nil || p.Concurrency == nil {
		return 0, 0, 0
	}
	return p.Concurrency.MaxRuns, p.Concurrency.MaxRunsPerRepository, p.Concurrency.ReservedVerifyRuns
}

// validatePolicy checks the workspace's policy against itself and against the
// platform ceilings. maxTimeout and maxBudget are the effective platform
// limits: the caller passes the configured values, or the defaults when it has
// none.
func validatePolicy(file string, policy *Policy, maxTimeout int, maxBudget float64) []error {
	if policy == nil {
		return nil
	}
	var errs []error
	if policy.Timeout != nil {
		errs = append(errs, validateTimeoutPolicy(file, policy.Timeout, maxTimeout)...)
	}
	if policy.BudgetUSD != nil {
		errs = append(errs, validateBudgetPolicy(file, policy.BudgetUSD, maxBudget)...)
	}
	if policy.Approval != nil {
		errs = append(errs, validateApprovalPolicy(file, policy.Approval)...)
	}
	if policy.Concurrency != nil {
		errs = append(errs, validateConcurrencyPolicy(file, policy.Concurrency)...)
	}
	return errs
}

func validateConcurrencyPolicy(file string, concurrency *ConcurrencyPolicy) []error {
	const field = "policy.concurrency"
	var errs []error
	if concurrency.MaxRuns < 0 {
		errs = append(errs, fieldError(file, field+".max_runs", "must be zero or positive, got %d", concurrency.MaxRuns))
	}
	if concurrency.MaxRunsPerRepository < 0 {
		errs = append(errs, fieldError(file, field+".max_runs_per_repository",
			"must be zero or positive, got %d", concurrency.MaxRunsPerRepository))
	}
	if concurrency.ReservedVerifyRuns < 0 {
		errs = append(errs, fieldError(file, field+".reserved_verify_runs",
			"must be zero or positive, got %d", concurrency.ReservedVerifyRuns))
	}
	if concurrency.ReservedVerifyRuns > 0 {
		if concurrency.MaxRuns <= 0 {
			errs = append(errs, fieldError(file, field+".reserved_verify_runs",
				"requires max_runs to be set"))
		} else if concurrency.ReservedVerifyRuns >= concurrency.MaxRuns {
			errs = append(errs, fieldError(file, field+".reserved_verify_runs",
				"must be less than max_runs %d", concurrency.MaxRuns))
		}
	}
	return errs
}

func validateTimeoutPolicy(file string, timeout *TimeoutPolicy, ceiling int) []error {
	const field = "policy.timeout"
	var errs []error
	if timeout.DefaultSeconds != nil && *timeout.DefaultSeconds <= 0 {
		errs = append(errs, fieldError(file, field+".default_seconds",
			"must be greater than 0, got %d", *timeout.DefaultSeconds))
	}
	if timeout.MaxSeconds != nil && *timeout.MaxSeconds <= 0 {
		errs = append(errs, fieldError(file, field+".max_seconds",
			"must be greater than 0, got %d", *timeout.MaxSeconds))
	}
	if timeout.DefaultSeconds != nil && timeout.MaxSeconds != nil &&
		*timeout.DefaultSeconds > *timeout.MaxSeconds {
		errs = append(errs, fieldError(file, field+".default_seconds",
			"must not exceed max_seconds %d", *timeout.MaxSeconds))
	}
	// A max with no default would leave a silent request to the platform's
	// fallback, which may be above the team's own ceiling. Make the team state
	// the value it wants when the request is silent.
	if timeout.MaxSeconds != nil && timeout.DefaultSeconds == nil {
		errs = append(errs, fieldError(file, field+".default_seconds",
			"is required when max_seconds is set, so a request that omits timeout_seconds stays within %d",
			*timeout.MaxSeconds))
	}
	switch {
	case timeout.MaxSeconds != nil && *timeout.MaxSeconds > ceiling:
		errs = append(errs, fieldError(file, field+".max_seconds",
			"%d exceeds the platform ceiling %d", *timeout.MaxSeconds, ceiling))
	case timeout.MaxSeconds == nil && timeout.DefaultSeconds != nil && *timeout.DefaultSeconds > ceiling:
		errs = append(errs, fieldError(file, field+".default_seconds",
			"%d exceeds the platform ceiling %d", *timeout.DefaultSeconds, ceiling))
	}
	return errs
}

func validateBudgetPolicy(file string, budget *BudgetPolicy, ceiling float64) []error {
	const field = "policy.budget_usd"
	var errs []error
	if budget.Default != nil && *budget.Default <= 0 {
		errs = append(errs, fieldError(file, field+".default",
			"must be greater than 0, got %s", formatUSD(*budget.Default)))
	}
	if budget.Max != nil && *budget.Max <= 0 {
		errs = append(errs, fieldError(file, field+".max",
			"must be greater than 0, got %s", formatUSD(*budget.Max)))
	}
	if budget.Default != nil && budget.Max != nil && *budget.Default > *budget.Max {
		errs = append(errs, fieldError(file, field+".default",
			"must not exceed max %s", formatUSD(*budget.Max)))
	}
	// The same rule as timeout: a max without a default would give a silent
	// request no cap at all, which is the opposite of what the max intends.
	if budget.Max != nil && budget.Default == nil {
		errs = append(errs, fieldError(file, field+".default",
			"is required when max is set, so a request that omits budget_usd stays within %s",
			formatUSD(*budget.Max)))
	}
	switch {
	case budget.Max != nil && *budget.Max > ceiling:
		errs = append(errs, fieldError(file, field+".max",
			"%s exceeds the platform ceiling %s", formatUSD(*budget.Max), formatUSD(ceiling)))
	case budget.Max == nil && budget.Default != nil && *budget.Default > ceiling:
		errs = append(errs, fieldError(file, field+".default",
			"%s exceeds the platform ceiling %s", formatUSD(*budget.Default), formatUSD(ceiling)))
	}
	return errs
}

func validateApprovalPolicy(file string, approval *ApprovalPolicy) []error {
	const field = "policy.approval"
	var errs []error
	required := approval.Required != nil && *approval.Required
	if required && approval.TimeoutSeconds == nil {
		errs = append(errs, fieldError(file, field+".timeout_seconds",
			"is required when approval.required is true"))
	}
	if approval.TimeoutSeconds != nil && *approval.TimeoutSeconds <= 0 {
		errs = append(errs, fieldError(file, field+".timeout_seconds",
			"must be greater than 0, got %d", *approval.TimeoutSeconds))
	}
	if approval.TimeoutSeconds != nil && *approval.TimeoutSeconds > MaxApprovalTimeoutSeconds {
		errs = append(errs, fieldError(file, field+".timeout_seconds",
			"%d exceeds the platform ceiling %d", *approval.TimeoutSeconds, MaxApprovalTimeoutSeconds))
	}
	return errs
}

// formatUSD renders a budget without trailing zeros, so an integer ceiling
// reads "50" rather than "50.000000".
func formatUSD(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}
