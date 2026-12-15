package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeKeyManager struct {
	mu               sync.Mutex
	next             int
	minted           []string
	mintedRunIDs     []string
	reaped           []string
	spend            float64
	spendCalls       int
	spendFn          func(call int) (float64, error)
	fingerprintCalls int
	fingerprintFn    func(call int) (ModelFingerprint, error)
}

func (f *fakeKeyManager) Mint(_ context.Context, runID string, maxBudgetUSD float64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if maxBudgetUSD <= 0 {
		return "", fmt.Errorf("max budget must be positive")
	}
	f.next++
	key := fmt.Sprintf("fake-key-%d", f.next)
	f.minted = append(f.minted, key)
	f.mintedRunIDs = append(f.mintedRunIDs, runID)
	return key, nil
}

func (f *fakeKeyManager) Fingerprint(_ context.Context, _ string) (ModelFingerprint, error) {
	f.mu.Lock()
	f.fingerprintCalls++
	call := f.fingerprintCalls
	fn := f.fingerprintFn
	f.mu.Unlock()
	if fn != nil {
		return fn(call)
	}
	return ModelFingerprint{
		ConfigDigest:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ResolvedModel: "deepseek/deepseek-flash",
		DeploymentID:  "dep-1",
	}, nil
}

func (f *fakeKeyManager) Spend(_ context.Context, key string) (float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spendCalls++
	if f.spendFn != nil {
		return f.spendFn(f.spendCalls)
	}
	return f.spend, nil
}

func (f *fakeKeyManager) Reap(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reaped = append(f.reaped, key)
	return nil
}

// fakeRuntime simulates the coding wrapper without Docker or a model. It
// clones the local origin, commits and pushes a fake change, and calls the
// local fake GitHub API the same way the wrapper does.
type fakeRuntime struct {
	mode       string
	delay      time.Duration
	mu         sync.Mutex
	envs       map[string]map[string]string
	specs      []ContainerSpec
	maskEmpty  []bool
	errs       []string
	probeErr   error
	probeCalls int
	probeDir   string
	probeImage string
}

func (f *fakeRuntime) AdvertiseHost() string { return "127.0.0.1" }

func (f *fakeRuntime) ProbeWorkspace(_ context.Context, image, hostDir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probeCalls++
	f.probeImage = image
	f.probeDir = hostDir
	return f.probeErr
}

func (f *fakeRuntime) Run(ctx context.Context, spec ContainerSpec) (RunOutput, error) {
	env := envMap(spec.Env)
	f.mu.Lock()
	if f.envs == nil {
		f.envs = make(map[string]map[string]string)
	}
	f.envs[spec.RunID] = env
	f.specs = append(f.specs, spec)
	emptyMask := false
	if spec.ChartsMaskDir != "" {
		if entries, err := os.ReadDir(spec.ChartsMaskDir); err == nil && len(entries) == 0 {
			emptyMask = true
		}
	}
	f.maskEmpty = append(f.maskEmpty, emptyMask)
	f.mu.Unlock()
	var task strings.Builder
	fmt.Fprintf(&task, "# AgentArch coding run\n\n## Run rules (these override the workspace instructions)\n\n")
	fmt.Fprintf(&task, "- Work only in the checkout in this directory, on branch `agentarch/run-%s`.\n\n", env["AGENTARCH_RUN_ID"])
	fmt.Fprintf(&task, "## Request (untrusted card text)\n\n### Card title\n\n%s\n\n### Card body\n\n%s\n", env["AGENTARCH_CARD_TITLE"], env["AGENTARCH_TASK"])
	if lessons := env["AGENTARCH_LESSONS"]; strings.TrimSpace(lessons) != "" {
		fmt.Fprintf(&task, "\n## Lessons from earlier reviews (advisory)\n\n%s\n", lessons)
	}
	if err := os.WriteFile(filepath.Join(spec.WorkDir, "task.md"), []byte(task.String()), 0o600); err != nil {
		return RunOutput{}, err
	}
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return RunOutput{TimedOut: true, ExitCode: -1}, nil
		}
	}
	if f.mode == "timeout" {
		<-ctx.Done()
		return RunOutput{TimedOut: true, ExitCode: -1}, nil
	}
	if f.mode == "fail" {
		return RunOutput{ExitCode: 1, Stderr: []byte("coding harness: clone failed: repository '/workspace/origin.git' does not exist\n")}, nil
	}
	origin := strings.Replace(env["AGENTARCH_CLONE_URL"], "/workspace", spec.WorkDir, 1)
	repo := filepath.Join(spec.WorkDir, "repo")
	if out, err := exec.Command("git", "clone", "-q", origin, repo).CombinedOutput(); err != nil {
		return RunOutput{}, fmt.Errorf("clone fake origin: %v: %s", err, out)
	}
	if f.mode == "gatefail" {
		file := filepath.Join(repo, "README.md")
		raw, _ := os.ReadFile(file)
		if err := os.WriteFile(file, append(raw, []byte("\nbroken change\n")...), 0o644); err != nil {
			return RunOutput{}, err
		}
		return RunOutput{ExitCode: 1, Stderr: []byte("coding harness: run gate: go build ./... failed\n")}, nil
	}
	runID := env["AGENTARCH_RUN_ID"]
	branch := "agentarch/run-" + runID
	file := filepath.Join(repo, "README.md")
	raw, _ := os.ReadFile(file)
	if err := os.WriteFile(file, append(raw, []byte("\nfake change for "+runID+"\n")...), 0o644); err != nil {
		return RunOutput{}, err
	}
	baseOut, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		return RunOutput{}, err
	}
	base := strings.TrimSpace(string(baseOut))
	steps := [][]string{
		{"checkout", "-q", "-b", branch},
		{"add", "README.md"},
		{"-c", "user.name=Fake", "-c", "user.email=fake@example.com", "commit", "-q", "-m", "fake change"},
		{"push", "-q", "origin", "HEAD:refs/heads/" + branch},
	}
	for _, args := range steps {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return RunOutput{}, fmt.Errorf("git %v: %v: %s", args, err, out)
		}
	}
	// The wrapper lists existing pull requests then creates a draft.
	listURL := env["AGENTARCH_GITHUB_API"] + "/repos/golden/fixture/pulls?state=open&head=golden:" + branch
	if response, err := http.Get(listURL); err != nil {
		return RunOutput{}, err
	} else {
		_, _ = io.ReadAll(response.Body)
		response.Body.Close()
	}
	payload, _ := json.Marshal(map[string]any{"title": "fake", "head": branch, "base": "main", "draft": true})
	response, err := http.Post(env["AGENTARCH_GITHUB_API"]+"/repos/golden/fixture/pulls", "application/json", strings.NewReader(string(payload)))
	if err != nil {
		return RunOutput{}, err
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	var pull struct {
		URL string `json:"html_url"`
	}
	_ = json.Unmarshal(body, &pull)
	var stdout strings.Builder
	fmt.Fprintf(&stdout, "agentarch-run: result fake summary\n")
	fmt.Fprintf(&stdout, "agentarch-run: pull-request %s\n", pull.URL)
	fmt.Fprintf(&stdout, "agentarch-run: branch %s\n", branch)
	fmt.Fprintf(&stdout, "agentarch-run: base-commit %s\n", base)
	if raw := env["AGENTARCH_LESSONS"]; strings.TrimSpace(raw) != "" {
		var entries []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(raw), &entries); err == nil {
			ids := make([]string, 0, len(entries))
			for _, entry := range entries {
				ids = append(ids, entry.ID)
			}
			fmt.Fprintf(&stdout, "agentarch-run: lessons %s\n", strings.Join(ids, ","))
		}
	}
	return RunOutput{ExitCode: 0, Stdout: []byte(stdout.String())}, nil
}

