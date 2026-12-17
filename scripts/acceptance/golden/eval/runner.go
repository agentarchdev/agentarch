package eval

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ContainerSpec is one invocation of the coding-harness runtime.
type ContainerSpec struct {
	RunID   string
	Image   string
	WorkDir string
	// ChartsMaskDir, when set, is an empty read-only directory mounted over
	// the image's baked charts. The fixture repository is not a chart repo, so
	// masking the baked archives keeps them out of the generated diff.
	ChartsMaskDir string
	Env           []string
	Timeout       time.Duration
}

// RunOutput is the result of one container invocation. A nonzero exit code is
// data, not an infrastructure error.
type RunOutput struct {
	ExitCode int
	Stdout   []byte
	Stderr   []byte
	TimedOut bool
}

// Runtime runs one coding-harness container and checks that a host directory
// is visible inside that container runtime. Production uses DockerRuntime;
// tests inject a fake runtime so no model call can happen.
type Runtime interface {
	Run(ctx context.Context, spec ContainerSpec) (RunOutput, error)
	ProbeWorkspace(ctx context.Context, image, hostDir string) error
}

// Advertiser tells the runner which host name a container can use to reach
// services on this machine.
type Advertiser interface {
	AdvertiseHost() string
}

// DockerRuntime runs the pinned coding-harness image with local Docker.
type DockerRuntime struct {
	DockerBin string
}

// AdvertiseHost is the Docker host alias for the local machine.
func (DockerRuntime) AdvertiseHost() string { return "host.docker.internal" }

// preflightMarkerName is the file a workspace probe writes on the host and
// reads back from inside the container.
const preflightMarkerName = ".golden-eval-preflight"

// ProbeWorkspace verifies that hostDir is really shared with the local Docker
// runtime. It writes a marker file in hostDir, bind-mounts the directory into
// the pinned image, and reads the marker back with /bin/cat. A bind mount of a
// directory the runtime cannot see (for example /tmp under Colima) appears
// empty, so the marker is missing and the probe fails closed with an error
// naming the path-visibility problem. No credentials, network or model calls
// are involved.
func (d DockerRuntime) ProbeWorkspace(ctx context.Context, image, hostDir string) error {
	absDir, err := filepath.Abs(hostDir)
	if err != nil {
		return fmt.Errorf("resolve output directory %s: %w", hostDir, err)
	}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return fmt.Errorf("create output directory %s: %w", absDir, err)
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Errorf("generate preflight marker token: %w", err)
	}
	token := hex.EncodeToString(raw[:])
	marker := filepath.Join(absDir, preflightMarkerName)
	if err := os.WriteFile(marker, []byte(token+"\n"), 0o644); err != nil {
		return fmt.Errorf("write preflight marker in %s: %w", absDir, err)
	}
	if err := os.Chmod(marker, 0o644); err != nil {
		return fmt.Errorf("chmod preflight marker in %s: %w", absDir, err)
	}
	defer os.Remove(marker)

	bin := d.DockerBin
	if bin == "" {
		bin = "docker"
	}
	args := []string{
		"run", "--rm",
		"--pull=never",
		"--network=none",
		"--entrypoint", "/bin/cat",
		"-v", absDir + ":/workspace:ro",
		image,
		"/workspace/" + preflightMarkerName,
	}
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, bin, args...).CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		} else {
			detail = fmt.Sprintf("%v: %s", err, detail)
		}
		return pathVisibilityError(absDir, detail)
	}
	if got := strings.TrimSpace(string(out)); got != token {
		return pathVisibilityError(absDir, fmt.Sprintf("container read %q, want the preflight marker token", got))
	}
	return nil
}

func pathVisibilityError(hostDir, detail string) error {
	return fmt.Errorf(
		"output directory %s is not visible inside the Docker runtime: %s; on macOS with Colima only host-shared paths such as /Users/<name> are mounted into the Docker VM (a path like /tmp is bind-mounted as an empty directory); choose an output directory under a shared path and retry",
		hostDir, detail,
	)
}

