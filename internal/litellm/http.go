package litellm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// keyPattern catches a virtual key that a proxy message might echo.
var keyPattern = regexp.MustCompile(`sk-[A-Za-z0-9_-]{8,}`)

// Sentinel errors the control plane reacts to. They are wrapped, never
// replaced, so callers can test them with errors.Is.
var (
	// ErrKeyExpired means LiteLLM answered 401 expired_key.
	ErrKeyExpired = errors.New("litellm: key expired")
	// ErrBudgetExceeded means LiteLLM answered 422 or 429 budget_exceeded.
	ErrBudgetExceeded = errors.New("litellm: budget exceeded")
	// ErrKeyNotFound means the proxy no longer knows the key.
	ErrKeyNotFound = errors.New("litellm: key not found")
	// ErrUnauthorized means the proxy rejected the master key.
	ErrUnauthorized = errors.New("litellm: proxy rejected the credential")
	// ErrInvalidResponse means a successful reply was not the documented shape.
	ErrInvalidResponse = errors.New("litellm: invalid response")
)

const (
	generatePath = "/key/generate"
	infoPath     = "/key/info"
	deletePath   = "/key/delete"
	spendPath    = "/spend/logs"

	// maxResponseBytes bounds how much of a reply is read. Key listings are
	// small; anything larger is a proxy problem, not a payload to buffer.
	maxResponseBytes = 1 << 20

	// defaultTimeout bounds one management call.
	defaultTimeout = 15 * time.Second
)

// HTTPClient is a Client backed by the LiteLLM proxy's management API.
type HTTPClient struct {
	baseURL   string
	masterKey string
	client    *http.Client
}

var _ Client = (*HTTPClient)(nil)

// NewHTTPClient builds a client for a LiteLLM proxy at baseURL. The master
// key is sent as a bearer token and never appears in an error.
func NewHTTPClient(baseURL, masterKey string) (*HTTPClient, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("litellm: base URL must be an absolute http or https URL")
	}
	if masterKey == "" {
		return nil, errors.New("litellm: master key is required")
	}
	return &HTTPClient{
		baseURL:   strings.TrimRight(parsed.String(), "/"),
		masterKey: masterKey,
		client: &http.Client{
			Timeout: defaultTimeout,
			// These are one-off management calls, so a pooled connection is a
			// liability rather than a saving. The proxy's uvicorn closes idle
			// keep-alive sockets after about five seconds, and Go does not
			// replay a POST with a body on a dead reused connection: the mint
			// or revoke then fails with EOF, and a revoke EOF leaves the key
			// alive past its run.
			Transport: &http.Transport{DisableKeepAlives: true},
		},
	}, nil
}

