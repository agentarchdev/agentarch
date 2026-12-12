package claims_test

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/claims"
)

func newSigner(t *testing.T) *claims.ES256 {
	t.Helper()
	key, err := claims.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey() unexpected error: %v", err)
	}
	signer, err := claims.NewES256(key, "", "")
	if err != nil {
		t.Fatalf("NewES256() unexpected error: %v", err)
	}
	return signer
}

func TestMintedTokenVerifiesAgainstPublishedJWKS(t *testing.T) {
	signer := newSigner(t)
	want := claims.Claims{
		RunID:       "run-1234",
		WorkspaceID: "ws-1",
		ProjectID:   "proj-1",
		SpecID:      "spec-1",
		Agent:       "coder",
		IssuedAt:    time.Now().UTC(),
		ExpiresAt:   time.Now().UTC().Add(15 * time.Minute),
	}

	token, err := signer.Sign(want)
	if err != nil {
		t.Fatalf("Sign() unexpected error: %v", err)
	}
	if strings.Count(token, ".") != 2 {
		t.Fatalf("Sign() = %q, want a compact JWS with three parts", token)
	}

	published, err := json.Marshal(signer.JWKS())
	if err != nil {
		t.Fatalf("marshal JWKS() unexpected error: %v", err)
	}
	var jwks claims.JWKS
	if err := json.Unmarshal(published, &jwks); err != nil {
		t.Fatalf("unmarshal JWKS() unexpected error: %v", err)
	}

	got, err := jwks.Verify(token)
	if err != nil {
		t.Fatalf("Verify() unexpected error: %v", err)
	}
	if got.RunID != want.RunID || got.WorkspaceID != want.WorkspaceID ||
		got.ProjectID != want.ProjectID || got.SpecID != want.SpecID || got.Agent != want.Agent {
		t.Fatalf("Verify() claims = %+v, want identifiers from %+v", got, want)
	}
	if got.Issuer != claims.DefaultIssuer || got.Audience != claims.DefaultAudience {
		t.Fatalf("Verify() issuer/audience = %q/%q", got.Issuer, got.Audience)
	}
	if got.Subject != want.RunID {
		t.Fatalf("Verify() subject = %q, want %q", got.Subject, want.RunID)
	}
	if !got.ExpiresAt.Equal(want.ExpiresAt) {
		t.Fatalf("Verify() exp = %v, want %v", got.ExpiresAt, want.ExpiresAt)
	}
}

func TestJWKSRejectsTamperedToken(t *testing.T) {
	signer := newSigner(t)
	token, err := signer.Sign(claims.Claims{RunID: "run-1", ExpiresAt: time.Now().UTC().Add(time.Hour)})
	if err != nil {
		t.Fatalf("Sign() unexpected error: %v", err)
	}
	parts := strings.Split(token, ".")
	payload := []byte(`{"run_id":"run-2","exp":"2099-01-01T00:00:00Z"}`)
	tampered := parts[0] + "." + b64(payload) + "." + parts[2]

	if _, err := signer.JWKS().Verify(tampered); err == nil {
		t.Fatal("Verify() of a tampered payload succeeded, want a signature error")
	}
}

func TestJWKSRejectsUnknownKid(t *testing.T) {
	signer := newSigner(t)
	other := newSigner(t)
	token, err := other.Sign(claims.Claims{RunID: "run-1", ExpiresAt: time.Now().UTC().Add(time.Hour)})
	if err != nil {
		t.Fatalf("Sign() unexpected error: %v", err)
	}
	if _, err := signer.JWKS().Verify(token); err == nil {
		t.Fatal("Verify() with an unrelated key succeeded, want an unknown-kid error")
	}
}

func TestJWKSRejectsExpiredToken(t *testing.T) {
	signer := newSigner(t)
	token, err := signer.Sign(claims.Claims{
		RunID:     "run-1",
		IssuedAt:  time.Now().UTC().Add(-2 * time.Hour),
		ExpiresAt: time.Now().UTC().Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("Sign() unexpected error: %v", err)
	}
	if _, err := signer.JWKS().Verify(token); err == nil {
		t.Fatal("Verify() of an expired token succeeded, want an expiry error")
	}
}

func TestParsePEM(t *testing.T) {
	signer := newSigner(t)
	key, err := claims.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey() unexpected error: %v", err)
	}
	pemBytes, err := encodePEM(key)
	if err != nil {
		t.Fatalf("encodePEM() unexpected error: %v", err)
	}
	parsed, err := claims.ParsePEM(pemBytes)
	if err != nil {
		t.Fatalf("ParsePEM() unexpected error: %v", err)
	}
	rotated, err := claims.NewES256(parsed, "issuer", "audience")
	if err != nil {
		t.Fatalf("NewES256() unexpected error: %v", err)
	}
	token, err := rotated.Sign(claims.Claims{RunID: "run-1", ExpiresAt: time.Now().UTC().Add(time.Hour)})
	if err != nil {
		t.Fatalf("Sign() unexpected error: %v", err)
	}
	if _, err := rotated.JWKS().Verify(token); err != nil {
		t.Fatalf("Verify() with the parsed key unexpected error: %v", err)
	}
	otherToken, err := signer.Sign(claims.Claims{RunID: "run-1", ExpiresAt: time.Now().UTC().Add(time.Hour)})
	if err != nil {
		t.Fatalf("Sign() unexpected error: %v", err)
	}
	if _, err := rotated.JWKS().Verify(otherToken); err == nil {
		t.Fatal("Verify() with the parsed wrong key succeeded, want a proof of key binding")
	}
	if _, err := claims.ParsePEM([]byte("not pem")); err == nil {
		t.Fatal("ParsePEM() of non-PEM data succeeded")
	}
}

func TestSignRequiresRunID(t *testing.T) {
	signer := newSigner(t)
	if _, err := signer.Sign(claims.Claims{}); err == nil {
		t.Fatal("Sign() without a run id succeeded")
	}
}

func b64(raw []byte) string {
	return base64.RawURLEncoding.EncodeToString(raw)
}

func encodePEM(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}