// Run executes one container. The container is always named, removed on exit,
// and force-removed when the context deadline expires. The GitHub host names
// are pinned to loopback inside the container so a misconfigured API URL or
// clone URL cannot reach real GitHub.
func (d DockerRuntime) Run(ctx context.Context, spec ContainerSpec) (RunOutput, error) {
	bin := d.DockerBin
	if bin == "" {
		bin = "docker"
	}
	name := containerName(spec.RunID)
	args := dockerRunArgs(spec)
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := RunOutput{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if err == nil {
		return out, nil
	}
	if ctx.Err() != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = exec.CommandContext(cleanupCtx, bin, "rm", "-f", name).Run()
		cancel()
		out.TimedOut = true
		out.ExitCode = -1
		return out, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		out.ExitCode = exitErr.ExitCode()
		return out, nil
	}
	return out, fmt.Errorf("docker run: %w", err)
}

func containerName(runID string) string {
	var b strings.Builder
	b.WriteString("golden-")
	for _, r := range runID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

func dockerRunArgs(spec ContainerSpec) []string {
	args := []string{
		"run", "--rm",
		"--pull=never",
		"--name", containerName(spec.RunID),
		"--add-host", "api.github.com:127.0.0.1",
		"--add-host", "github.com:127.0.0.1",
		"--add-host", "host.docker.internal:host-gateway",
		"-v", spec.WorkDir + ":/workspace:rw",
	}
	if spec.ChartsMaskDir != "" {
		args = append(args, "-v", spec.ChartsMaskDir+":/opt/agentarch/charts:ro")
	}
	env := append([]string{}, spec.Env...)
	sort.Strings(env)
	for _, entry := range env {
		args = append(args, "-e", entry)
	}
	args = append(args, spec.Image)
	return args
}

// Runner executes a golden plan and writes one artifact directory per run.
type Runner struct {
	Bundle    *Bundle
	OutputDir string
	Runtime   Runtime
	Keys      KeyManager
	Now       func() time.Time
	Force     bool
	// SpendPollInterval and SpendPollTimeout bound the post-run wait for
	// LiteLLM to settle asynchronous spend accounting. Zero uses ~1s/12s.
	SpendPollInterval time.Duration
	SpendPollTimeout  time.Duration
}

// Summary is the result of a sweep or pilot execution.
type Summary struct {
	Planned           int               `json:"planned"`
	Completed         int               `json:"completed"`
	Skipped           int               `json:"skipped"`
	Failed            int               `json:"failed"`
	Outcomes          map[string]int    `json:"outcomes,omitempty"`
	SpentUSD          float64           `json:"spent_usd"`
	BudgetHit         bool              `json:"budget_hit"`
	ModelDrift        bool              `json:"model_drift,omitempty"`
	FingerprintBefore *ModelFingerprint `json:"fingerprint_before,omitempty"`
	FingerprintAfter  *ModelFingerprint `json:"fingerprint_after,omitempty"`
	Committed         []string          `json:"committed,omitempty"`
	ArtifactsDir      string            `json:"artifacts_dir"`
}

// FilterPlan narrows an expanded plan for the approved pilot or a partial run.
// repetitions > 0 keeps only the first N repetitions; maxRuns > 0 truncates
// the ordered list; cardIDs restricts cards when non-empty.
func FilterPlan(plan Plan, cardIDs []string, repetitions, maxRuns int) []RunSpec {
	allowed := make(map[string]bool)
	for _, id := range cardIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			allowed[trimmed] = true
		}
	}
	out := make([]RunSpec, 0, len(plan.Runs))
	for _, run := range plan.Runs {
		if len(allowed) > 0 && !allowed[run.CardID] {
			continue
		}
		if repetitions > 0 && run.Repetition > repetitions {
			continue
		}
		out = append(out, run)
		if maxRuns > 0 && len(out) >= maxRuns {
			break
		}
	}
	return out
}

type spendRow struct {
	RunID      string  `json:"run_id"`
	CardID     string  `json:"card_id"`
	Arm        string  `json:"arm"`
	SpendUSD   float64 `json:"spend_usd"`
	DurationMS int64   `json:"duration_ms"`
}

func recordSpendRow(record RunRecord) spendRow {
	return spendRow{
		RunID: record.RunID, CardID: record.CardID, Arm: record.Arm,
		SpendUSD: record.SpendUSD, DurationMS: record.DurationMS,
	}
}

