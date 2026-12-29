package auth

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/principal"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type testSigningKey struct {
	kid string
	alg string
	rsa *rsa.PrivateKey
	ec  *ecdsa.PrivateKey
}

func newRSAKey(t *testing.T, kid string) testSigningKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	return testSigningKey{kid: kid, alg: "RS256", rsa: key}
}

func newECKey(t *testing.T, kid string) testSigningKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ECDSA key: %v", err)
	}
	return testSigningKey{kid: kid, alg: "ES256", ec: key}
}

func (k testSigningKey) jwk() map[string]any {
	doc := map[string]any{
		"kid": k.kid,
		"use": "sig",
		"alg": k.alg,
	}
	if k.rsa != nil {
		doc["kty"] = "RSA"
		doc["n"] = b64url(k.rsa.N.Bytes())
		doc["e"] = b64url(big.NewInt(int64(k.rsa.E)).Bytes())
		return doc
	}
	doc["kty"] = "EC"
	doc["crv"] = "P-256"
	size := (k.ec.Curve.Params().BitSize + 7) / 8
	doc["x"] = b64url(padBytes(k.ec.X.Bytes(), size))
	doc["y"] = b64url(padBytes(k.ec.Y.Bytes(), size))
	return doc
}

type testOIDCProvider struct {
	t *testing.T

	server *httptest.Server

	mu              sync.Mutex
	keys            []testSigningKey
	issuerOverride  string
	jwksURIOverride string
	discoveryStatus int
	jwksStatus      int
	discoveryCalls  int
	jwksCalls       int
	jwksBlockCall   int
	jwksBlocked     chan struct{}
	jwksRelease     chan struct{}
}

func newTestOIDCProvider(t *testing.T) *testOIDCProvider {
	t.Helper()
	p := &testOIDCProvider{t: t}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.discoveryCalls++
		status := p.discoveryStatus
		issuer := p.server.URL
		if p.issuerOverride != "" {
			issuer = p.issuerOverride
		}
		jwksURI := p.server.URL + "/jwks"
		if p.jwksURIOverride != "" {
			jwksURI = p.jwksURIOverride
		}
		p.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":   issuer,
			"jwks_uri": jwksURI,
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.jwksCalls++
		call := p.jwksCalls
		status := p.jwksStatus
		keys := append([]testSigningKey(nil), p.keys...)
		block := p.jwksBlockCall == call
		blocked := p.jwksBlocked
		release := p.jwksRelease
		p.mu.Unlock()
		if block && blocked != nil && release != nil {
			close(blocked)
			<-release
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		docs := make([]map[string]any, 0, len(keys))
		for _, key := range keys {
			docs = append(docs, key.jwk())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": docs})
	})
	p.server = httptest.NewServer(mux)
	t.Cleanup(p.server.Close)
	return p
}

func (p *testOIDCProvider) setKeys(keys ...testSigningKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.keys = append([]testSigningKey(nil), keys...)
}

func (p *testOIDCProvider) counts() (discovery, jwks int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.discoveryCalls, p.jwksCalls
}

func (p *testOIDCProvider) config(clock *testClock) OIDCConfig {
	p.mu.Lock()
	issuer := p.server.URL
	p.mu.Unlock()
	return OIDCConfig{
		Issuer:     issuer,
		Audience:   "agentarch-api",
		HTTPClient: p.server.Client(),
		Now:        clock.Now,
	}
}

