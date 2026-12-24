package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/agentarchdev/agentarch/internal/claims"
	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/metrics"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/sandbox"
)

const testRunID = "11111111-1111-4111-8111-111111111111"

type fakeRuntime struct {
	mu             sync.Mutex
	states         []sandbox.RunState
	statusCalls    int
	creates        []sandbox.RunRequest
	refreshedToken []string
	createErr      error
	statusErr      error
	// statusErrAfter fails Status once this many successful calls have
	// happened. Zero fails every call when statusErr is set.
	statusErrAfter int
	cancels        int
}

func (f *fakeRuntime) Create(_ context.Context, req sandbox.RunRequest) (sandbox.RunRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return sandbox.RunRef{}, f.createErr
	}
	f.creates = append(f.creates, req)
	return sandbox.RunRef{Namespace: req.Namespace, Name: "run-" + req.RunID}, nil
}

func (f *fakeRuntime) Status(context.Context, sandbox.RunRef) (sandbox.RunState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusErr != nil &&
		(f.statusErrAfter == 0 || f.statusCalls >= f.statusErrAfter) {
		return "", f.statusErr
	}
	if len(f.states) == 0 {
		return sandbox.RunRunning, nil
	}
	index := f.statusCalls
	f.statusCalls++
	if index >= len(f.states) {
		index = len(f.states) - 1
	}
	return f.states[index], nil
}

func (f *fakeRuntime) Cancel(context.Context, sandbox.RunRef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels++
	return nil
}

func (f *fakeRuntime) Delete(context.Context, sandbox.RunRef) error { return nil }

func (f *fakeRuntime) RefreshGitToken(_ context.Context, _ sandbox.RunRef, token string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshedToken = append(f.refreshedToken, token)
	return nil
}

func (f *fakeRuntime) createRequests() []sandbox.RunRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sandbox.RunRequest(nil), f.creates...)
}

type fakeKeys struct {
	mu        sync.Mutex
	info      litellm.KeyInfo
	infoErr   error
	deleted   []string
	deleteErr error
	infos     int
}

func (f *fakeKeys) Generate(context.Context, litellm.GenerateRequest) (litellm.Generated, error) {
	return litellm.Generated{Key: "sk-generated"}, nil
}

func (f *fakeKeys) Info(context.Context, string) (litellm.KeyInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.infos++
	return f.info, f.infoErr
}

// Spend is not used by these paths: only a leader turn prices a request.
func (f *fakeKeys) Spend(context.Context, litellm.SpendRequest) (litellm.SpendRecord, error) {
	return litellm.SpendRecord{}, litellm.ErrNotImplemented
}

func (f *fakeKeys) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = append(f.deleted, key)
	return nil
}

func (f *fakeKeys) deletedKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

type fakeClaims struct {
	mu     sync.Mutex
	signed []claims.Claims
}

func (f *fakeClaims) Sign(c claims.Claims) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signed = append(f.signed, c)
	return fmt.Sprintf("jwt-test-%d", len(f.signed)), nil
}

func (f *fakeClaims) requests() []claims.Claims {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]claims.Claims(nil), f.signed...)
}

// fakeLogs lives in card_test.go; this test only seeds its chunks.

type testEnv struct {
	runtime    *fakeRuntime
	keys       *fakeKeys
	store      *runs.MemoryStore
	claims     *fakeClaims
	activities *Activities
	metrics    *metrics.Metrics
}

