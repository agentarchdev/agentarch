package leaderturn

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// answerServer serves one OpenAI-compatible completion carrying decision.
func answerServer(t *testing.T, decision string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + quote(decision) + `}}],
			"usage":{"prompt_tokens":120,"completion_tokens":45}}`))
	}))
	t.Cleanup(server.Close)
	return server
}

// captured is what the server saw, so assertions run on the test goroutine.
type captured struct {
	mu       sync.Mutex
	path     string
	auth     string
	model    string
	temp     float64
	messages []chatMessage
}

func capturingServer(t *testing.T, decision string) (*httptest.Server, *captured) {
	t.Helper()
	seen := &captured{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request chatRequest
		_ = json.NewDecoder(r.Body).Decode(&request)
		seen.mu.Lock()
		seen.path = r.URL.Path
		seen.auth = r.Header.Get("Authorization")
		seen.model = request.Model
		seen.temp = request.Temperature
		seen.messages = request.Messages
		seen.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + quote(decision) + `}}],
			"usage":{"prompt_tokens":120,"completion_tokens":45}}`))
	}))
	t.Cleanup(server.Close)
	return server, seen
}

func quote(s string) string {
	encoded, _ := json.Marshal(s)
	return string(encoded)
}

func TestModelParsesAFencedDecision(t *testing.T) {
	payload, _ := json.Marshal(validDecision())
	server, seen := capturingServer(t, "```json\n"+string(payload)+"\n```")
	model, err := NewModel(ModelConfig{BaseURL: server.URL + "/v1", Client: server.Client()})
	if err != nil {
		t.Fatalf("NewModel() unexpected error: %v", err)
	}
	brief := NewBrief(BriefInput{Card: Card{Title: "Move the widget"}})
	decision, usage, err := model.Decide(
		context.Background(), brief, "deepseek-flash", "workspace prompt: be brief", "sk-turn")
	if err != nil {
		t.Fatalf("Decide() unexpected error: %v", err)
	}
	if decision.Kind != KindPlan || decision.Plan == nil || len(decision.Plan.Tasks) != 2 {
		t.Fatalf("decision = %+v, want the plan the model answered", decision)
	}
	if usage.PromptTokens != 120 || usage.CompletionTokens != 45 {
		t.Fatalf("usage = %+v, want the provider's tokens", usage)
	}
	if seen.path != "/v1/chat/completions" {
		t.Fatalf("path = %q, want the gateway's chat path", seen.path)
	}
	if seen.auth != "Bearer sk-turn" {
		t.Fatalf("Authorization = %q, want the turn's key", seen.auth)
	}
	if seen.model != "deepseek-flash" || seen.temp != 0 {
		t.Fatalf("model = %q, temperature = %v, want the pinned model at zero", seen.model, seen.temp)
	}
	if len(seen.messages) != 2 || seen.messages[0].Role != "system" {
		t.Fatalf("messages = %+v, want a system contract and one brief", seen.messages)
	}
	if !strings.Contains(seen.messages[0].Content, "workspace prompt") {
		t.Fatal("the system prompt does not carry the leader agent's instructions")
	}
	if !strings.Contains(seen.messages[1].Content, "Move the widget") {
		t.Fatalf("the brief does not carry the card title: %s", seen.messages[1].Content)
	}
}

// An answer that is not a decision is ErrBadAnswer, so the caller records a
// failed turn instead of retrying a call that will answer the same way.
func TestModelReportsAnUnreadableAnswer(t *testing.T) {
	server := answerServer(t, "I would start by reading the card.")
	model, err := NewModel(ModelConfig{BaseURL: server.URL + "/v1", Client: server.Client()})
	if err != nil {
		t.Fatalf("NewModel() unexpected error: %v", err)
	}
	_, _, err = model.Decide(context.Background(), NewBrief(BriefInput{}), "m", "", "sk-turn")
	if !errors.Is(err, ErrBadAnswer) {
		t.Fatalf("Decide() error = %v, want ErrBadAnswer", err)
	}
}

// A gateway error is a transport failure, not a bad answer: the two are
// recorded differently.
func TestModelReportsAGatewayError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"error":{"message":"budget exceeded","type":"auth"}}`))
	}))
	defer server.Close()
	model, err := NewModel(ModelConfig{BaseURL: server.URL + "/v1", Client: server.Client()})
	if err != nil {
		t.Fatalf("NewModel() unexpected error: %v", err)
	}
	_, _, err = model.Decide(context.Background(), NewBrief(BriefInput{}), "m", "", "sk-turn")
	if err == nil || !strings.Contains(err.Error(), "402") {
		t.Fatalf("Decide() error = %v, want one naming the status", err)
	}
	if errors.Is(err, ErrBadAnswer) {
		t.Fatal("a gateway error was reported as a bad answer")
	}
}

func TestNewModelNeedsAnEndpoint(t *testing.T) {
	if _, err := NewModel(ModelConfig{}); err == nil {
		t.Fatal("NewModel() accepted an empty endpoint")
	}
}