func fixedClock() *testClock {
	return &testClock{now: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
}

func baseClaims(issuer string, now time.Time) map[string]any {
	return map[string]any{
		"iss":                issuer,
		"aud":                "agentarch-api",
		"sub":                "subject-123",
		"exp":                now.Add(time.Hour).Unix(),
		"iat":                now.Unix(),
		"preferred_username": "alice",
		"email":              "alice@example.test",
		"name":               "Alice Example",
	}
}

func (k testSigningKey) sign(t *testing.T, kid, alg string, claims map[string]any) string {
	t.Helper()
	header := map[string]any{"alg": alg, "typ": "JWT", "kid": kid}
	headerBytes, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	input := b64url(headerBytes) + "." + b64url(payloadBytes)
	var sig []byte
	switch alg {
	case "RS256", "RS384", "RS512":
		h, digest := digestFor(alg, []byte(input))
		sig, err = rsa.SignPKCS1v15(rand.Reader, k.rsa, h, digest)
	case "PS256":
		h, digest := digestFor(alg, []byte(input))
		sig, err = rsa.SignPSS(rand.Reader, k.rsa, h, digest, &rsa.PSSOptions{
			SaltLength: rsa.PSSSaltLengthEqualsHash,
			Hash:       h,
		})
	case "ES256":
		h, digest := digestFor(alg, []byte(input))
		_ = h
		r, s, signErr := ecdsa.Sign(rand.Reader, k.ec, digest)
		if signErr != nil {
			err = signErr
			break
		}
		size := (k.ec.Curve.Params().BitSize + 7) / 8
		sig = append(padBytes(r.Bytes(), size), padBytes(s.Bytes(), size)...)
	default:
		t.Fatalf("unsupported test alg %q", alg)
	}
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return input + "." + b64url(sig)
}

func digestFor(alg string, input []byte) (crypto.Hash, []byte) {
	switch alg {
	case "RS256", "PS256", "ES256":
		sum := sha256.Sum256(input)
		return crypto.SHA256, sum[:]
	case "RS384":
		sum := sha512.Sum384(input)
		return crypto.SHA384, sum[:]
	case "RS512":
		sum := sha512.Sum512(input)
		return crypto.SHA512, sum[:]
	default:
		panic("unsupported digest alg: " + alg)
	}
}

func b64url(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}

func padBytes(data []byte, size int) []byte {
	if len(data) >= size {
		return data
	}
	out := make([]byte, size)
	copy(out[size-len(data):], data)
	return out
}

func bearerRequest(token string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func TestOIDCVerifierAcceptsValidTokensAndMapsPrincipal(t *testing.T) {
	provider := newTestOIDCProvider(t)
	clock := fixedClock()
	rsaKey := newRSAKey(t, "rsa-1")
	psKey := rsaKey
	psKey.kid = "rsa-ps-1"
	psKey.alg = "PS256"
	ecKey := newECKey(t, "ec-1")
	provider.setKeys(rsaKey, psKey, ecKey)

	verifier, err := NewOIDC(provider.config(clock))
	if err != nil {
		t.Fatalf("NewOIDC() unexpected error: %v", err)
	}
	tests := []struct {
		name string
		key  testSigningKey
		alg  string
	}{
		{name: "RS256", key: rsaKey, alg: "RS256"},
		{name: "PS256", key: psKey, alg: "PS256"},
		{name: "ES256", key: ecKey, alg: "ES256"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claims := baseClaims(provider.server.URL, clock.Now())
			claims["aud"] = []string{"other-audience", "agentarch-api"}
			token := tt.key.sign(t, tt.key.kid, tt.alg, claims)
			req := bearerRequest(token)
			p, err := verifier.VerifyIdentity(req)
			if err != nil {
				t.Fatalf("VerifyIdentity() unexpected error: %v", err)
			}
			if p.Kind != principal.KindUser || p.ID != "subject-123" || p.Login != "alice" ||
				p.Email != "alice@example.test" || p.DisplayName != "Alice Example" ||
				p.ActorType != principal.ActorUser || p.Resolution != principal.ResolutionOIDC {
				t.Fatalf("principal = %+v, want the mapped OIDC identity", p)
			}
			if err := verifier.Verify(req); err != nil {
				t.Fatalf("Verify() unexpected error: %v", err)
			}
		})
	}
}

func TestOIDCVerifierUsesExplicitJWKSWithoutDiscovery(t *testing.T) {
	provider := newTestOIDCProvider(t)
	clock := fixedClock()
	key := newRSAKey(t, "rsa-1")
	provider.setKeys(key)
	cfg := provider.config(clock)
	cfg.JWKSURL = provider.server.URL + "/jwks"

	verifier, err := NewOIDC(cfg)
	if err != nil {
		t.Fatalf("NewOIDC() unexpected error: %v", err)
	}
	token := key.sign(t, key.kid, key.alg, baseClaims(provider.server.URL, clock.Now()))
	if _, err := verifier.VerifyIdentity(bearerRequest(token)); err != nil {
		t.Fatalf("VerifyIdentity() unexpected error: %v", err)
	}
	discovery, jwks := provider.counts()
	if discovery != 0 || jwks != 1 {
		t.Fatalf("provider calls discovery=%d jwks=%d, want discovery skipped and jwks fetched once", discovery, jwks)
	}
}

func TestOIDCVerifierRejectsInvalidTokens(t *testing.T) {
	provider := newTestOIDCProvider(t)
	clock := fixedClock()
	key := newRSAKey(t, "rsa-1")
	provider.setKeys(key)
	verifier, err := NewOIDC(provider.config(clock))
	if err != nil {
		t.Fatalf("NewOIDC() unexpected error: %v", err)
	}
	otherKey := newRSAKey(t, "rsa-1")

	claimsWith := func(mutate func(map[string]any)) map[string]any {
		claims := baseClaims(provider.server.URL, clock.Now())
		if mutate != nil {
			mutate(claims)
		}
		return claims
	}
	validToken := key.sign(t, key.kid, key.alg, claimsWith(nil))

	tests := []struct {
		name   string
		header string
	}{
		{name: "missing header"},
		{name: "wrong scheme", header: "Basic abc"},
		{name: "malformed token", header: "Bearer not-a-jwt"},
		{name: "none algorithm", header: "Bearer " + b64url([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + b64url([]byte(`{"sub":"x"}`)) + "."},
		{name: "HMAC algorithm", header: "Bearer " + b64url([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + b64url([]byte(`{"sub":"x"}`)) + ".AAAA"},
		{name: "wrong issuer", header: "Bearer " + key.sign(t, key.kid, key.alg, claimsWith(func(c map[string]any) {
			c["iss"] = "https://issuer.example.test"
		}))},
		{name: "issuer trailing slash", header: "Bearer " + key.sign(t, key.kid, key.alg, claimsWith(func(c map[string]any) {
			c["iss"] = provider.server.URL + "/"
		}))},
		{name: "wrong audience", header: "Bearer " + key.sign(t, key.kid, key.alg, claimsWith(func(c map[string]any) {
			c["aud"] = "someone-else"
		}))},
		{name: "expired", header: "Bearer " + key.sign(t, key.kid, key.alg, claimsWith(func(c map[string]any) {
			c["exp"] = clock.Now().Add(-time.Hour).Unix()
		}))},
		{name: "not yet valid", header: "Bearer " + key.sign(t, key.kid, key.alg, claimsWith(func(c map[string]any) {
			c["nbf"] = clock.Now().Add(time.Hour).Unix()
		}))},
		{name: "missing exp", header: "Bearer " + key.sign(t, key.kid, key.alg, claimsWith(func(c map[string]any) {
			delete(c, "exp")
		}))},
		{name: "non-numeric exp", header: "Bearer " + key.sign(t, key.kid, key.alg, claimsWith(func(c map[string]any) {
			c["exp"] = "tomorrow"
		}))},
		{name: "missing subject", header: "Bearer " + key.sign(t, key.kid, key.alg, claimsWith(func(c map[string]any) {
			delete(c, "sub")
		}))},
		{name: "empty subject", header: "Bearer " + key.sign(t, key.kid, key.alg, claimsWith(func(c map[string]any) {
			c["sub"] = "   "
		}))},
		{name: "wrong signature", header: "Bearer " + otherKey.sign(t, otherKey.kid, otherKey.alg, claimsWith(nil))},
		{name: "unknown key", header: "Bearer " + key.sign(t, "unknown-kid", key.alg, claimsWith(nil))},
		{name: "tampered payload", header: func() string {
			parts := strings.Split(validToken, ".")
			parts[1] = b64url([]byte(`{"sub":"other"}`))
			return "Bearer " + strings.Join(parts, ".")
		}()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			_, err := verifier.VerifyIdentity(req)
			if !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("VerifyIdentity() = %v, want ErrUnauthorized", err)
			}
			if tt.header != "" && strings.Contains(err.Error(), strings.TrimPrefix(tt.header, "Bearer ")) {
				t.Fatalf("error echoed the token: %v", err)
			}
		})
	}
}

func TestOIDCVerifierRotationRefreshIsRateLimited(t *testing.T) {
	provider := newTestOIDCProvider(t)
	clock := fixedClock()
	first := newRSAKey(t, "key-1")
	second := newRSAKey(t, "key-2")
	provider.setKeys(first)

	cfg := provider.config(clock)
	cfg.RefreshInterval = time.Minute
	verifier, err := NewOIDC(cfg)
	if err != nil {
		t.Fatalf("NewOIDC() unexpected error: %v", err)
	}
	token1 := first.sign(t, first.kid, first.alg, baseClaims(provider.server.URL, clock.Now()))
	if _, err := verifier.VerifyIdentity(bearerRequest(token1)); err != nil {
		t.Fatalf("verify first key: %v", err)
	}
	_, fetched := provider.counts()
	if fetched != 1 {
		t.Fatalf("JWKS fetches = %d, want 1", fetched)
	}

	// Rotate the provider keys. The new kid is unknown to the cache; a refresh
	// is attempted but rate limited inside the interval, so the token is
	// rejected and the provider is not hit again.
	provider.setKeys(first, second)
	token2 := second.sign(t, second.kid, second.alg, baseClaims(provider.server.URL, clock.Now()))
	if _, err := verifier.VerifyIdentity(bearerRequest(token2)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("verify rotated key inside refresh interval = %v, want ErrUnauthorized", err)
	}
	_, fetched = provider.counts()
	if fetched != 1 {
		t.Fatalf("JWKS fetches inside refresh interval = %d, want 1 (rate limited)", fetched)
	}

	// Once the interval passes, the refresh succeeds and the rotated key works.
	clock.Advance(2 * time.Minute)
	if _, err := verifier.VerifyIdentity(bearerRequest(token2)); err != nil {
		t.Fatalf("verify rotated key after interval: %v", err)
	}
	discovery, fetched := provider.counts()
	if fetched != 2 {
		t.Fatalf("JWKS fetches after refresh = %d, want 2", fetched)
	}
	if discovery != 1 {
		t.Fatalf("discovery fetches = %d, want 1 (cached)", discovery)
	}
}

func TestOIDCVerifierRefreshesExpiredCache(t *testing.T) {
	provider := newTestOIDCProvider(t)
	clock := fixedClock()
	key := newRSAKey(t, "key-1")
	provider.setKeys(key)
	cfg := provider.config(clock)
	cfg.KeyCacheTTL = 5 * time.Minute
	verifier, err := NewOIDC(cfg)
	if err != nil {
		t.Fatalf("NewOIDC() unexpected error: %v", err)
	}
	token := key.sign(t, key.kid, key.alg, baseClaims(provider.server.URL, clock.Now()))
	if _, err := verifier.VerifyIdentity(bearerRequest(token)); err != nil {
		t.Fatalf("first verify: %v", err)
	}
	if _, err := verifier.VerifyIdentity(bearerRequest(token)); err != nil {
		t.Fatalf("cached verify: %v", err)
	}
	_, fetched := provider.counts()
	if fetched != 1 {
		t.Fatalf("JWKS fetches within cache TTL = %d, want 1", fetched)
	}
	clock.Advance(6 * time.Minute)
	if _, err := verifier.VerifyIdentity(bearerRequest(token)); err != nil {
		t.Fatalf("verify after cache TTL: %v", err)
	}
	_, fetched = provider.counts()
	if fetched != 2 {
		t.Fatalf("JWKS fetches after cache TTL = %d, want 2", fetched)
	}
}

func TestOIDCVerifierServesCachedKeysDuringStalledRefresh(t *testing.T) {
	provider := newTestOIDCProvider(t)
	clock := fixedClock()
	first := newRSAKey(t, "key-1")
	second := newRSAKey(t, "key-2")
	provider.setKeys(first)
	cfg := provider.config(clock)
	cfg.RefreshInterval = 10 * time.Second
	verifier, err := NewOIDC(cfg)
	if err != nil {
		t.Fatalf("NewOIDC() unexpected error: %v", err)
	}
	token1 := first.sign(t, first.kid, first.alg, baseClaims(provider.server.URL, clock.Now()))
	if _, err := verifier.VerifyIdentity(bearerRequest(token1)); err != nil {
		t.Fatalf("verify first key: %v", err)
	}

	provider.setKeys(first, second)
	blocked := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFetch := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFetch()
	provider.mu.Lock()
	provider.jwksBlockCall = 2
	provider.jwksBlocked = blocked
	provider.jwksRelease = release
	provider.mu.Unlock()

	clock.Advance(cfg.RefreshInterval + time.Second)
	token2 := second.sign(t, second.kid, second.alg, baseClaims(provider.server.URL, clock.Now()))

	const workers = 4
	start := make(chan struct{})
	results := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func() {
			<-start
			_, verifyErr := verifier.VerifyIdentity(bearerRequest(token2))
			results <- verifyErr
		}()
	}
	close(start)
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		releaseFetch()
		t.Fatal("unknown-kid refresh did not reach the JWKS endpoint")
	}

	cachedDone := make(chan error, 1)
	go func() {
		_, verifyErr := verifier.VerifyIdentity(bearerRequest(token1))
		cachedDone <- verifyErr
	}()
	select {
	case err := <-cachedDone:
		if err != nil {
			releaseFetch()
			t.Fatalf("cached-key verification error: %v", err)
		}
	case <-time.After(250 * time.Millisecond):
		releaseFetch()
		t.Fatal("cached-key verification blocked behind a stalled JWKS refresh")
	}

	releaseFetch()
	for i := 0; i < workers; i++ {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("unknown-kid verification error after refresh: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("unknown-kid verification did not finish after refresh")
		}
	}
	discovery, jwks := provider.counts()
	if discovery != 1 || jwks != 2 {
		t.Fatalf("provider calls discovery=%d jwks=%d, want one discovery and one coalesced refresh (total 2 jwks)", discovery, jwks)
	}
}

func TestOIDCVerifierEmailLoginRequiresVerifiedEmail(t *testing.T) {
	provider := newTestOIDCProvider(t)
	clock := fixedClock()
	key := newRSAKey(t, "key-1")
	provider.setKeys(key)
	verifier, err := NewOIDC(provider.config(clock))
	if err != nil {
		t.Fatalf("NewOIDC() unexpected error: %v", err)
	}
	tests := []struct {
		name        string
		verified    any
		hasVerified bool
		wantLogin   string
	}{
		{name: "verified email", verified: true, hasVerified: true, wantLogin: "alice@example.test"},
		{name: "unverified email", verified: false, hasVerified: true, wantLogin: "subject-123"},
		{name: "missing email_verified", hasVerified: false, wantLogin: "subject-123"},
		{name: "non-boolean email_verified", verified: "true", hasVerified: true, wantLogin: "subject-123"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claims := baseClaims(provider.server.URL, clock.Now())
			delete(claims, "preferred_username")
			if tt.hasVerified {
				claims["email_verified"] = tt.verified
			}
			token := key.sign(t, key.kid, key.alg, claims)
			p, err := verifier.VerifyIdentity(bearerRequest(token))
			if err != nil {
				t.Fatalf("VerifyIdentity() unexpected error: %v", err)
			}
			if p.ID != "subject-123" || p.Login != tt.wantLogin {
				t.Fatalf("principal id/login = %q/%q, want subject-123/%q", p.ID, p.Login, tt.wantLogin)
			}
			if p.Email != "alice@example.test" {
				t.Fatalf("principal email = %q, want the email claim retained", p.Email)
			}
			if p.DisplayName != "Alice Example" {
				t.Fatalf("principal display = %q, want Alice Example", p.DisplayName)
			}
		})
	}
}