func newTestEnv(t *testing.T, states ...sandbox.RunState) *testEnv {
	t.Helper()

	store := runs.NewMemoryStore()
	now := time.Now().UTC()
	_, err := store.Create(
		context.Background(),
		runs.Run{
			ID:          testRunID,
			WorkspaceID: "ws-1",
			ProjectID:   "proj-1",
			SpecID:      "spec-1",
			Agent:       "coder",
			Model:       "deepseek-chat",
			Status:      runs.StatusPending,
			KeyAlias:    "run-" + testRunID,
			PodName:     "run-" + testRunID,
			BudgetUSD:   1.5,
			CreatedAt:   now,
			UpdatedAt:   now,
		},
		"idem-test",
		"hash-test",
		func(context.Context) (string, error) { return "sk-test", nil },
	)
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}

	env := &testEnv{
		runtime: &fakeRuntime{states: states},
		keys:    &fakeKeys{},
		store:   store,
		claims:  &fakeClaims{},
		metrics: metrics.New(),
	}
	env.activities = &Activities{
		Runtime:      env.runtime,
		Keys:         env.keys,
		Store:        env.store,
		Claims:       env.claims,
		Namespace:    "control-plane",
		PollInterval: time.Millisecond,
		Metrics:      env.metrics,
	}
	return env
}

func testInput() Input {
	return Input{
		RunID:       testRunID,
		WorkspaceID: "ws-1",
		ProjectID:   "proj-1",
		SpecID:      "spec-1",
		Agent:       "coder",
		Model:       "deepseek-chat",
		KeyAlias:    "run-" + testRunID,
		PodName:     "run-" + testRunID,
		BudgetUSD:   1.5,
		CreatedAt:   time.Now().UTC(),
		Namespace:   "control-plane",
		Timeout:     time.Minute,
	}
}

func (e *testEnv) execute(t *testing.T, setup func(*testsuite.TestWorkflowEnvironment)) (runs.View, error) {
	t.Helper()
	return e.executeInput(t, testInput(), setup)
}

func TestInputPinsResolvedAgent(t *testing.T) {
	definition := runs.AgentConfig{
		Name:         "coder",
		Runtime:      "stub-shell",
		Image:        "busybox:1.36",
		Model:        "deepseek-chat",
		Skills:       []string{"go-testing"},
		Instructions: "Reply with exactly: agentarch-run-ok",
		Env:          []runs.EnvVar{{Name: "AGENTARCH_RUNNER", Value: "stub-shell"}},
	}
	in := InputFromRequest(runs.StartRequest{
		Run: runs.Run{
			ID: testRunID, WorkspaceID: "ws-1", ProjectID: "proj-1", SpecID: "spec-1",
			Agent: "coder", Model: "deepseek-chat", ConfigVersion: "abc123",
			ModelSource: "agent", Definition: definition,
			Stage: "In Progress", Role: "writer", ClaimID: "claim-1", Parent: "run-parent",
			Attempt: 2, ApprovedBy: "octocat",
		},
		Namespace: "control-plane",
		Timeout:   time.Minute,
	})

	if in.ConfigVersion != "abc123" || in.ModelSource != "agent" {
		t.Fatalf("input version/source = %q/%q, want abc123/agent", in.ConfigVersion, in.ModelSource)
	}
	if in.Stage != "In Progress" || in.Role != "writer" || in.ClaimID != "claim-1" || in.Parent != "run-parent" {
		t.Fatalf("input provenance = %q/%q/%q/%q, want the card's stage and claim",
			in.Stage, in.Role, in.ClaimID, in.Parent)
	}
	// The attempt and the approval are what a card's run is judged by, and the
	// view is where a reader sees them: a run that reports neither is a run
	// nobody can tell a rework of the first from.
	if in.Attempt != 2 || in.ApprovedBy != "octocat" {
		t.Fatalf("input attempt/approver = %d/%q, want 2/octocat", in.Attempt, in.ApprovedBy)
	}
	if in.Definition.Name != definition.Name || in.Definition.Image != definition.Image ||
		in.Definition.Instructions != definition.Instructions ||
		len(in.Definition.Skills) != 1 || len(in.Definition.Env) != 1 {
		t.Fatalf("input definition = %+v, want the resolved agent carried whole", in.Definition)
	}
	view := in.run()
	if view.ConfigVersion != "abc123" || view.ModelSource != "agent" ||
		view.Definition.Name != "coder" || view.Definition.Instructions != definition.Instructions {
		t.Fatalf("workflow state = %+v, want the pinned definition and version", view)
	}
	if view.Attempt != 2 || view.ApprovedBy != "octocat" {
		t.Fatalf("workflow state attempt/approver = %d/%q, want 2/octocat; the view is "+
			"what GET /v1/runs/{id} answers with", view.Attempt, view.ApprovedBy)
	}
}

