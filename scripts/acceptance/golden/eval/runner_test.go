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
	mu     sync.Mutex
	next   int
	minted []string
	reaped []string
	spend  float64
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
	return key, nil
}

func (f *fakeKeyManager) Spend(_ context.Context, key string) (float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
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
	mode string
	mu   sync.Mutex
	envs map[string]map[string]string
	errs []string
}

func (f *fakeRuntime) AdvertiseHost() string { return "127.0.0.1" }

func (f *fakeRuntime) Run(ctx context.Context, spec ContainerSpec) (RunOutput, error) {
	env := envMap(spec.Env)
	f.mu.Lock()
	if f.envs == nil {
		f.envs = make(map[string]map[string]string)
	}
	f.envs[spec.RunID] = env
	f.mu.Unlock()
	if err := os.WriteFile(filepath.Join(spec.WorkDir, "task.md"), []byte(env["AGENTARCH_CARD_TITLE"]+"\n"+env["AGENTARCH_TASK"]+"\n"+env["AGENTARCH_LESSONS"]), 0o600); err != nil {
		return RunOutput{}, err
	}
	if f.mode == "timeout" {
		<-ctx.Done()
		return RunOutput{TimedOut: true, ExitCode: -1}, nil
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
	// Compared with the same card, the only differing inputs between arms are
	// the run id, the per-run key, and the lessons env.
	offEnv := runtime.envs[byArm["off"].RunID]
	onEnv := runtime.envs[byArm["on"].RunID]
	negEnv := runtime.envs[byArm["negative"].RunID]
	if onEnv["AGENTARCH_LESSONS"] == "" || offEnv["AGENTARCH_LESSONS"] != "" || negEnv["AGENTARCH_LESSONS"] == "" {
		t.Fatalf("lessons env wrong: off=%q on-len=%d neg-len=%d", offEnv["AGENTARCH_LESSONS"], len(onEnv["AGENTARCH_LESSONS"]), len(negEnv["AGENTARCH_LESSONS"]))
	}
	if err := compareEnvs(offEnv, onEnv, "AGENTARCH_RUN_ID", "OPENAI_API_KEY", "AGENTARCH_LESSONS", "AGENTARCH_GITHUB_API"); err != nil {
		t.Fatalf("off/on env differ outside run id, key, lessons and the per-run local GitHub port: %v", err)
	}
	if err := compareEnvs(offEnv, negEnv, "AGENTARCH_RUN_ID", "OPENAI_API_KEY", "AGENTARCH_LESSONS", "AGENTARCH_GITHUB_API"); err != nil {
		t.Fatalf("off/negative env differ outside run id, key, lessons and the per-run local GitHub port: %v", err)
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
	runner := &Runner{Bundle: bundle, OutputDir: t.TempDir(), Runtime: &fakeRuntime{mode: "gatefail"}, Keys: &fakeKeyManager{}, Force: true}
	if _, err := runner.Execute(context.Background(), []RunSpec{gateRun}); err != nil {
		t.Fatalf("Execute(): %v", err)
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
	timeoutRunner := &Runner{Bundle: timed, OutputDir: t.TempDir(), Runtime: &fakeRuntime{mode: "timeout"}, Keys: &fakeKeyManager{}, Force: true}
	if _, err := timeoutRunner.Execute(context.Background(), []RunSpec{timeoutRun}); err != nil {
		t.Fatalf("Execute(timeout): %v", err)
	}
	timeoutRecords, err := loadRecords(timeoutRunner.OutputDir)
	if err != nil || len(timeoutRecords) != 1 {
		t.Fatalf("timeout records = %v, %v", timeoutRecords, err)
	}
	if timeoutRecords[0].Outcome != "timeout" || !timeoutRecords[0].TimedOut || timeoutRecords[0].GateStatus != "unknown" {
		t.Fatalf("timeout record = %+v", timeoutRecords[0])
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
		RunID:   "golden-G-01-off-r01",
		Image:   "ghcr.io/agentarchdev/agentarch/coding-harness@sha256:bcd95b8e2b9a59bfbec9dac23a344e5b27d57de86cf148b722319cc4d461ddfe",
		WorkDir: "/tmp/golden-work",
		Env:     []string{"B=2", "A=1"},
	})
	joined := strings.Join(args, " ")
	for _, required := range []string{
		"run --rm", "--pull=never", "--name golden-golden-G-01-off-r01",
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
	spec := ContainerSpec{RunID: "golden-G-01-off-r01", Image: "img@sha256:abc", WorkDir: t.TempDir(), Env: []string{"A=1"}}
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
	if !strings.Contains(string(raw), "rm\n-f\ngolden-golden-G-01-off-r01") {
		t.Fatalf("timeout cleanup did not force-remove the container:\n%s", raw)
	}
}