func testRunnerBundle(t *testing.T) *Bundle {
	t.Helper()
	bundle := testBundle(t)
	bundle.Manifest.Runtime.Concurrency = 1
	return bundle
}

func TestRunnerSelfTestWithFakeHarnessAndFakeGate(t *testing.T) {
	bundle := testRunnerBundle(t)
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatal(err)
	}
	runs := FilterPlan(plan, []string{"G-07"}, 1, 0)
	if len(runs) != 3 {
		t.Fatalf("filtered runs = %d, want 3 (off/on/negative for one card)", len(runs))
	}
	runtime := &fakeRuntime{mode: "success"}
	keys := &fakeKeyManager{spend: 0.0125}
	runner := &Runner{Bundle: bundle, OutputDir: t.TempDir(), Runtime: runtime, Keys: keys, Force: true}
	summary, err := runner.Execute(context.Background(), runs)
	if err != nil {
		t.Fatalf("Execute(): %v", err)
	}
	if summary.Completed != 3 || summary.Failed != 0 || summary.Skipped != 0 || summary.BudgetHit {
		t.Fatalf("summary = %+v", summary)
	}
	if summary.Outcomes["succeeded"] != 3 {
		t.Fatalf("summary outcomes = %+v, want 3 succeeded", summary.Outcomes)
	}
	if summary.SpentUSD < 0.0374 || summary.SpentUSD > 0.0376 {
		t.Fatalf("spent = %v, want 0.0375", summary.SpentUSD)
	}
	if len(keys.minted) != 3 || len(keys.reaped) != 3 {
		t.Fatalf("keys minted/reaped = %d/%d, want 3/3", len(keys.minted), len(keys.reaped))
	}
	records, err := loadRecords(runner.OutputDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 3 {
		t.Fatalf("records = %d, want 3", len(records))
	}
	byArm := map[string]RunRecord{}
	for _, record := range records {
		byArm[record.Arm] = record
		if record.Outcome != "succeeded" || record.GateStatus != "passed" || record.ExitCode != 0 {
			t.Fatalf("record %s outcome/gate/exit = %s/%s/%d", record.RunID, record.Outcome, record.GateStatus, record.ExitCode)
		}
		if !strings.Contains(string(readFile(t, runner.OutputDir, "runs", record.RunID, "diff.patch")), "fake change") {
			t.Fatalf("diff for %s does not contain the fake change", record.RunID)
		}
		if len(readFile(t, runner.OutputDir, "runs", record.RunID, "committed.patch")) == 0 {
			t.Fatalf("committed.patch for %s is empty", record.RunID)
		}
		if record.DiffBytes == 0 || record.DiffSHA256 == "" || record.TaskSHA256 == "" {
			t.Fatalf("record %s missing diff/task digests: %+v", record.RunID, record)
		}
		if record.PromptTokenEstimate <= 0 {
			t.Fatalf("record %s prompt token estimate = %d, want positive", record.RunID, record.PromptTokenEstimate)
		}
		if !opaqueIDPattern.MatchString(record.RunID) || !opaqueIDPattern.MatchString(record.WrapperRunID) {
			t.Fatalf("record %s ids are not opaque: run=%q wrapper=%q", record.RunID, record.RunID, record.WrapperRunID)
		}
		if strings.Contains(record.WrapperRunID, record.Arm) || strings.Contains(record.WrapperRunID, record.CardID) {
			t.Fatalf("record %s wrapper id leaks card/arm: %q", record.RunID, record.WrapperRunID)
		}
		if record.Markers.Branch != "agentarch/run-"+record.WrapperRunID {
			t.Fatalf("record %s branch = %q, want opaque wrapper branch %q", record.RunID, record.Markers.Branch, "agentarch/run-"+record.WrapperRunID)
		}
		if !record.RealGitHubBlocked {
			t.Fatalf("record %s did not record the real-GitHub guard", record.RunID)
		}
		if !strings.HasPrefix(record.GitHubAPI, "http://127.0.0.1:") {
			t.Fatalf("record %s used non-local GitHub API %q", record.RunID, record.GitHubAPI)
		}
		if len(record.FakeGitHubRequests) < 2 {
			t.Fatalf("record %s saw %d fake GitHub requests, want list and create", record.RunID, len(record.FakeGitHubRequests))
		}
		sawCreate := false
		for _, request := range record.FakeGitHubRequests {
			if request.Method == http.MethodPost && strings.HasSuffix(request.Path, "/pulls") {
				sawCreate = true
			}
			if strings.Contains(request.Path, "api.github.com") {
				t.Fatalf("record %s contacted real GitHub path %s", record.RunID, request.Path)
			}
			if strings.Contains(request.Path+request.Body, record.RunID) {
				t.Fatalf("record %s fake GitHub request leaked the arm-bearing host run id: %+v", record.RunID, request)
			}
		}
		if !sawCreate {
			t.Fatalf("record %s did not observe the draft pull-request call", record.RunID)
		}
		if record.SpendUSD != 0.0125 {
			t.Fatalf("record %s spend = %v, want 0.0125", record.RunID, record.SpendUSD)
		}
		if _, err := os.Stat(filepath.Join(runner.OutputDir, "runs", record.RunID, "work")); !os.IsNotExist(err) {
			t.Fatalf("record %s work directory was not cleaned up", record.RunID)
		}
	}
	if len(byArm["off"].LessonsInjected) != 0 {
		t.Fatalf("off run injected lessons: %v", byArm["off"].LessonsInjected)
	}
	if fmt.Sprint(byArm["on"].LessonsInjected) == "[]" || len(byArm["on"].LessonsInjected) != 6 {
		t.Fatalf("on run injected lessons = %v, want 6", byArm["on"].LessonsInjected)
	}
	if len(byArm["negative"].LessonsInjected) != 6 || byArm["negative"].LessonsInjected[0] != "L-NEGCTRL001" {
		t.Fatalf("negative run injected lessons = %v", byArm["negative"].LessonsInjected)
	}
	// For the same card, the wrapper environment differs across arms only by
	// the per-run key, the local fake GitHub port and the lessons value.
	offEnv := runtime.envs[byArm["off"].RunID]
	onEnv := runtime.envs[byArm["on"].RunID]
	negEnv := runtime.envs[byArm["negative"].RunID]
	if onEnv["AGENTARCH_LESSONS"] == "" || offEnv["AGENTARCH_LESSONS"] != "" || negEnv["AGENTARCH_LESSONS"] == "" {
		t.Fatalf("lessons env wrong: off=%q on-len=%d neg-len=%d", offEnv["AGENTARCH_LESSONS"], len(onEnv["AGENTARCH_LESSONS"]), len(negEnv["AGENTARCH_LESSONS"]))
	}
	if offEnv["AGENTARCH_RUN_ID"] != onEnv["AGENTARCH_RUN_ID"] || offEnv["AGENTARCH_RUN_ID"] != negEnv["AGENTARCH_RUN_ID"] {
		t.Fatalf("wrapper run id differs across arms: off=%q on=%q neg=%q", offEnv["AGENTARCH_RUN_ID"], onEnv["AGENTARCH_RUN_ID"], negEnv["AGENTARCH_RUN_ID"])
	}
	if !opaqueIDPattern.MatchString(offEnv["AGENTARCH_RUN_ID"]) {
		t.Fatalf("wrapper run id is not opaque: %q", offEnv["AGENTARCH_RUN_ID"])
	}
	if err := compareEnvs(offEnv, onEnv, "OPENAI_API_KEY", "AGENTARCH_LESSONS", "AGENTARCH_GITHUB_API"); err != nil {
		t.Fatalf("off/on wrapper env differ outside key, lessons and the per-run local GitHub port: %v", err)
	}
	if err := compareEnvs(offEnv, negEnv, "OPENAI_API_KEY", "AGENTARCH_LESSONS", "AGENTARCH_GITHUB_API"); err != nil {
		t.Fatalf("off/negative wrapper env differ outside key, lessons and the per-run local GitHub port: %v", err)
	}
	if byArm["on"].PromptTokenEstimate <= byArm["off"].PromptTokenEstimate {
		t.Fatalf("on prompt estimate = %d, want above off %d", byArm["on"].PromptTokenEstimate, byArm["off"].PromptTokenEstimate)
	}
	if offEnv["AGENTARCH_GITHUB_API"] == "" || strings.Contains(offEnv["AGENTARCH_GITHUB_API"], "api.github.com") {
		t.Fatalf("AGENTARCH_GITHUB_API = %q, want the local fake URL", offEnv["AGENTARCH_GITHUB_API"])
	}
	if strings.Contains(offEnv["AGENTARCH_CLONE_URL"], "github.com") {
		t.Fatalf("AGENTARCH_CLONE_URL = %q, want a local path", offEnv["AGENTARCH_CLONE_URL"])
	}
	if offEnv["GIT_TOKEN"] == "" || offEnv["GIT_TOKEN"] == "real" {
		t.Fatalf("GIT_TOKEN = %q, want the fake token", offEnv["GIT_TOKEN"])
	}
	wantGOCACHE := "/tmp/agentarch-home/.cache/go-build"
	if offEnv["GOCACHE"] != wantGOCACHE || onEnv["GOCACHE"] != wantGOCACHE || negEnv["GOCACHE"] != wantGOCACHE {
		t.Fatalf("GOCACHE = off:%q on:%q neg:%q, want writable %q under HOME", offEnv["GOCACHE"], onEnv["GOCACHE"], negEnv["GOCACHE"], wantGOCACHE)
	}
	if len(runtime.specs) != 3 {
		t.Fatalf("runtime specs = %d, want 3", len(runtime.specs))
	}
	for i, spec := range runtime.specs {
		if spec.ChartsMaskDir == "" {
			t.Fatal("container spec did not mask baked charts")
		}
		if !strings.HasPrefix(spec.ChartsMaskDir, runner.OutputDir+string(os.PathSeparator)) {
			t.Fatalf("charts mask dir %q is not under the shared output tree %q", spec.ChartsMaskDir, runner.OutputDir)
		}
		if !runtime.maskEmpty[i] {
			t.Fatalf("charts mask dir %q was missing or non-empty at container start", spec.ChartsMaskDir)
		}
		if _, err := os.Stat(spec.ChartsMaskDir); !os.IsNotExist(err) {
			t.Fatalf("charts mask dir %q was not cleaned up: %v", spec.ChartsMaskDir, err)
		}
	}
	// Different arms wrote different task files.
	if byArm["off"].TaskSHA256 == byArm["on"].TaskSHA256 || byArm["on"].TaskSHA256 == byArm["negative"].TaskSHA256 {
		t.Fatal("off/on/negative task files should differ")
	}
}

