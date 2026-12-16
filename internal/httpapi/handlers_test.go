package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/agentarchdev/agentarch/internal/auth"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/metrics"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/runs"
)

const (
	userToken     = "user-token"
	internalToken = "internal-token"
	testRunID     = "11111111-1111-4111-8111-111111111111"
	validBody     = `{"workspace_id":"ws-1","project_id":"proj-1","spec_id":"spec-1","agent":"coder","model":"deepseek-chat"}`
	// testStartupTimeout mirrors the chart's RUN_STARTUP_TIMEOUT default.
	testStartupTimeout = 15 * time.Minute
)

type fakeKeys struct {
	mu          sync.Mutex
	generated   int
	aliases     []string
	requests    []litellm.GenerateRequest
	deleted     []string
	generateErr error
	deleteErr   error
	infoErr     error
}

func (f *fakeKeys) Generate(_ context.Context, req litellm.GenerateRequest) (litellm.Generated, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.generateErr != nil {
		return litellm.Generated{}, f.generateErr
	}
	f.generated++
	f.aliases = append(f.aliases, req.Alias)
	f.requests = append(f.requests, req)
	return litellm.Generated{
		Key:   fmt.Sprintf("sk-test-%d", f.generated),
		Alias: req.Alias,
	}, nil
}

func (f *fakeKeys) Info(context.Context, string) (litellm.KeyInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.infoErr != nil {
		return litellm.KeyInfo{}, f.infoErr
	}
	return litellm.KeyInfo{}, nil
}

// Spend is not used by these paths: only a leader turn prices a request.
func (f *fakeKeys) Spend(context.Context, litellm.SpendRequest) (litellm.SpendRecord, error) {
	return litellm.SpendRecord{}, litellm.ErrNotImplemented
}

func (f *fakeKeys) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, key)
	return f.deleteErr
}

func (f *fakeKeys) stats() (generated int, aliases, deleted []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.generated, append([]string(nil), f.aliases...), append([]string(nil), f.deleted...)
}

func (f *fakeKeys) generateRequests() []litellm.GenerateRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]litellm.GenerateRequest(nil), f.requests...)
}

type fakeWorkflow struct {
	mu         sync.Mutex
	starts     []runs.StartRequest
	cancels    []string
	approvals  []approvalCall
	startErr   error
	startErrs  []error
	cancelErr  error
	approveErr error
	// startEntered and startRelease hold the first Start inside the workflow
	// call, so a test can drive a concurrent replay while it is in flight.
	startEntered chan struct{}
	startRelease chan struct{}
	startOnce    sync.Once
}

// approvalCall is one decision the handler delivered.
type approvalCall struct {
	RunID    string
	Decision runs.ApprovalDecision
	Reason   string
	Approver principal.Principal
}

func (f *fakeWorkflow) Start(_ context.Context, req runs.StartRequest) error {
	f.startOnce.Do(func() {
		if f.startEntered != nil {
			close(f.startEntered)
		}
		if f.startRelease != nil {
			<-f.startRelease
		}
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.startErrs) > 0 {
		err := f.startErrs[0]
		f.startErrs = f.startErrs[1:]
		if err != nil {
			return err
		}
	} else if f.startErr != nil {
		return f.startErr
	}
	f.starts = append(f.starts, req)
	return nil
}

func (f *fakeWorkflow) Cancel(_ context.Context, runID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cancelErr != nil {
		return f.cancelErr
	}
	f.cancels = append(f.cancels, runID)
	return nil
}

func (f *fakeWorkflow) started() []runs.StartRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]runs.StartRequest(nil), f.starts...)
}

func (f *fakeWorkflow) canceled() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cancels...)
}

func (f *fakeWorkflow) Approve(
	ctx context.Context, runID string, decision runs.ApprovalDecision, reason string,
) error {
	return f.ApproveAs(ctx, runID, decision, reason, principal.Principal{})
}

func (f *fakeWorkflow) ApproveAs(
	_ context.Context, runID string, decision runs.ApprovalDecision, reason string,
	approver principal.Principal,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.approveErr != nil {
		return f.approveErr
	}
	f.approvals = append(f.approvals, approvalCall{
		RunID: runID, Decision: decision, Reason: reason, Approver: approver,
	})
	return nil
}

func (f *fakeWorkflow) approvalCalls() []approvalCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]approvalCall(nil), f.approvals...)
}

type harness struct {
	handler  http.Handler
	store    *runs.MemoryStore
	keys     *fakeKeys
	workflow *fakeWorkflow
	metrics  *metrics.Metrics
	factory  *fakeFactory
	runMeta  *fakeRunMeta
	logs     *bytes.Buffer
}

// fakeRunMeta is the create-only in-memory counterpart of runmeta.K8s.
type fakeRunMeta struct {
	mu      sync.Mutex
	records map[string]runmeta.Record
	err     error
}

func newFakeRunMeta() *fakeRunMeta {
	return &fakeRunMeta{records: map[string]runmeta.Record{}}
}

func (f *fakeRunMeta) Record(_ context.Context, record runmeta.Record) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, f.err
	}
	if f.records == nil {
		f.records = map[string]runmeta.Record{}
	}
	if _, exists := f.records[record.RunID]; exists {
		return false, nil
	}
	f.records[record.RunID] = record
	return true, nil
}

func (f *fakeRunMeta) Get(_ context.Context, runID string) (runmeta.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return runmeta.Record{}, f.err
	}
	record, ok := f.records[runID]
	if !ok {
		return runmeta.Record{}, runmeta.ErrNotFound
	}
	return record, nil
}

func (f *fakeRunMeta) set(record runmeta.Record) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.records == nil {
		f.records = map[string]runmeta.Record{}
	}
	f.records[record.RunID] = record
}

func (f *fakeRunMeta) setError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// fakeFactory serves one snapshot. The zero value is not usable; newFakeFactory
// supplies the acceptance definition the existing request bodies name.
type fakeFactory struct {
	mu       sync.Mutex
	snapshot factory.Snapshot
	err      error
	calls    []string
}

func newFakeFactory() *fakeFactory {
	return &fakeFactory{snapshot: factory.Snapshot{
		Workspace: "ws-1",
		Name:      "agentarch-factory-ws-1-abc123",
		Version:   "abc123",
		Settings: factory.Settings{
			Runtime: "stub-shell",
			Model:   "deepseek-chat",
			Board: &factory.BoardSettings{
				Provider:      "github",
				ProjectNumber: "7",
				SuccessColumn: "Review",
				FailureColumn: "Blocked",
			},
		},
		Agents: map[string]factory.SnapshotAgent{
			"coder": {
				Name:         "coder",
				Runtime:      "stub-shell",
				Model:        "deepseek-chat",
				Skills:       []string{"go-testing"},
				Instructions: "Reply with exactly: agentarch-run-ok",
				Image:        "busybox:1.36",
				Env:          []factory.EnvVar{{Name: "AGENTARCH_RUNNER", Value: "stub-shell"}},
			},
			// Used by the idempotency-conflict test: a different agent name
			// with the same body shape must pass resolution and then conflict
			// on the request hash.
			"other": {
				Name:         "other",
				Runtime:      "stub-shell",
				Model:        "deepseek-chat",
				Instructions: "Reply with exactly: agentarch-run-ok",
				Image:        "busybox:1.36",
			},
		},
	}}
}

func (f *fakeFactory) Current(_ context.Context, workspace string) (factory.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, workspace)
	if f.err != nil {
		return factory.Snapshot{}, f.err
	}
	return f.snapshot, nil
}

func (f *fakeFactory) resolveCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeFactory) setError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// removeAgent simulates a team changing its definition: the agent it named is
// gone from the next snapshot.
func (f *fakeFactory) removeAgent(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.snapshot.Agents, name)
}

// setBoard simulates a team editing factory.yaml: the next snapshot carries a
// different mapping, while a run already created keeps the one it pinned.
func (f *fakeFactory) setBoard(board *factory.BoardSettings) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapshot.Settings.Board = board
}

// setPolicy simulates a team adding or changing policy: in factory.yaml.
func (f *fakeFactory) setPolicy(policy *factory.Policy) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapshot.Settings.Policy = policy
}

// setProvenance simulates a snapshot published from a git checkout.
func (f *fakeFactory) setProvenance(provenance factory.Provenance) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapshot.Provenance = provenance
}

// setRunInputs simulates a snapshot with skill content and MCP servers, so a
// test can assert what create pins into the start request.
func (f *fakeFactory) setRunInputs(skillsConfigMap string, servers map[string]factory.MCPServer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapshot.SkillsConfigMap = skillsConfigMap
	f.snapshot.MCPServers = servers
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessWithOptions(t, 0, testStartupTimeout)
}

