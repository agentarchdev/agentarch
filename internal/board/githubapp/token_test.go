package githubapp

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// testKey returns a fresh RSA key and its PKCS#1 PEM, the form GitHub hands
// out for an App.
func testKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}
	return key, string(pem.EncodeToMemory(block))
}

// verifyJWT checks the signature and returns the claims.
func verifyJWT(t *testing.T, raw string, key *rsa.PrivateKey) map[string]any {
	t.Helper()
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q is not a JWT", raw)
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], signature); err != nil {
		t.Fatalf("verify JWT signature: %v", err)
	}
	claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode claims: %v", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(claimsJSON, &claims); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	return claims
}

func TestStaticTokenSkipsMinting(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
	}))
	defer server.Close()

	token, err := New(server.URL, server.Client()).Token(context.Background(), Credentials{Token: "ghp_static"})
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	if token != "ghp_static" {
		t.Fatalf("token = %q, want the static token", token)
	}
	if calls != 0 {
		t.Fatalf("HTTP calls = %d, want 0 for a static token", calls)
	}
}

func TestTokenMintsAndCachesAnInstallationToken(t *testing.T) {
	key, pemKey := testKey(t)
	var minted int
	var gotJWT string
	expiry := time.Now().Add(time.Hour).UTC().Truncate(time.Second)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if want := "/app/installations/456/access_tokens"; r.URL.Path != want {
			t.Errorf("path = %s, want %s", r.URL.Path, want)
		}
		if got := r.Header.Get("X-GitHub-Api-Version"); got != apiVersion {
			t.Errorf("api version = %q, want %q", got, apiVersion)
		}
		gotJWT = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		minted++
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"token":"ghs_minted","expires_at":%q}`, expiry.Format(time.RFC3339))
	}))
	defer server.Close()

	src := New(server.URL, server.Client())
	creds := Credentials{AppID: "123", InstallationID: "456", PrivateKey: pemKey}

	first, err := src.Token(context.Background(), creds)
	if err != nil {
		t.Fatalf("first token: %v", err)
	}
	if first != "ghs_minted" {
		t.Fatalf("token = %q, want ghs_minted", first)
	}

	claims := verifyJWT(t, gotJWT, key)
	if claims["iss"] != "123" {
		t.Fatalf("iss = %v, want the app id", claims["iss"])
	}
	iat, _ := claims["iat"].(float64)
	exp, _ := claims["exp"].(float64)
	if iat == 0 || exp == 0 {
		t.Fatalf("claims = %v, want iat and exp", claims)
	}
	if time.Unix(int64(exp), 0).Sub(time.Unix(int64(iat), 0)) > 10*time.Minute {
		t.Fatalf("lifetime = %v, GitHub rejects more than ten minutes", time.Unix(int64(exp), 0).Sub(time.Unix(int64(iat), 0)))
	}

	second, err := src.Token(context.Background(), creds)
	if err != nil {
		t.Fatalf("second token: %v", err)
	}
	if second != "ghs_minted" || minted != 1 {
		t.Fatalf("tokens = %q, minted = %d, want one cached mint", second, minted)
	}
}

func TestTokenRefreshesBeforeExpiry(t *testing.T) {
	_, pemKey := testKey(t)
	minted := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		minted++
		w.WriteHeader(http.StatusCreated)
		// Two minutes of life is inside the refresh margin, so the source
		// must not cache it.
		_, _ = fmt.Fprintf(w, `{"token":"ghs_%d","expires_at":%q}`,
			minted, time.Now().Add(2*time.Minute).UTC().Format(time.RFC3339))
	}))
	defer server.Close()

	src := New(server.URL, server.Client())
	creds := Credentials{AppID: "123", InstallationID: "456", PrivateKey: pemKey}

	for i := 1; i <= 2; i++ {
		if _, err := src.Token(context.Background(), creds); err != nil {
			t.Fatalf("token %d: %v", i, err)
		}
	}
	if minted != 2 {
		t.Fatalf("minted = %d, want 2 because the first token was inside the refresh margin", minted)
	}
}

func TestTokenReportsAnExchangeFailure(t *testing.T) {
	_, pemKey := testKey(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"bad JWT"}`))
	}))
	defer server.Close()

	_, err := New(server.URL, server.Client()).Token(context.Background(), Credentials{
		AppID: "1", InstallationID: "2", PrivateKey: pemKey,
	})
	if err == nil {
		t.Fatal("token succeeded, want an error")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Fatalf("error = %q, want the status", err)
	}
}

func TestTokenRequiresTheAppFields(t *testing.T) {
	_, err := New("", nil).Token(context.Background(), Credentials{AppID: "1"})
	if err == nil || !strings.Contains(err.Error(), "installation") {
		t.Fatalf("error = %v, want the missing fields named", err)
	}
}
