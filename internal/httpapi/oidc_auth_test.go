package httpapi_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/auth"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type oidcTestIssuer struct {
	t        *testing.T
	server   *httptest.Server
	key      *rsa.PrivateKey
	kid      string
	issuer   string
	audience string
}

func newOIDCTestIssuer(t *testing.T) *oidcTestIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	issuer := &oidcTestIssuer{t: t, key: key, kid: "test-key-1", audience: "agentarch-api"}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":   issuer.issuer,
			"jwks_uri": issuer.issuer + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA",
				"kid": issuer.kid,
				"use": "sig",
				"alg": "RS256",
				"n":   b64RawURL(key.N.Bytes()),
				"e":   b64RawURL(big.NewInt(int64(key.E)).Bytes()),
			}},
		})
	})
	issuer.server = httptest.NewServer(mux)
	issuer.issuer = issuer.server.URL
	t.Cleanup(issuer.server.Close)
	return issuer
}

func b64RawURL(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}

func (i *oidcTestIssuer) verifier(t *testing.T) *auth.OIDCVerifier {
	t.Helper()
	verifier, err := auth.NewOIDC(auth.OIDCConfig{
		Issuer:     i.issuer,
		Audience:   i.audience,
		HTTPClient: i.server.Client(),
	})
	if err != nil {
		t.Fatalf("auth.NewOIDC() unexpected error: %v", err)
	}
	return verifier
}

func (i *oidcTestIssuer) claims() map[string]any {
	return map[string]any{
		"iss":                i.issuer,
		"aud":                i.audience,
		"sub":                "subject-42",
		"exp":                time.Now().Add(time.Hour).Unix(),
		"iat":                time.Now().Unix(),
		"preferred_username": "alice",
		"email":              "alice@example.test",
		"name":               "Alice Example",
	}
}

func (i *oidcTestIssuer) sign(t *testing.T, kid string, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	header := map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid}
	headerBytes, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	input := b64RawURL(headerBytes) + "." + b64RawURL(payloadBytes)
	sum := sha256.Sum256([]byte(input))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return input + "." + b64RawURL(signature)
}

func TestOIDCAuthenticatedCreateRecordsRequestedBy(t *testing.T) {
	issuer := newOIDCTestIssuer(t)
	verifier := issuer.verifier(t)
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.UserAuth = verifier
	})
	token := issuer.sign(t, issuer.kid, issuer.key, issuer.claims())

	rec := h.do(t, "POST", "/v1/runs", token, validBody, "idem-oidc-create")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	created := decode(t, rec)
	requested, ok := created["requested_by"].(map[string]any)
	if !ok {
		t.Fatalf("requested_by = %v, want an object", created["requested_by"])
	}
	want := principal.Authenticated("subject-42", "alice", "alice@example.test", "Alice Example")
	if requested["kind"] != want.Kind || requested["id"] != want.ID ||
		requested["login"] != want.Login || requested["actor_type"] != want.ActorType ||
		requested["resolution"] != want.Resolution ||
		requested["email"] != want.Email || requested["display_name"] != want.DisplayName {
		t.Fatalf("requested_by = %v, want %+v", requested, want)
	}
	starts := h.workflow.started()
	if len(starts) != 1 {
		t.Fatalf("workflow starts = %d, want 1", len(starts))
	}
	if starts[0].Run.RequestedBy != want {
		t.Fatalf("workflow RequestedBy = %+v, want %+v", starts[0].Run.RequestedBy, want)
	}
	if strings.Contains(h.logs.String(), token) {
		t.Fatal("logs contain the bearer token")
	}
}

func TestOIDCAuthenticatedCreateRejectsClientIdentityFields(t *testing.T) {
	issuer := newOIDCTestIssuer(t)
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.UserAuth = issuer.verifier(t)
	})
	token := issuer.sign(t, issuer.kid, issuer.key, issuer.claims())
	body := `{"workspace_id":"ws-1","project_id":"proj-1","spec_id":"spec-1","agent":"coder","model":"deepseek-chat",` +
		`"requested_by":{"kind":"user","id":"attacker","login":"mallory"}}`

	rec := h.do(t, "POST", "/v1/runs", token, body, "idem-oidc-override")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body.String())
	}
	if generated, _, _ := h.keys.stats(); generated != 0 {
		t.Fatalf("keys minted = %d, want none", generated)
	}
	if starts := h.workflow.started(); len(starts) != 0 {
		t.Fatalf("workflow starts = %d, want none", len(starts))
	}
}

func TestOIDCAuthenticatedCreateIgnoresUnverifiedEmailForLogin(t *testing.T) {
	issuer := newOIDCTestIssuer(t)
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.UserAuth = issuer.verifier(t)
	})
	claims := issuer.claims()
	delete(claims, "preferred_username")
	claims["email_verified"] = false
	token := issuer.sign(t, issuer.kid, issuer.key, claims)

	rec := h.do(t, "POST", "/v1/runs", token, validBody, "idem-oidc-unverified-email")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	created := decode(t, rec)
	requested, ok := created["requested_by"].(map[string]any)
	if !ok {
		t.Fatalf("requested_by = %v, want an object", created["requested_by"])
	}
	if requested["id"] != "subject-42" || requested["login"] != "subject-42" {
		t.Fatalf("requested_by id/login = %v/%v, want stable subject subject-42", requested["id"], requested["login"])
	}
	if requested["email"] != "alice@example.test" {
		t.Fatalf("requested_by email = %v, want the email claim retained", requested["email"])
	}
}