// Execute runs the filtered plan with the manifest's concurrency and sweep cap.
// Existing records in the output directory are loaded first so a resumed
// sweep counts their spend and retains their spend rows. Before a run starts,
// its per-run cap is reserved; a run starts only if the already-spent total,
// in-flight reservations and its cap fit under the sweep cap. The LiteLLM
// model fingerprint is recorded before and after, and a change aborts.
func (r *Runner) Execute(ctx context.Context, runs []RunSpec) (Summary, error) {
	if r.Bundle == nil {
		return Summary{}, errors.New("runner has no bundle")
	}
	if r.Runtime == nil {
		return Summary{}, errors.New("runner has no runtime")
	}
	if r.OutputDir == "" {
		return Summary{}, errors.New("runner has no output directory")
	}
	if r.Now == nil {
		r.Now = func() time.Time { return time.Now().UTC() }
	}
	if err := os.MkdirAll(filepath.Join(r.OutputDir, "runs"), 0o755); err != nil {
		return Summary{}, err
	}
	// Fail closed before any fingerprint, key mint or container run when the
	// Docker runtime cannot see the output directory the work trees live in.
	if err := r.Runtime.ProbeWorkspace(ctx, r.Bundle.Manifest.Image, r.OutputDir); err != nil {
		return Summary{Planned: len(runs), ArtifactsDir: r.OutputDir}, fmt.Errorf("preflight output directory: %w", err)
	}
	if err := r.writeMatrix(runs); err != nil {
		return Summary{}, err
	}
	summary := Summary{Planned: len(runs), ArtifactsDir: r.OutputDir}

	// Resume state: every record already in the output directory contributes
	// to the lifetime sweep spend and stays in spend.json.
	existingRecords, err := loadRecords(r.OutputDir)
	if err != nil {
		return summary, err
	}
	existingByRun := make(map[string]RunRecord, len(existingRecords))
	spendRows := make([]spendRow, 0, len(existingRecords)+len(runs))
	spent := 0.0
	for _, record := range existingRecords {
		existingByRun[record.RunID] = record
		spendRows = append(spendRows, recordSpendRow(record))
		spent += record.SpendUSD
	}
	toRun := make([]RunSpec, 0, len(runs))
	for _, run := range runs {
		if _, exists := existingByRun[run.RunID]; exists && !r.Force {
			summary.Skipped++
			continue
		}
		toRun = append(toRun, run)
	}

	var before, after *ModelFingerprint
	if fingerprinter, ok := r.Keys.(Fingerprinter); ok {
		fingerprint, err := fingerprinter.Fingerprint(ctx, r.Bundle.Manifest.Model)
		if err != nil {
			return summary, fmt.Errorf("read LiteLLM fingerprint before sweep: %w", err)
		}
		before = &fingerprint
		summary.FingerprintBefore = before
	}

	concurrency := r.Bundle.Manifest.Runtime.Concurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	if concurrency > len(toRun) {
		concurrency = len(toRun)
	}
	budgetHit := false
	if concurrency > 0 {
		type result struct {
			record RunRecord
			err    error
		}
		jobs := make(chan RunSpec)
		results := make(chan result, len(toRun))
		var wg sync.WaitGroup
		var budgetMu sync.Mutex
		reserved := 0.0
		perRunCap := r.Bundle.Manifest.Limits.PerRunBudgetUSD
		sweepCap := r.Bundle.Manifest.Limits.SweepBudgetUSD
		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for run := range jobs {
					budgetMu.Lock()
					// Reserve the full per-run cap before starting, so
					// concurrent lanes cannot collectively cross the sweep cap.
					if budgetHit || spent+reserved+perRunCap > sweepCap+1e-9 {
						budgetHit = true
						budgetMu.Unlock()
						results <- result{err: errBudgetExceeded, record: RunRecord{RunID: run.RunID}}
						continue
					}
					reserved += perRunCap
					budgetMu.Unlock()
					record, err := r.runOne(ctx, run)
					budgetMu.Lock()
					reserved -= perRunCap
					if err == nil && !record.Skipped {
						spent += record.SpendUSD
					}
					budgetMu.Unlock()
					results <- result{record: record, err: err}
				}
			}()
		}
		go func() {
			for _, run := range toRun {
				jobs <- run
			}
			close(jobs)
			wg.Wait()
			close(results)
		}()
		var records []RunRecord
		addOutcome := func(outcome string) {
			if outcome == "" {
				outcome = "unknown"
			}
			if summary.Outcomes == nil {
				summary.Outcomes = make(map[string]int)
			}
			summary.Outcomes[outcome]++
		}
		for item := range results {
			if errors.Is(item.err, errBudgetExceeded) {
				summary.Skipped++
				continue
			}
			if item.err != nil {
				summary.Failed++
				outcome := item.record.Outcome
				if outcome == "" {
					outcome = "infrastructure_error"
				}
				addOutcome(outcome)
				continue
			}
			if item.record.Skipped {
				summary.Skipped++
				continue
			}
			addOutcome(item.record.Outcome)
			records = append(records, item.record)
			if item.record.Outcome != "succeeded" {
				summary.Failed++
				continue
			}
			summary.Completed++
			summary.Committed = append(summary.Committed, item.record.RunID)
		}
		sort.Slice(records, func(i, j int) bool { return records[i].OrderIndex < records[j].OrderIndex })
		for _, record := range records {
			spendRows = append(spendRows, recordSpendRow(record))
		}
		budgetMu.Lock()
		summary.BudgetHit = budgetHit
		budgetMu.Unlock()
	}
	sort.SliceStable(spendRows, func(i, j int) bool { return spendRows[i].RunID < spendRows[j].RunID })
	summary.SpentUSD = spent

	if fingerprinter, ok := r.Keys.(Fingerprinter); ok {
		fingerprint, err := fingerprinter.Fingerprint(ctx, r.Bundle.Manifest.Model)
		if err != nil {
			summary.FingerprintBefore = before
			_ = r.writeSpend(spendRows, summary, before, nil)
			return summary, fmt.Errorf("read LiteLLM fingerprint after sweep: %w", err)
		}
		after = &fingerprint
		summary.FingerprintAfter = after
		summary.ModelDrift = before != nil && !before.Equal(*after)
	}
	if summary.ModelDrift {
		// Persist the observed before/after pair before returning the drift
		// error so the operator can see what changed.
		_ = r.writeSpend(spendRows, summary, before, after)
		return summary, fmt.Errorf("LiteLLM model configuration drifted during sweep: before=%+v after=%+v", *before, *after)
	}
	if err := r.writeSpend(spendRows, summary, before, after); err != nil {
		return summary, err
	}
	return summary, nil
}

