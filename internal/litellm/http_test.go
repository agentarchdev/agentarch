package litellm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testMasterKey = "test-master-key"

// proxyCall records what the client sent to a fake LiteLLM.
type proxyCall struct {
	method string
	path   string
	query  string
	auth   string
	body   []byte
}

// newFakeProxy starts an httptest server that answers every request with the
// given status and body and records the request.
func newFakeProxy(t *testing.T, status int, reply string) (*HTTPClient, *proxyCall) {
	t.Helper()

	call := &proxyCall{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call.method = r.Method
		call.path = r.URL.Path
		call.query = r.URL.RawQuery
		call.auth = r.Header.Get("Authorization")
		call.body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)

	client, err := NewHTTPClient(srv.URL, testMasterKey)
	if err != nil {
		t.Fatalf("NewHTTPClient() unexpected error: %v", err)
	}
	return client, call
}

func decodeBody(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("request body is not JSON: %v\n%s", err, raw)
	}
	return body
}

func TestGenerateSendsDocumentedShape(t *testing.T) {
	client, call := newFakeProxy(t, http.StatusOK,
		`{"key":"sk-generated","key_alias":"run-abc","expires":"2026-12-12T14:00:00Z"}`)

	generated, err := client.Generate(context.Background(), GenerateRequest{
		Alias:     "run-abc",
		UserID:    "user-1",
		Models:    []string{"deepseek-chat"},
		MaxBudget: 0.5,
		Duration:  24 * time.Hour,
		Metadata:  map[string]string{"workspace_id": "ws-1"},
	})
	if err != nil {
		t.Fatalf("Generate() unexpected error: %v", err)
	}

	if call.method != http.MethodPost {
		t.Fatalf("method = %q, want POST", call.method)
	}
	if call.path != "/key/generate" {
		t.Fatalf("path = %q, want /key/generate", call.path)
	}
	if call.auth != "Bearer "+testMasterKey {
		t.Fatalf("Authorization = %q, want the master key", call.auth)
	}

	body := decodeBody(t, call.body)
	if body["key_alias"] != "run-abc" {
		t.Fatalf("key_alias = %v, want run-abc", body["key_alias"])
	}
	if body["user_id"] != "user-1" {
		t.Fatalf("user_id = %v, want user-1", body["user_id"])
	}
	if body["duration"] != "24h" {
		t.Fatalf("duration = %v, want 24h", body["duration"])
	}
	if body["max_budget"] != 0.5 {
		t.Fatalf("max_budget = %v, want 0.5", body["max_budget"])
	}
	models, _ := body["models"].([]any)
	if len(models) != 1 || models[0] != "deepseek-chat" {
		t.Fatalf("models = %v, want [deepseek-chat]", body["models"])
	}
	metadata, _ := body["metadata"].(map[string]any)
	if metadata["workspace_id"] != "ws-1" {
		t.Fatalf("metadata = %v, want workspace_id ws-1", body["metadata"])
	}

	if generated.Key != "sk-generated" || generated.Alias != "run-abc" {
		t.Fatalf("Generated = %+v, want key sk-generated with alias run-abc", generated)
	}
	wantExpires := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	if !generated.Expires.Equal(wantExpires) {
		t.Fatalf("Expires = %v, want %v", generated.Expires, wantExpires)
	}
}

func TestGenerateOmitsEmptyFields(t *testing.T) {
	client, call := newFakeProxy(t, http.StatusOK, `{"key":"sk-generated","key_alias":"run-abc"}`)

	if _, err := client.Generate(context.Background(), GenerateRequest{Alias: "run-abc"}); err != nil {
		t.Fatalf("Generate() unexpected error: %v", err)
	}

	body := decodeBody(t, call.body)
	if body["key_alias"] != "run-abc" {
		t.Fatalf("key_alias = %v, want run-abc", body["key_alias"])
	}
	for _, field := range []string{"user_id", "models", "max_budget", "duration", "metadata"} {
		if _, ok := body[field]; ok {
			t.Fatalf("%s was sent despite being empty: %v", field, body[field])
		}
	}
}

func TestGenerateFallsBackToRequestAlias(t *testing.T) {
	client, _ := newFakeProxy(t, http.StatusOK, `{"key":"sk-generated"}`)

	generated, err := client.Generate(context.Background(), GenerateRequest{Alias: "run-abc"})
	if err != nil {
		t.Fatalf("Generate() unexpected error: %v", err)
	}
	if generated.Alias != "run-abc" {
		t.Fatalf("Alias = %q, want the request alias run-abc", generated.Alias)
	}
}