func TestCreateRunCarriesResolvedDefinition(t *testing.T) {
	env := newTestEnv(t)
	in := testInput()
	in.ConfigVersion = "abc123"
	in.Definition = runs.AgentConfig{
		Name: "coder", Runtime: "stub-shell", Image: "ghcr.io/example/runner:1",
		Model: "deepseek-chat", Skills: []string{"go-testing"},
		Instructions: "Reply with exactly: agentarch-run-ok",
		Env: []runs.EnvVar{
			{Name: "AGENTARCH_RUNNER", Value: "stub-shell"},
			{Name: "BUNDLE_SECRET", SecretName: "bundle-secret", SecretKey: "token"},
		},
	}

	if _, err := env.activities.CreateRun(context.Background(), in); err != nil {
		t.Fatalf("CreateRun() unexpected error: %v", err)
	}
	requests := env.runtime.createRequests()
	if len(requests) != 1 {
		t.Fatalf("create requests = %d, want 1", len(requests))
	}
	req := requests[0]
	if req.Image != in.Definition.Image || req.Instructions != in.Definition.Instructions ||
		req.ConfigVersion != in.ConfigVersion || req.Runtime != in.Definition.Runtime {
		t.Fatalf("RunRequest = %+v, want the resolved definition carried", req)
	}
	if len(req.Skills) != 1 || req.Skills[0] != "go-testing" {
		t.Fatalf("RunRequest.Skills = %v, want the agent's selection", req.Skills)
	}
	if len(req.Env) != 2 || req.Env[0].Name != "AGENTARCH_RUNNER" ||
		req.Env[1].SecretName != "bundle-secret" || req.Env[1].SecretKey != "token" {
		t.Fatalf("RunRequest.Env = %+v, want the bundle environment converted", req.Env)
	}
}

// TestCreateRunLifetimeCoversStartup pins the activity's arithmetic: the
// Sandbox's shutdownTime and the claims' expiry both get the startup budget
// on top of the execution window. A fake runtime with no shutdown check would
// let the workflow tests pass while a real pod was deleted mid-start.
func TestCreateRunLifetimeCoversStartup(t *testing.T) {
	env := newTestEnv(t)
	in := testInput()
	in.StartupTimeout = 10 * time.Minute
	in.Timeout = 2 * time.Minute

	if _, err := env.activities.CreateRun(context.Background(), in); err != nil {
		t.Fatalf("CreateRun() unexpected error: %v", err)
	}

	requests := env.runtime.createRequests()
	if len(requests) != 1 {
		t.Fatalf("create requests = %d, want 1", len(requests))
	}
	want := 15 * time.Minute
	if requests[0].Timeout != want {
		t.Fatalf("RunRequest.Timeout = %v, want %v (startup 10m + execution 2m + margin 3m)",
			requests[0].Timeout, want)
	}

	signed := env.claims.requests()
	if len(signed) != 1 {
		t.Fatalf("signed claims = %d, want 1", len(signed))
	}
	if lifetime := signed[0].ExpiresAt.Sub(signed[0].IssuedAt); lifetime < want {
		t.Fatalf("claims lifetime = %v, want at least %v", lifetime, want)
	}
}

// TestLifetimeMarginCoversCreateActivity guards the two numbers against drift:
// the margin must at least absorb the create activity's own bound plus the
// scheduling gap before the readiness clock starts.
func TestLifetimeMarginCoversCreateActivity(t *testing.T) {
	if runs.LifetimeMargin < CreateRunTimeout+time.Minute {
		t.Fatalf("runs.LifetimeMargin = %v, want at least CreateRunTimeout (%v) + 1m",
			runs.LifetimeMargin, CreateRunTimeout)
	}
}