var errBudgetExceeded = errors.New("sweep budget exhausted")

func (r *Runner) writeMatrix(runs []RunSpec) error {
	payload := map[string]any{
		"schema": 1,
		"name":   r.Bundle.Manifest.Name,
		"seed":   r.Bundle.Manifest.Runtime.OrderSeed,
		"runs":   runs,
		"count":  len(runs),
		"model":  r.Bundle.Manifest.Model,
		"image":  r.Bundle.Manifest.Image,
		"base":   r.Bundle.Manifest.Fixture.BaseCommit,
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(r.OutputDir, "matrix.json"), append(raw, '\n'), 0o644)
}

func (r *Runner) writeSpend(rows []spendRow, summary Summary, before, after *ModelFingerprint) error {
	payload := map[string]any{
		"total_usd":                summary.SpentUSD,
		"runs":                     rows,
		"budget_hit":               summary.BudgetHit,
		"cap_usd":                  r.Bundle.Manifest.Limits.SweepBudgetUSD,
		"model_drift":              summary.ModelDrift,
		"model_fingerprint_before": before,
		"model_fingerprint_after":  after,
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(r.OutputDir, "spend.json"), append(raw, '\n'), 0o644)
}

// RunRecord is the sealed record of one run. It is the source for blinding and
// reporting and must never be shown to the grader unredacted.
type RunRecord struct {
	Schema              int             `json:"schema"`
	RunID               string          `json:"run_id"`
	WrapperRunID        string          `json:"wrapper_run_id,omitempty"`
	CardID              string          `json:"card_id"`
	Group               string          `json:"group"`
	Split               string          `json:"split"`
	Arm                 string          `json:"arm"`
	Repetition          int             `json:"repetition"`
	OrderIndex          int             `json:"order_index"`
	Model               string          `json:"model"`
	Image               string          `json:"image"`
	BaseCommit          string          `json:"base_commit"`
	StartedAt           string          `json:"started_at"`
	DurationMS          int64           `json:"duration_ms"`
	ExitCode            int             `json:"exit_code"`
	TimedOut            bool            `json:"timed_out"`
	Outcome             string          `json:"outcome"`
	GateStatus          string          `json:"gate_status"`
	Markers             Markers         `json:"markers"`
	LessonsInjected     []string        `json:"lessons_injected"`
	TaskSHA256          string          `json:"task_sha256,omitempty"`
	TaskBytes           int             `json:"task_bytes,omitempty"`
	PromptTokenEstimate int             `json:"prompt_token_estimate,omitempty"`
	SpendUSD            float64         `json:"spend_usd"`
	SpendError          string          `json:"spend_error,omitempty"`
	DiffSHA256          string          `json:"diff_sha256,omitempty"`
	DiffBytes           int             `json:"diff_bytes"`
	GitHubAPI           string          `json:"github_api"`
	FakeGitHubRequests  []GitHubRequest `json:"fake_github_requests"`
	RealGitHubBlocked   bool            `json:"real_github_blocked"`
	Error               string          `json:"error,omitempty"`
	Skipped             bool            `json:"skipped,omitempty"`
}