func newHarnessWithTTL(t *testing.T, keyTTL time.Duration) *harness {
	t.Helper()
	return newHarnessWithOptions(t, keyTTL, testStartupTimeout)
}

func newHarnessWithStartup(t *testing.T, startup time.Duration) *harness {
	t.Helper()
	return newHarnessWithOptions(t, 0, startup)
}

func newHarnessWithOptions(t *testing.T, keyTTL, startup time.Duration) *harness {
	t.Helper()
	return newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.KeyTTL = keyTTL
		d.StartupTimeout = startup
	})
}

// newHarnessWithDeps builds the handler with the defaults a test normally
// wants, then lets the caller change them.
func newHarnessWithDeps(t *testing.T, mutate func(*httpapi.Deps)) *harness {
	t.Helper()

	userAuth, err := auth.NewDev(userToken, "development")
	if err != nil {
		t.Fatalf("auth.NewDev() unexpected error: %v", err)
	}
	store := runs.NewMemoryStore()
	keys := &fakeKeys{}
	runWorkflow := &fakeWorkflow{}
	metricSet := metrics.New()
	factoryProvider := newFakeFactory()
	runMeta := newFakeRunMeta()
	logs := &bytes.Buffer{}
	deps := httpapi.Deps{
		Store:          store,
		Projection:     store,
		Keys:           keys,
		StartupTimeout: testStartupTimeout,
		Workflow:       runWorkflow,
		Factory:        factoryProvider,
		UserAuth:       userAuth,
		InternalAuth:   auth.NewInternal(internalToken),
		Logger:         slog.New(slog.NewJSONHandler(logs, nil)),
		Metrics:        metricSet,
		RunMeta:        runMeta,
	}
	if mutate != nil {
		mutate(&deps)
	}
	handler := httpapi.New(deps)
	return &harness{
		handler: handler, store: store, keys: keys, workflow: runWorkflow,
		metrics: metricSet, factory: factoryProvider, runMeta: runMeta, logs: logs,
	}
}

func (h *harness) do(t *testing.T, method, path, token, body, idempotencyKey string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *harness) seed(t *testing.T, id string, status runs.Status) string {
	t.Helper()
	now := time.Now().UTC()
	key := "sk-seed-" + id
	_, err := h.store.Create(
		context.Background(),
		runs.Run{
			ID:          id,
			WorkspaceID: "ws-1",
			ProjectID:   "proj-1",
			SpecID:      "spec-1",
			Agent:       "coder",
			Model:       "deepseek-chat",
			Status:      runs.StatusPending,
			KeyAlias:    "run-" + id,
			CreatedAt:   now,
			UpdatedAt:   now,
		},
		"seed-"+id,
		"seed-hash-"+id,
		func(context.Context) (string, error) { return key, nil },
	)
	if err != nil {
		t.Fatalf("seed Create() unexpected error: %v", err)
	}
	if status != runs.StatusPending {
		run, err := h.store.Get(context.Background(), id)
		if err != nil {
			t.Fatalf("seed Get() unexpected error: %v", err)
		}
		run.Status = status
		run.UpdatedAt = now
		if err := h.store.Update(context.Background(), run); err != nil {
			t.Fatalf("seed Update() unexpected error: %v", err)
		}
	}
	return key
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not JSON: %v\n%s", err, rec.Body.String())
	}
	return body
}

func TestRunStatusMatrix(t *testing.T) {
	terminal := runs.StatusSucceeded
	running := runs.StatusRunning

	tests := []struct {
		name       string
		method     string
		path       string
		token      string
		body       string
		idempotent string
		seed       *runs.Status
		wantStatus int
		wantJSON   bool
	}{
		{
			name: "create returns 201", method: "POST", path: "/v1/runs",
			token: userToken, body: validBody, idempotent: "idem-1",
			wantStatus: http.StatusCreated, wantJSON: true,
		},
		{
			name: "create without token returns 401", method: "POST", path: "/v1/runs",
			body: validBody, idempotent: "idem-1", wantStatus: http.StatusUnauthorized,
		},
		{
			name: "create with wrong token returns 401", method: "POST", path: "/v1/runs",
			token: "wrong", body: validBody, idempotent: "idem-1", wantStatus: http.StatusUnauthorized,
		},
		{
			name: "create with internal token returns 401", method: "POST", path: "/v1/runs",
			token: internalToken, body: validBody, idempotent: "idem-1", wantStatus: http.StatusUnauthorized,
		},
		{
			name: "create without idempotency key returns 422", method: "POST", path: "/v1/runs",
			token: userToken, body: validBody, wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name: "create with malformed JSON returns 422", method: "POST", path: "/v1/runs",
			token: userToken, body: `{"workspace_id":`, idempotent: "idem-1",
			wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name: "create with unknown field returns 422", method: "POST", path: "/v1/runs",
			token:      userToken,
			body:       `{"workspace_id":"ws","project_id":"p","spec_id":"s","agent":"a","model":"m","extra":true}`,
			idempotent: "idem-1", wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name: "create with caller lessons returns 422", method: "POST", path: "/v1/runs",
			token: userToken,
			body: `{"workspace_id":"ws","project_id":"p","spec_id":"s","agent":"a","model":"m",` +
				`"lessons":[{"id":"L-01J9Z6K3Q8","digest":"d","source_url":"https://example.test"}]}`,
			idempotent: "idem-1", wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name: "create without workspace returns 422", method: "POST", path: "/v1/runs",
			token:      userToken,
			body:       `{"project_id":"p","spec_id":"s","agent":"a","model":"m"}`,
			idempotent: "idem-1", wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name: "create with zero budget returns 422", method: "POST", path: "/v1/runs",
			token:      userToken,
			body:       `{"workspace_id":"ws","project_id":"p","spec_id":"s","agent":"a","model":"m","budget_usd":0}`,
			idempotent: "idem-1", wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name: "create with zero timeout returns 422", method: "POST", path: "/v1/runs",
			token:      userToken,
			body:       `{"workspace_id":"ws","project_id":"p","spec_id":"s","agent":"a","model":"m","timeout_seconds":0}`,
			idempotent: "idem-1", wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name: "get returns 200", method: "GET", path: "/v1/runs/" + testRunID,
			token: userToken, seed: ptr(runs.StatusPending),
			wantStatus: http.StatusOK, wantJSON: true,
		},
		{
			name: "get without token returns 401", method: "GET", path: "/v1/runs/" + testRunID,
			seed: ptr(runs.StatusPending), wantStatus: http.StatusUnauthorized,
		},
		{
			name: "get unknown run returns 404", method: "GET", path: "/v1/runs/missing",
			token: userToken, wantStatus: http.StatusNotFound,
		},
		{
			name: "cancel pending run returns 202", method: "POST", path: "/v1/runs/" + testRunID + "/cancel",
			token: userToken, seed: &running, wantStatus: http.StatusAccepted, wantJSON: true,
		},
		{
			name: "cancel terminal run returns 409", method: "POST", path: "/v1/runs/" + testRunID + "/cancel",
			token: userToken, seed: &terminal, wantStatus: http.StatusConflict,
		},
		{
			name: "cancel unknown run returns 404", method: "POST", path: "/v1/runs/missing/cancel",
			token: userToken, wantStatus: http.StatusNotFound,
		},
		{
			name: "revoke returns 204", method: "POST", path: "/v1/internal/runs/" + testRunID + "/revoke",
			token: internalToken, seed: ptr(runs.StatusPending), wantStatus: http.StatusNoContent,
		},
		{
			name: "revoke without token returns 401", method: "POST", path: "/v1/internal/runs/" + testRunID + "/revoke",
			seed: ptr(runs.StatusPending), wantStatus: http.StatusUnauthorized,
		},
		{
			name: "revoke with user token returns 401", method: "POST", path: "/v1/internal/runs/" + testRunID + "/revoke",
			token: userToken, seed: ptr(runs.StatusPending), wantStatus: http.StatusUnauthorized,
		},
		{
			name: "revoke unknown run returns 404", method: "POST", path: "/v1/internal/runs/missing/revoke",
			token: internalToken, wantStatus: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			if tt.seed != nil {
				h.seed(t, testRunID, *tt.seed)
			}
			rec := h.do(t, tt.method, tt.path, tt.token, tt.body, tt.idempotent)

			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tt.wantStatus, rec.Body.String())
			}

			switch {
			case tt.wantStatus == http.StatusNoContent:
				if rec.Body.Len() != 0 {
					t.Fatalf("204 body = %q, want empty", rec.Body.String())
				}
			case tt.wantStatus >= 400:
				if got := rec.Header().Get("Content-Type"); got != "application/problem+json" {
					t.Fatalf("Content-Type = %q, want application/problem+json", got)
				}
				body := decode(t, rec)
				if body["type"] != "about:blank" {
					t.Fatalf("problem type = %v, want about:blank", body["type"])
				}
				if got := int(body["status"].(float64)); got != tt.wantStatus {
					t.Fatalf("problem status = %d, want %d", got, tt.wantStatus)
				}
				if _, ok := body["title"]; !ok {
					t.Fatal("problem is missing title")
				}
			case tt.wantJSON:
				if got := rec.Header().Get("Content-Type"); got != "application/json" {
					t.Fatalf("Content-Type = %q, want application/json", got)
				}
			}
		})
	}
}