func (e *testEnv) executeInput(t *testing.T, in Input, setup func(*testsuite.TestWorkflowEnvironment)) (runs.View, error) {
	t.Helper()

	var suite testsuite.WorkflowTestSuite
	suite.SetMetricsHandler(NewMetricsHandler(e.metrics))
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(RunWorkflow)
	env.RegisterActivity(e.activities)
	if setup != nil {
		setup(env)
	}
	env.ExecuteWorkflow(RunWorkflow, in)

	workflowErr := env.GetWorkflowError()
	var view runs.View
	resultErr := env.GetWorkflowResult(&view)
	if resultErr != nil {
		return runs.View{}, errors.Join(workflowErr, resultErr)
	}
	return view, workflowErr
}

func assertHistory(t *testing.T, got []runs.Status, want ...runs.Status) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("status history = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("status history = %v, want %v", got, want)
		}
	}
}

func assertOneRevoke(t *testing.T, env *testEnv) {
	t.Helper()
	deleted := env.keys.deletedKeys()
	if len(deleted) != 1 {
		t.Fatalf("key delete calls = %d, want exactly 1", len(deleted))
	}
	if deleted[0] != "sk-test" {
		t.Fatalf("deleted key = %q, want the minted key", deleted[0])
	}
}

func TestRunWorkflowSucceeds(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunRunning, sandbox.RunSucceeded)

	view, err := env.execute(t, nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded", view.Run.Status)
	}
	assertHistory(t, view.StatusHistory,
		runs.StatusPending, runs.StatusRunning, runs.StatusSucceeded)
	assertOneRevoke(t, env)
	t.Logf("status history: %v; key delete calls: %d", view.StatusHistory, len(env.keys.deletedKeys()))

	creates := env.runtime.createRequests()
	if len(creates) != 1 {
		t.Fatalf("runtime Create calls = %d, want 1", len(creates))
	}
	if creates[0].Key != "sk-test" {
		t.Fatalf("runtime key = %q, want the stored key", creates[0].Key)
	}
	if creates[0].Claims == "" {
		t.Fatal("runtime claims = empty, want a signed token")
	}
	if creates[0].SecretName != "run-"+testRunID {
		t.Fatalf("secret name = %q, want run-%s", creates[0].SecretName, testRunID)
	}
	if got := env.claims.requests(); len(got) != 1 {
		t.Fatalf("claims Sign calls = %d, want 1", len(got))
	}
	if env.runtime.statusCalls < 4 {
		t.Fatalf("status polls = %d, want at least 4", env.runtime.statusCalls)
	}
}

func TestRunWorkflowRecordsTerminalMetricsOnce(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)

	if _, err := env.execute(t, nil); err != nil {
		t.Fatalf("workflow error = %v", err)
	}

	// The terminal counter and the duration distribution are recorded from
	// workflow code, not from a retried activity, so one run is one
	// observation. A second observation per run would break this.
	want := `
# HELP agentarch_run_terminal_total Runs that reached a terminal status.
# TYPE agentarch_run_terminal_total counter
agentarch_run_terminal_total{status="succeeded"} 1
`
	if err := testutil.GatherAndCompare(env.metrics.Gatherer(), strings.NewReader(want),
		"agentarch_run_terminal_total"); err != nil {
		t.Fatal(err)
	}
	if got := histogramSamples(t, env.metrics, "agentarch_run_duration_seconds"); got != 1 {
		t.Fatalf("run duration observations = %d, want 1", got)
	}
}

// histogramSamples returns the sample count of the single family, which has
// one series in these tests.
func histogramSamples(t *testing.T, m *metrics.Metrics, name string) uint64 {
	t.Helper()
	families, err := m.Gatherer().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		var total uint64
		for _, metric := range family.GetMetric() {
			total += metric.GetHistogram().GetSampleCount()
		}
		return total
	}
	t.Fatalf("metric family %q not found", name)
	return 0
}

