package factory

import (
	"errors"
	"strings"
	"testing"
)

// policyFindings loads a workspace with the supplied factory.yaml and returns
// every FieldError it produced.
func policyFindings(t *testing.T, settings string) []*FieldError {
	t.Helper()
	root := writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": settings}))
	_, err := Load(root, LoadOptions{})
	if err == nil {
		t.Fatal("Load() succeeded, want an error")
	}
	var findings []*FieldError
	for _, finding := range flattenErrors(t, err) {
		var fieldErr *FieldError
		if errors.As(finding, &fieldErr) {
			findings = append(findings, fieldErr)
		}
	}
	return findings
}

func findingFor(findings []*FieldError, field string) *FieldError {
	for _, finding := range findings {
		if finding.Field == field {
			return finding
		}
	}
	return nil
}

func TestLoadPolicy(t *testing.T) {
	settings := `runtime: stub-shell
model: deepseek-chat
policy:
  timeout:
    default_seconds: 900
    max_seconds: 3600
  budget_usd:
    default: 0.50
    max: 2.00
  approval:
    required: true
    timeout_seconds: 3600
`
	root := writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": settings}))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	policy := tree.Workspaces[0].Settings.Policy
	if policy == nil || policy.Timeout == nil || policy.BudgetUSD == nil || policy.Approval == nil {
		t.Fatalf("policy = %+v, want every declared block", policy)
	}
	if *policy.Timeout.DefaultSeconds != 900 || *policy.Timeout.MaxSeconds != 3600 {
		t.Fatalf("timeout = %+v", policy.Timeout)
	}
	if *policy.BudgetUSD.Default != 0.50 || *policy.BudgetUSD.Max != 2.00 {
		t.Fatalf("budget = %+v", policy.BudgetUSD)
	}
	if !*policy.Approval.Required || *policy.Approval.TimeoutSeconds != 3600 {
		t.Fatalf("approval = %+v", policy.Approval)
	}
}

func TestLoadPolicyBounds(t *testing.T) {
	const prefix = "runtime: stub-shell\nmodel: deepseek-chat\npolicy:\n"
	tests := []struct {
		name      string
		block     string
		wantField string
		wantText  string
	}{
		{
			name: "default above max",
			block: `  timeout:
    default_seconds: 7200
    max_seconds: 3600
`,
			wantField: "policy.timeout.default_seconds",
			wantText:  "must not exceed max_seconds 3600",
		},
		{
			name: "team timeout above the platform ceiling",
			block: `  timeout:
    default_seconds: 90000
    max_seconds: 90000
`,
			wantField: "policy.timeout.max_seconds",
			wantText:  "90000 exceeds the platform ceiling 86400",
		},
		{
			name: "team budget above the platform ceiling",
			block: `  budget_usd:
    default: 500
    max: 500
`,
			wantField: "policy.budget_usd.max",
			wantText:  "500 exceeds the platform ceiling 50",
		},
		{
			name: "timeout max without a default",
			block: `  timeout:
    max_seconds: 3600
`,
			wantField: "policy.timeout.default_seconds",
			wantText:  "is required when max_seconds is set",
		},
		{
			name: "budget max without a default",
			block: `  budget_usd:
    max: 2
`,
			wantField: "policy.budget_usd.default",
			wantText:  "is required when max is set",
		},
		{
			name: "default above max budget",
			block: `  budget_usd:
    default: 5
    max: 2
`,
			wantField: "policy.budget_usd.default",
			wantText:  "must not exceed max 2",
		},
		{
			name: "approval required without a window",
			block: `  approval:
    required: true
`,
			wantField: "policy.approval.timeout_seconds",
			wantText:  "is required when approval.required is true",
		},
		{
			name: "zero timeout",
			block: `  timeout:
    default_seconds: 0
`,
			wantField: "policy.timeout.default_seconds",
			wantText:  "must be greater than 0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			findings := policyFindings(t, prefix+tt.block)
			finding := findingFor(findings, tt.wantField)
			if finding == nil {
				t.Fatalf("no finding for %q in %+v", tt.wantField, findings)
			}
			if !strings.Contains(finding.Problem, tt.wantText) {
				t.Fatalf("problem = %q, want %q", finding.Problem, tt.wantText)
			}
		})
	}
}

