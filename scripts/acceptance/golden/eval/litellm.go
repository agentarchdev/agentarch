package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// KeyManager mints one scoped key per run, reads its spend, and deletes it.
// The key value is never logged or stored in a run record.
type KeyManager interface {
	Mint(ctx context.Context, runID string, maxBudgetUSD float64) (string, error)
	Spend(ctx context.Context, key string) (float64, error)
	Reap(ctx context.Context, key string) error
}

// LiteLLM is a KeyManager for the local LiteLLM admin API (make dev-litellm).
type LiteLLM struct {
	BaseURL   string
	MasterKey string
	HTTP      *http.Client
}

// NewLiteLLM builds an admin client. masterKey is required and must come from
// the environment, never from a file in the repository.
func NewLiteLLM(baseURL, masterKey string) (*LiteLLM, error) {
	if strings.TrimSpace(baseURL) == "" {
		return nil, fmt.Errorf("LiteLLM admin URL is required")
	}
	if strings.TrimSpace(masterKey) == "" {
		return nil, fmt.Errorf("LITELLM_MASTER_KEY is not set")
	}
	return &LiteLLM{
		BaseURL:   strings.TrimRight(baseURL, "/"),
		MasterKey: masterKey,
		HTTP:      &http.Client{Timeout: 20 * time.Second},
	}, nil
}

// Mint creates a virtual key capped at maxBudgetUSD for one run.
func (l *LiteLLM) Mint(ctx context.Context, runID string, maxBudgetUSD float64) (string, error) {
	payload := map[string]any{
		"key_alias":  "golden-" + runID,
		"max_budget": maxBudgetUSD,
		"metadata":   map[string]any{"golden_run": runID},
	}
	raw, err := l.do(ctx, http.MethodPost, "/key/generate", payload)
	if err != nil {
		return "", fmt.Errorf("mint run key: %w", err)
	}
	var decoded struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return "", fmt.Errorf("decode minted key: %w", err)
	}
	if strings.TrimSpace(decoded.Key) == "" {
		return "", fmt.Errorf("LiteLLM returned no key")
	}
	return decoded.Key, nil
}

// Spend reads the spend recorded for one key.
func (l *LiteLLM) Spend(ctx context.Context, key string) (float64, error) {
	endpoint := "/key/info?key=" + url.QueryEscape(key)
	raw, err := l.do(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, fmt.Errorf("read run spend: %w", err)
	}
	var decoded struct {
		Spend float64 `json:"spend"`
		Info  struct {
			Spend float64 `json:"spend"`
		} `json:"info"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return 0, fmt.Errorf("decode run spend: %w", err)
	}
	if decoded.Spend != 0 {
		return decoded.Spend, nil
	}
	return decoded.Info.Spend, nil
}

// Reap deletes the run key.
func (l *LiteLLM) Reap(ctx context.Context, key string) error {
	_, err := l.do(ctx, http.MethodPost, "/key/delete", map[string]any{"keys": []string{key}})
	if err != nil {
		return fmt.Errorf("delete run key: %w", err)
	}
	return nil
}

func (l *LiteLLM) do(ctx context.Context, method, endpoint string, payload any) ([]byte, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, l.BaseURL+endpoint, body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+l.MasterKey)
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := l.HTTP.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: %s: %s", method, endpoint, response.Status, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}