func TestRunWorkflowStartupBudgetExpires(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending)
	in := testInput()
	// The readiness budget is tiny so the test does not wait; the run's own
	// timeout is deliberately longer so the startup wait cannot be mistaken
	// for the execution budget.
	in.StartupTimeout = 50 * time.Millisecond
	in.Timeout = time.Second

	view, err := env.executeInput(t, in, nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	if view.Run.Error == nil {
		t.Fatal("run error is nil, want the startup budget outcome")
	}
	if !strings.Contains(*view.Run.Error, "did not become ready") {
		t.Fatalf("run error = %q, want it to say the sandbox did not become ready", *view.Run.Error)
	}
	if !strings.Contains(*view.Run.Error, in.StartupTimeout.String()) {
		t.Fatalf("run error = %q, want it to name the %s startup budget", *view.Run.Error, in.StartupTimeout)
	}
	if strings.Contains(*view.Run.Error, "could not observe") {
		t.Fatalf("run error = %q, want the startup outcome, not could not observe", *view.Run.Error)
	}
	assertHistory(t, view.StatusHistory, runs.StatusPending, runs.StatusFailed)
	assertOneRevoke(t, env)
}

// An unpullable image is diagnosed by the adapter and is not retried: the run
// fails with the reason instead of spending the readiness budget on a pull
// that cannot succeed.
func TestRunWorkflowUnpullableImageFailsFast(t *testing.T) {
	image := "ghcr.io/acme/runner@sha256:" + strings.Repeat("a", 64)
	env := newTestEnv(t, sandbox.RunPending)
	env.runtime.statusErr = &sandbox.ImagePullError{Image: image, Reason: "ErrImagePull"}
	in := testInput()
	// A long budget proves the failure did not wait for it.
	in.StartupTimeout = time.Hour
	in.Timeout = time.Second

	started := time.Now()
	view, err := env.executeInput(t, in, nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	if view.Run.Error == nil || *view.Run.Error != "run pod cannot pull image "+image+": ErrImagePull" {
		t.Fatalf("run error = %v, want the pull reason", view.Run.Error)
	}
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Fatalf("failure took %s, want it to fail fast rather than retry", elapsed)
	}
	assertHistory(t, view.StatusHistory, runs.StatusPending, runs.StatusFailed)
	assertOneRevoke(t, env)
}

func TestRunWorkflowLateReadyInsideStartupBudget(t *testing.T) {
	states := make([]sandbox.RunState, 0, 102)
	for range 100 {
		states = append(states, sandbox.RunPending)
	}
	states = append(states, sandbox.RunRunning, sandbox.RunSucceeded)
	env := newTestEnv(t, states...)

	in := testInput()
	// Ready arrives after the run's execution timeout would have expired, but
	// inside the startup budget: execution counts from Ready, so the run must
	// still reach running and then succeed.
	in.Timeout = 20 * time.Millisecond
	in.StartupTimeout = 2 * time.Second

	view, err := env.executeInput(t, in, nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded after a late Ready", view.Run.Status)
	}
	assertHistory(t, view.StatusHistory,
		runs.StatusPending, runs.StatusRunning, runs.StatusSucceeded)
	assertOneRevoke(t, env)
}

func TestRunWorkflowAgentFailure(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunRunning, sandbox.RunFailed)

	view, err := env.execute(t, nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	if view.Run.Error == nil {
		t.Fatal("run error = nil, want a failure message")
	}
	assertHistory(t, view.StatusHistory,
		runs.StatusPending, runs.StatusRunning, runs.StatusFailed)
	assertOneRevoke(t, env)
	t.Logf("status history: %v; key delete calls: %d", view.StatusHistory, len(env.keys.deletedKeys()))
}