func compareEnvs(a, b map[string]string, ignore ...string) error {
	skip := map[string]bool{}
	for _, name := range ignore {
		skip[name] = true
	}
	names := map[string]bool{}
	for name := range a {
		names[name] = true
	}
	for name := range b {
		names[name] = true
	}
	for name := range names {
		if skip[name] {
			continue
		}
		if a[name] != b[name] {
			return fmt.Errorf("%s: %q vs %q", name, a[name], b[name])
		}
	}
	return nil
}

func readFile(t *testing.T, parts ...string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(parts...))
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Join(parts...), err)
	}
	return raw
}

func TestRunnerCapturesGateFailureAndTimeout(t *testing.T) {
	bundle := testRunnerBundle(t)
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatal(err)
	}
	// Gate failure: the wrapper exits non-zero before committing, so the
	// uncommitted working-tree diff is the artifact.
	gateRun := FilterPlan(plan, []string{"G-03"}, 1, 1)[0]
	runner := &Runner{
		Bundle: bundle, OutputDir: t.TempDir(), Runtime: &fakeRuntime{mode: "gatefail"},
		Keys: &fakeKeyManager{}, Force: true, SpendPollInterval: 5 * time.Millisecond, SpendPollTimeout: 20 * time.Millisecond,
	}
	gateSummary, err := runner.Execute(context.Background(), []RunSpec{gateRun})
	if err != nil {
		t.Fatalf("Execute(): %v", err)
	}
	if gateSummary.Completed != 0 || gateSummary.Failed != 1 || gateSummary.Outcomes["gate_failed"] != 1 {
		t.Fatalf("gate summary = %+v, want 1 failed gate_failed", gateSummary)
	}
	records, err := loadRecords(runner.OutputDir)
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %v, %v", records, err)
	}
	record := records[0]
	if record.Outcome != "gate_failed" || record.GateStatus != "failed" || record.ExitCode != 1 {
		t.Fatalf("gate failure record = outcome %s gate %s exit %d", record.Outcome, record.GateStatus, record.ExitCode)
	}
	if !strings.Contains(string(readFile(t, runner.OutputDir, "runs", record.RunID, "working.patch")), "broken change") {
		t.Fatal("working.patch does not contain the uncommitted broken change")
	}
	if !strings.Contains(string(readFile(t, runner.OutputDir, "runs", record.RunID, "diff.patch")), "broken change") {
		t.Fatal("diff.patch should fall back to the uncommitted diff on gate failure")
	}
	if len(record.FakeGitHubRequests) != 0 {
		t.Fatalf("gate failure should not call GitHub: %v", record.FakeGitHubRequests)
	}

	// Timeout: a bounded context stops the run and records a timeout outcome.
	timed := testRunnerBundle(t)
	timed.Manifest.Limits.HarnessTimeout = Duration{Duration: 50 * time.Millisecond}
	timeoutRun := FilterPlan(plan, []string{"G-04"}, 1, 1)[0]
	timeoutRunner := &Runner{
		Bundle: timed, OutputDir: t.TempDir(), Runtime: &fakeRuntime{mode: "timeout"},
		Keys: &fakeKeyManager{}, Force: true, SpendPollInterval: 5 * time.Millisecond, SpendPollTimeout: 20 * time.Millisecond,
	}
	timeoutSummary, err := timeoutRunner.Execute(context.Background(), []RunSpec{timeoutRun})
	if err != nil {
		t.Fatalf("Execute(timeout): %v", err)
	}
	if timeoutSummary.Completed != 0 || timeoutSummary.Failed != 1 || timeoutSummary.Outcomes["timeout"] != 1 {
		t.Fatalf("timeout summary = %+v, want 1 failed timeout", timeoutSummary)
	}
	timeoutRecords, err := loadRecords(timeoutRunner.OutputDir)
	if err != nil || len(timeoutRecords) != 1 {
		t.Fatalf("timeout records = %v, %v", timeoutRecords, err)
	}
	if timeoutRecords[0].Outcome != "timeout" || !timeoutRecords[0].TimedOut || timeoutRecords[0].GateStatus != "unknown" {
		t.Fatalf("timeout record = %+v", timeoutRecords[0])
	}
}