func TestOIDCVerifierRequireHTTPS(t *testing.T) {
	clock := fixedClock()
	key := newRSAKey(t, "key-1")
	for name, cfg := range map[string]OIDCConfig{
		"http issuer": {Issuer: "http://idp.example.test", Audience: "agentarch-api", RequireHTTPS: true},
		"http jwks":   {Issuer: "https://idp.example.test", Audience: "agentarch-api", JWKSURL: "http://idp.example.test/jwks", RequireHTTPS: true},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewOIDC(cfg); err == nil {
				t.Fatal("NewOIDC() accepted a plain-HTTP endpoint with RequireHTTPS")
			}
		})
	}

	t.Run("discovery rejects http jwks_uri", func(t *testing.T) {
		var server *httptest.Server
		server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":   server.URL,
				"jwks_uri": "http://idp.example.test/jwks",
			})
		}))
		defer server.Close()
		verifier, err := NewOIDC(OIDCConfig{
			Issuer: server.URL, Audience: "agentarch-api",
			HTTPClient: server.Client(), Now: clock.Now, RequireHTTPS: true,
		})
		if err != nil {
			t.Fatalf("NewOIDC() unexpected error: %v", err)
		}
		token := key.sign(t, key.kid, key.alg, baseClaims(server.URL, clock.Now()))
		if _, err := verifier.VerifyIdentity(bearerRequest(token)); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("VerifyIdentity() = %v, want ErrUnauthorized for http discovery jwks_uri", err)
		}
	})
}