// Markers are the machine-readable lines the wrapper prints.
type Markers struct {
	Result      string   `json:"result,omitempty"`
	PullRequest string   `json:"pull_request,omitempty"`
	Branch      string   `json:"branch,omitempty"`
	BaseCommit  string   `json:"base_commit,omitempty"`
	Lessons     []string `json:"lessons,omitempty"`
}

const (
	markerResult      = "agentarch-run: result "
	markerPullRequest = "agentarch-run: pull-request "
	markerBranch      = "agentarch-run: branch "
	markerBaseCommit  = "agentarch-run: base-commit "
	markerLessons     = "agentarch-run: lessons "
)

func parseMarkers(stdout []byte) Markers {
	var m Markers
	for _, line := range strings.Split(string(stdout), "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, markerResult):
			m.Result = strings.TrimSpace(strings.TrimPrefix(line, markerResult))
		case strings.HasPrefix(line, markerPullRequest):
			m.PullRequest = strings.TrimSpace(strings.TrimPrefix(line, markerPullRequest))
		case strings.HasPrefix(line, markerBranch):
			m.Branch = strings.TrimSpace(strings.TrimPrefix(line, markerBranch))
		case strings.HasPrefix(line, markerBaseCommit):
			m.BaseCommit = strings.TrimSpace(strings.TrimPrefix(line, markerBaseCommit))
		case strings.HasPrefix(line, markerLessons):
			raw := strings.TrimSpace(strings.TrimPrefix(line, markerLessons))
			for _, id := range strings.Split(raw, ",") {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					m.Lessons = append(m.Lessons, trimmed)
				}
			}
		}
	}
	return m
}