func ptr[T any](v T) *T {
	return &v
}

func TestCreateRunResponse(t *testing.T) {
	h := newHarness(t)
	rec := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}

	if got := rec.Header().Get("Location"); !strings.HasPrefix(got, "/v1/runs/") {
		t.Fatalf("Location = %q, want a run URI", got)
	}

	body := decode(t, rec)
	id, _ := body["id"].(string)
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(id) {
		t.Fatalf("id = %q, want a UUID v4", id)
	}
	key, _ := body["key"].(string)
	if !strings.HasPrefix(key, "sk-") {
		t.Fatalf("key = %q, want an sk- key", key)
	}
	if body["status"] != "pending" {
		t.Fatalf("status = %v, want pending", body["status"])
	}
	if body["key_alias"] != "run-"+id {
		t.Fatalf("key_alias = %v, want run-%s", body["key_alias"], id)
	}
	if body["pod_name"] != "run-"+id {
		t.Fatalf("pod_name = %v, want the sandbox name run-%s", body["pod_name"], id)
	}
	if _, ok := body["workspace_id"]; ok {
		t.Fatal("create response exposed workspace_id")
	}

	starts := h.workflow.started()
	if len(starts) != 1 {
		t.Fatalf("workflow starts = %d, want 1", len(starts))
	}
	start := starts[0]
	if start.Run.ID != id || start.Run.PodName != "run-"+id || start.Run.KeyAlias != "run-"+id {
		t.Fatalf("workflow start = %+v, want the run record with run-%s", start, id)
	}
	if start.Namespace != "control-plane" {
		t.Fatalf("workflow namespace = %q, want control-plane", start.Namespace)
	}
	if start.Timeout <= 0 {
		t.Fatalf("workflow timeout = %v, want positive", start.Timeout)
	}

	read := h.do(t, "GET", "/v1/runs/"+id, userToken, "", "")
	if read.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", read.Code)
	}
	if _, ok := decode(t, read)["key"]; ok {
		t.Fatal("GET exposed the virtual key")
	}
}

const bodyWithoutModel = `{"workspace_id":"ws-1","project_id":"proj-1","spec_id":"spec-1","agent":"coder"}`

func TestCreateRunModelDefaultsToAgent(t *testing.T) {
	h := newHarness(t)
	rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-default")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	if body["model_source"] != "agent" {
		t.Fatalf("model_source = %v, want agent", body["model_source"])
	}
	if body["config_version"] != "abc123" {
		t.Fatalf("config_version = %v, want abc123", body["config_version"])
	}

	starts := h.workflow.started()
	if len(starts) != 1 {
		t.Fatalf("workflow starts = %d, want 1", len(starts))
	}
	run := starts[0].Run
	if run.Model != "deepseek-chat" {
		t.Fatalf("workflow model = %q, want the agent default", run.Model)
	}
	if run.Definition.Name != "coder" || run.Definition.Image != "busybox:1.36" ||
		run.Definition.Instructions != "Reply with exactly: agentarch-run-ok" ||
		len(run.Definition.Skills) != 1 || run.Definition.Skills[0] != "go-testing" ||
		len(run.Definition.Env) != 1 {
		t.Fatalf("workflow definition = %+v, want the resolved agent", run.Definition)
	}

	requests := h.keys.generateRequests()
	if len(requests) != 1 || len(requests[0].Models) != 1 || requests[0].Models[0] != "deepseek-chat" {
		t.Fatalf("key requests = %+v, want the agent's model scoped", requests)
	}

	read := h.do(t, "GET", "/v1/runs/"+body["id"].(string), userToken, "", "")
	if read.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", read.Code)
	}
	echoed := decode(t, read)
	if echoed["config_version"] != "abc123" || echoed["model_source"] != "agent" {
		t.Fatalf("GET reader fields = %v/%v, want abc123/agent",
			echoed["config_version"], echoed["model_source"])
	}
}

func TestCreateRunModelOverrideIsRecorded(t *testing.T) {
	h := newHarness(t)
	body := `{"workspace_id":"ws-1","project_id":"proj-1","spec_id":"spec-1","agent":"coder","model":"other-model"}`
	rec := h.do(t, "POST", "/v1/runs", userToken, body, "idem-override")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	created := decode(t, rec)
	if created["model_source"] != "request" {
		t.Fatalf("model_source = %v, want request", created["model_source"])
	}
	starts := h.workflow.started()
	if len(starts) != 1 || starts[0].Run.Model != "other-model" {
		t.Fatalf("workflow run = %+v, want the request model", starts)
	}
	if starts[0].Run.Definition.Model != "deepseek-chat" {
		t.Fatalf("definition model = %q, want the agent default kept", starts[0].Run.Definition.Model)
	}
	requests := h.keys.generateRequests()
	if len(requests) != 1 || requests[0].Models[0] != "other-model" {
		t.Fatalf("key requests = %+v, want the override scoped", requests)
	}
}

func TestCreateRunUnknownAgentNamesIt(t *testing.T) {
	h := newHarness(t)
	body := strings.Replace(bodyWithoutModel, `"agent":"coder"`, `"agent":"missing"`, 1)
	rec := h.do(t, "POST", "/v1/runs", userToken, body, "idem-missing-agent")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
	}
	detail, _ := decode(t, rec)["detail"].(string)
	for _, want := range []string{`agent "missing"`, "agentarch-factory-ws-1-abc123"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("detail = %q, want %q", detail, want)
		}
	}
	if generated, _, _ := h.keys.stats(); generated != 0 {
		t.Fatalf("keys minted = %d, want none before the agent resolves", generated)
	}
	if starts := h.workflow.started(); len(starts) != 0 {
		t.Fatalf("workflow starts = %d, want none", len(starts))
	}
}

func TestCreateRunMissingSnapshotIsRejected(t *testing.T) {
	h := newHarness(t)
	h.factory.setError(fmt.Errorf("%w: ConfigMap control-plane/agentarch-factory-ws-1 is missing",
		factory.ErrNotConfigured))
	rec := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-no-snapshot")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
	}
	detail, _ := decode(t, rec)["detail"].(string)
	if !strings.Contains(detail, "agentarch-factory-ws-1") {
		t.Fatalf("detail = %q, want the missing object named", detail)
	}
	if generated, _, _ := h.keys.stats(); generated != 0 {
		t.Fatalf("keys minted = %d, want none", generated)
	}
}

// A preflight finding is the platform refusing before it mints a key: a
// missing skills ConfigMap or MCP credential Secret is a 422 that names it.
func TestCreateRunMissingPrerequisiteIsRejected(t *testing.T) {
	h := newHarness(t)
	h.factory.setError(&factory.PreflightError{
		Problem: `mcp server "github" needs Secret control-plane/agentarch-mcp-ws-1-github, which is missing`,
	})
	rec := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-missing-prereq")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
	}
	detail, _ := decode(t, rec)["detail"].(string)
	if !strings.Contains(detail, "agentarch-mcp-ws-1-github") {
		t.Fatalf("detail = %q, want the missing Secret named", detail)
	}
	if generated, _, _ := h.keys.stats(); generated != 0 {
		t.Fatalf("keys minted = %d, want none", generated)
	}
	if starts := h.workflow.started(); len(starts) != 0 {
		t.Fatalf("workflow starts = %d, want none", len(starts))
	}
}

// Create pins the skills ConfigMap and the MCP server declarations into the
// start request; a later publish cannot change what the run mounts.
func TestCreateRunPinsSkillsAndMCPServers(t *testing.T) {
	h := newHarness(t)
	h.factory.setRunInputs("agentarch-factory-skills-ws-1-abc123", map[string]factory.MCPServer{
		"github": {
			Endpoint:   "https://mcp.acme.internal/github",
			Transport:  "http",
			Credential: "github",
		},
	})
	rec := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-pinned-inputs")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	starts := h.workflow.started()
	if len(starts) != 1 {
		t.Fatalf("workflow starts = %d, want 1", len(starts))
	}
	if starts[0].SkillsConfigMap != "agentarch-factory-skills-ws-1-abc123" {
		t.Fatalf("start skills ConfigMap = %q, want the pinned name", starts[0].SkillsConfigMap)
	}
	if starts[0].MCPServers["github"].Credential != "github" {
		t.Fatalf("start MCP servers = %+v, want the declared slot", starts[0].MCPServers)
	}
}