// generateBody is the subset of /key/generate the slice sends. Omitted
// fields are left out rather than sent as zero values.
type generateBody struct {
	KeyAlias  string            `json:"key_alias"`
	UserID    string            `json:"user_id,omitempty"`
	Models    []string          `json:"models,omitempty"`
	MaxBudget float64           `json:"max_budget,omitempty"`
	Duration  string            `json:"duration,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

type generateResponse struct {
	Key      string          `json:"key"`
	KeyAlias string          `json:"key_alias"`
	Expires  json.RawMessage `json:"expires"`
}

// Generate implements Client.
func (c *HTTPClient) Generate(ctx context.Context, req GenerateRequest) (Generated, error) {
	body := generateBody{
		KeyAlias:  req.Alias,
		UserID:    req.UserID,
		Models:    req.Models,
		MaxBudget: req.MaxBudget,
		Duration:  formatDuration(req.Duration),
		Metadata:  req.Metadata,
	}
	var resp generateResponse
	if err := c.do(ctx, http.MethodPost, generatePath, "", body, &resp); err != nil {
		return Generated{}, err
	}
	if resp.Key == "" {
		return Generated{}, fmt.Errorf("%w: /key/generate returned no key", ErrInvalidResponse)
	}
	alias := resp.KeyAlias
	if alias == "" {
		alias = req.Alias
	}
	return Generated{
		Key:     resp.Key,
		Alias:   alias,
		Expires: parseTimestamp(resp.Expires),
	}, nil
}

// infoDetail is the object LiteLLM nests under "info". A few versions return
// the same fields at the top level, so the envelope carries both.
type infoDetail struct {
	KeyAlias  string          `json:"key_alias"`
	Status    string          `json:"status"`
	Spend     float64         `json:"spend"`
	MaxBudget *float64        `json:"max_budget"`
	Expires   json.RawMessage `json:"expires"`
}

type infoResponse struct {
	infoDetail
	Info *infoDetail `json:"info"`
}

// Info implements Client.
//
// LiteLLM soft-deletes keys: a deleted key still answers /key/info with
// status "deleted". To the control plane that key no longer exists, so it is
// reported as ErrKeyNotFound.
func (c *HTTPClient) Info(ctx context.Context, key string) (KeyInfo, error) {
	var resp infoResponse
	query := "key=" + url.QueryEscape(key)
	if err := c.do(ctx, http.MethodGet, infoPath, query, nil, &resp); err != nil {
		return KeyInfo{}, err
	}
	detail := resp.infoDetail
	if resp.Info != nil {
		detail = *resp.Info
	}
	if strings.EqualFold(detail.Status, "deleted") {
		return KeyInfo{}, fmt.Errorf("%w: key is deleted", ErrKeyNotFound)
	}
	var maxBudget float64
	if detail.MaxBudget != nil {
		maxBudget = *detail.MaxBudget
	}
	return KeyInfo{
		Alias:     detail.KeyAlias,
		Spend:     detail.Spend,
		MaxBudget: maxBudget,
		Expires:   parseTimestamp(detail.Expires),
	}, nil
}

// spendRow is the subset of one /spend/logs row the turn record needs.
type spendRow struct {
	RequestID string  `json:"request_id"`
	Spend     float64 `json:"spend"`
	Model     string  `json:"model"`
}

// Spend implements Client. The proxy prices a request after it completes, so a
// row may be missing for a moment; that is Found=false, not an error. The
// filter is applied locally as well as in the query, because a proxy that
// ignores an unknown filter would otherwise answer with someone else's cost.
func (c *HTTPClient) Spend(ctx context.Context, req SpendRequest) (SpendRecord, error) {
	if req.RequestID == "" && req.APIKey == "" {
		return SpendRecord{}, errors.New("litellm: a spend read needs a request id or a key")
	}
	query := "limit=20"
	if req.RequestID != "" {
		query += "&request_id=" + url.QueryEscape(req.RequestID)
	}
	if req.APIKey != "" {
		query += "&api_key=" + url.QueryEscape(req.APIKey)
	}
	var rows []spendRow
	if err := c.do(ctx, http.MethodGet, spendPath, query, nil, &rows); err != nil {
		return SpendRecord{}, err
	}
	for _, row := range rows {
		if req.RequestID != "" && row.RequestID != req.RequestID {
			continue
		}
		return SpendRecord{
			Found:     true,
			USD:       row.Spend,
			Model:     row.Model,
			RequestID: row.RequestID,
		}, nil
	}
	return SpendRecord{}, nil
}

type deleteBody struct {
	Keys []string `json:"keys"`
}

type deleteResponse struct {
	DeletedKeys []string `json:"deleted_keys"`
}

// Delete implements Client. A delete whose reply omits the key, or answers
// that the key is gone, is already deleted and therefore a success.
func (c *HTTPClient) Delete(ctx context.Context, key string) error {
	var resp deleteResponse
	err := c.do(ctx, http.MethodPost, deletePath, "", deleteBody{Keys: []string{key}}, &resp)
	if errors.Is(err, ErrKeyNotFound) {
		return nil
	}
	return err
}

// do sends one management request and decodes a success body into out. The
// path is what errors name; rawQuery may carry the inspected key and must not
// leak through an error.
func (c *HTTPClient) do(ctx context.Context, method, path, rawQuery string, in, out any) error {
	var body io.Reader
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("litellm: encode %s request: %w", path, err)
		}
		body = bytes.NewReader(encoded)
	}

	requestURL := c.baseURL + path
	if rawQuery != "" {
		requestURL += "?" + rawQuery
	}
	req, err := http.NewRequestWithContext(ctx, method, requestURL, body)
	if err != nil {
		return fmt.Errorf("litellm: build %s request: %w", path, stripURL(err))
	}
	req.Header.Set("Authorization", "Bearer "+c.masterKey)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agentarch-control-plane")

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("litellm: %s %s: %w", method, path, stripURL(err))
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("litellm: read %s response: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return mapError(method, path, resp.StatusCode, payload)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(payload, out); err != nil {
		return fmt.Errorf("%w: %s %s returned malformed JSON", ErrInvalidResponse, method, path)
	}
	return nil
}

// errorEnvelope accepts both LiteLLM error shapes: an object with type,
// message, param, and code, or a bare string.
type errorEnvelope struct {
	Error json.RawMessage `json:"error"`
}

type errorObject struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

func mapError(method, path string, status int, payload []byte) error {
	kind, message := decodeError(payload)
	lowerMessage := strings.ToLower(message)

	expired := kind == "expired_key" ||
		strings.Contains(lowerMessage, "expired_key") ||
		strings.Contains(lowerMessage, "expired key")
	budget := kind == "budget_exceeded" ||
		strings.Contains(lowerMessage, "budget_exceeded") ||
		strings.Contains(lowerMessage, "budget exceeded")

	switch {
	case status == http.StatusUnauthorized && expired:
		return fmt.Errorf("%w: %s", ErrKeyExpired, describe(message))
	case (status == http.StatusUnprocessableEntity || status == http.StatusTooManyRequests) && budget:
		return fmt.Errorf("%w: %s", ErrBudgetExceeded, describe(message))
	case status == http.StatusUnauthorized:
		return fmt.Errorf("%w: %s %s: %s", ErrUnauthorized, method, path, describe(message))
	case status == http.StatusNotFound:
		return fmt.Errorf("%w: %s %s: %s", ErrKeyNotFound, method, path, describe(message))
	case kind == "key_not_found" || strings.Contains(lowerMessage, "key not found") ||
		strings.Contains(lowerMessage, "not found in database"):
		return fmt.Errorf("%w: %s %s: %s", ErrKeyNotFound, method, path, describe(message))
	default:
		return fmt.Errorf("litellm: %s %s: status %d: %s", method, path, status, describe(message))
	}
}

// stripURL drops the request URL from a transport error. The info lookup puts
// the key in the query string, so an unmodified *url.Error would leak it.
func stripURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("%s: %w", urlErr.Op, urlErr.Err)
	}
	return err
}

// decodeError extracts the error type and message. It deliberately does not
// fall back to the raw body, which can contain a key.
func decodeError(payload []byte) (kind, message string) {
	var envelope errorEnvelope
	if err := json.Unmarshal(payload, &envelope); err != nil || len(envelope.Error) == 0 {
		return "", ""
	}
	var text string
	if err := json.Unmarshal(envelope.Error, &text); err == nil {
		return "", text
	}
	var object errorObject
	if err := json.Unmarshal(envelope.Error, &object); err != nil {
		return "", ""
	}
	return object.Type, object.Message
}

// describe keeps an error readable without letting an unbounded or empty
// proxy message produce a dangling colon.
func describe(message string) string {
	const max = 200
	message = strings.TrimSpace(keyPattern.ReplaceAllString(message, "[REDACTED]"))
	if message == "" {
		return "no error message"
	}
	if len(message) > max {
		return message[:max]
	}
	return message
}

// formatDuration writes a LiteLLM duration string ("24h", "90m", "45s"). The
// proxy parses a single unit, so time.Duration's "24h0m0s" would be rejected.
func formatDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	seconds := d / time.Second
	if d%time.Second != 0 {
		seconds++
	}
	return fmt.Sprintf("%ds", seconds)
}

// parseTimestamp accepts the shapes LiteLLM uses for "expires": an RFC 3339
// string, a naive datetime, or null. An unreadable value is reported as zero
// rather than failing an otherwise successful key mint.
func parseTimestamp(raw json.RawMessage) time.Time {
	if len(raw) == 0 || string(raw) == "null" {
		return time.Time{}
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999",
		"2006-01-02 15:04:05.999999+00:00",
		"2006-01-02 15:04:05.999999",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, text); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}