func TestRunWorkflowNamedFailureOutcomeBecomesRunErrorAndCardComment(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunFailed)
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: strings.Join([]string{
		"agentarch-run: markers-begin outcome-test",
		"agentarch-run: outcome failed stage gate reason gate failed: make verify: exit status 2",
		"agentarch-run: markers-end outcome-test",
	}, "\n")}}
	fake := withHandoff(env, nil)

	view, err := env.executeWith(t, testInputWithRef(), nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	if view.Run.Error == nil || *view.Run.Error != "run failed at stage gate: gate failed: make verify: exit status 2" {
		t.Fatalf("run error = %v, want the staged gate failure", view.Run.Error)
	}
	calls := fake.requests()
	if len(calls) != 1 || calls[0].Outcome == nil ||
		calls[0].Outcome.Stage != "gate" ||
		calls[0].Outcome.Reason != "gate failed: make verify: exit status 2" {
		t.Fatalf("handoff calls = %+v, want the parsed outcome", calls)
	}
	body := handoff.Body(calls[0])
	if !strings.Contains(body, "- Outcome: **failed** at stage `gate`: gate failed: make verify: exit status 2") {
		t.Fatalf("card comment = %q, want the outcome line", body)
	}
}

func TestRunWorkflowBudgetExhausted(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunRunning, sandbox.RunFailed)
	env.keys.info = litellm.KeyInfo{Spend: 1.5, MaxBudget: 1.5}

	view, err := env.execute(t, nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusBudgetExhausted {
		t.Fatalf("status = %q, want budget_exhausted", view.Run.Status)
	}
	if view.Run.Error == nil || !strings.Contains(*view.Run.Error, "budget") {
		t.Fatalf("run error = %v, want a budget message", view.Run.Error)
	}
	assertHistory(t, view.StatusHistory,
		runs.StatusPending, runs.StatusRunning, runs.StatusBudgetExhausted)
	assertOneRevoke(t, env)
	t.Logf("status history: %v; key delete calls: %d", view.StatusHistory, len(env.keys.deletedKeys()))
}

func TestRunWorkflowCanceled(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning)

	view, err := env.execute(t, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			env.CancelWorkflow()
		}, 20*time.Millisecond)
	})
	if err != nil && !temporal.IsCanceledError(err) {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusCanceled {
		t.Fatalf("status = %q, want canceled", view.Run.Status)
	}
	assertHistory(t, view.StatusHistory,
		runs.StatusPending, runs.StatusRunning, runs.StatusCanceled)
	assertOneRevoke(t, env)
	t.Logf("status history: %v; key delete calls: %d", view.StatusHistory, len(env.keys.deletedKeys()))
	if env.runtime.cancels != 1 {
		t.Fatalf("runtime Cancel calls = %d, want 1", env.runtime.cancels)
	}
}

// A canceled workflow never reaches the normal artifact read. The deferred
// cleanup reads the pod log with a disconnected context, so the canceled run
// still reports the trace id the runner printed.
func TestRunWorkflowCanceledKeepsTheTraceID(t *testing.T) {
	const traceID = "84c39bb4ffacf07f02b28417ae91da2b"
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning)
	env.activities.Logs = &fakeLogs{
		head: handoff.LogChunk{Text: "agentarch-run: trace " + traceID + " span 0123456789abcdef\n"},
	}

	view, err := env.execute(t, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			env.CancelWorkflow()
		}, 20*time.Millisecond)
	})
	if err != nil && !temporal.IsCanceledError(err) {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusCanceled {
		t.Fatalf("status = %q, want canceled", view.Run.Status)
	}
	if view.Run.TraceID != traceID {
		t.Fatalf("trace id = %q, want %q from the pod log", view.Run.TraceID, traceID)
	}
}