func TestCreateRunFactoryReadFailureIs500(t *testing.T) {
	h := newHarness(t)
	h.factory.setError(errors.New("api server unavailable"))
	rec := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-factory-500")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body %s", rec.Code, rec.Body.String())
	}
}

func TestCreateRunEmptyModelIsRejected(t *testing.T) {
	h := newHarness(t)
	body := strings.Replace(bodyWithoutModel, `"agent":"coder"`, `"agent":"coder","model":""`, 1)
	rec := h.do(t, "POST", "/v1/runs", userToken, body, "idem-empty-model")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
	}
	detail, _ := decode(t, rec)["detail"].(string)
	if !strings.Contains(detail, "model must not be empty") {
		t.Fatalf("detail = %q, want the model field named", detail)
	}
}

func TestCreateRunExternalRef(t *testing.T) {
	h := newHarness(t)
	body := validBody[:len(validBody)-1] + `,"external_ref":{"provider":"github","board":"7","item":"PVTI_1"}}`

	rec := h.do(t, "POST", "/v1/runs", userToken, body, "idem-ref")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	created := decode(t, rec)
	ref, ok := created["external_ref"].(map[string]any)
	if !ok {
		t.Fatalf("create response external_ref = %v, want an object", created["external_ref"])
	}
	if ref["provider"] != "github" || ref["board"] != "7" || ref["item"] != "PVTI_1" {
		t.Fatalf("create response external_ref = %v, want the submitted reference", ref)
	}

	starts := h.workflow.started()
	if len(starts) != 1 {
		t.Fatalf("workflow starts = %d, want 1", len(starts))
	}
	want := runs.ExternalRef{Provider: "github", Board: "7", Item: "PVTI_1"}
	if got := starts[0].Run.ExternalRef; got == nil || *got != want {
		t.Fatalf("workflow start external ref = %+v, want %+v", got, want)
	}

	read := h.do(t, "GET", "/v1/runs/"+created["id"].(string), userToken, "", "")
	if read.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200; body %s", read.Code, read.Body.String())
	}
	echoed, ok := decode(t, read)["external_ref"].(map[string]any)
	if !ok {
		t.Fatal("GET did not echo the external reference")
	}
	if echoed["provider"] != "github" || echoed["board"] != "7" || echoed["item"] != "PVTI_1" {
		t.Fatalf("GET external_ref = %v, want the submitted reference", echoed)
	}
}

// A card from another project is refused at create, before a key is minted:
// the workspace's board mapping is the boundary, not the handoff's.
func TestCreateRunRejectsACardFromAnotherProject(t *testing.T) {
	h := newHarness(t)
	body := validBody[:len(validBody)-1] + `,"external_ref":{"provider":"github","board":"9","item":"PVTI_1"}}`

	rec := h.do(t, "POST", "/v1/runs", userToken, body, "idem-ref")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
	}
	want := `card PVTI_1 belongs to project 9, but workspace "ws-1" is configured for project 7`
	if got := decode(t, rec)["detail"]; got != want {
		t.Fatalf("problem detail = %v, want %q", got, want)
	}
	if generated, _, _ := h.keys.stats(); generated != 0 {
		t.Fatalf("keys minted = %d, want 0", generated)
	}
	if starts := h.workflow.started(); len(starts) != 0 {
		t.Fatalf("workflow starts = %d, want 0", len(starts))
	}
}

// A workspace with no board block refuses a run that names a card: there is no
// project to check the reference against.
func TestCreateRunRejectsExternalRefWithoutABoard(t *testing.T) {
	h := newHarness(t)
	h.factory.setBoard(nil)
	body := validBody[:len(validBody)-1] + `,"external_ref":{"provider":"github","board":"7","item":"PVTI_1"}}`

	rec := h.do(t, "POST", "/v1/runs", userToken, body, "idem-ref")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
	}
	want := `workspace "ws-1" has no board configuration; add board: to factory.yaml or omit external_ref`
	if got := decode(t, rec)["detail"]; got != want {
		t.Fatalf("problem detail = %v, want %q", got, want)
	}
	if generated, _, _ := h.keys.stats(); generated != 0 {
		t.Fatalf("keys minted = %d, want 0", generated)
	}
}

// The mapping is pinned into the start request. A team changing factory.yaml
// after the create cannot change where this run's card lands.
func TestCreateRunPinsTheBoardMapping(t *testing.T) {
	h := newHarness(t)
	body := validBody[:len(validBody)-1] + `,"external_ref":{"provider":"github","board":"7","item":"PVTI_1"}}`

	rec := h.do(t, "POST", "/v1/runs", userToken, body, "idem-ref")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	h.factory.setBoard(&factory.BoardSettings{
		Provider:      "github",
		ProjectNumber: "8",
		SuccessColumn: "Done",
		FailureColumn: "Stuck",
	})

	starts := h.workflow.started()
	if len(starts) != 1 {
		t.Fatalf("workflow starts = %d, want 1", len(starts))
	}
	board := starts[0].Board
	if board == nil {
		t.Fatal("start request carries no board mapping")
	}
	want := runs.BoardConfig{Provider: "github", ProjectNumber: "7", SuccessColumn: "Review", FailureColumn: "Blocked"}
	if *board != want {
		t.Fatalf("pinned board = %+v, want %+v (a later merge must not change it)", *board, want)
	}
}

func TestCreateRunExternalRefValidation(t *testing.T) {
	tests := []struct {
		name string
		ref  string
		want string
	}{
		{
			name: "unknown provider",
			ref:  `{"provider":"jira","board":"7","item":"PVTI_1"}`,
			want: "external_ref.provider must be github",
		},
		{
			name: "missing provider",
			ref:  `{"board":"7","item":"PVTI_1"}`,
			want: "external_ref.provider must be github",
		},
		{
			name: "empty board",
			ref:  `{"provider":"github","board":"","item":"PVTI_1"}`,
			want: "external_ref.board is required",
		},
		{
			name: "empty item",
			ref:  `{"provider":"github","board":"7","item":""}`,
			want: "external_ref.item is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			body := validBody[:len(validBody)-1] + `,"external_ref":` + tt.ref + `}`

			rec := h.do(t, "POST", "/v1/runs", userToken, body, "idem-ref")
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
			}
			if got := decode(t, rec)["detail"]; got != tt.want {
				t.Fatalf("problem detail = %v, want %q", got, tt.want)
			}
			if got := len(h.workflow.started()); got != 0 {
				t.Fatalf("workflow starts = %d, want 0", got)
			}
		})
	}
}

func TestCreateRunIdempotentReplay(t *testing.T) {
	h := newHarness(t)

	first := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-replay")
	if first.Code != http.StatusCreated {
		t.Fatalf("first create status = %d, want 201; body %s", first.Code, first.Body.String())
	}
	firstBody := decode(t, first)

	second := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-replay")
	if second.Code != http.StatusCreated {
		t.Fatalf("replay status = %d, want 201; body %s", second.Code, second.Body.String())
	}
	secondBody := decode(t, second)

	if firstBody["id"] != secondBody["id"] {
		t.Fatalf("replay id = %v, want %v", secondBody["id"], firstBody["id"])
	}
	if firstBody["key"] != secondBody["key"] {
		t.Fatalf("replay key = %v, want the original key", secondBody["key"])
	}

	generated, aliases, _ := h.keys.stats()
	if generated != 1 {
		t.Fatalf("keys generated = %d, want 1", generated)
	}
	if len(aliases) != 1 {
		t.Fatalf("mint calls = %d, want 1", len(aliases))
	}
	if got := len(h.workflow.started()); got != 1 {
		t.Fatalf("workflow starts = %d, want 1", got)
	}

	conflictBody := `{"workspace_id":"ws-1","project_id":"proj-1","spec_id":"spec-1","agent":"other","model":"deepseek-chat"}`
	conflict := h.do(t, "POST", "/v1/runs", userToken, conflictBody, "idem-replay")
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflicting body status = %d, want 409; body %s", conflict.Code, conflict.Body.String())
	}
	if got := conflict.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("conflict Content-Type = %q, want application/problem+json", got)
	}
}