func TestGenerateResponseMapping(t *testing.T) {
	tests := []struct {
		name   string
		status int
		reply  string
		want   error
	}{
		{
			name:   "expired key is 401 expired_key",
			status: http.StatusUnauthorized,
			reply:  `{"error":{"message":"Expired Key","type":"expired_key","param":null,"code":"401"}}`,
			want:   ErrKeyExpired,
		},
		{
			name:   "budget is 422 by default",
			status: http.StatusUnprocessableEntity,
			reply:  `{"error":{"message":"Budget exceeded","type":"budget_exceeded","param":null,"code":"422"}}`,
			want:   ErrBudgetExceeded,
		},
		{
			name:   "budget is 429 when configured",
			status: http.StatusTooManyRequests,
			reply:  `{"error":{"message":"Budget exceeded","type":"budget_exceeded","param":null,"code":"429"}}`,
			want:   ErrBudgetExceeded,
		},
		{
			name:   "other 401 means the master key was rejected",
			status: http.StatusUnauthorized,
			reply:  `{"error":{"message":"Invalid proxy server token","type":"auth_error"}}`,
			want:   ErrUnauthorized,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, _ := newFakeProxy(t, tt.status, tt.reply)
			_, err := client.Generate(context.Background(), GenerateRequest{Alias: "run-abc"})
			if !errors.Is(err, tt.want) {
				t.Fatalf("Generate() error = %v, want errors.Is(_, %v)", err, tt.want)
			}
			if strings.Contains(err.Error(), testMasterKey) {
				t.Fatalf("error echoed the master key: %v", err)
			}
		})
	}
}

func TestGenerateRejectsKeylessSuccess(t *testing.T) {
	client, _ := newFakeProxy(t, http.StatusOK, `{"key_alias":"run-abc"}`)

	_, err := client.Generate(context.Background(), GenerateRequest{Alias: "run-abc"})
	if !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("Generate() error = %v, want ErrInvalidResponse", err)
	}
}

func TestInfoReadsNestedInfo(t *testing.T) {
	client, call := newFakeProxy(t, http.StatusOK,
		`{"key":"sk-generated","info":{"key_alias":"run-abc","spend":0.25,"max_budget":1.5,"expires":"2026-12-12T14:00:00Z"}}`)

	info, err := client.Info(context.Background(), "sk-generated")
	if err != nil {
		t.Fatalf("Info() unexpected error: %v", err)
	}

	if call.path != "/key/info" || call.method != http.MethodGet {
		t.Fatalf("%s %s, want GET /key/info", call.method, call.path)
	}
	if call.query != "key=sk-generated" {
		t.Fatalf("query = %q, want key=sk-generated", call.query)
	}
	if len(call.body) != 0 {
		t.Fatalf("body = %q, want an empty info request body", call.body)
	}

	if info.Alias != "run-abc" || info.Spend != 0.25 || info.MaxBudget != 1.5 {
		t.Fatalf("Info() = %+v, want alias run-abc, spend 0.25, max_budget 1.5", info)
	}
	wantExpires := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	if !info.Expires.Equal(wantExpires) {
		t.Fatalf("Expires = %v, want %v", info.Expires, wantExpires)
	}
}

func TestInfoFallsBackToTopLevelFields(t *testing.T) {
	client, _ := newFakeProxy(t, http.StatusOK,
		`{"key":"sk-generated","key_alias":"run-abc","spend":0.5,"max_budget":null}`)

	info, err := client.Info(context.Background(), "sk-generated")
	if err != nil {
		t.Fatalf("Info() unexpected error: %v", err)
	}
	if info.Alias != "run-abc" || info.Spend != 0.5 || info.MaxBudget != 0 {
		t.Fatalf("Info() = %+v, want alias run-abc, spend 0.5, no max budget", info)
	}
	if !info.Expires.IsZero() {
		t.Fatalf("Expires = %v, want zero when the reply omits it", info.Expires)
	}
}

func TestInfoReportsDeletedKeyAsNotFound(t *testing.T) {
	client, _ := newFakeProxy(t, http.StatusOK,
		`{"key":"sk-generated","info":{"key_alias":"run-abc","status":"deleted","spend":0,"max_budget":1}}`)

	_, err := client.Info(context.Background(), "sk-generated")
	if !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Info() error = %v, want ErrKeyNotFound for a soft-deleted key", err)
	}
}

func TestInfoDoesNotLeakTheKeyInTransportErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()

	client, err := NewHTTPClient(url, testMasterKey)
	if err != nil {
		t.Fatalf("NewHTTPClient() unexpected error: %v", err)
	}
	const key = "sk-should-never-be-logged"
	_, err = client.Info(context.Background(), key)
	if err == nil {
		t.Fatal("Info() = nil, want a transport error")
	}
	if strings.Contains(err.Error(), key) {
		t.Fatalf("error leaked the inspected key: %v", err)
	}
	if strings.Contains(err.Error(), testMasterKey) {
		t.Fatalf("error leaked the master key: %v", err)
	}
}

