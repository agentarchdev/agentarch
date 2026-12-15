package eval

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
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

// ModelFingerprint pins the effective LiteLLM model configuration observed
// before and after a sweep. The config digest covers the sanitized model
// entries returned by the admin API; secrets are removed before hashing.
type ModelFingerprint struct {
	ConfigDigest  string `json:"config_digest"`
	ResolvedModel string `json:"resolved_model"`
	DeploymentID  string `json:"deployment_id,omitempty"`
}

// Equal reports whether two fingerprints describe the same model config.
func (f ModelFingerprint) Equal(other ModelFingerprint) bool {
	return f.ConfigDigest == other.ConfigDigest &&
		f.ResolvedModel == other.ResolvedModel &&
		f.DeploymentID == other.DeploymentID
}

// Fingerprinter is implemented by key managers that can read the gateway's
// effective model configuration. The runner records the fingerprint before
// and after a sweep and aborts on drift.
type Fingerprinter interface {
	Fingerprint(ctx context.Context, model string) (ModelFingerprint, error)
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

// Fingerprint reads the effective LiteLLM model entries for model and hashes
// their sanitized configuration. It also records the resolved upstream model
// string and deployment id so a mid-sweep config or model version change is
// detectable.
func (l *LiteLLM) Fingerprint(ctx context.Context, model string) (ModelFingerprint, error) {
	raw, err := l.do(ctx, http.MethodGet, "/model/info", nil)
	if err != nil {
		return ModelFingerprint{}, fmt.Errorf("read LiteLLM model info: %w", err)
	}
	var decoded struct {
		Data []struct {
			ModelName     string         `json:"model_name"`
			LitellmParams map[string]any `json:"litellm_params"`
			ModelInfo     map[string]any `json:"model_info"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return ModelFingerprint{}, fmt.Errorf("decode LiteLLM model info: %w", err)
	}
	type entry struct {
		ModelName     string         `json:"model_name"`
		LitellmParams map[string]any `json:"litellm_params"`
		ModelInfo     map[string]any `json:"model_info"`
	}
	var matched []entry
	for _, item := range decoded.Data {
		if item.ModelName != model {
			continue
		}
		matched = append(matched, entry{
			ModelName:     item.ModelName,
			LitellmParams: sanitizeModelMap(item.LitellmParams),
			ModelInfo:     sanitizeModelMap(item.ModelInfo),
		})
	}
	if len(matched) == 0 {
		return ModelFingerprint{}, fmt.Errorf("LiteLLM /model/info has no entry for model %q", model)
	}
	sort.Slice(matched, func(i, j int) bool {
		left, _ := json.Marshal(matched[i])
		right, _ := json.Marshal(matched[j])
		return string(left) < string(right)
	})
	canonical, err := json.Marshal(matched)
	if err != nil {
		return ModelFingerprint{}, err
	}
	sum := sha256.Sum256(canonical)
	resolved := make(map[string]bool)
	deployments := make(map[string]bool)
	for _, item := range matched {
		if value, ok := item.LitellmParams["model"].(string); ok && strings.TrimSpace(value) != "" {
			resolved[value] = true
		}
		if value, ok := item.ModelInfo["id"].(string); ok && strings.TrimSpace(value) != "" {
			deployments[value] = true
		}
	}
	return ModelFingerprint{
		ConfigDigest:  hex.EncodeToString(sum[:]),
		ResolvedModel: strings.Join(sortedKeys(resolved), ","),
		DeploymentID:  strings.Join(sortedKeys(deployments), ","),
	}, nil
}

func sanitizeModelMap(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	out := make(map[string]any, len(input))
	for key, value := range input {
		if isSecretModelKey(strings.ToLower(key)) {
			continue
		}
		out[key] = sanitizeModelValue(value)
	}
	return out
}

func isSecretModelKey(lower string) bool {
	switch lower {
	case "key", "token", "apikey", "api_key", "auth_token", "access_token", "refresh_token":
		return true
	}
	for _, term := range []string{"api_key", "secret", "password", "credential", "authorization"} {
		if strings.Contains(lower, term) {
			return true
		}
	}
	return false
}

func sanitizeModelValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return sanitizeModelMap(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = sanitizeModelValue(item)
		}
		return out
	default:
		return value
	}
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