// A replay must not consult the current definition. A team removing or
// renaming an agent is a normal change, and a client retry within the key's
// lifetime must still receive the body the first create returned.
func TestCreateRunReplayAfterAgentRemoved(t *testing.T) {
	h := newHarness(t)

	first := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-removed-agent")
	if first.Code != http.StatusCreated {
		t.Fatalf("first create status = %d, want 201; body %s", first.Code, first.Body.String())
	}
	firstBody := first.Body.String()

	h.factory.removeAgent("coder")

	second := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-removed-agent")
	if second.Code != http.StatusCreated {
		t.Fatalf("replay after agent removal status = %d, want 201; body %s", second.Code, second.Body.String())
	}
	if second.Body.String() != firstBody {
		t.Fatalf("replay body = %s, want the stored body %s", second.Body.String(), firstBody)
	}

	generated, _, _ := h.keys.stats()
	if generated != 1 {
		t.Fatalf("keys minted = %d, want 1; a replay must not mint", generated)
	}
	if got := len(h.workflow.started()); got != 1 {
		t.Fatalf("workflow starts = %d, want 1", got)
	}
	if got := len(h.factory.resolveCalls()); got != 1 {
		t.Fatalf("factory reads = %d, want 1; a replay must not resolve the agent", got)
	}
}

// The same removed agent must still reject a genuinely new create, naming the
// agent and the snapshot, before any key exists.
func TestCreateRunNewRequestAfterAgentRemovedNamesIt(t *testing.T) {
	h := newHarness(t)

	first := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-removed-agent")
	if first.Code != http.StatusCreated {
		t.Fatalf("first create status = %d, want 201; body %s", first.Code, first.Body.String())
	}
	h.factory.removeAgent("coder")

	rec := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-new-after-removal")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("new create status = %d, want 422; body %s", rec.Code, rec.Body.String())
	}
	detail, _ := decode(t, rec)["detail"].(string)
	for _, want := range []string{`agent "coder"`, "agentarch-factory-ws-1-abc123"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("detail = %q, want %q", detail, want)
		}
	}
	generated, _, _ := h.keys.stats()
	if generated != 1 {
		t.Fatalf("keys minted = %d, want only the first create's key", generated)
	}
	if got := len(h.workflow.started()); got != 1 {
		t.Fatalf("workflow starts = %d, want 1", got)
	}
}

func TestRevokeRunTwice(t *testing.T) {
	h := newHarness(t)
	seededKey := h.seed(t, testRunID, runs.StatusPending)

	first := h.do(t, "POST", "/v1/internal/runs/"+testRunID+"/revoke", internalToken, "", "")
	if first.Code != http.StatusNoContent {
		t.Fatalf("first revoke status = %d, want 204; body %s", first.Code, first.Body.String())
	}
	second := h.do(t, "POST", "/v1/internal/runs/"+testRunID+"/revoke", internalToken, "", "")
	if second.Code != http.StatusNoContent {
		t.Fatalf("second revoke status = %d, want 204; body %s", second.Code, second.Body.String())
	}

	_, _, deleted := h.keys.stats()
	if len(deleted) != 2 {
		t.Fatalf("delete calls = %d, want 2", len(deleted))
	}
	for _, key := range deleted {
		if key != seededKey {
			t.Fatalf("deleted key = %q, want %q", key, seededKey)
		}
	}

	read := h.do(t, "GET", "/v1/runs/"+testRunID, userToken, "", "")
	if read.Code != http.StatusOK {
		t.Fatalf("GET after revoke status = %d, want 200", read.Code)
	}
	if got := decode(t, read)["status"]; got != "pending" {
		t.Fatalf("status after revoke = %v, want pending; revoke must not write state", got)
	}
}

func TestRevokeRunConcurrentDeleteIsIdempotent(t *testing.T) {
	h := newHarness(t)
	h.seed(t, testRunID, runs.StatusPending)
	h.keys.deleteErr = errors.New("proxy returned a transient error")
	h.keys.infoErr = litellm.ErrKeyNotFound

	rec := h.do(t, "POST", "/v1/internal/runs/"+testRunID+"/revoke", internalToken, "", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke status = %d, want 204 when the key is already gone; body %s", rec.Code, rec.Body.String())
	}
}

func TestRevokeRunSurfacesRealDeleteError(t *testing.T) {
	h := newHarness(t)
	h.seed(t, testRunID, runs.StatusPending)
	h.keys.deleteErr = errors.New("proxy unavailable")

	rec := h.do(t, "POST", "/v1/internal/runs/"+testRunID+"/revoke", internalToken, "", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("revoke status = %d, want 500 when the key may still be live", rec.Code)
	}
}

func TestCancelDoesNotWriteTerminalState(t *testing.T) {
	h := newHarness(t)
	h.seed(t, testRunID, runs.StatusRunning)

	rec := h.do(t, "POST", "/v1/runs/"+testRunID+"/cancel", userToken, "", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("cancel status = %d, want 202", rec.Code)
	}
	if got := decode(t, rec)["status"]; got != "running" {
		t.Fatalf("cancel body status = %v, want the current running state", got)
	}
	canceled := h.workflow.canceled()
	if len(canceled) != 1 || canceled[0] != testRunID {
		t.Fatalf("workflow cancels = %v, want [%s]", canceled, testRunID)
	}

	read := h.do(t, "GET", "/v1/runs/"+testRunID, userToken, "", "")
	if got := decode(t, read)["status"]; got != "running" {
		t.Fatalf("status after cancel = %v, want running; the workflow owns the transition", got)
	}
}

func TestCreateRunKeyDuration(t *testing.T) {
	t.Run("the configured TTL fills in an omitted timeout", func(t *testing.T) {
		h := newHarnessWithTTL(t, 90*time.Minute)
		rec := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-ttl")
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
		}
		requests := h.keys.generateRequests()
		if len(requests) != 1 {
			t.Fatalf("mint calls = %d, want 1", len(requests))
		}
		// The default startup budget (15m) plus the configured execution
		// timeout (1h30m) plus the create/scheduling margin (3m) plus the
		// revoke minute.
		if want := 15*time.Minute + 90*time.Minute + 3*time.Minute + time.Minute; requests[0].Duration != want {
			t.Fatalf("mint duration = %v, want %v", requests[0].Duration, want)
		}
	})

	t.Run("an explicit timeout sets the execution window", func(t *testing.T) {
		h := newHarnessWithTTL(t, 90*time.Minute)
		body := `{"workspace_id":"ws-1","project_id":"proj-1","spec_id":"spec-1","agent":"coder","model":"deepseek-chat","timeout_seconds":120}`
		rec := h.do(t, "POST", "/v1/runs", userToken, body, "idem-timeout")
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
		}
		requests := h.keys.generateRequests()
		if len(requests) != 1 {
			t.Fatalf("mint calls = %d, want 1", len(requests))
		}
		if want := 15*time.Minute + 2*time.Minute + 3*time.Minute + time.Minute; requests[0].Duration != want {
			t.Fatalf("mint duration = %v, want %v", requests[0].Duration, want)
		}
		started := h.workflow.started()
		if len(started) != 1 || started[0].Timeout != 2*time.Minute {
			t.Fatalf("workflow timeouts = %v, want the 2m execution window", timeouts(started))
		}
	})
}

func TestCreateRunKeyLifetimeCoversStartup(t *testing.T) {
	const startup = 5 * time.Minute
	h := newHarnessWithStartup(t, startup)
	body := `{"workspace_id":"ws-1","project_id":"proj-1","spec_id":"spec-1","agent":"coder","model":"deepseek-chat","timeout_seconds":120}`

	rec := h.do(t, "POST", "/v1/runs", userToken, body, "idem-startup")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}

	requests := h.keys.generateRequests()
	if len(requests) != 1 {
		t.Fatalf("mint calls = %d, want 1", len(requests))
	}
	if want := startup + 2*time.Minute + 3*time.Minute + time.Minute; requests[0].Duration != want {
		t.Fatalf("mint duration = %v, want startup %v + execution 2m + margin 3m + revoke 1m = %v", requests[0].Duration, startup, want)
	}

	// The longer key must not lengthen the run: the workflow still gets the
	// execution timeout alone, counted from running.
	started := h.workflow.started()
	if len(started) != 1 || started[0].Timeout != 2*time.Minute {
		t.Fatalf("workflow timeouts = %v, want the 2m execution window", timeouts(started))
	}
}

func timeouts(started []runs.StartRequest) []time.Duration {
	out := make([]time.Duration, len(started))
	for i, start := range started {
		out[i] = start.Timeout
	}
	return out
}

