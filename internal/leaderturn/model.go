package leaderturn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Model-call constants. The turn is one request: it either returns a decision
// or it fails, and a failed turn is recorded instead of retried, so a slow or
// broken gateway cannot bill the card twice.
const (
	// DefaultTurnTimeout bounds one model call.
	DefaultTurnTimeout = 90 * time.Second
	// DefaultMaxOutputTokens bounds the answer. A plan of the largest allowed
	// size fits well inside it.
	DefaultMaxOutputTokens = 2048
	// maxAnswerBytes bounds the whole response body read from the gateway.
	maxAnswerBytes = 256 << 10
)

// ErrBadAnswer reports a model answer this platform cannot read as a decision.
// It is never wrapped by the transport, so a caller can record it as a failed
// turn rather than as a gateway outage.
var ErrBadAnswer = errors.New("leaderturn: the model did not return a readable decision")

// ModelConfig pins the endpoint one control plane calls. The model name and the
// instructions arrive per turn, because they belong to the card's pinned squad.
type ModelConfig struct {
	// BaseURL is the OpenAI-compatible base, for example
	// http://agentgateway.agentgateway-system.svc/v1.
	BaseURL string
	// Timeout bounds one call. Zero means DefaultTurnTimeout.
	Timeout time.Duration
	// MaxOutputTokens bounds the answer. Zero means DefaultMaxOutputTokens.
	MaxOutputTokens int
	// Client overrides the HTTP client. Tests point it at an httptest server.
	Client *http.Client
}

// Model is the leader's one call. It holds no credential: the key is minted per
// turn and passed in.
type Model struct {
	url             string
	client          *http.Client
	maxOutputTokens int
}

// NewModel validates the endpoint and returns the call.
func NewModel(cfg ModelConfig) (*Model, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		return nil, errors.New("leaderturn: the gateway base URL is required")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTurnTimeout
	}
	maxOutput := cfg.MaxOutputTokens
	if maxOutput <= 0 {
		maxOutput = DefaultMaxOutputTokens
	}
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	return &Model{
		url:             strings.TrimRight(base, "/") + "/chat/completions",
		client:          client,
		maxOutputTokens: maxOutput,
	}, nil
}

// Usage is what the provider reported for the call. Spend is read separately
// from the key, which is the priced number.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	// RequestID is the proxy's id for this call, which is what prices it in the
	// spend log once the bookkeeping catches up.
	RequestID string
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
}