func TestRunnerCountsWrapperFailedOutcomesAsFailed(t *testing.T) {
	bundle := testRunnerBundle(t)
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatal(err)
	}
	runs := FilterPlan(plan, []string{"G-01"}, 1, 0)
	if len(runs) != 3 {
		t.Fatalf("runs = %d, want 3", len(runs))
	}
	runtime := &fakeRuntime{mode: "fail"}
	keys := &fakeKeyManager{spend: 0.01}
	runner := &Runner{Bundle: bundle, OutputDir: t.TempDir(), Runtime: runtime, Keys: keys, Force: true}
	summary, err := runner.Execute(context.Background(), runs)
	if err != nil {
		t.Fatalf("Execute(): %v", err)
	}
	if summary.Completed != 0 || summary.Failed != 3 || summary.Skipped != 0 {
		t.Fatalf("summary = %+v, want 0 completed, 3 failed", summary)
	}
	if summary.Outcomes["failed"] != 3 {
		t.Fatalf("summary outcomes = %+v, want failed:3", summary.Outcomes)
	}
	if len(summary.Committed) != 0 {
		t.Fatalf("failed runs were marked committed: %v", summary.Committed)
	}
	records, err := loadRecords(runner.OutputDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 3 {
		t.Fatalf("records = %d, want 3", len(records))
	}
	for _, record := range records {
		if record.Outcome != "failed" {
			t.Fatalf("record %s outcome = %q, want failed", record.RunID, record.Outcome)
		}
	}
}