// A wait that fails before the pod is ready still reads the trace line before
// the failure becomes public.
func TestRunWorkflowWaitReadyFailureKeepsTheTraceID(t *testing.T) {
	const traceID = "c1e0a7e2f39e479db7e0b00f6afca3c0"
	env := newTestEnv(t, sandbox.RunPending)
	env.runtime.statusErr = errors.New("status unavailable")
	env.activities.Logs = &fakeLogs{
		head: handoff.LogChunk{Text: "agentarch-run: trace " + traceID + " span 0123456789abcdef\n"},
	}

	view, err := env.execute(t, nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	if view.Run.TraceID != traceID {
		t.Fatalf("trace id = %q, want %q from the pod log", view.Run.TraceID, traceID)
	}
}

// A failure reading the terminal state still reads the trace line the pod
// printed before AwaitFinished gave up.
func TestRunWorkflowAwaitFinishedFailureKeepsTheTraceID(t *testing.T) {
	const traceID = "e3e578913746672277e1251a28ee9993"
	env := newTestEnv(t, sandbox.RunRunning)
	env.runtime.statusErr = errors.New("status unavailable")
	env.runtime.statusErrAfter = 2 // WaitReady and one AwaitFinished poll succeed.
	env.activities.Logs = &fakeLogs{
		head: handoff.LogChunk{Text: "agentarch-run: trace " + traceID + " span 0123456789abcdef\n"},
	}

	view, err := env.execute(t, nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	if view.Run.TraceID != traceID {
		t.Fatalf("trace id = %q, want %q from the pod log", view.Run.TraceID, traceID)
	}
}

func TestRunWorkflowCreateFailureStillRevokes(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending)
	env.runtime.createErr = errors.New("sandbox API unavailable")

	view, err := env.execute(t, nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	assertHistory(t, view.StatusHistory, runs.StatusPending, runs.StatusFailed)
	assertOneRevoke(t, env)
}

func TestRunWorkflowMissingKeyFailsFast(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending)

	// Simulate a control-plane restart: the workflow exists, the in-memory
	// store no longer has the run.
	env.store = runs.NewMemoryStore()
	env.activities.Store = env.store

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = env.execute(t, nil)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("workflow did not end; a missing key must be non-retryable")
	}

	if got := env.keys.deletedKeys(); len(got) != 0 {
		t.Fatalf("key delete calls = %d, want 0 (the key is unrecoverable)", len(got))
	}
}

func TestActivityClassifyBudgetUsesSpendAndLimit(t *testing.T) {
	tests := []struct {
		name    string
		info    litellm.KeyInfo
		budget  float64
		want    bool
		wantErr bool
	}{
		{
			name:   "spend below the key limit",
			info:   litellm.KeyInfo{Spend: 0.4, MaxBudget: 1.5},
			budget: 1.5,
			want:   false,
		},
		{
			name:   "spend at the key limit",
			info:   litellm.KeyInfo{Spend: 1.5, MaxBudget: 1.5},
			budget: 1.5,
			want:   true,
		},
		{
			name:   "the request budget is the fallback",
			info:   litellm.KeyInfo{Spend: 2},
			budget: 2,
			want:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t, sandbox.RunPending)
			env.keys.info = tt.info
			got, err := env.activities.ClassifyBudget(context.Background(), testRunID, tt.budget)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ClassifyBudget() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("ClassifyBudget() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRunWorkflowRecordsObservedSpendEvenWithoutCardKey(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	decisions := &workflowDecisions{}
	env.activities.Decisions = decisions
	env.keys.info = litellm.KeyInfo{Spend: 0.42}

	if _, err := env.execute(t, nil); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var spend *ledger.Entry
	for i := range decisions.entries {
		if decisions.entries[i].Kind == "run_spend_recorded" {
			spend = &decisions.entries[i]
			break
		}
	}
	if spend == nil {
		t.Fatalf("decisions = %+v, want run_spend_recorded for a direct run", decisions.entries)
	}
	outcome, ok := spend.Outcome.(map[string]any)
	if !ok || outcome["spend_known"] != true || outcome["spend_usd"] != 0.42 ||
		outcome["spend_source"] != "key" || outcome["status"] != "succeeded" {
		t.Fatalf("spend outcome = %#v, want known spend 0.42 from key", spend.Outcome)
	}
}

func TestObserveRunSpendReportsUnknownWhenKeyIsGone(t *testing.T) {
	env := newTestEnv(t)
	observed, err := env.activities.ObserveRunSpend(context.Background(), "missing-run")
	if err != nil || observed.Known || observed.Source != "missing_key" {
		t.Fatalf("ObserveRunSpend(missing) = %+v, %v; want unknown missing_key", observed, err)
	}
}