func TestOIDCVerifierAllowsSameOriginHTTPSDiscovery(t *testing.T) {
	clock := fixedClock()
	key := newRSAKey(t, "key-1")
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":   server.URL,
				"jwks_uri": server.URL + "/jwks",
			})
		case "/jwks":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{key.jwk()}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	verifier, err := NewOIDC(OIDCConfig{
		Issuer: server.URL, Audience: "agentarch-api",
		HTTPClient: server.Client(), Now: clock.Now, RequireHTTPS: true,
	})
	if err != nil {
		t.Fatalf("NewOIDC() unexpected error: %v", err)
	}
	token := key.sign(t, key.kid, key.alg, baseClaims(server.URL, clock.Now()))
	if _, err := verifier.VerifyIdentity(bearerRequest(token)); err != nil {
		t.Fatalf("VerifyIdentity() unexpected error: %v", err)
	}
}

func TestOIDCVerifierRestrictsProviderRedirects(t *testing.T) {
	clock := fixedClock()
	key := newRSAKey(t, "key-1")

	t.Run("cross-origin discovery redirect refused", func(t *testing.T) {
		var mu sync.Mutex
		hits := 0
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits++
			mu.Unlock()
			http.NotFound(w, r)
		}))
		defer other.Close()
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
		}))
		defer provider.Close()
		verifier, err := NewOIDC(OIDCConfig{
			Issuer: provider.URL, Audience: "agentarch-api",
			HTTPClient: provider.Client(), Now: clock.Now,
		})
		if err != nil {
			t.Fatalf("NewOIDC() unexpected error: %v", err)
		}
		token := key.sign(t, key.kid, key.alg, baseClaims(provider.URL, clock.Now()))
		if _, err := verifier.VerifyIdentity(bearerRequest(token)); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("VerifyIdentity() = %v, want ErrUnauthorized for cross-origin redirect", err)
		}
		mu.Lock()
		got := hits
		mu.Unlock()
		if got != 0 {
			t.Fatalf("cross-origin redirect target received %d requests, want 0", got)
		}
	})

	t.Run("cross-origin JWKS redirect refused", func(t *testing.T) {
		var mu sync.Mutex
		hits := 0
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{key.jwk()}})
		}))
		defer other.Close()
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/jwks", http.StatusFound)
		}))
		defer provider.Close()
		verifier, err := NewOIDC(OIDCConfig{
			Issuer: provider.URL, Audience: "agentarch-api",
			JWKSURL: provider.URL + "/jwks", HTTPClient: provider.Client(), Now: clock.Now,
		})
		if err != nil {
			t.Fatalf("NewOIDC() unexpected error: %v", err)
		}
		token := key.sign(t, key.kid, key.alg, baseClaims(provider.URL, clock.Now()))
		if _, err := verifier.VerifyIdentity(bearerRequest(token)); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("VerifyIdentity() = %v, want ErrUnauthorized for cross-origin redirect", err)
		}
		mu.Lock()
		got := hits
		mu.Unlock()
		if got != 0 {
			t.Fatalf("cross-origin redirect target received %d requests, want 0", got)
		}
	})

	t.Run("same-origin redirects are bounded", func(t *testing.T) {
		var mu sync.Mutex
		hits := 0
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits++
			mu.Unlock()
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
		}))
		defer provider.Close()
		verifier, err := NewOIDC(OIDCConfig{
			Issuer: provider.URL, Audience: "agentarch-api",
			HTTPClient: provider.Client(), Now: clock.Now,
		})
		if err != nil {
			t.Fatalf("NewOIDC() unexpected error: %v", err)
		}
		token := key.sign(t, key.kid, key.alg, baseClaims(provider.URL, clock.Now()))
		if _, err := verifier.VerifyIdentity(bearerRequest(token)); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("VerifyIdentity() = %v, want ErrUnauthorized for redirect loop", err)
		}
		mu.Lock()
		got := hits
		mu.Unlock()
		if got != maxOIDCRedirects+1 {
			t.Fatalf("redirect loop requests = %d, want %d", got, maxOIDCRedirects+1)
		}
	})

	t.Run("same-origin redirect allowed", func(t *testing.T) {
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/openid-configuration":
				_ = json.NewEncoder(w).Encode(map[string]string{
					"issuer":   server.URL,
					"jwks_uri": server.URL + "/jwks-redirect",
				})
			case "/jwks-redirect":
				http.Redirect(w, r, "/jwks", http.StatusFound)
			case "/jwks":
				_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{key.jwk()}})
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		verifier, err := NewOIDC(OIDCConfig{
			Issuer: server.URL, Audience: "agentarch-api",
			HTTPClient: server.Client(), Now: clock.Now,
		})
		if err != nil {
			t.Fatalf("NewOIDC() unexpected error: %v", err)
		}
		token := key.sign(t, key.kid, key.alg, baseClaims(server.URL, clock.Now()))
		if _, err := verifier.VerifyIdentity(bearerRequest(token)); err != nil {
			t.Fatalf("VerifyIdentity() unexpected error: %v", err)
		}
	})
}