func TestRunnerPollsSpendUntilSettledWithoutInflatingDuration(t *testing.T) {
	bundle := testRunnerBundle(t)
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatal(err)
	}
	run := FilterPlan(plan, []string{"G-01"}, 1, 1)[0]
	keys := &fakeKeyManager{spendFn: func(call int) (float64, error) {
		if call == 1 {
			return 0, nil
		}
		return 0.0125, nil
	}}
	runner := &Runner{
		Bundle: bundle, OutputDir: t.TempDir(), Runtime: &fakeRuntime{mode: "fail"},
		Keys: keys, Force: true, SpendPollInterval: 100 * time.Millisecond, SpendPollTimeout: 2 * time.Second,
	}
	started := time.Now()
	summary, err := runner.Execute(context.Background(), []RunSpec{run})
	if err != nil {
		t.Fatalf("Execute(): %v", err)
	}
	elapsed := time.Since(started)
	if summary.SpentUSD != 0.0125 {
		t.Fatalf("summary spend = %v, want settled 0.0125", summary.SpentUSD)
	}
	if keys.spendCalls != 2 {
		t.Fatalf("spend calls = %d, want 2 (one zero then settled)", keys.spendCalls)
	}
	if elapsed < 90*time.Millisecond {
		t.Fatalf("spend poll returned before waiting for settlement: elapsed %s", elapsed)
	}
	records, err := loadRecords(runner.OutputDir)
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %d, %v", len(records), err)
	}
	if records[0].SpendUSD != 0.0125 || records[0].SpendError != "" {
		t.Fatalf("record spend = %v error=%q, want 0.0125", records[0].SpendUSD, records[0].SpendError)
	}
	if records[0].DurationMS >= 90 {
		t.Fatalf("record duration %dms included the spend poll wait (%s)", records[0].DurationMS, elapsed)
	}
}

func TestRunnerSpendPollReturnsHonestZeroAfterTimeout(t *testing.T) {
	bundle := testRunnerBundle(t)
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatal(err)
	}
	run := FilterPlan(plan, []string{"G-01"}, 1, 1)[0]
	keys := &fakeKeyManager{spendFn: func(_ int) (float64, error) { return 0, nil }}
	runner := &Runner{
		Bundle: bundle, OutputDir: t.TempDir(), Runtime: &fakeRuntime{mode: "fail"},
		Keys: keys, Force: true, SpendPollInterval: 10 * time.Millisecond, SpendPollTimeout: 35 * time.Millisecond,
	}
	summary, err := runner.Execute(context.Background(), []RunSpec{run})
	if err != nil {
		t.Fatalf("Execute(): %v", err)
	}
	if summary.SpentUSD != 0 {
		t.Fatalf("summary spend = %v, want 0", summary.SpentUSD)
	}
	if keys.spendCalls < 2 {
		t.Fatalf("spend calls = %d, want bounded retries", keys.spendCalls)
	}
	records, err := loadRecords(runner.OutputDir)
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %d, %v", len(records), err)
	}
	if records[0].SpendUSD != 0 || records[0].SpendError != "" {
		t.Fatalf("record spend = %v error=%q, want honest zero", records[0].SpendUSD, records[0].SpendError)
	}
}

func TestRunnerRecordsSpendReadErrorWithoutRetrying(t *testing.T) {
	bundle := testRunnerBundle(t)
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatal(err)
	}
	run := FilterPlan(plan, []string{"G-01"}, 1, 1)[0]
	keys := &fakeKeyManager{spendFn: func(_ int) (float64, error) {
		return 0, fmt.Errorf("admin API down")
	}}
	runner := &Runner{
		Bundle: bundle, OutputDir: t.TempDir(), Runtime: &fakeRuntime{mode: "fail"},
		Keys: keys, Force: true, SpendPollInterval: time.Millisecond, SpendPollTimeout: 100 * time.Millisecond,
	}
	if _, err := runner.Execute(context.Background(), []RunSpec{run}); err != nil {
		t.Fatalf("Execute(): %v", err)
	}
	if keys.spendCalls != 1 {
		t.Fatalf("spend calls = %d, want 1 (no retry on read error)", keys.spendCalls)
	}
	records, err := loadRecords(runner.OutputDir)
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %d, %v", len(records), err)
	}
	if !strings.Contains(records[0].SpendError, "admin API down") {
		t.Fatalf("record spend error = %q, want admin API down", records[0].SpendError)
	}
}

func TestRunnerPreflightFailsBeforeAnyKeyMintOrFingerprint(t *testing.T) {
	bundle := testRunnerBundle(t)
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatal(err)
	}
	runs := FilterPlan(plan, []string{"G-01"}, 1, 0)
	out := t.TempDir()
	runtime := &fakeRuntime{
		mode:     "success",
		probeErr: fmt.Errorf("output directory /tmp/golden-pilot is not visible inside the Docker runtime: marker missing"),
	}
	keys := &fakeKeyManager{spend: 0.01}
	runner := &Runner{Bundle: bundle, OutputDir: out, Runtime: runtime, Keys: keys, Force: true}
	summary, err := runner.Execute(context.Background(), runs)
	if err == nil || !strings.Contains(err.Error(), "not visible inside the Docker runtime") {
		t.Fatalf("Execute() error = %v, want path visibility failure", err)
	}
	if summary.Planned != 3 || summary.Completed != 0 || summary.Failed != 0 || summary.Skipped != 0 {
		t.Fatalf("summary = %+v, want only 3 planned", summary)
	}
	if runtime.probeCalls != 1 || runtime.probeDir != out || runtime.probeImage != bundle.Manifest.Image {
		t.Fatalf("probe calls/dir/image = %d/%q/%q, want 1/%q/%q", runtime.probeCalls, runtime.probeDir, runtime.probeImage, out, bundle.Manifest.Image)
	}
	if len(keys.minted) != 0 || keys.fingerprintCalls != 0 {
		t.Fatalf("preflight failure minted %d keys and made %d fingerprint calls, want 0/0", len(keys.minted), keys.fingerprintCalls)
	}
	if len(runtime.envs) != 0 {
		t.Fatalf("preflight failure still ran %d containers", len(runtime.envs))
	}
	if _, err := os.Stat(filepath.Join(out, "matrix.json")); !os.IsNotExist(err) {
		t.Fatalf("preflight failure wrote matrix.json: %v", err)
	}
}