func TestCreateRunKeyMintingFailure(t *testing.T) {
	h := newHarness(t)
	h.keys.generateErr = errors.New("proxy unavailable")

	rec := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-1")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body %s", rec.Code, rec.Body.String())
	}
	if got := len(h.workflow.started()); got != 0 {
		t.Fatalf("workflow starts = %d, want 0", got)
	}
}

func TestCreateRunWorkflowStartFailureRevokesKey(t *testing.T) {
	h := newHarness(t)
	h.workflow.startErr = errors.New("temporal unavailable")

	rec := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-start-fail")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body %s", rec.Code, rec.Body.String())
	}

	_, _, deleted := h.keys.stats()
	if len(deleted) != 1 {
		t.Fatalf("delete calls = %d, want the minted key revoked once", len(deleted))
	}
	if deleted[0] == "" {
		t.Fatal("deleted key is empty")
	}

	// The failed run must not be replayed: a retry with the same
	// Idempotency-Key has to mint a new key and start a fresh workflow.
	h.workflow.startErr = nil
	retry := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-start-fail")
	if retry.Code != http.StatusCreated {
		t.Fatalf("retry status = %d, want 201; body %s", retry.Code, retry.Body.String())
	}
	generated, _, _ := h.keys.stats()
	if generated != 2 {
		t.Fatalf("keys generated = %d, want 2 (the failed attempt and the retry)", generated)
	}
	if got := len(h.workflow.started()); got != 1 {
		t.Fatalf("workflow starts = %d, want 1 after the retry", got)
	}
}

func TestCreateRunConcurrentReplayNeverReturnsUnownedRun(t *testing.T) {
	h := newHarness(t)
	h.workflow.startEntered = make(chan struct{})
	h.workflow.startRelease = make(chan struct{})
	// Only the first start fails; the retry must mint and start its own run.
	h.workflow.startErrs = []error{errors.New("temporal unavailable")}

	firstCh := make(chan *httptest.ResponseRecorder, 1)
	secondCh := make(chan *httptest.ResponseRecorder, 1)

	go func() {
		firstCh <- h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-concurrent")
	}()
	select {
	case <-h.workflow.startEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("first create never reached Workflow.Start")
	}

	go func() {
		secondCh <- h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-concurrent")
	}()

	// The replay must wait for the first attempt's outcome or answer only for
	// a run whose workflow exists. Under the old code it answered 201 here,
	// while the first Start was still blocked.
	var early *httptest.ResponseRecorder
	select {
	case early = <-secondCh:
	case <-time.After(200 * time.Millisecond):
	}
	close(h.workflow.startRelease)

	first := <-firstCh
	second := early
	if second == nil {
		second = <-secondCh
	}

	if early != nil {
		t.Fatal("the replay answered while the first create was still inside Workflow.Start")
	}
	if first.Code != http.StatusInternalServerError {
		t.Fatalf("first create status = %d, want 500; body %s", first.Code, first.Body.String())
	}
	if second.Code != http.StatusCreated {
		t.Fatalf("retry status = %d, want 201; body %s", second.Code, second.Body.String())
	}
	started := h.workflow.started()
	if len(started) != 1 {
		t.Fatalf("workflow starts = %d, want 1 (the retry's run)", len(started))
	}
	if got := decode(t, second)["id"]; got != started[0].Run.ID {
		t.Fatalf("201 run id = %v, want the started run %q", got, started[0].Run.ID)
	}
}

func TestCreateRunStartFailureAfterRevokeErrorAllowsFreshRetry(t *testing.T) {
	h := newHarness(t)
	h.workflow.startErr = errors.New("temporal unavailable")
	h.keys.deleteErr = errors.New("proxy unavailable")

	first := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-start-revoke-fail")
	if first.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body %s", first.Code, first.Body.String())
	}
	if got := len(h.workflow.started()); got != 0 {
		t.Fatalf("workflow starts = %d, want 0", got)
	}

	// The key could not be revoked, so its run stays so the key remains
	// discoverable. The idempotency outcome must still be released: a retry
	// with the same key and body starts a fresh run, never replays the one
	// without a workflow.
	requests := h.keys.generateRequests()
	if len(requests) != 1 {
		t.Fatalf("mint calls = %d, want 1", len(requests))
	}
	oldID := strings.TrimPrefix(requests[0].Alias, "run-")
	if _, err := h.store.Get(context.Background(), oldID); err != nil {
		t.Fatalf("failed start run record error = %v, want it kept for the unrevoked key", err)
	}

	h.workflow.startErr = nil
	h.keys.deleteErr = nil
	retry := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-start-revoke-fail")
	if retry.Code != http.StatusCreated {
		t.Fatalf("retry status = %d, want 201; body %s", retry.Code, retry.Body.String())
	}
	generated, _, deleted := h.keys.stats()
	if generated != 2 {
		t.Fatalf("keys generated = %d, want 2", generated)
	}
	if len(deleted) != 1 {
		t.Fatalf("delete calls = %d, want 1", len(deleted))
	}
	if got := len(h.workflow.started()); got != 1 {
		t.Fatalf("workflow starts = %d, want 1 after the retry", got)
	}
}

func TestCreateRunRecordsOneCreateOutcome(t *testing.T) {
	h := newHarness(t)

	resp := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-metrics")
	if resp.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", resp.Code, resp.Body.String())
	}

	want := `
# HELP agentarch_run_creates_total Run create attempts by outcome.
# TYPE agentarch_run_creates_total counter
agentarch_run_creates_total{outcome="created"} 1
`
	if err := testutil.GatherAndCompare(h.metrics.Gatherer(), strings.NewReader(want),
		"agentarch_run_creates_total"); err != nil {
		t.Fatal(err)
	}
	if got := histogramSamples(t, h.metrics, "agentarch_run_create_duration_seconds"); got != 1 {
		t.Fatalf("create duration observations = %d, want 1", got)
	}
}

func TestCreateRunRejectsAreCountedWithoutRecordingTheAttempt(t *testing.T) {
	h := newHarness(t)

	// An invalid body is one attempt with its own outcome; it must not be
	// counted as a created run.
	bad := h.do(t, "POST", "/v1/runs", userToken, `{"workspace_id":"ws-1"}`, "idem-invalid")
	if bad.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body %s", bad.Code, bad.Body.String())
	}

	want := `
# HELP agentarch_run_creates_total Run create attempts by outcome.
# TYPE agentarch_run_creates_total counter
agentarch_run_creates_total{outcome="invalid"} 1
`
	if err := testutil.GatherAndCompare(h.metrics.Gatherer(), strings.NewReader(want),
		"agentarch_run_creates_total"); err != nil {
		t.Fatal(err)
	}
}

func TestRoutesRecordStatusWithFixedRouteNames(t *testing.T) {
	h := newHarness(t)

	// Unknown run: getRun answers 404 with its own route label, never the
	// request path, so cardinality cannot grow with client input.
	missing := h.do(t, "GET", "/v1/runs/does-not-exist", userToken, "", "")
	if missing.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body %s", missing.Code, missing.Body.String())
	}
	// No credentials: the wrapper records the rejection too.
	unauthorized := h.do(t, "GET", "/v1/runs/anything", "", "", "")
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body %s", unauthorized.Code, unauthorized.Body.String())
	}

	want := `
# HELP agentarch_http_requests_total HTTP requests by route, method, and status.
# TYPE agentarch_http_requests_total counter
agentarch_http_requests_total{method="GET",route="getRun",status="Not Found"} 1
agentarch_http_requests_total{method="GET",route="getRun",status="Unauthorized"} 1
`
	if err := testutil.GatherAndCompare(h.metrics.Gatherer(), strings.NewReader(want),
		"agentarch_http_requests_total"); err != nil {
		t.Fatal(err)
	}
}

// histogramSamples sums a family's observations; these tests use one series.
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

// withFields appends JSON members to the minimal valid create body.
func withFields(fields string) string {
	return bodyWithoutModel[:len(bodyWithoutModel)-1] + "," + fields + "}"
}

