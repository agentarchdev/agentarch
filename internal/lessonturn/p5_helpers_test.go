package lessonturn

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/rejection"
)

const validNoopAnswer = `{"kind":"noop","reason":"the rejection states no reusable rule"}`

const validLessonAnswer = `{"kind":"lesson","reason":"add the unknown-key test",
 "lesson":{"role":"writer","trigger":"pr_changes_requested",
  "applies_to":{"stages":["development"],"paths":["internal/factory/**"]},
  "text":"When a loader change adds a key, add the unknown-key test beside it.","expires_in_days":90,"supersedes":""}}`

type lessonCapture struct {
	mu        sync.Mutex
	calls     int
	path      string
	auth      string
	model     string
	temp      float64
	maxTokens int
	messages  []chatMessage
}

type lessonCaptureSnapshot struct {
	calls     int
	path      string
	auth      string
	model     string
	temp      float64
	maxTokens int
	messages  []chatMessage
}

func (c *lessonCapture) snapshot() lessonCaptureSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return lessonCaptureSnapshot{
		calls:     c.calls,
		path:      c.path,
		auth:      c.auth,
		model:     c.model,
		temp:      c.temp,
		maxTokens: c.maxTokens,
		messages:  append([]chatMessage(nil), c.messages...),
	}
}

func quoteJSON(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// newLessonServer serves one OpenAI-compatible completion carrying answer.
func newLessonServer(t *testing.T, answer string) (*httptest.Server, *lessonCapture) {
	t.Helper()
	seen := &lessonCapture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request chatRequest
		_ = json.NewDecoder(r.Body).Decode(&request)
		seen.mu.Lock()
		seen.calls++
		seen.path = r.URL.Path
		seen.auth = r.Header.Get("Authorization")
		seen.model = request.Model
		seen.temp = request.Temperature
		seen.maxTokens = request.MaxTokens
		seen.messages = request.Messages
		seen.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"req-lesson-1","choices":[{"message":{"content":` +
			quoteJSON(answer) + `}}],"usage":{"prompt_tokens":120,"completion_tokens":45}}`))
	}))
	t.Cleanup(server.Close)
	return server, seen
}

func (f *workflowFixture) useTurn(t *testing.T, answer string, keys *fakeLessonKeys) {
	t.Helper()
	if keys == nil {
		keys = &fakeLessonKeys{spend: 0.0123}
	}
	f.keys = keys
	f.turn, f.capture = newTurnForTest(t, answer, keys, func() time.Time { return testNow })
}

func newTurnForTest(
	t *testing.T, answer string, keys *fakeLessonKeys, now func() time.Time,
) (*Turn, *lessonCapture) {
	t.Helper()
	server, seen := newLessonServer(t, answer)
	model, err := NewModel(ModelConfig{
		BaseURL: server.URL + "/v1",
		Name:    "deepseek-flash",
		Client:  server.Client(),
	})
	if err != nil {
		t.Fatalf("NewModel() unexpected error: %v", err)
	}
	if keys == nil {
		keys = &fakeLessonKeys{spend: 0.0123}
	}
	if now == nil {
		now = func() time.Time { return testNow }
	}
	return &Turn{Model: model, Keys: keys, Now: now}, seen
}

type fakeLessonKeys struct {
	mu           sync.Mutex
	requests     []litellm.GenerateRequest
	minted       []string
	deleted      []string
	generateErr  error
	infoErr      error
	delErr       error
	spend        float64
	logged       map[string]float64
	spendErr     error
	spendLookup  []string
	infoCalls    int
	deleteCalls  int
	generateCall int
}

func (f *fakeLessonKeys) Generate(_ context.Context, req litellm.GenerateRequest) (litellm.Generated, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.generateCall++
	f.requests = append(f.requests, req)
	if f.generateErr != nil {
		return litellm.Generated{}, f.generateErr
	}
	key := "sk-lesson-secret-" + req.Alias
	f.minted = append(f.minted, key)
	return litellm.Generated{Key: key, Alias: req.Alias, Expires: time.Now().Add(req.Duration)}, nil
}

func (f *fakeLessonKeys) Info(_ context.Context, _ string) (litellm.KeyInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.infoCalls++
	if f.infoErr != nil {
		return litellm.KeyInfo{}, f.infoErr
	}
	return litellm.KeyInfo{Spend: f.spend, MaxBudget: TurnBudgetUSD}, nil
}

func (f *fakeLessonKeys) Spend(_ context.Context, req litellm.SpendRequest) (litellm.SpendRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spendLookup = append(f.spendLookup, req.RequestID)
	if f.spendErr != nil {
		return litellm.SpendRecord{}, f.spendErr
	}
	usd, ok := f.logged[req.RequestID]
	if !ok {
		return litellm.SpendRecord{}, nil
	}
	return litellm.SpendRecord{Found: true, USD: usd, RequestID: req.RequestID}, nil
}

func (f *fakeLessonKeys) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	if f.delErr != nil {
		return f.delErr
	}
	f.deleted = append(f.deleted, key)
	return nil
}

func (f *fakeLessonKeys) snapshot() (requests []litellm.GenerateRequest, minted, deleted []string, infoCalls, deleteCalls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]litellm.GenerateRequest(nil), f.requests...),
		append([]string(nil), f.minted...),
		append([]string(nil), f.deleted...),
		f.infoCalls, f.deleteCalls
}

type memOutcomes struct {
	mu       sync.Mutex
	outcomes map[string]rejection.Outcome
	list     []rejection.Outcome
	err      error
	getErr   error
}

func newMemOutcomes() *memOutcomes {
	return &memOutcomes{outcomes: make(map[string]rejection.Outcome)}
}

func (m *memOutcomes) RecordOutcome(_ context.Context, outcome rejection.Outcome) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return false, m.err
	}
	if err := outcome.Validate(); err != nil {
		return false, err
	}
	if _, exists := m.outcomes[outcome.RejectionID]; exists {
		return false, nil
	}
	m.outcomes[outcome.RejectionID] = outcome
	m.list = append(m.list, outcome)
	return true, nil
}

func (m *memOutcomes) GetOutcome(_ context.Context, rejectionID string) (rejection.Outcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getErr != nil {
		return rejection.Outcome{}, m.getErr
	}
	outcome, ok := m.outcomes[rejectionID]
	if !ok {
		return rejection.Outcome{}, fmt.Errorf("%w: outcome for rejection %q", rejection.ErrNotFound, rejectionID)
	}
	return outcome, nil
}

func (m *memOutcomes) outcome(id string) (rejection.Outcome, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	outcome, ok := m.outcomes[id]
	return outcome, ok
}

func (m *memOutcomes) all() []rejection.Outcome {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]rejection.Outcome(nil), m.list...)
}

func (m *memOutcomes) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.list)
}