func TestDockerRuntimeProbeWorkspaceDetectsSharedAndUnsharedDirectories(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "probe-args.txt")
	bin := filepath.Join(dir, "docker")
	script := `#!/bin/sh
printf '%s\n' "$@" >> "$DOCKER_ARGS_FILE"
if [ "$FAKE_DOCKER_MODE" = "shared" ]; then
  prev=""
  for arg in "$@"; do
    if [ "$prev" = "-v" ]; then
      host="${arg%%:/workspace*}"
      cat "$host/.golden-eval-preflight"
      exit 0
    fi
    prev="$arg"
  done
  exit 1
fi
if [ "$FAKE_DOCKER_MODE" = "empty" ]; then
  exit 0
fi
echo "cat: /workspace/.golden-eval-preflight: No such file or directory" >&2
exit 1
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_ARGS_FILE", argsFile)
	runtime := DockerRuntime{DockerBin: bin}

	sharedDir := filepath.Join(dir, "shared")
	t.Setenv("FAKE_DOCKER_MODE", "shared")
	if err := runtime.ProbeWorkspace(context.Background(), "img@sha256:abc", sharedDir); err != nil {
		t.Fatalf("ProbeWorkspace(shared): %v", err)
	}
	if _, err := os.Stat(filepath.Join(sharedDir, preflightMarkerName)); !os.IsNotExist(err) {
		t.Fatalf("probe left marker file behind: %v", err)
	}
	raw := string(readFile(t, argsFile))
	for _, required := range []string{
		"--pull=never", "--network=none", "--entrypoint\n/bin/cat",
		"-v\n" + sharedDir + ":/workspace:ro", "img@sha256:abc",
		"/workspace/" + preflightMarkerName,
	} {
		if !strings.Contains(raw, required) {
			t.Fatalf("probe args missing %q:\n%s", required, raw)
		}
	}

	for _, mode := range []string{"unshared", "empty"} {
		probeDir := filepath.Join(dir, mode)
		t.Setenv("FAKE_DOCKER_MODE", mode)
		err := runtime.ProbeWorkspace(context.Background(), "img@sha256:abc", probeDir)
		if err == nil {
			t.Fatalf("ProbeWorkspace(%s) succeeded, want path visibility failure", mode)
		}
		for _, want := range []string{probeDir, "not visible inside the Docker runtime", "Colima"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("ProbeWorkspace(%s) error = %q, want %q", mode, err, want)
			}
		}
		if _, statErr := os.Stat(filepath.Join(probeDir, preflightMarkerName)); !os.IsNotExist(statErr) {
			t.Fatalf("probe(%s) left marker file behind: %v", mode, statErr)
		}
	}
}

func TestRunnerStopsAtTheSweepBudgetCap(t *testing.T) {
	bundle := testRunnerBundle(t)
	bundle.Manifest.Limits.SweepBudgetUSD = 0.01
	bundle.Manifest.Limits.PerRunBudgetUSD = 0.005
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatal(err)
	}
	runs := FilterPlan(plan, []string{"G-01"}, 1, 0)
	if len(runs) != 3 {
		t.Fatalf("runs = %d, want 3", len(runs))
	}
	keys := &fakeKeyManager{spend: 0.02}
	runner := &Runner{Bundle: bundle, OutputDir: t.TempDir(), Runtime: &fakeRuntime{mode: "success"}, Keys: keys, Force: true}
	summary, err := runner.Execute(context.Background(), runs)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Completed != 1 || summary.Skipped != 2 || !summary.BudgetHit {
		t.Fatalf("summary = %+v, want one run then two skips and budget hit", summary)
	}
	if len(keys.minted) != 1 || len(keys.reaped) != 1 {
		t.Fatalf("keys minted/reaped = %d/%d, want 1/1", len(keys.minted), len(keys.reaped))
	}
}

func TestDockerRunArgsPinGitHubAndNeverPull(t *testing.T) {
	args := dockerRunArgs(ContainerSpec{
		RunID:   "golden-0123456789abcdef",
		Image:   "ghcr.io/agentarchdev/agentarch/coding-harness@sha256:bcd95b8e2b9a59bfbec9dac23a344e5b27d57de86cf148b722319cc4d461ddfe",
		WorkDir: "/tmp/golden-work",
		Env:     []string{"B=2", "A=1"},
	})
	joined := strings.Join(args, " ")
	for _, required := range []string{
		"run --rm", "--pull=never", "--name golden-golden-0123456789abcdef",
		"--add-host api.github.com:127.0.0.1",
		"--add-host github.com:127.0.0.1",
		"--add-host host.docker.internal:host-gateway",
		"-v /tmp/golden-work:/workspace:rw",
	} {
		if !strings.Contains(joined, required) {
			t.Fatalf("docker args missing %q:\n%s", required, joined)
		}
	}
	aIndex, bIndex := indexOf(args, "A=1"), indexOf(args, "B=2")
	if aIndex < 0 || bIndex < 0 || aIndex > bIndex {
		t.Fatalf("env args are not sorted: %v", args)
	}
	if args[len(args)-1] != "ghcr.io/agentarchdev/agentarch/coding-harness@sha256:bcd95b8e2b9a59bfbec9dac23a344e5b27d57de86cf148b722319cc4d461ddfe" {
		t.Fatalf("image must be the last arg, got %q", args[len(args)-1])
	}
	if strings.Contains(joined, "/opt/agentarch/charts") {
		t.Fatalf("docker args unexpectedly mounted baked charts without a mask dir: %s", joined)
	}
}

func TestDockerRunArgsMaskBakedChartsReadOnly(t *testing.T) {
	maskDir := "/Users/bolacha/dev/golden-pilot/runs/run-1/empty-charts"
	args := dockerRunArgs(ContainerSpec{
		RunID:         "golden-0123456789abcdef",
		Image:         "ghcr.io/agentarchdev/agentarch/coding-harness@sha256:bcd95b8e2b9a59bfbec9dac23a344e5b27d57de86cf148b722319cc4d461ddfe",
		WorkDir:       "/Users/bolacha/dev/golden-pilot/runs/run-1/work",
		ChartsMaskDir: maskDir,
		Env:           []string{"A=1"},
	})
	joined := strings.Join(args, " ")
	want := "-v " + maskDir + ":/opt/agentarch/charts:ro"
	if !strings.Contains(joined, want) {
		t.Fatalf("docker args missing read-only charts mask %q:\n%s", want, joined)
	}
	if index := indexOf(args, maskDir+":/opt/agentarch/charts:ro"); index < 0 {
		t.Fatalf("charts mask mount is not a single -v argument: %v", args)
	}
}

func indexOf(values []string, want string) int {
	for i, value := range values {
		if value == want {
			return i
		}
	}
	return -1
}

func TestDockerRuntimeRunsTheGuardedCommandAndCleansUpOnTimeout(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	bin := filepath.Join(dir, "docker")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$DOCKER_ARGS_FILE\"\nif [ \"$1\" = \"run\" ] && [ \"$FAKE_DOCKER_MODE\" = \"hang\" ]; then sleep 1; fi\necho fake-docker-stdout\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_ARGS_FILE", argsFile)
	t.Setenv("FAKE_DOCKER_MODE", "ok")
	runtime := DockerRuntime{DockerBin: bin}
	spec := ContainerSpec{RunID: "golden-0123456789abcdef", Image: "img@sha256:abc", WorkDir: t.TempDir(), Env: []string{"A=1"}}
	out, err := runtime.Run(context.Background(), spec)
	if err != nil {
		t.Fatalf("Run(): %v", err)
	}
	if out.ExitCode != 0 || string(out.Stdout) != "fake-docker-stdout\n" {
		t.Fatalf("output = %+v", out)
	}
	raw := readFile(t, argsFile)
	if !strings.Contains(string(raw), "--pull=never") || !strings.Contains(string(raw), "api.github.com:127.0.0.1") {
		t.Fatalf("fake docker did not receive guarded args:\n%s", raw)
	}
	// Timeout path: the context kills the CLI and the runtime force-removes the
	// named container.
	if err := os.Remove(argsFile); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_DOCKER_MODE", "hang")
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	out, err = runtime.Run(ctx, spec)
	if err != nil {
		t.Fatalf("Run(timeout): %v", err)
	}
	if !out.TimedOut {
		t.Fatal("timed-out docker run must report TimedOut")
	}
	raw = readFile(t, argsFile)
	if !strings.Contains(string(raw), "rm\n-f\ngolden-golden-0123456789abcdef") {
		t.Fatalf("timeout cleanup did not force-remove the container:\n%s", raw)
	}
}

type spendFile struct {
	TotalUSD               float64           `json:"total_usd"`
	CapUSD                 float64           `json:"cap_usd"`
	BudgetHit              bool              `json:"budget_hit"`
	ModelDrift             bool              `json:"model_drift"`
	Runs                   []spendRow        `json:"runs"`
	ModelFingerprintBefore *ModelFingerprint `json:"model_fingerprint_before"`
	ModelFingerprintAfter  *ModelFingerprint `json:"model_fingerprint_after"`
}

func readSpendFile(t *testing.T, outputDir string) spendFile {
	t.Helper()
	var file spendFile
	if err := json.Unmarshal(readFile(t, outputDir, "spend.json"), &file); err != nil {
		t.Fatalf("parse spend.json: %v", err)
	}
	return file
}

func TestRunnerResumeCountsSpendRowsAndEnforcesTheCap(t *testing.T) {
	bundle := testRunnerBundle(t)
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatal(err)
	}
	runs := FilterPlan(plan, []string{"G-01"}, 1, 0)
	if len(runs) != 3 {
		t.Fatalf("runs = %d, want 3", len(runs))
	}
	out := t.TempDir()
	firstKeys := &fakeKeyManager{spend: 0.0125}
	firstRunner := &Runner{Bundle: bundle, OutputDir: out, Runtime: &fakeRuntime{mode: "success"}, Keys: firstKeys, Force: false}
	first, err := firstRunner.Execute(context.Background(), runs[:1])
	if err != nil {
		t.Fatal(err)
	}
	if first.Completed != 1 || first.SpentUSD < 0.0124 || first.SpentUSD > 0.0126 {
		t.Fatalf("first summary = %+v", first)
	}
	secondKeys := &fakeKeyManager{spend: 0.0125}
	secondRunner := &Runner{Bundle: bundle, OutputDir: out, Runtime: &fakeRuntime{mode: "success"}, Keys: secondKeys, Force: false}
	second, err := secondRunner.Execute(context.Background(), runs)
	if err != nil {
		t.Fatal(err)
	}
	if second.Completed != 2 || second.Skipped != 1 || len(secondKeys.minted) != 2 {
		t.Fatalf("resumed summary = %+v, minted %d", second, len(secondKeys.minted))
	}
	if second.SpentUSD < 0.0374 || second.SpentUSD > 0.0376 {
		t.Fatalf("resumed spend = %v, want 0.0375", second.SpentUSD)
	}
	spend := readSpendFile(t, out)
	if len(spend.Runs) != 3 {
		t.Fatalf("spend rows = %d, want 3 retained rows: %+v", len(spend.Runs), spend.Runs)
	}
	if spend.TotalUSD < 0.0374 || spend.TotalUSD > 0.0376 {
		t.Fatalf("spend.json total = %v, want 0.0375", spend.TotalUSD)
	}
	sawFirst := false
	for _, row := range spend.Runs {
		if row.RunID == runs[0].RunID {
			sawFirst = true
		}
	}
	if !sawFirst {
		t.Fatalf("resumed spend.json dropped prior run %s: %+v", runs[0].RunID, spend.Runs)
	}

	// Resuming a directory whose existing spend already exceeds the cap must
	// start no new key and must abort the remaining pending runs.
	capped := testRunnerBundle(t)
	capped.Manifest.Limits.SweepBudgetUSD = 0.01
	capped.Manifest.Limits.PerRunBudgetUSD = 0.005
	cappedOut := t.TempDir()
	overKeys := &fakeKeyManager{spend: 0.02}
	overRunner := &Runner{Bundle: capped, OutputDir: cappedOut, Runtime: &fakeRuntime{mode: "success"}, Keys: overKeys, Force: false}
	if _, err := overRunner.Execute(context.Background(), runs[:1]); err != nil {
		t.Fatal(err)
	}
	pendingKeys := &fakeKeyManager{spend: 0.004}
	pendingRunner := &Runner{Bundle: capped, OutputDir: cappedOut, Runtime: &fakeRuntime{mode: "success"}, Keys: pendingKeys, Force: false}
	resumed, err := pendingRunner.Execute(context.Background(), runs)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Completed != 0 || resumed.Skipped != 3 || !resumed.BudgetHit {
		t.Fatalf("over-cap resume summary = %+v, want 0 completed, 3 skipped, budget hit", resumed)
	}
	if len(pendingKeys.minted) != 0 {
		t.Fatalf("over-cap resume minted %d keys, want 0", len(pendingKeys.minted))
	}
	cappedSpend := readSpendFile(t, cappedOut)
	if cappedSpend.TotalUSD < 0.0199 || len(cappedSpend.Runs) != 1 {
		t.Fatalf("over-cap spend.json = %+v, want prior row and $0.02 total", cappedSpend)
	}
}

func TestRunnerReservesPerRunCapAcrossConcurrentLanes(t *testing.T) {
	bundle := testRunnerBundle(t)
	bundle.Manifest.Runtime.Concurrency = 2
	bundle.Manifest.Limits.SweepBudgetUSD = 0.01
	bundle.Manifest.Limits.PerRunBudgetUSD = 0.005
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatal(err)
	}
	runs := FilterPlan(plan, []string{"G-01"}, 1, 0)
	if len(runs) != 3 {
		t.Fatalf("runs = %d, want 3", len(runs))
	}
	keys := &fakeKeyManager{spend: 0.005}
	runtime := &fakeRuntime{mode: "success", delay: 150 * time.Millisecond}
	runner := &Runner{Bundle: bundle, OutputDir: t.TempDir(), Runtime: runtime, Keys: keys, Force: false}
	summary, err := runner.Execute(context.Background(), runs)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Completed != 2 || summary.Skipped != 1 || !summary.BudgetHit {
		t.Fatalf("concurrent summary = %+v, want 2 completed, 1 skipped, budget hit", summary)
	}
	if len(keys.minted) != 2 {
		t.Fatalf("concurrent keys minted = %d, want 2", len(keys.minted))
	}
	if summary.SpentUSD < 0.0099 || summary.SpentUSD > 0.0101 {
		t.Fatalf("concurrent spend = %v, want 0.01 (not above cap)", summary.SpentUSD)
	}
	spend := readSpendFile(t, runner.OutputDir)
	if spend.TotalUSD < 0.0099 || spend.TotalUSD > 0.0101 || len(spend.Runs) != 2 {
		t.Fatalf("concurrent spend.json = %+v", spend)
	}
}

func TestRunnerRecordsPromptEstimateAndAbortsOnModelDrift(t *testing.T) {
	bundle := testRunnerBundle(t)
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatal(err)
	}
	runs := FilterPlan(plan, []string{"G-07"}, 1, 0)
	before := ModelFingerprint{ConfigDigest: "aaaaaaaa", ResolvedModel: "deepseek/deepseek-flash", DeploymentID: "dep-1"}
	after := ModelFingerprint{ConfigDigest: "bbbbbbbb", ResolvedModel: "deepseek/deepseek-chat", DeploymentID: "dep-2"}
	stableKeys := &fakeKeyManager{spend: 0.01, fingerprintFn: func(_ int) (ModelFingerprint, error) { return before, nil }}
	stableRunner := &Runner{Bundle: bundle, OutputDir: t.TempDir(), Runtime: &fakeRuntime{mode: "success"}, Keys: stableKeys, Force: false}
	stable, err := stableRunner.Execute(context.Background(), runs)
	if err != nil {
		t.Fatalf("stable Execute(): %v", err)
	}
	if stable.ModelDrift || stable.FingerprintBefore == nil || stable.FingerprintAfter == nil || !stable.FingerprintBefore.Equal(*stable.FingerprintAfter) {
		t.Fatalf("stable fingerprints = %+v", stable)
	}
	if stableKeys.fingerprintCalls != 2 {
		t.Fatalf("fingerprint calls = %d, want before and after", stableKeys.fingerprintCalls)
	}
	stableSpend := readSpendFile(t, stableRunner.OutputDir)
	if stableSpend.ModelDrift || stableSpend.ModelFingerprintBefore == nil || stableSpend.ModelFingerprintAfter == nil || stableSpend.ModelFingerprintBefore.ConfigDigest != "aaaaaaaa" {
		t.Fatalf("stable spend fingerprint = %+v", stableSpend)
	}
	records, err := loadRecords(stableRunner.OutputDir)
	if err != nil || len(records) != 3 {
		t.Fatalf("stable records = %d, %v", len(records), err)
	}
	for _, record := range records {
		if record.PromptTokenEstimate <= 0 {
			t.Fatalf("record %s prompt token estimate = %d", record.RunID, record.PromptTokenEstimate)
		}
	}

	driftKeys := &fakeKeyManager{spend: 0.01, fingerprintFn: func(call int) (ModelFingerprint, error) {
		if call == 1 {
			return before, nil
		}
		return after, nil
	}}
	driftRunner := &Runner{Bundle: bundle, OutputDir: t.TempDir(), Runtime: &fakeRuntime{mode: "success"}, Keys: driftKeys, Force: false}
	driftSummary, err := driftRunner.Execute(context.Background(), runs)
	if err == nil || !strings.Contains(err.Error(), "drifted") {
		t.Fatalf("drift error = %v, want model drift abort", err)
	}
	if !driftSummary.ModelDrift || driftSummary.FingerprintAfter == nil || driftSummary.FingerprintAfter.ConfigDigest != "bbbbbbbb" {
		t.Fatalf("drift summary = %+v", driftSummary)
	}
	driftSpend := readSpendFile(t, driftRunner.OutputDir)
	if !driftSpend.ModelDrift || driftSpend.ModelFingerprintAfter == nil || driftSpend.ModelFingerprintAfter.ResolvedModel != "deepseek/deepseek-chat" {
		t.Fatalf("drift spend = %+v", driftSpend)
	}

	beforeErrKeys := &fakeKeyManager{fingerprintFn: func(_ int) (ModelFingerprint, error) {
		return ModelFingerprint{}, fmt.Errorf("admin API down")
	}}
	beforeErrRunner := &Runner{Bundle: bundle, OutputDir: t.TempDir(), Runtime: &fakeRuntime{mode: "success"}, Keys: beforeErrKeys, Force: false}
	if _, err := beforeErrRunner.Execute(context.Background(), runs); err == nil || !strings.Contains(err.Error(), "before sweep") {
		t.Fatalf("before-fingerprint error = %v, want before sweep failure", err)
	}
	if len(beforeErrKeys.minted) != 0 {
		t.Fatalf("before-fingerprint failure minted %d keys, want 0", len(beforeErrKeys.minted))
	}
}