func TestCreateRunPolicyEffectiveDefaults(t *testing.T) {
	h := newHarness(t)
	h.factory.setPolicy(&factory.Policy{
		Timeout:   &factory.TimeoutPolicy{DefaultSeconds: ptr(300), MaxSeconds: ptr(3600)},
		BudgetUSD: &factory.BudgetPolicy{Default: ptr(0.25), Max: ptr(2.0)},
	})

	rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-policy-defaults")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	created := decode(t, rec)
	if created["timeout_seconds"] != float64(300) {
		t.Fatalf("timeout_seconds = %v, want the workspace default 300", created["timeout_seconds"])
	}
	if created["budget_usd"] != 0.25 {
		t.Fatalf("budget_usd = %v, want the workspace default 0.25", created["budget_usd"])
	}

	starts := h.workflow.started()
	if len(starts) != 1 {
		t.Fatalf("workflow starts = %d, want 1", len(starts))
	}
	start := starts[0]
	if start.Timeout != 5*time.Minute {
		t.Fatalf("start timeout = %v, want 5m", start.Timeout)
	}
	if start.Run.TimeoutSeconds != 300 || start.Run.BudgetUSD != 0.25 {
		t.Fatalf("start run = %d/%v, want the effective 300/0.25",
			start.Run.TimeoutSeconds, start.Run.BudgetUSD)
	}
	if start.ApprovalTimeout != 0 {
		t.Fatalf("approval timeout = %v, want no gate", start.ApprovalTimeout)
	}

	requests := h.keys.generateRequests()
	if len(requests) != 1 || requests[0].MaxBudget != 0.25 {
		t.Fatalf("key requests = %+v, want the effective budget as the cap", requests)
	}
	// Startup (15m) + execution (5m) + the 3m create/scheduling margin + 1m
	// for the revoke.
	if want := testStartupTimeout + 5*time.Minute + 4*time.Minute; requests[0].Duration != want {
		t.Fatalf("key duration = %v, want %v", requests[0].Duration, want)
	}

	// A read echoes the effective values, not the policy tree.
	read := h.do(t, "GET", "/v1/runs/"+created["id"].(string), userToken, "", "")
	if read.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", read.Code)
	}
	echoed := decode(t, read)
	if echoed["timeout_seconds"] != float64(300) || echoed["budget_usd"] != 0.25 {
		t.Fatalf("GET timeout/budget = %v/%v, want 300/0.25",
			echoed["timeout_seconds"], echoed["budget_usd"])
	}
}

// A supplied value above the workspace cap is refused, never clamped, and a
// refusal creates no run: no key, no workflow, one policy_rejected outcome.
func TestCreateRunPolicyRefusesAboveTeamCap(t *testing.T) {
	tests := []struct {
		name   string
		policy *factory.Policy
		body   string
		detail string
		field  string
	}{
		{
			name: "timeout",
			policy: &factory.Policy{
				Timeout: &factory.TimeoutPolicy{DefaultSeconds: ptr(300), MaxSeconds: ptr(3600)},
			},
			body:   withFields(`"timeout_seconds":7200`),
			detail: `timeout_seconds 7200 exceeds workspace "ws-1" policy max_seconds 3600`,
			field:  "timeout_seconds",
		},
		{
			name:   "budget",
			policy: &factory.Policy{BudgetUSD: &factory.BudgetPolicy{Default: ptr(0.5), Max: ptr(2.0)}},
			body:   withFields(`"budget_usd":5`),
			detail: `budget_usd 5 exceeds workspace "ws-1" policy max 2`,
			field:  "budget_usd",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.factory.setPolicy(tt.policy)

			rec := h.do(t, "POST", "/v1/runs", userToken, tt.body, "idem-"+tt.name)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
			}
			if got := decode(t, rec)["detail"]; got != tt.detail {
				t.Fatalf("detail = %v, want %q", got, tt.detail)
			}
			if generated, _, _ := h.keys.stats(); generated != 0 {
				t.Fatalf("keys minted = %d, want none", generated)
			}
			if starts := h.workflow.started(); len(starts) != 0 {
				t.Fatalf("workflow starts = %d, want none", len(starts))
			}

			want := `
# HELP agentarch_run_creates_total Run create attempts by outcome.
# TYPE agentarch_run_creates_total counter
agentarch_run_creates_total{outcome="policy_rejected"} 1
`
			if err := testutil.GatherAndCompare(h.metrics.Gatherer(), strings.NewReader(want),
				"agentarch_run_creates_total"); err != nil {
				t.Fatal(err)
			}

			// The refusal names the workspace, field, requested and allowed
			// value in one log line, because there is no run id to look up.
			logged := h.logs.String()
			for _, want := range []string{
				`"workspace_id":"ws-1"`,
				`"field":"` + tt.field + `"`,
				`"requested":`,
				`"allowed":`,
				"run create refused by workspace policy",
			} {
				if !strings.Contains(logged, want) {
					t.Fatalf("log = %s, want %q", logged, want)
				}
			}
		})
	}
}

// The platform ceilings bind even when the workspace's own policy would allow
// the value, and even when the value came from a default rather than the
// request. A bad snapshot must not grant an unbounded run.
func TestCreateRunPolicyEnforcesPlatformCeilings(t *testing.T) {
	t.Run("a supplied timeout above the ceiling", func(t *testing.T) {
		h := newHarness(t)
		rec := h.do(t, "POST", "/v1/runs", userToken, withFields(`"timeout_seconds":100000`), "idem-ceiling")
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
		}
		want := `timeout_seconds 100000 exceeds the platform ceiling 86400`
		if got := decode(t, rec)["detail"]; got != want {
			t.Fatalf("detail = %v, want %q", got, want)
		}
		if generated, _, _ := h.keys.stats(); generated != 0 {
			t.Fatalf("keys minted = %d, want none", generated)
		}
	})

	t.Run("a lower configured ceiling binds a team-allowed value", func(t *testing.T) {
		h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
			d.PolicyMaxTimeoutSeconds = 600
		})
		h.factory.setPolicy(&factory.Policy{
			Timeout: &factory.TimeoutPolicy{MaxSeconds: ptr(3600)},
		})
		rec := h.do(t, "POST", "/v1/runs", userToken, withFields(`"timeout_seconds":900`), "idem-ceiling-600")
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
		}
		want := `timeout_seconds 900 exceeds the platform ceiling 600`
		if got := decode(t, rec)["detail"]; got != want {
			t.Fatalf("detail = %v, want %q", got, want)
		}
	})

	t.Run("a default above the ceiling is refused too", func(t *testing.T) {
		h := newHarness(t)
		// Publish rejects this tree; an older snapshot must still not grant
		// the value at create.
		h.factory.setPolicy(&factory.Policy{
			BudgetUSD: &factory.BudgetPolicy{Default: ptr(100.0), Max: ptr(100.0)},
		})
		rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-ceiling-default")
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
		}
		want := `budget_usd 100 exceeds the platform ceiling 50`
		if got := decode(t, rec)["detail"]; got != want {
			t.Fatalf("detail = %v, want %q", got, want)
		}
	})
}

// Publish now requires a default beside a max, but an older or hand-written
// snapshot may lack one. The effective value is still bounded: a timeout that
// would fall back to RUN_KEY_TTL over the max is refused, and a max budget
// with no default cannot hand out an uncapped key.
func TestCreateRunPolicyRefusesAnOldSnapshotOverMax(t *testing.T) {
	t.Run("timeout falls back above the max", func(t *testing.T) {
		h := newHarnessWithTTL(t, 90*time.Minute)
		h.factory.setPolicy(&factory.Policy{
			Timeout: &factory.TimeoutPolicy{MaxSeconds: ptr(3600)},
		})

		rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-old-timeout")
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
		}
		want := `timeout_seconds 5400 exceeds workspace "ws-1" policy max_seconds 3600`
		if got := decode(t, rec)["detail"]; got != want {
			t.Fatalf("detail = %v, want %q", got, want)
		}
		if generated, _, _ := h.keys.stats(); generated != 0 {
			t.Fatalf("keys minted = %d, want none", generated)
		}
		if starts := h.workflow.started(); len(starts) != 0 {
			t.Fatalf("workflow starts = %d, want none", len(starts))
		}
	})

	t.Run("timeout fallback within the max still runs", func(t *testing.T) {
		h := newHarnessWithTTL(t, 30*time.Minute)
		h.factory.setPolicy(&factory.Policy{
			Timeout: &factory.TimeoutPolicy{MaxSeconds: ptr(3600)},
		})

		rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-old-timeout-ok")
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
		}
		created := decode(t, rec)
		if created["timeout_seconds"] != float64(1800) {
			t.Fatalf("timeout_seconds = %v, want the 30m fallback", created["timeout_seconds"])
		}
	})

	t.Run("budget max with no default cannot uncap the key", func(t *testing.T) {
		h := newHarness(t)
		h.factory.setPolicy(&factory.Policy{
			BudgetUSD: &factory.BudgetPolicy{Max: ptr(2.0)},
		})

		rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-old-budget")
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
		}
		want := `budget_usd is required by workspace "ws-1" policy max 2; set budget_usd or add budget_usd.default to factory.yaml`
		if got := decode(t, rec)["detail"]; got != want {
			t.Fatalf("detail = %v, want %q", got, want)
		}
		if generated, _, _ := h.keys.stats(); generated != 0 {
			t.Fatalf("keys minted = %d, want none", generated)
		}
		if starts := h.workflow.started(); len(starts) != 0 {
			t.Fatalf("workflow starts = %d, want none", len(starts))
		}
	})
}

