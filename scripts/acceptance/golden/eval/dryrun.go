package eval

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	planningMinPerRun = 3 * time.Minute
	planningMaxPerRun = 8 * time.Minute
	// minFreeDiskBytes leaves room for the pinned image layers, logs and
	// diffs from a 320-run sweep. Diffs and logs are small, but Docker's own
	// storage and the host filesystem share this space.
	minFreeDiskBytes = uint64(2) << 30
)

// Prerequisite is one dry-run check with its status.
type Prerequisite struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// RuntimeEstimate is the dry-run wall-time planning range. The pilot replaces
// the per-run assumption with measured values.
type RuntimeEstimate struct {
	Runs          int    `json:"runs"`
	Concurrency   int    `json:"concurrency"`
	MinDurationMS int64  `json:"min_duration_ms"`
	MaxDurationMS int64  `json:"max_duration_ms"`
	Assumption    string `json:"assumption"`
}

// DryRunReport is the printed plan and prerequisite summary.
type DryRunReport struct {
	Plan            Plan            `json:"plan"`
	Prerequisites   []Prerequisite  `json:"prerequisites"`
	FixtureCommit   string          `json:"fixture_commit"`
	RuntimeEstimate RuntimeEstimate `json:"runtime_estimate"`
}

// EstimateRuntime computes a wall-time range from the plan's run count and
// the manifest concurrency.
func EstimateRuntime(plan Plan, concurrency int) RuntimeEstimate {
	runs := plan.Counts.TotalRuns
	if runs == 0 {
		runs = len(plan.Runs)
	}
	lanes := concurrency
	if lanes <= 0 {
		lanes = 1
	}
	if runs > 0 && lanes > runs {
		lanes = runs
	}
	estimate := RuntimeEstimate{
		Runs: runs, Concurrency: lanes,
		Assumption: "planning range 3-8 min per run; pilot measurements replace it",
	}
	if runs == 0 || lanes == 0 {
		return estimate
	}
	estimate.MinDurationMS = ((time.Duration(runs)*planningMinPerRun + time.Duration(lanes) - 1) / time.Duration(lanes)).Milliseconds()
	estimate.MaxDurationMS = ((time.Duration(runs)*planningMaxPerRun + time.Duration(lanes) - 1) / time.Duration(lanes)).Milliseconds()
	return estimate
}

// RunDryRun validates the bundle, expands the plan and checks prerequisites
// without invoking the model or starting a container. The fixture commit,
// fixture make verify gate, disk space and runtime estimate are checked
// locally; Docker, dev/.env.local and LiteLLM are checked when checkRuntime
// is true.
func RunDryRun(ctx context.Context, root string, checkRuntime bool) (DryRunReport, error) {
	bundle, err := LoadBundle(root)
	if err != nil {
		return DryRunReport{}, err
	}
	plan, err := bundle.Expand()
	if err != nil {
		return DryRunReport{}, err
	}
	report := DryRunReport{
		Plan:            plan,
		RuntimeEstimate: EstimateRuntime(plan, bundle.Manifest.Runtime.Concurrency),
	}
	// Build the fixture commit in a temp directory and compare it with the
	// pinned SHA. This is deterministic and does not call a model.
	temp, err := os.MkdirTemp("", "golden-fixture-check-")
	if err != nil {
		return report, err
	}
	defer os.RemoveAll(temp)
	origin, commit, err := BuildOrigin(ctx, filepath.Join(root, bundle.Manifest.Fixture.Path), temp)
	if err != nil {
		report.Prerequisites = append(report.Prerequisites, Prerequisite{Name: "fixture", OK: false, Detail: err.Error()})
		return report, fmt.Errorf("build fixture: %w", err)
	}
	report.FixtureCommit = commit
	if commit != bundle.Manifest.Fixture.BaseCommit {
		detail := fmt.Sprintf("fixture commit %s does not match pinned %s", commit, bundle.Manifest.Fixture.BaseCommit)
		report.Prerequisites = append(report.Prerequisites, Prerequisite{Name: "fixture", OK: false, Detail: detail})
		return report, fmt.Errorf("%s", detail)
	}
	report.Prerequisites = append(report.Prerequisites, Prerequisite{Name: "fixture", OK: true, Detail: "base commit " + commit})
	checkout := filepath.Join(temp, "gate-checkout")
	if out, err := exec.CommandContext(ctx, "git", "clone", "-q", origin, checkout).CombinedOutput(); err != nil {
		gate := Prerequisite{Name: "fixture-gate", OK: false, Detail: "clone fixture for gate check: " + strings.TrimSpace(string(out))}
		report.Prerequisites = append(report.Prerequisites, gate)
		return report, fmt.Errorf("clone fixture for gate check: %w: %s", err, strings.TrimSpace(string(out)))
	}
	gate, gateErr := checkFixtureGate(ctx, checkout)
	report.Prerequisites = append(report.Prerequisites, gate)
	if gateErr != nil {
		return report, gateErr
	}
	report.Prerequisites = append(report.Prerequisites, checkDiskSpace(root, minFreeDiskBytes))
	if !checkRuntime {
		return report, nil
	}
	report.Prerequisites = append(report.Prerequisites, checkDocker(ctx, bundle.Manifest.Image)...)
	report.Prerequisites = append(report.Prerequisites, checkEnvFile(root)...)
	report.Prerequisites = append(report.Prerequisites, checkLiteLLM(ctx, bundle.Manifest.Runtime.LiteLLMAdminURL))
	return report, nil
}