func TestOIDCVerifierRejectsDiscoveryIssuerMismatch(t *testing.T) {
	for name, override := range map[string]string{
		"different issuer":   "https://other-issuer.example.test",
		"trailing slash":     "",
		"surrounding spaces": " ",
	} {
		t.Run(name, func(t *testing.T) {
			provider := newTestOIDCProvider(t)
			clock := fixedClock()
			key := newRSAKey(t, "key-1")
			provider.setKeys(key)
			if override == "" {
				override = provider.server.URL + "/"
			} else if override == " " {
				override = " " + provider.server.URL
			}
			provider.mu.Lock()
			provider.issuerOverride = override
			provider.mu.Unlock()
			verifier, err := NewOIDC(provider.config(clock))
			if err != nil {
				t.Fatalf("NewOIDC() unexpected error: %v", err)
			}
			token := key.sign(t, key.kid, key.alg, baseClaims(provider.server.URL, clock.Now()))
			if _, err := verifier.VerifyIdentity(bearerRequest(token)); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("VerifyIdentity() with mismatched discovery issuer = %v, want ErrUnauthorized", err)
			}
		})
	}
}

func TestNewOIDCRejectsInvalidConfig(t *testing.T) {
	tests := []struct {
		name string
		cfg  OIDCConfig
	}{
		{name: "missing issuer", cfg: OIDCConfig{Audience: "a"}},
		{name: "invalid issuer", cfg: OIDCConfig{Issuer: "not-a-url", Audience: "a"}},
		{name: "issuer with query", cfg: OIDCConfig{Issuer: "https://idp.test?x=1", Audience: "a"}},
		{name: "missing audience", cfg: OIDCConfig{Issuer: "https://idp.test"}},
		{name: "invalid jwks url", cfg: OIDCConfig{Issuer: "https://idp.test", Audience: "a", JWKSURL: "ftp://idp.test/jwks"}},
		{name: "jwks url with credentials", cfg: OIDCConfig{Issuer: "https://idp.test", Audience: "a", JWKSURL: "https://user:pass@idp.test/jwks"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewOIDC(tt.cfg); err == nil {
				t.Fatal("NewOIDC() succeeded, want error")
			}
		})
	}
}