func TestOIDCAuthenticatedApprovalCarriesApprover(t *testing.T) {
	issuer := newOIDCTestIssuer(t)
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.UserAuth = issuer.verifier(t)
	})
	h.seed(t, testRunID, runs.StatusWaitingForApproval)
	token := issuer.sign(t, issuer.kid, issuer.key, issuer.claims())

	rec := h.do(t, "POST", "/v1/runs/"+testRunID+"/approval", token, `{"decision":"approve","reason":"looks good"}`, "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body %s", rec.Code, rec.Body.String())
	}
	calls := h.workflow.approvalCalls()
	if len(calls) != 1 {
		t.Fatalf("approval signals = %d, want 1", len(calls))
	}
	want := principal.Authenticated("subject-42", "alice", "alice@example.test", "Alice Example")
	if calls[0].Approver != want {
		t.Fatalf("approval Approver = %+v, want %+v", calls[0].Approver, want)
	}
	if strings.Contains(h.logs.String(), token) {
		t.Fatal("logs contain the bearer token")
	}
}

func TestOIDCAuthenticatedApprovalIgnoresUnverifiedEmailForIdentity(t *testing.T) {
	issuer := newOIDCTestIssuer(t)
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.UserAuth = issuer.verifier(t)
	})
	h.seed(t, testRunID, runs.StatusWaitingForApproval)
	claims := issuer.claims()
	delete(claims, "preferred_username")
	// Missing email_verified is unverified too.
	token := issuer.sign(t, issuer.kid, issuer.key, claims)

	rec := h.do(t, "POST", "/v1/runs/"+testRunID+"/approval", token, `{"decision":"approve","reason":"looks good"}`, "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body %s", rec.Code, rec.Body.String())
	}
	calls := h.workflow.approvalCalls()
	if len(calls) != 1 {
		t.Fatalf("approval signals = %d, want 1", len(calls))
	}
	approver := calls[0].Approver
	if approver.ID != "subject-42" || approver.Login != "subject-42" {
		t.Fatalf("approval approver id/login = %q/%q, want stable subject subject-42", approver.ID, approver.Login)
	}
	if approver.Email != "alice@example.test" {
		t.Fatalf("approval approver email = %q, want the email claim retained", approver.Email)
	}
}

func TestOIDCTokenFailuresReturn401(t *testing.T) {
	issuer := newOIDCTestIssuer(t)
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate other RSA key: %v", err)
	}
	claimsWith := func(mutate func(map[string]any)) map[string]any {
		claims := issuer.claims()
		if mutate != nil {
			mutate(claims)
		}
		return claims
	}
	tests := []struct {
		name  string
		token string
	}{
		{name: "missing token", token: ""},
		{name: "malformed token", token: "not-a-jwt"},
		{name: "expired", token: issuer.sign(t, issuer.kid, issuer.key, claimsWith(func(c map[string]any) {
			c["exp"] = time.Now().Add(-time.Hour).Unix()
		}))},
		{name: "wrong issuer", token: issuer.sign(t, issuer.kid, issuer.key, claimsWith(func(c map[string]any) {
			c["iss"] = "https://other-issuer.example.test"
		}))},
		{name: "wrong audience", token: issuer.sign(t, issuer.kid, issuer.key, claimsWith(func(c map[string]any) {
			c["aud"] = "other-audience"
		}))},
		{name: "wrong signature", token: issuer.sign(t, issuer.kid, otherKey, claimsWith(nil))},
		{name: "unknown key", token: issuer.sign(t, "unknown-kid", issuer.key, claimsWith(nil))},
	}
	for _, tt := range tests {
		t.Run(tt.name+"/get", func(t *testing.T) {
			h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
				d.UserAuth = issuer.verifier(t)
			})
			h.seed(t, testRunID, runs.StatusPending)
			rec := h.do(t, "GET", "/v1/runs/"+testRunID, tt.token, "", "")
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body %s", rec.Code, rec.Body.String())
			}
		})
		t.Run(tt.name+"/create", func(t *testing.T) {
			h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
				d.UserAuth = issuer.verifier(t)
			})
			rec := h.do(t, "POST", "/v1/runs", tt.token, validBody, "idem-oidc-401")
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body %s", rec.Code, rec.Body.String())
			}
			if generated, _, _ := h.keys.stats(); generated != 0 {
				t.Fatalf("keys minted = %d, want none", generated)
			}
			if starts := h.workflow.started(); len(starts) != 0 {
				t.Fatalf("workflow starts = %d, want none", len(starts))
			}
			if tt.token != "" && strings.Contains(h.logs.String(), tt.token) {
				t.Fatal("logs contain the rejected token")
			}
		})
	}
}