func checkFixtureGate(ctx context.Context, repoDir string) (Prerequisite, error) {
	if _, err := exec.LookPath("make"); err != nil {
		return Prerequisite{Name: "fixture-gate", OK: false, Detail: "make is not installed"}, fmt.Errorf("fixture gate: make is not installed")
	}
	gateCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	started := time.Now()
	cmd := exec.CommandContext(gateCtx, "make", "verify")
	cmd.Dir = repoDir
	out, err := cmd.CombinedOutput()
	elapsed := time.Since(started)
	if err != nil {
		detail := fmt.Sprintf("make verify failed after %s: %v: %s", elapsed.Round(time.Millisecond), err, tailText(string(out), 400))
		return Prerequisite{Name: "fixture-gate", OK: false, Detail: detail}, fmt.Errorf("fixture gate: %s", detail)
	}
	return Prerequisite{Name: "fixture-gate", OK: true, Detail: fmt.Sprintf("make verify passed in %s", elapsed.Round(time.Millisecond))}, nil
}

func tailText(text string, limit int) string {
	text = strings.TrimSpace(text)
	if len(text) <= limit {
		return text
	}
	return "..." + text[len(text)-limit:]
}

func diskFreeBytes(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil
}

func checkDiskSpace(path string, minBytes uint64) Prerequisite {
	free, err := diskFreeBytes(path)
	if err != nil {
		return Prerequisite{Name: "disk", OK: false, Detail: err.Error()}
	}
	detail := fmt.Sprintf("%.1f GiB free (minimum %.1f GiB)", float64(free)/(1<<30), float64(minBytes)/(1<<30))
	return Prerequisite{Name: "disk", OK: free >= minBytes, Detail: detail}
}

func checkDocker(ctx context.Context, image string) []Prerequisite {
	var out []Prerequisite
	if _, err := exec.LookPath("docker"); err != nil {
		return []Prerequisite{{Name: "docker", OK: false, Detail: "docker command not found"}}
	}
	versionCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	version, err := exec.CommandContext(versionCtx, "docker", "version", "--format", "{{.Server.Version}}").CombinedOutput()
	if err != nil {
		return []Prerequisite{{Name: "docker", OK: false, Detail: strings.TrimSpace(string(version))}}
	}
	out = append(out, Prerequisite{Name: "docker", OK: true, Detail: "server " + strings.TrimSpace(string(version))})
	inspectCtx, inspectCancel := context.WithTimeout(ctx, 10*time.Second)
	defer inspectCancel()
	id, err := exec.CommandContext(inspectCtx, "docker", "image", "inspect", image, "--format", "{{.Id}}").CombinedOutput()
	if err != nil {
		out = append(out, Prerequisite{Name: "image", OK: false, Detail: "pinned image is not present locally; pull it explicitly before the sweep"})
		return out
	}
	out = append(out, Prerequisite{Name: "image", OK: true, Detail: strings.TrimSpace(string(id))})
	return out
}

