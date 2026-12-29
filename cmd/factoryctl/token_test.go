package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestTokenCommandClientCredentialsAndRefresh(t *testing.T) {
	const clientSecret = "super-secret-client"
	var gotForm url.Values
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":         "http://" + r.Host,
				"token_endpoint": "http://" + r.Host + "/token",
			})
		case "/token":
			gotPath = r.URL.Path
			_ = r.ParseForm()
			gotForm = r.PostForm
			w.Header().Set("Content-Type", "application/json")
			if r.PostForm.Get("client_secret") == "wrong" || r.PostForm.Get("grant_type") == "refresh_token" && r.PostForm.Get("refresh_token") == "bad" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error": "invalid_client", "error_description": "client authentication failed",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "access-token-123", "token_type": "Bearer",
				"expires_in": 300, "refresh_token": "refresh-token-123", "scope": "agentarch:write",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("TEST_CLIENT_SECRET", clientSecret)
	t.Setenv("TEST_REFRESH_TOKEN", "refresh-token-abc")

	var stdout, stderr bytes.Buffer
	code := run([]string{
		"token", "--issuer", server.URL, "--client-id", "agentarch-agent",
		"--client-secret-env", "TEST_CLIENT_SECRET", "--scope", "agentarch:write",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("token = %d; stderr %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "access-token-123" {
		t.Fatalf("stdout = %q, want only the access token", stdout.String())
	}
	if strings.Contains(stderr.String(), clientSecret) || strings.Contains(stdout.String(), clientSecret) {
		t.Fatal("client secret was printed")
	}
	if gotPath != "/token" || gotForm.Get("grant_type") != "client_credentials" ||
		gotForm.Get("client_id") != "agentarch-agent" || gotForm.Get("client_secret") != clientSecret ||
		gotForm.Get("scope") != "agentarch:write" {
		t.Fatalf("form = %v", gotForm)
	}

	stdout.Reset()
	stderr.Reset()
	t.Setenv("TEST_CLIENT_SECRET", "")
	code = run([]string{
		"token", "--issuer", server.URL, "--client-id", "agentarch-agent",
		"--refresh-token-env", "TEST_REFRESH_TOKEN", "--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("token refresh = %d; stderr %s", code, stderr.String())
	}
	if gotForm.Get("grant_type") != "refresh_token" || gotForm.Get("refresh_token") != "refresh-token-abc" ||
		gotForm.Get("client_secret") != "" {
		t.Fatalf("refresh form = %v", gotForm)
	}
	var payload map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("--json output is not JSON: %v\n%s", err, stdout.String())
	}
	if payload["access_token"] != "access-token-123" || payload["refresh_token"] != "refresh-token-123" {
		t.Fatalf("token JSON = %v", payload)
	}

	// Provider refusals surface the OAuth error without echoing the secret.
	stdout.Reset()
	stderr.Reset()
	t.Setenv("TEST_CLIENT_SECRET", "wrong")
	code = run([]string{
		"token", "--issuer", server.URL, "--client-id", "agentarch-agent",
		"--client-secret-env", "TEST_CLIENT_SECRET",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("refused token = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "invalid_client") || strings.Contains(stderr.String(), "wrong") {
		t.Fatalf("stderr = %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"token", "--issuer", server.URL, "--client-id", "agentarch-agent", "--client-secret-env", "TEST_CLIENT_SECRET"}, &stdout, &stderr); code != 1 {
		t.Fatalf("missing secret = %d, want 1", code)
	}
}

func TestTokenCommandRejectsPlainHTTPNonLocalIssuer(t *testing.T) {
	t.Setenv("TEST_CLIENT_SECRET", "secret")
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"token", "--issuer", "http://idp.example.test", "--client-id", "agentarch-agent",
		"--client-secret-env", "TEST_CLIENT_SECRET",
	}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "localhost") {
		t.Fatalf("token = %d stderr=%q, want plain-http refusal", code, stderr.String())
	}
}