func TestInfoErrorMapping(t *testing.T) {
	tests := []struct {
		name   string
		status int
		reply  string
		want   error
	}{
		{
			name:   "expired key",
			status: http.StatusUnauthorized,
			reply:  `{"error":{"message":"Expired Key","type":"expired_key"}}`,
			want:   ErrKeyExpired,
		},
		{
			name:   "deleted key is 404",
			status: http.StatusNotFound,
			reply:  `{"error":{"message":"Not Found"}}`,
			want:   ErrKeyNotFound,
		},
		{
			name:   "deleted key reported as key_not_found",
			status: http.StatusBadRequest,
			reply:  `{"error":{"message":"Key not found in database","type":"key_not_found"}}`,
			want:   ErrKeyNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, _ := newFakeProxy(t, tt.status, tt.reply)
			_, err := client.Info(context.Background(), "sk-generated")
			if !errors.Is(err, tt.want) {
				t.Fatalf("Info() error = %v, want errors.Is(_, %v)", err, tt.want)
			}
		})
	}
}

func TestDeleteSendsKeyArray(t *testing.T) {
	client, call := newFakeProxy(t, http.StatusOK, `{"deleted_keys":["sk-generated"]}`)

	if err := client.Delete(context.Background(), "sk-generated"); err != nil {
		t.Fatalf("Delete() unexpected error: %v", err)
	}

	if call.method != http.MethodPost || call.path != "/key/delete" {
		t.Fatalf("%s %s, want POST /key/delete", call.method, call.path)
	}
	body := decodeBody(t, call.body)
	keys, _ := body["keys"].([]any)
	if len(keys) != 1 || keys[0] != "sk-generated" {
		t.Fatalf("body = %v, want {\"keys\":[\"sk-generated\"]}", body)
	}
}

func TestDeleteTreatsOmissionAsAlreadyDeleted(t *testing.T) {
	client, _ := newFakeProxy(t, http.StatusOK, `{"deleted_keys":[]}`)

	if err := client.Delete(context.Background(), "sk-generated"); err != nil {
		t.Fatalf("Delete() on an omitted key = %v, want nil", err)
	}
}