func checkEnvFile(root string) []Prerequisite {
	repoRoot := filepath.Clean(filepath.Join(root, "..", "..", ".."))
	path := filepath.Join(repoRoot, "dev", ".env.local")
	if info, err := os.Stat(path); err != nil {
		return []Prerequisite{{Name: "dev/.env.local", OK: false, Detail: "missing; local LiteLLM needs OPENAI_COMPATIBLE_KEY, OPENAI_COMPATIBLE_URL, LITELLM_MASTER_KEY and LITELLM_SALT_KEY"}}
	} else if info.Size() == 0 {
		return []Prerequisite{{Name: "dev/.env.local", OK: false, Detail: "present but empty"}}
	}
	return []Prerequisite{{Name: "dev/.env.local", OK: true, Detail: "present (contents not read by the dry run)"}}
}

func checkLiteLLM(ctx context.Context, baseURL string) Prerequisite {
	client := &http.Client{Timeout: 2 * time.Second}
	requestCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	url := strings.TrimRight(baseURL, "/") + "/health/liveliness"
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, url, nil)
	if err != nil {
		return Prerequisite{Name: "litellm", OK: false, Detail: err.Error()}
	}
	response, err := client.Do(request)
	if err != nil {
		return Prerequisite{Name: "litellm", OK: false, Detail: "unreachable at " + baseURL + "; start make dev-litellm before a pilot or sweep"}
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return Prerequisite{Name: "litellm", OK: false, Detail: fmt.Sprintf("%s returned %s", url, response.Status)}
	}
	return Prerequisite{Name: "litellm", OK: true, Detail: "healthy at " + baseURL}
}

// PrintDryRun writes the exact planned runs and prerequisite statuses.
func PrintDryRun(w io.Writer, report DryRunReport) {
	plan := report.Plan
	fmt.Fprintf(w, "Golden-set dry run: %d planned runs across %d cards\n", plan.Counts.TotalRuns, plan.Counts.Cards)
	fmt.Fprintf(w, "  cards: %d training, %d held-out\n", plan.Counts.TrainCards, plan.Counts.HeldOutCards)
	fmt.Fprintf(w, "  split runs: %d training, %d held-out\n", plan.Counts.TrainRuns, plan.Counts.HeldOutRuns)
	fmt.Fprintf(w, "  order seed: %s\n", plan.Seed)
	fmt.Fprintf(w, "  by arm:")
	for _, arm := range []string{"off", "on", "negative"} {
		fmt.Fprintf(w, " %s=%d", arm, plan.Counts.ByArm[arm])
	}
	fmt.Fprintf(w, "\n  by group:")
	for _, group := range []string{"test-only", "bug-fix", "feature-edge", "refactor"} {
		fmt.Fprintf(w, " %s=%d", group, plan.Counts.ByGroup[group])
	}
	fmt.Fprintln(w)
	estimate := report.RuntimeEstimate
	fmt.Fprintf(w, "Runtime estimate: %s (%d runs, concurrency %d; %s)\n",
		formatWallRange(estimate.MinDurationMS, estimate.MaxDurationMS),
		estimate.Runs, estimate.Concurrency, estimate.Assumption)
	fmt.Fprintln(w, "Prerequisites:")
	for _, item := range report.Prerequisites {
		status := "OK"
		if !item.OK {
			status = "BLOCKER"
		}
		fmt.Fprintf(w, "  [%s] %s: %s\n", status, item.Name, item.Detail)
	}
	fmt.Fprintln(w, "Run plan (in execution order):")
	for _, run := range plan.Runs {
		fmt.Fprintf(w, "  %03d %s card=%s split=%s arm=%s rep=%d\n", run.OrderIndex+1, run.RunID, run.CardID, run.Split, run.Arm, run.Repetition)
	}
}

func formatWallRange(minMS, maxMS int64) string {
	unit := "min"
	divisor := float64(time.Minute / time.Millisecond)
	if maxMS >= int64(time.Hour/time.Millisecond) {
		unit = "h"
		divisor = float64(time.Hour / time.Millisecond)
	}
	return fmt.Sprintf("%.1f-%.1f %s", float64(minMS)/divisor, float64(maxMS)/divisor, unit)
}