func (r *Runner) runOne(ctx context.Context, spec RunSpec) (RunRecord, error) {
	card, ok := r.Bundle.CardByID(spec.CardID)
	if !ok {
		return RunRecord{}, fmt.Errorf("run %s names unknown card %s", spec.RunID, spec.CardID)
	}
	runDir := filepath.Join(r.OutputDir, "runs", spec.RunID)
	recordPath := filepath.Join(runDir, "record.json")
	if !r.Force {
		if raw, err := os.ReadFile(recordPath); err == nil {
			var existing RunRecord
			if err := json.Unmarshal(raw, &existing); err == nil {
				existing.Skipped = true
				return existing, nil
			}
		}
	}
	if err := os.RemoveAll(runDir); err != nil {
		return RunRecord{}, err
	}
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return RunRecord{}, err
	}
	workDir := filepath.Join(runDir, "work")
	if err := os.MkdirAll(workDir, 0o777); err != nil {
		return RunRecord{}, err
	}
	if err := os.Chmod(workDir, 0o777); err != nil {
		return RunRecord{}, err
	}
	// The coding-harness image bakes chart archives under /opt/agentarch/charts
	// and copies them into deploy/charts before the gate. The fixture is not a
	// chart repository, so mask that directory with an empty read-only mount
	// from inside the shared output tree.
	chartsMaskDir := filepath.Join(runDir, "empty-charts")
	if err := os.MkdirAll(chartsMaskDir, 0o755); err != nil {
		return RunRecord{}, err
	}
	defer func() {
		// The work tree is oversized and contains outputs from the model. Only
		// captured diffs and logs belong in artifacts.
		_ = os.RemoveAll(workDir)
		_ = os.RemoveAll(chartsMaskDir)
	}()
	origin, baseCommit, err := BuildOrigin(ctx, filepath.Join(r.Bundle.Root, r.Bundle.Manifest.Fixture.Path), workDir)
	if err != nil {
		return r.infrastructureFailure(runDir, spec, card, err)
	}
	if baseCommit != r.Bundle.Manifest.Fixture.BaseCommit {
		return r.infrastructureFailure(runDir, spec, card, fmt.Errorf("fixture base commit = %s, manifest pins %s", baseCommit, r.Bundle.Manifest.Fixture.BaseCommit))
	}
	if err := os.Chmod(workDir, 0o777); err != nil {
		return RunRecord{}, err
	}
	if err := chmodTree(origin, 0o777); err != nil {
		return RunRecord{}, err
	}
	advertise := "127.0.0.1"
	if adv, ok := r.Runtime.(Advertiser); ok && adv.AdvertiseHost() != "" {
		advertise = adv.AdvertiseHost()
	}
	fake, err := StartFakeGitHub(advertise)
	if err != nil {
		return r.infrastructureFailure(runDir, spec, card, err)
	}
	defer fake.Close()

	lessonsJSON, err := r.Bundle.SerializeLessons(spec.Arm)
	if err != nil {
		return r.infrastructureFailure(runDir, spec, card, err)
	}
	var key string
	if r.Keys != nil {
		key, err = r.Keys.Mint(ctx, spec.RunID, r.Bundle.Manifest.Limits.PerRunBudgetUSD)
		if err != nil {
			return r.infrastructureFailure(runDir, spec, card, err)
		}
		defer func() {
			reapCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = r.Keys.Reap(reapCtx, key)
		}()
	}
	cardURL := strings.TrimRight(r.Bundle.Manifest.CardURLPrefix, "/") + "/" + spec.CardID
	env := buildRunEnv(r.Bundle.Manifest, card, spec, key, lessonsJSON, fake.BaseURL(), cardURL)
	started := r.Now()
	timeoutCtx, cancel := context.WithTimeout(ctx, r.Bundle.Manifest.Limits.HarnessTimeout.Duration)
	out, runErr := r.Runtime.Run(timeoutCtx, ContainerSpec{
		RunID:         spec.RunID,
		Image:         r.Bundle.Manifest.Image,
		WorkDir:       workDir,
		ChartsMaskDir: chartsMaskDir,
		Env:           env,
		Timeout:       r.Bundle.Manifest.Limits.HarnessTimeout.Duration,
	})
	cancel()
	// Duration measures the container run only, not the asynchronous spend
	// settlement poll below.
	duration := r.Now().Sub(started)

	record := RunRecord{
		Schema:          1,
		RunID:           spec.RunID,
		WrapperRunID:    spec.WrapperRunID,
		CardID:          spec.CardID,
		Group:           card.Group,
		Split:           card.Split,
		Arm:             spec.Arm,
		Repetition:      spec.Repetition,
		OrderIndex:      spec.OrderIndex,
		Model:           r.Bundle.Manifest.Model,
		Image:           r.Bundle.Manifest.Image,
		BaseCommit:      r.Bundle.Manifest.Fixture.BaseCommit,
		StartedAt:       started.Format(time.RFC3339),
		DurationMS:      duration.Milliseconds(),
		ExitCode:        out.ExitCode,
		TimedOut:        out.TimedOut,
		GitHubAPI:       fake.BaseURL(),
		LessonsInjected: lessonIDsFromJSON(lessonsJSON),
	}
	if runErr != nil {
		record.Error = runErr.Error()
	}
	record.FakeGitHubRequests = fake.Requests()
	record.RealGitHubBlocked = localGitHub(r.Bundle.Manifest, fake.BaseURL())
	if r.Keys != nil {
		spend, spendErr := r.waitForSpend(ctx, key)
		if spendErr != nil {
			record.SpendError = spendErr.Error()
		} else {
			record.SpendUSD = spend
		}
	}
	record.Markers = parseMarkers(out.Stdout)

	// Save logs and inspect the bind-mounted task file and repository.
	if err := os.WriteFile(filepath.Join(runDir, "wrapper.log"), append(append([]byte{}, out.Stdout...), out.Stderr...), 0o644); err != nil {
		return record, err
	}
	if task, err := os.ReadFile(filepath.Join(workDir, "task.md")); err == nil {
		sum := sha256.Sum256(task)
		record.TaskSHA256 = hex.EncodeToString(sum[:])
		record.TaskBytes = len(task)
		record.PromptTokenEstimate = estimatePromptTokens(string(task))
		_ = os.WriteFile(filepath.Join(runDir, "task.md"), task, 0o600)
	}
	committed, working, status := captureDiffs(ctx, origin, workDir, baseCommit, record.Markers.Branch)
	if err := os.WriteFile(filepath.Join(runDir, "committed.patch"), committed, 0o644); err != nil {
		return record, err
	}
	if err := os.WriteFile(filepath.Join(runDir, "working.patch"), working, 0o644); err != nil {
		return record, err
	}
	if err := os.WriteFile(filepath.Join(runDir, "status.txt"), []byte(status), 0o644); err != nil {
		return record, err
	}
	primary := committed
	if len(bytes.TrimSpace(primary)) == 0 {
		primary = working
	}
	if err := os.WriteFile(filepath.Join(runDir, "diff.patch"), primary, 0o644); err != nil {
		return record, err
	}
	diffSum := sha256.Sum256(primary)
	record.DiffSHA256 = hex.EncodeToString(diffSum[:])
	record.DiffBytes = len(primary)
	record.Outcome, record.GateStatus = classifyOutcome(record, out)
	if err := writeRecord(recordPath, record); err != nil {
		return record, err
	}
	return record, nil
}