func TestCreateRunApprovalKeyLifetime(t *testing.T) {
	h := newHarness(t)
	h.factory.setPolicy(&factory.Policy{
		Timeout:  &factory.TimeoutPolicy{DefaultSeconds: ptr(600), MaxSeconds: ptr(3600)},
		Approval: &factory.ApprovalPolicy{Required: ptr(true), TimeoutSeconds: ptr(3600)},
	})

	rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-approval")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}

	starts := h.workflow.started()
	if len(starts) != 1 {
		t.Fatalf("workflow starts = %d, want 1", len(starts))
	}
	if starts[0].ApprovalTimeout != time.Hour {
		t.Fatalf("approval timeout = %v, want 1h", starts[0].ApprovalTimeout)
	}
	if starts[0].Timeout != 10*time.Minute {
		t.Fatalf("execution timeout = %v, want 10m", starts[0].Timeout)
	}

	requests := h.keys.generateRequests()
	if len(requests) != 1 {
		t.Fatalf("mint calls = %d, want 1", len(requests))
	}
	// approval (1h) + startup (15m) + execution (10m) + margin (3m) + revoke
	// (1m): the key must outlive the wait, or the pod starts with a dead key.
	want := time.Hour + testStartupTimeout + 10*time.Minute + 4*time.Minute
	if requests[0].Duration != want {
		t.Fatalf("key duration = %v, want %v", requests[0].Duration, want)
	}
}

// A required gate with no window is a malformed snapshot. It must refuse, not
// silently run unapproved.
func TestCreateRunApprovalWithoutAWindowIsRefused(t *testing.T) {
	h := newHarness(t)
	h.factory.setPolicy(&factory.Policy{
		Approval: &factory.ApprovalPolicy{Required: ptr(true)},
	})

	rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-approval-no-window")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
	}
	want := `workspace "ws-1" requires approval but defines no approval.timeout_seconds`
	if got := decode(t, rec)["detail"]; got != want {
		t.Fatalf("detail = %v, want %q", got, want)
	}
	if generated, _, _ := h.keys.stats(); generated != 0 {
		t.Fatalf("keys minted = %d, want none", generated)
	}
	if starts := h.workflow.started(); len(starts) != 0 {
		t.Fatalf("workflow starts = %d, want none", len(starts))
	}
}

func TestApproveRunSignalsTheDecision(t *testing.T) {
	tests := []struct {
		name     string
		decision string
		reason   string
	}{
		{name: "approve", decision: "approve"},
		{name: "reject", decision: "reject", reason: "budget too high"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.seed(t, testRunID, runs.StatusWaitingForApproval)

			body := fmt.Sprintf(`{"decision":%q,"reason":%q}`, tt.decision, tt.reason)
			rec := h.do(t, "POST", "/v1/runs/"+testRunID+"/approval", userToken, body, "")
			if rec.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202; body %s", rec.Code, rec.Body.String())
			}
			if got := decode(t, rec)["status"]; got != "waiting_for_approval" {
				t.Fatalf("status = %v, want the run's current state", got)
			}

			calls := h.workflow.approvalCalls()
			if len(calls) != 1 {
				t.Fatalf("approval signals = %d, want 1", len(calls))
			}
			if calls[0].RunID != testRunID ||
				calls[0].Decision != runs.ApprovalDecision(tt.decision) ||
				calls[0].Reason != tt.reason {
				t.Fatalf("approval call = %+v, want %s/%s", calls[0], tt.decision, tt.reason)
			}
		})
	}
}

func TestApproveRunValidation(t *testing.T) {
	h := newHarness(t)
	h.seed(t, testRunID, runs.StatusWaitingForApproval)

	tests := []struct {
		name string
		path string
		body string
		want int
	}{
		{
			name: "unknown run",
			path: "/v1/runs/22222222-2222-4222-8222-222222222222/approval",
			body: `{"decision":"approve"}`,
			want: http.StatusNotFound,
		},
		{
			name: "missing decision",
			path: "/v1/runs/" + testRunID + "/approval",
			body: `{"reason":"ok"}`,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "unknown decision",
			path: "/v1/runs/" + testRunID + "/approval",
			body: `{"decision":"maybe"}`,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "unknown field",
			path: "/v1/runs/" + testRunID + "/approval",
			body: `{"decision":"approve","approved_by":"me"}`,
			want: http.StatusUnprocessableEntity,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := h.do(t, "POST", tt.path, userToken, tt.body, "")
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tt.want, rec.Body.String())
			}
		})
	}
	if calls := h.workflow.approvalCalls(); len(calls) != 0 {
		t.Fatalf("approval signals = %d, want none for rejected requests", len(calls))
	}
}

func TestApproveRunRequiresAWaitingRun(t *testing.T) {
	t.Run("terminal run", func(t *testing.T) {
		h := newHarness(t)
		h.seed(t, testRunID, runs.StatusSucceeded)
		rec := h.do(t, "POST", "/v1/runs/"+testRunID+"/approval", userToken, `{"decision":"approve"}`, "")
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409; body %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("running run", func(t *testing.T) {
		h := newHarness(t)
		h.seed(t, testRunID, runs.StatusRunning)
		rec := h.do(t, "POST", "/v1/runs/"+testRunID+"/approval", userToken, `{"decision":"approve"}`, "")
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409; body %s", rec.Code, rec.Body.String())
		}
		if got := decode(t, rec)["detail"]; got != "run is not waiting for approval" {
			t.Fatalf("detail = %v, want the gate named", got)
		}
	})
}

func TestRunConfigSourceIsPinnedAndEchoed(t *testing.T) {
	const (
		repository = "https://github.com/acme/agentarch-config.git"
		commit     = "0123456789abcdef0123456789abcdef01234567"
	)
	h := newHarness(t)
	h.factory.setProvenance(factory.Provenance{Repository: repository, Commit: commit})

	rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-source")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	created := decode(t, rec)
	source, ok := created["config_source"].(map[string]any)
	if !ok {
		t.Fatalf("create config_source = %v, want an object", created["config_source"])
	}
	if source["repository"] != repository || source["commit"] != commit {
		t.Fatalf("create config_source = %v, want %s@%s", source, repository, commit)
	}

	starts := h.workflow.started()
	if len(starts) != 1 {
		t.Fatalf("workflow starts = %d, want 1", len(starts))
	}
	pinned := starts[0].Run.ConfigSource
	if pinned == nil || pinned.Repository != repository || pinned.Commit != commit {
		t.Fatalf("workflow config source = %+v, want %s@%s", pinned, repository, commit)
	}

	read := h.do(t, "GET", "/v1/runs/"+created["id"].(string), userToken, "", "")
	if read.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", read.Code)
	}
	echoed, ok := decode(t, read)["config_source"].(map[string]any)
	if !ok || echoed["repository"] != repository || echoed["commit"] != commit {
		t.Fatalf("GET config_source = %v, want it echoed", echoed)
	}
}

// An older snapshot has no provenance annotations. The run omits the field
// rather than inventing values, and the create body never accepts it.
func TestRunConfigSourceOmittedWithoutProvenance(t *testing.T) {
	h := newHarness(t)
	rec := h.do(t, "POST", "/v1/runs", userToken, bodyWithoutModel, "idem-no-source")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	created := decode(t, rec)
	if _, ok := created["config_source"]; ok {
		t.Fatalf("create config_source = %v, want it omitted", created["config_source"])
	}

	read := h.do(t, "GET", "/v1/runs/"+created["id"].(string), userToken, "", "")
	if _, ok := decode(t, read)["config_source"]; ok {
		t.Fatal("GET invented a config_source")
	}
}

func TestCreateRunDoesNotAcceptReadOnlyAuditFields(t *testing.T) {
	for _, field := range []string{"config_source", "approved_by"} {
		t.Run(field, func(t *testing.T) {
			h := newHarness(t)
			body := withFields(fmt.Sprintf(`%q:{"repository":"x","commit":"y"}`, field))
			if field == "approved_by" {
				body = withFields(`"approved_by":"someone"`)
			}
			rec := h.do(t, "POST", "/v1/runs", userToken, body, "idem-readonly-"+field)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
			}
			if generated, _, _ := h.keys.stats(); generated != 0 {
				t.Fatalf("keys minted = %d, want none", generated)
			}
			if starts := h.workflow.started(); len(starts) != 0 {
				t.Fatalf("workflow starts = %d, want none", len(starts))
			}
		})
	}
}
