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
	"time"
)

// Prerequisite is one dry-run check with its status.
type Prerequisite struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// DryRunReport is the printed plan and prerequisite summary.
type DryRunReport struct {
	Plan          Plan           `json:"plan"`
	Prerequisites []Prerequisite `json:"prerequisites"`
	FixtureCommit string         `json:"fixture_commit"`
}

// RunDryRun validates the bundle, expands the plan and checks prerequisites
// without invoking the model or starting a container. Checks that touch the
// local machine (Docker, LiteLLM, dev/.env.local) are reported as
// prerequisites rather than structural failures.
func RunDryRun(ctx context.Context, root string, checkRuntime bool) (DryRunReport, error) {
	bundle, err := LoadBundle(root)
	if err != nil {
		return DryRunReport{}, err
	}
	plan, err := bundle.Expand()
	if err != nil {
		return DryRunReport{}, err
	}
	report := DryRunReport{Plan: plan}
	// Build the fixture commit in a temp directory and compare it with the
	// pinned SHA. This is deterministic and does not call a model.
	temp, err := os.MkdirTemp("", "golden-fixture-check-")
	if err != nil {
		return report, err
	}
	defer os.RemoveAll(temp)
	_, commit, err := BuildOrigin(ctx, filepath.Join(root, bundle.Manifest.Fixture.Path), temp)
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
	if !checkRuntime {
		return report, nil
	}
	report.Prerequisites = append(report.Prerequisites, checkDocker(ctx, bundle.Manifest.Image)...)
	report.Prerequisites = append(report.Prerequisites, checkEnvFile(root)...)
	report.Prerequisites = append(report.Prerequisites, checkLiteLLM(ctx, bundle.Manifest.Runtime.LiteLLMAdminURL))
	return report, nil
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
		return []Prerequisite{{Name: "dev/.env.local", OK: false, Detail: "missing; local LiteLLM needs DEEPSEEK_API_KEY, DEEPSEEK_API_BASE, LITELLM_MASTER_KEY and LITELLM_SALT_KEY"}}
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