// waitForSpend polls the key's spend after a run because LiteLLM books spend
// asynchronously. It stops as soon as a positive amount is observed, returns
// an honest zero when the bounded wait expires, and returns a read error
// immediately so the caller records it as before.
func (r *Runner) waitForSpend(ctx context.Context, key string) (float64, error) {
	interval := r.SpendPollInterval
	if interval <= 0 {
		interval = time.Second
	}
	timeout := r.SpendPollTimeout
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		spendCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		spend, err := r.Keys.Spend(spendCtx, key)
		cancel()
		if err != nil {
			return 0, err
		}
		if spend > 0 || !time.Now().Before(deadline) {
			return spend, nil
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return spend, nil
		case <-timer.C:
		}
	}
}

func (r *Runner) infrastructureFailure(runDir string, spec RunSpec, card Card, cause error) (RunRecord, error) {
	record := RunRecord{
		Schema: 1, RunID: spec.RunID, WrapperRunID: spec.WrapperRunID,
		CardID: spec.CardID, Group: card.Group,
		Split: card.Split, Arm: spec.Arm, Repetition: spec.Repetition,
		OrderIndex: spec.OrderIndex, Model: r.Bundle.Manifest.Model,
		Image: r.Bundle.Manifest.Image, BaseCommit: r.Bundle.Manifest.Fixture.BaseCommit,
		StartedAt: r.Now().Format(time.RFC3339), Outcome: "infrastructure_error",
		GateStatus: "unknown", ExitCode: -1, Error: cause.Error(),
		RealGitHubBlocked: true,
	}
	_ = writeRecord(filepath.Join(runDir, "record.json"), record)
	return record, cause
}