type chatResponse struct {
	ID      string `json:"id"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// Decide makes the turn's one model call and returns the decision it carries.
// A transport failure is returned as an error; an answer that is not a decision
// is ErrBadAnswer, because the two are recorded differently.
func (m *Model) Decide(ctx context.Context, brief Brief, model, instructions, apiKey string) (Decision, Usage, error) {
	payload, err := json.Marshal(brief)
	if err != nil {
		return Decision{}, Usage{}, fmt.Errorf("leaderturn: encode brief: %w", err)
	}
	request := chatRequest{
		Model: model,
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt(instructions)},
			{Role: "user", Content: "Brief:\n" + string(payload)},
		},
		// Zero temperature: a plan is a decision, not a draft.
		Temperature: 0,
		MaxTokens:   m.maxOutputTokens,
	}
	body, err := json.Marshal(request)
	if err != nil {
		return Decision{}, Usage{}, fmt.Errorf("leaderturn: encode request: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, m.url, bytes.NewReader(body))
	if err != nil {
		return Decision{}, Usage{}, fmt.Errorf("leaderturn: build request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+apiKey)

	response, err := m.client.Do(httpRequest)
	if err != nil {
		return Decision{}, Usage{}, fmt.Errorf("leaderturn: call the gateway: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(response.Body, maxAnswerBytes))
	if err != nil {
		return Decision{}, Usage{}, fmt.Errorf("leaderturn: read the gateway answer: %w", err)
	}

	var decoded chatResponse
	if err := json.Unmarshal(answer, &decoded); err != nil {
		return Decision{}, Usage{}, fmt.Errorf("%w: the answer is not JSON (status %d)", ErrBadAnswer, response.StatusCode)
	}
	if response.StatusCode != http.StatusOK {
		detail := ""
		if decoded.Error != nil {
			detail = ": " + cut(decoded.Error.Message, MaxReasonChars)
		}
		return Decision{}, Usage{}, fmt.Errorf("leaderturn: the gateway answered %d%s", response.StatusCode, detail)
	}
	if decoded.Error != nil {
		return Decision{}, Usage{}, fmt.Errorf("leaderturn: the gateway answered an error: %s",
			cut(decoded.Error.Message, MaxReasonChars))
	}
	if len(decoded.Choices) == 0 || strings.TrimSpace(decoded.Choices[0].Message.Content) == "" {
		return Decision{}, Usage{}, fmt.Errorf("%w: the answer carried no content", ErrBadAnswer)
	}
	usage := Usage{
		PromptTokens:     decoded.Usage.PromptTokens,
		CompletionTokens: decoded.Usage.CompletionTokens,
		RequestID:        decoded.ID,
	}
	decision, err := parseDecision(decoded.Choices[0].Message.Content)
	if err != nil {
		return Decision{}, usage, err
	}
	return decision, usage, nil
}

// parseDecision reads the JSON object out of an answer. Models wrap JSON in a
// fence or a sentence often enough that stripping to the outermost braces is
// part of parsing, not a repair of a wrong answer.
func parseDecision(content string) (Decision, error) {
	text := strings.TrimSpace(content)
	if fenced, ok := strings.CutPrefix(text, "```"); ok {
		text = strings.TrimPrefix(fenced, "json")
		if end := strings.LastIndex(text, "```"); end >= 0 {
			text = text[:end]
		}
		text = strings.TrimSpace(text)
	}
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return Decision{}, fmt.Errorf("%w: no JSON object in the answer", ErrBadAnswer)
	}
	var decision Decision
	if err := json.Unmarshal([]byte(text[start:end+1]), &decision); err != nil {
		return Decision{}, fmt.Errorf("%w: %v", ErrBadAnswer, err)
	}
	return decision, nil
}

// systemPrompt is the fixed contract plus the leader agent's own trusted
// instructions. The contract is last, so a workspace prompt cannot relax the
// rules by describing a different output shape.
func systemPrompt(instructions string) string {
	instructions = cut(instructions, MaxInstructionsChars)
	if instructions == "" {
		return contract
	}
	return instructions + "\n\n" + contract
}

const contract = `You are the leader of a squad working one card on a board.

You have no tools. You cannot read a file, move a card, run a command or ask a
follow-up question outside the decision itself. Everything you know is in the
brief, and the only thing you produce is one JSON decision.

Return exactly one JSON object and nothing else. A plan decision looks like:

{"kind":"plan","reason":"one sentence",
 "plan":{"summary":"what the plan achieves",
         "tasks":[{"key":"stable-short-key","title":"what to do",
                   "body":"context the worker needs","role":"a role from the roster",
                   "acceptance":"how a person knows it is done",
                   "depends_on":["another-task-key"],"budget_usd":0.0,
                   "stage":"a configured column name or empty"}]}}

An ask decision asks a person one bounded question with ordered options:

{"kind":"ask","reason":"why this is needed",
 "question":{"prompt":"the question",
             "options":[{"id":"option-a","label":"short label",
                         "detail":"optional context"}],
             "allow_other":false}}

Rules the platform enforces, so a decision that breaks one is refused whole:
- "kind" is "plan", "noop" or "ask". Use "noop" when no work is needed, and say why.
- Use "ask" only when a person's choice is genuinely needed; it needs a prompt
  and two to eight options with unique safe ids and labels.
- An ask decision may not carry a plan, and plan/noop may not carry a question.
- "prior_answers" in the brief records earlier questions, chosen options and
  reasons. Use those answers and reasons instead of re-asking what was already
  answered.
- Every task names a role that appears in the brief's roster.
- Task keys are unique, short and stable; dependencies name keys in this plan.
- The task count, the dependency depth and the total budget must stay under
  the caps in the brief's limits and budget.
- A task's optional stage must be a configured column.

Prefer few, clear tasks with testable acceptance statements.`