func TestOIDCVerifierExtractsScopesAndRolesForCommonProviders(t *testing.T) {
	provider := newTestOIDCProvider(t)
	clock := fixedClock()
	key := newRSAKey(t, "rsa-1")
	provider.setKeys(key)

	verifier, err := NewOIDC(provider.config(clock))
	if err != nil {
		t.Fatalf("NewOIDC() unexpected error: %v", err)
	}
	claims := baseClaims(provider.server.URL, clock.Now())
	claims["scope"] = "openid profile agentarch:mcp:read"
	claims["scp"] = []any{"agentarch:mcp:write"}
	claims["roles"] = []any{"plain-role"}
	claims["groups"] = []any{"okta-group", "shared"}
	claims["realm_access"] = map[string]any{"roles": []any{"realm-writer", "shared"}}
	claims["resource_access"] = map[string]any{
		"agentarch-api": map[string]any{"roles": []any{"client-writer"}},
	}
	token := key.sign(t, key.kid, key.alg, claims)
	p, grants, err := verifier.VerifyIdentityWithGrants(bearerRequest(token))
	if err != nil {
		t.Fatalf("VerifyIdentityWithGrants() unexpected error: %v", err)
	}
	if p.ID != "subject-123" {
		t.Fatalf("principal = %+v", p)
	}
	if !grants.HasScope("openid") || !grants.HasScope("agentarch:mcp:read") || !grants.HasScope("agentarch:mcp:write") {
		t.Fatalf("Scopes = %v, want scope and scp values", grants.Scopes)
	}
	for _, role := range []string{"plain-role", "okta-group", "realm-writer", "shared"} {
		if !grants.HasRole(role) {
			t.Fatalf("Roles = %v, want %q", grants.Roles, role)
		}
	}
	if grants.HasRole("client-writer") {
		t.Fatalf("Roles = %v, client role was not configured", grants.Roles)
	}
	if got := len(grants.Roles); got != 4 {
		t.Fatalf("Roles = %v, want deduplicated four values", grants.Roles)
	}

	custom, err := NewOIDC(func() OIDCConfig {
		cfg := provider.config(clock)
		cfg.RolesClaims = []string{"resource_access.agentarch-api.roles"}
		return cfg
	}())
	if err != nil {
		t.Fatalf("NewOIDC(custom roles) unexpected error: %v", err)
	}
	_, grants, err = custom.VerifyIdentityWithGrants(bearerRequest(token))
	if err != nil {
		t.Fatalf("VerifyIdentityWithGrants(custom roles) unexpected error: %v", err)
	}
	if !grants.HasRole("client-writer") || grants.HasRole("realm-writer") {
		t.Fatalf("custom Roles = %v, want only the configured client role", grants.Roles)
	}
	if !grants.AllowsWrite(nil, []string{"client-writer"}) || grants.AllowsWrite([]string{"missing"}, []string{"missing"}) {
		t.Fatalf("AllowsWrite mismatch for custom roles: scopes=%v roles=%v", grants.Scopes, grants.Roles)
	}
}