func writeRecord(path string, record RunRecord) error {
	raw, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func buildRunEnv(m Manifest, card Card, spec RunSpec, key, lessonsJSON, githubBase, cardURL string) []string {
	values := map[string]string{
		// WrapperRunID is arm-neutral and opaque; the internal RunID never
		// reaches the wrapper, prompt or harness environment.
		"AGENTARCH_RUN_ID":       spec.WrapperRunID,
		"AGENTARCH_WORKSPACE":    m.Workspace,
		"AGENTARCH_AGENT":        m.Agent,
		"AGENTARCH_REPOSITORY":   m.Repository,
		"AGENTARCH_TASK":         card.Body,
		"AGENTARCH_CARD_TITLE":   card.Title,
		"AGENTARCH_CARD_URL":     cardURL,
		"AGENTARCH_INSTRUCTIONS": m.Instructions,
		"AGENTARCH_MODEL":        m.Model,
		"OPENAI_BASE_URL":        m.Runtime.GatewayURL,
		"OPENAI_API_KEY":         key,
		"GIT_TOKEN":              "golden-eval-fake-token",
		"HOME":                   "/tmp/agentarch-home",
		// The image sets GOCACHE under /home/agent, which does not exist in
		// the local runner's container; keep it under the writable HOME.
		"GOCACHE":                   "/tmp/agentarch-home/.cache/go-build",
		"AGENTARCH_CLONE_URL":       "/workspace/origin.git",
		"AGENTARCH_GITHUB_API":      githubBase,
		"AGENTARCH_HARNESS_TIMEOUT": m.Limits.HarnessTimeout.String(),
		// The fixture's bundled Go/Helm gate and acceptance commands. The
		// pinned 0.6.0 image ignores injected commands until a runtime image
		// is built and pinned from the recipe; the source wrapper and
		// task-file renderer consume them here.
		"AGENTARCH_GATE_COMMANDS":   `["go build ./...","make verify"]`,
		"AGENTARCH_VERIFY_COMMANDS": `["make verify"]`,
	}
	if strings.TrimSpace(lessonsJSON) != "" {
		values["AGENTARCH_LESSONS"] = lessonsJSON
	}
	keys := make([]string, 0, len(values))
	for name := range values {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, name := range keys {
		env = append(env, name+"="+values[name])
	}
	return env
}

// RunEnv returns the wrapper environment for one planned run, built through
// the same path the runner uses. Tests use it to render actual wrapper task
// files from runner-generated specs without starting a container.
func RunEnv(b *Bundle, spec RunSpec, key, githubBase string) ([]string, error) {
	card, ok := b.CardByID(spec.CardID)
	if !ok {
		return nil, fmt.Errorf("run %s names unknown card %s", spec.RunID, spec.CardID)
	}
	lessonsJSON, err := b.SerializeLessons(spec.Arm)
	if err != nil {
		return nil, err
	}
	cardURL := strings.TrimRight(b.Manifest.CardURLPrefix, "/") + "/" + spec.CardID
	return buildRunEnv(b.Manifest, card, spec, key, lessonsJSON, githubBase, cardURL), nil
}

// estimatePromptTokens is a deterministic planning estimate for a task file,
// roughly four Unicode characters per model token. The measured value in the
// pilot replaces this heuristic in the report.
func estimatePromptTokens(text string) int {
	runes := utf8.RuneCountInString(text)
	if runes == 0 {
		return 0
	}
	return (runes + 3) / 4
}

func localGitHub(m Manifest, base string) bool {
	if strings.Contains(base, "api.github.com") || strings.Contains(base, "github.com/") {
		return false
	}
	if !strings.HasPrefix(base, "http://127.0.0.1:") && !strings.HasPrefix(base, "http://host.docker.internal:") {
		return false
	}
	gateway := m.Runtime.GatewayURL
	return strings.Contains(gateway, "host.docker.internal") || strings.Contains(gateway, "127.0.0.1") || strings.Contains(gateway, "localhost")
}

func lessonIDsFromJSON(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var entries []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.ID != "" {
			ids = append(ids, entry.ID)
		}
	}
	return ids
}

// classifyOutcome maps one finished container to an outcome and gate status.
// Success is marker-based only when the process exits zero with the wrapper's
// result marker. Gate failure is a heuristic: the wrapper prints
// "gate failed:" for a failed gate and the fake harness uses "run gate:".
// There is no structured gate marker today, so a non-gate failure whose log
// happens to carry those phrases could still be classified as gate_failed;
// the pilot logs are checked to confirm the classification.
func classifyOutcome(record RunRecord, out RunOutput) (string, string) {
	logs := strings.ToLower(string(out.Stdout) + "\n" + string(out.Stderr))
	gateMentioned := strings.Contains(logs, "coding harness: gate failed:") ||
		strings.Contains(logs, "run gate:")
	switch {
	case out.TimedOut:
		return "timeout", "unknown"
	case record.ExitCode == 0 && record.Markers.Result != "":
		return "succeeded", "passed"
	case gateMentioned:
		return "gate_failed", "failed"
	case record.ExitCode != 0:
		return "failed", "unknown"
	default:
		return "failed", "unknown"
	}
}

func captureDiffs(ctx context.Context, origin, workDir, baseCommit, branch string) (committed, working []byte, status string) {
	if branch != "" {
		gitDir := origin
		if out, err := gitOutput(ctx, "", "--git-dir", gitDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil && strings.TrimSpace(string(out)) != "" {
			committed, _ = gitOutput(ctx, "", "--git-dir", gitDir, "diff", baseCommit, "refs/heads/"+branch)
		}
	}
	repoDir := filepath.Join(workDir, "repo")
	if info, err := os.Stat(filepath.Join(repoDir, ".git")); err == nil && info.IsDir() {
		statusBytes, _ := gitOutput(ctx, repoDir, "status", "--porcelain=v1")
		status = string(statusBytes)
		// Intent-to-add makes untracked files visible in a diff without
		// altering the checkout's content.
		_, _ = gitOutput(ctx, repoDir, "add", "-A", "-N")
		working, _ = gitOutput(ctx, repoDir, "diff", baseCommit)
	}
	return committed, working, status
}

func gitOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.Bytes(), err
}

// stringify helper used in tests to make env lookup easy.
func envMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if ok {
			out[name] = value
		}
	}
	return out
}