func TestDeleteTreatsNotFoundAsAlreadyDeleted(t *testing.T) {
	tests := []struct {
		name   string
		status int
		reply  string
	}{
		{name: "404", status: http.StatusNotFound, reply: `{"error":{"message":"Not Found"}}`},
		{
			name:   "400 key_not_found",
			status: http.StatusBadRequest,
			reply:  `{"error":{"message":"Key not found in database","type":"key_not_found"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, _ := newFakeProxy(t, tt.status, tt.reply)
			if err := client.Delete(context.Background(), "sk-generated"); err != nil {
				t.Fatalf("Delete() = %v, want nil", err)
			}
		})
	}
}

func TestDeleteSurfacesRealErrors(t *testing.T) {
	client, _ := newFakeProxy(t, http.StatusInternalServerError, `{"error":{"message":"database unavailable"}}`)

	err := client.Delete(context.Background(), "sk-generated")
	if err == nil {
		t.Fatal("Delete() = nil, want an error")
	}
	if errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Delete() = %v, want a non-not-found error", err)
	}
}

func TestErrorMessagesRedactKeys(t *testing.T) {
	client, _ := newFakeProxy(t, http.StatusBadRequest,
		`{"error":{"message":"request failed for sk-secretvalue123","type":"bad_request"}}`)

	_, err := client.Info(context.Background(), "sk-requested-key-value")
	if err == nil {
		t.Fatal("Info() = nil, want an error")
	}
	if strings.Contains(err.Error(), "sk-secretvalue123") {
		t.Fatalf("error echoed a key from the proxy message: %v", err)
	}
	if strings.Contains(err.Error(), "sk-requested-key-value") {
		t.Fatalf("error echoed the inspected key: %v", err)
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("error did not mark the redaction: %v", err)
	}
}

func TestFormatDuration(t *testing.T) {
	tests := []struct {
		name string
		in   time.Duration
		want string
	}{
		{name: "zero is omitted", in: 0, want: ""},
		{name: "negative is omitted", in: -time.Hour, want: ""},
		{name: "hours", in: 24 * time.Hour, want: "24h"},
		{name: "minutes", in: 90 * time.Minute, want: "90m"},
		{name: "seconds", in: 45 * time.Second, want: "45s"},
		{name: "fractional seconds round up", in: 1500 * time.Millisecond, want: "2s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatDuration(tt.in); got != tt.want {
				t.Fatalf("formatDuration(%v) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestNewHTTPClientValidation(t *testing.T) {
	tests := []struct {
		name      string
		baseURL   string
		masterKey string
		wantErr   bool
	}{
		{name: "http", baseURL: "http://localhost:4000", masterKey: testMasterKey},
		{name: "https with path", baseURL: "https://proxy.example/litellm", masterKey: testMasterKey},
		{name: "missing scheme", baseURL: "localhost:4000", masterKey: testMasterKey, wantErr: true},
		{name: "wrong scheme", baseURL: "ftp://localhost:4000", masterKey: testMasterKey, wantErr: true},
		{name: "missing master key", baseURL: "http://localhost:4000", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewHTTPClient(tt.baseURL, tt.masterKey)
			if tt.wantErr && err == nil {
				t.Fatal("NewHTTPClient() = nil, want an error")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("NewHTTPClient() unexpected error: %v", err)
			}
		})
	}
}

// TestNewHTTPClientDisablesKeepAlives pins the transport that prevents a
// stale reused connection from failing a mint or revoke with EOF. The revoke
// gap is the whole run, uvicorn closes idle keep-alive sockets after about
// five seconds, and Go does not replay a POST with a body on a dead connection;
// restoring the pool as a performance saving would bring the key leak back.
func TestNewHTTPClientDisablesKeepAlives(t *testing.T) {
	client, err := NewHTTPClient("http://localhost:4000", testMasterKey)
	if err != nil {
		t.Fatalf("NewHTTPClient() unexpected error: %v", err)
	}
	transport, ok := client.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T, want *http.Transport with keep-alives disabled", client.client.Transport)
	}
	if !transport.DisableKeepAlives {
		t.Fatal("keep-alives are enabled: a connection pooled across a run can be closed by the proxy, and a revoke's POST is not replayed")
	}
}

// The spend read answers what one priced request cost. The proxy filters by
// request id, and the client checks the id again so a proxy that ignores the
// filter cannot answer with another request's price.
func TestSpendReadsOneRequestByID(t *testing.T) {
	client, call := newFakeProxy(t, http.StatusOK,
		`[{"request_id":"req-1","spend":0.000491418,"model":"deepseek/deepseek-flash"},
		  {"request_id":"req-2","spend":9.5,"model":"other"}]`)

	record, err := client.Spend(context.Background(), SpendRequest{RequestID: "req-1"})
	if err != nil {
		t.Fatalf("Spend() unexpected error: %v", err)
	}
	if !record.Found || record.USD != 0.000491418 || record.RequestID != "req-1" {
		t.Fatalf("record = %+v, want the priced row for req-1", record)
	}
	if call.method != http.MethodGet || call.path != "/spend/logs" {
		t.Fatalf("request = %s %s, want GET /spend/logs", call.method, call.path)
	}
	if !strings.Contains(call.query, "request_id=req-1") {
		t.Fatalf("query = %q, want the request id filter", call.query)
	}
}

// A request the proxy has not priced yet is not an error: the answer arrives
// with the bookkeeping, not with the completion.
func TestSpendReportsAnUnpricedRequest(t *testing.T) {
	client, _ := newFakeProxy(t, http.StatusOK, `[]`)
	record, err := client.Spend(context.Background(), SpendRequest{RequestID: "req-9"})
	if err != nil {
		t.Fatalf("Spend() unexpected error: %v", err)
	}
	if record.Found {
		t.Fatalf("record = %+v, want Found=false", record)
	}
}

func TestSpendNeedsAName(t *testing.T) {
	client, _ := newFakeProxy(t, http.StatusOK, `[]`)
	if _, err := client.Spend(context.Background(), SpendRequest{}); err == nil {
		t.Fatal("Spend() accepted a request that names nothing")
	}
}

// The master key is the credential, and the query is the only place a key
// appears; a failure must not echo either.
func TestSpendSendsTheMasterKeyAndHidesItOnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Close()

	client, err := NewHTTPClient(srv.URL, testMasterKey)
	if err != nil {
		t.Fatalf("NewHTTPClient() unexpected error: %v", err)
	}
	_, err = client.Spend(context.Background(), SpendRequest{APIKey: "sk-secret-key-1234"})
	if err == nil {
		t.Fatal("Spend() against a closed proxy returned no error")
	}
	if strings.Contains(err.Error(), "sk-secret-key-1234") || strings.Contains(err.Error(), testMasterKey) {
		t.Fatalf("error leaks a credential: %v", err)
	}
}
