package eval

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLiteLLMFingerprintReadsModelInfoAndIgnoresSecrets(t *testing.T) {
	response := `{
	  "data": [
	    {"model_name": "deepseek-chat", "litellm_params": {"model": "deepseek/deepseek-chat"}, "model_info": {"id": "other"}},
	    {"model_name": "deepseek-flash", "litellm_params": {"model": "deepseek/deepseek-flash", "api_key": "secret-one", "api_base": "https://api.deepseek.com/v1"}, "model_info": {"id": "dep-flash", "input_cost_per_token": 3e-7}}
	  ]
	}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/model/info" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer master-test" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(response))
	}))
	defer server.Close()
	client, err := NewLiteLLM(server.URL, "master-test")
	if err != nil {
		t.Fatal(err)
	}
	first, err := client.Fingerprint(context.Background(), "deepseek-flash")
	if err != nil {
		t.Fatalf("Fingerprint(): %v", err)
	}
	if len(first.ConfigDigest) != 64 || first.ResolvedModel != "deepseek/deepseek-flash" || first.DeploymentID != "dep-flash" {
		t.Fatalf("fingerprint = %+v", first)
	}
	// A changed secret must not change the sanitized config digest.
	response = strings.Replace(response, "secret-one", "secret-two", 1)
	second, err := client.Fingerprint(context.Background(), "deepseek-flash")
	if err != nil {
		t.Fatal(err)
	}
	if !first.Equal(second) {
		t.Fatalf("secret-only change altered fingerprint: %+v vs %+v", first, second)
	}
	// Changing the resolved model or config changes the fingerprint.
	response = strings.Replace(response, "deepseek/deepseek-flash", "deepseek/deepseek-chat", 1)
	changed, err := client.Fingerprint(context.Background(), "deepseek-flash")
	if err != nil {
		t.Fatal(err)
	}
	if first.Equal(changed) || changed.ResolvedModel != "deepseek/deepseek-chat" {
		t.Fatalf("resolved-model change not detected: %+v vs %+v", first, changed)
	}
	response = strings.Replace(response, `"input_cost_per_token": 3e-7`, `"input_cost_per_token": 6e-7`, 1)
	cost, err := client.Fingerprint(context.Background(), "deepseek-flash")
	if err != nil {
		t.Fatal(err)
	}
	if changed.Equal(cost) {
		t.Fatalf("config cost change not detected: %+v vs %+v", changed, cost)
	}
	if _, err := client.Fingerprint(context.Background(), "unknown-model"); err == nil || !strings.Contains(err.Error(), "no entry") {
		t.Fatalf("missing model error = %v, want no entry", err)
	}
}

func TestLiteLLMFingerprintFailsWhenAdminAPIErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client, err := NewLiteLLM(server.URL, "master-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Fingerprint(context.Background(), "deepseek-flash"); err == nil || !strings.Contains(err.Error(), "read LiteLLM model info") {
		t.Fatalf("admin API error = %v, want read failure", err)
	}
}