// The ceilings are loader options: an operator's lower ceiling is enforced.
func TestLoadPolicyUsesConfiguredCeilings(t *testing.T) {
	settings := "runtime: stub-shell\nmodel: deepseek-chat\npolicy:\n" +
		"  timeout:\n    default_seconds: 3600\n    max_seconds: 3600\n" +
		"  budget_usd:\n    default: 5\n    max: 5\n"
	root := writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": settings}))
	_, err := Load(root, LoadOptions{PolicyMaxTimeoutSeconds: 600, PolicyMaxBudgetUSD: 1})
	if err == nil {
		t.Fatal("Load() succeeded, want the ceiling errors")
	}
	for _, want := range []string{
		"3600 exceeds the platform ceiling 600",
		"5 exceeds the platform ceiling 1",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want %q", err, want)
		}
	}
}

func TestPolicyChangeMovesTheDigest(t *testing.T) {
	digest := func(max string) string {
		settings := "runtime: stub-shell\nmodel: deepseek-chat\npolicy:\n  timeout:\n    default_seconds: " + max + "\n    max_seconds: " + max + "\n"
		root := writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": settings}))
		tree, err := Load(root, LoadOptions{})
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		snapshot, err := BuildSnapshot(tree.Workspaces[0])
		if err != nil {
			t.Fatalf("BuildSnapshot() unexpected error: %v", err)
		}
		return snapshot.Version
	}
	if digest("3600") == digest("1800") {
		t.Fatal("a policy change did not change the digest")
	}
}

// An approval wait is part of a run's lifespan, so a workspace may not declare
// one longer than the platform allows: the reservation the card holds covers
// that wait, and an unbounded wait would make every hold unbounded.
func TestLoadPolicyConcurrency(t *testing.T) {
	settings := `runtime: stub-shell
model: deepseek-chat
policy:
  concurrency:
    max_runs: 4
    max_runs_per_repository: 2
    reserved_verify_runs: 1
`
	root := writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": settings}))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	policy := tree.Workspaces[0].Settings.Policy
	if policy == nil || policy.Concurrency == nil ||
		policy.Concurrency.MaxRuns != 4 || policy.Concurrency.MaxRunsPerRepository != 2 ||
		policy.Concurrency.ReservedVerifyRuns != 1 {
		t.Fatalf("concurrency policy = %+v", policy)
	}
	maxRuns, maxRepo, reserved := policy.ConcurrencyLimits()
	if maxRuns != 4 || maxRepo != 2 || reserved != 1 {
		t.Fatalf("ConcurrencyLimits = %d/%d/%d", maxRuns, maxRepo, reserved)
	}

	invalid := []struct {
		name  string
		block string
		field string
	}{
		{"negative max", "    max_runs: -1\n", "policy.concurrency.max_runs"},
		{"negative repository", "    max_runs_per_repository: -1\n", "policy.concurrency.max_runs_per_repository"},
		{"negative reserved", "    reserved_verify_runs: -1\n", "policy.concurrency.reserved_verify_runs"},
		{"reserved without max", "    reserved_verify_runs: 1\n", "policy.concurrency.reserved_verify_runs"},
		{"reserved equal to max", "    max_runs: 2\n    reserved_verify_runs: 2\n", "policy.concurrency.reserved_verify_runs"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			block := "runtime: stub-shell\nmodel: deepseek-chat\npolicy:\n  concurrency:\n" + tc.block
			root := writeTree(t, workspaceFiles(map[string]string{"ws/factory.yaml": block}))
			_, err := Load(root, LoadOptions{})
			if err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("Load() error = %v, want field %q", err, tc.field)
			}
		})
	}
}

func TestApprovalTimeoutCeiling(t *testing.T) {
	allowed := MaxApprovalTimeoutSeconds
	if errs := validateApprovalPolicy("factory.yaml", &ApprovalPolicy{TimeoutSeconds: &allowed}); len(errs) != 0 {
		t.Fatalf("validateApprovalPolicy(%d) = %v, want the ceiling accepted", allowed, errs)
	}
	tooLong := MaxApprovalTimeoutSeconds + 1
	errs := validateApprovalPolicy("factory.yaml", &ApprovalPolicy{TimeoutSeconds: &tooLong})
	if len(errs) == 0 {
		t.Fatalf("validateApprovalPolicy(%d) accepted a wait above the ceiling %d",
			tooLong, MaxApprovalTimeoutSeconds)
	}
}
