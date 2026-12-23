// Package githubapp mints GitHub App installation tokens.
//
// A GitHub App authenticates in two steps: a short-lived RS256 JWT signed with
// the App's private key proves the App's identity, and exchanging that JWT for
// an installation token produces the credential that reads and writes project
// items. The token lives for an hour, so the source caches it and refreshes
// before it expires.
package githubapp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	// defaultEndpoint is the REST API that exchanges the JWT.
	defaultEndpoint = "https://api.github.com"
	// apiVersion pins the REST API version, as the adapter does.
	apiVersion = "2026-03-10"
	// jwtLifetime is the documented maximum for an App JWT. GitHub allows ten
	// minutes; the source backdates the start so clock skew cannot reject it.
	jwtLifetime = 9 * time.Minute
	// clockSkew backdates iat and expires the cached token early, so a handoff
	// never starts with a token that dies mid-request.
	clockSkew = time.Minute
	// refreshMargin is how long before expiry a cached token is replaced.
	refreshMargin = 5 * time.Minute
	// defaultTokenTTL is the platform's client-side token lifetime policy:
	// GitHub issues installation tokens for an hour, and the platform treats
	// them as valid for 30 minutes and mints a fresh one before then.
	defaultTokenTTL = 30 * time.Minute
)

// Credentials are one workspace's App identity. Token, when set, is used
// as-is; it exists for the local stub, which has no App.
type Credentials struct {
	AppID          string
	InstallationID string
	PrivateKey     string
	Token          string
}

// doer is the HTTP seam, satisfied by *http.Client and by test doubles.
type doer interface {
	Do(*http.Request) (*http.Response, error)
}

// Source mints and caches installation tokens per installation id.
type Source struct {
	endpoint string
	client   doer
	now      func() time.Time
	// tokenTTL is the client-side cache lifetime for a minted token,
	// independent of the longer expiry GitHub reports.
	tokenTTL time.Duration

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	token      string
	expires    time.Time
	cacheUntil time.Time
}

// New returns a Source. An empty endpoint means api.github.com; a nil client
// means http.DefaultClient.
func New(endpoint string, client doer) *Source {
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	if client == nil {
		client = http.DefaultClient
	}
	return &Source{
		endpoint: endpoint, client: client, now: time.Now,
		tokenTTL: defaultTokenTTL, cache: map[string]cached{},
	}
}

// Scope narrows an installation token. Repositories names the one repository a
// coding run may touch; Permissions is the subset of the App's grants it needs.
type Scope struct {
	Repositories []string          `json:"repositories"`
	Permissions  map[string]string `json:"permissions"`
}

// ScopedToken returns a repository-scoped token for creds and scope, minting
// one when the cache has nothing valid under the client-side 30-minute TTL.
// Concurrent runs of the same repository share the cached credential.
func (s *Source) ScopedToken(ctx context.Context, creds Credentials, scope Scope) (string, time.Time, error) {
	if creds.AppID == "" || creds.InstallationID == "" || creds.PrivateKey == "" {
		return "", time.Time{}, fmt.Errorf("github app: app id, installation id, and private key are all required")
	}
	if len(scope.Repositories) == 0 {
		return "", time.Time{}, errors.New("github app: a scoped token needs at least one repository")
	}
	body, err := json.Marshal(scope)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("github app: encode token scope: %w", err)
	}
	key := "scoped:" + creds.InstallationID + ":" + string(body)
	now := s.now()
	if entry, ok := s.cachedToken(key, now); ok {
		return entry.token, entry.expires, nil
	}
	return s.mintScoped(ctx, creds, body, key, now)
}

// ScopedTokenFresh bypasses the cache and mints a new scoped token. The
// control plane calls it to rotate a long-running pod's credential before the
// client-side TTL expires.
func (s *Source) ScopedTokenFresh(ctx context.Context, creds Credentials, scope Scope) (string, time.Time, error) {
	if creds.AppID == "" || creds.InstallationID == "" || creds.PrivateKey == "" {
		return "", time.Time{}, fmt.Errorf("github app: app id, installation id, and private key are all required")
	}
	if len(scope.Repositories) == 0 {
		return "", time.Time{}, errors.New("github app: a scoped token needs at least one repository")
	}
	body, err := json.Marshal(scope)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("github app: encode token scope: %w", err)
	}
	key := "scoped:" + creds.InstallationID + ":" + string(body)
	return s.mintScoped(ctx, creds, body, key, s.now())
}

func (s *Source) mintScoped(
	ctx context.Context, creds Credentials, body []byte, key string, now time.Time,
) (string, time.Time, error) {
	token, expires, err := s.mint(ctx, creds, now, body)
	if err != nil {
		return "", time.Time{}, err
	}
	s.storeToken(key, token, expires, now)
	return token, expires, nil
}

// cachedToken returns a token whose cache lifetime still has the refresh
// margin left.
func (s *Source) cachedToken(key string, now time.Time) (cached, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.cache[key]
	if !ok || !entry.cacheUntil.After(now.Add(refreshMargin)) {
		return cached{}, false
	}
	return entry, true
}

// storeToken caches a minted token for at most the configured client TTL,
// never beyond the expiry GitHub reported.
func (s *Source) storeToken(key, token string, expires, now time.Time) {
	cacheUntil := expires
	ttl := s.tokenTTL
	if ttl <= 0 {
		ttl = defaultTokenTTL
	}
	if until := now.Add(ttl); until.Before(cacheUntil) {
		cacheUntil = until
	}
	s.mu.Lock()
	s.cache[key] = cached{token: token, expires: expires, cacheUntil: cacheUntil}
	s.mu.Unlock()
}

// Token returns a usable credential for creds, minting one if the cache has
// nothing valid. A static token short-circuits minting.
func (s *Source) Token(ctx context.Context, creds Credentials) (string, error) {
	if creds.Token != "" {
		return creds.Token, nil
	}
	if creds.AppID == "" || creds.InstallationID == "" || creds.PrivateKey == "" {
		return "", fmt.Errorf("github app: app id, installation id, and private key are all required")
	}

	now := s.now()
	key := "install:" + creds.InstallationID
	if entry, ok := s.cachedToken(key, now); ok {
		return entry.token, nil
	}
	token, expires, err := s.mint(ctx, creds, now, []byte("{}"))
	if err != nil {
		return "", err
	}
	s.storeToken(key, token, expires, now)
	return token, nil
}

// mint signs a JWT and exchanges it for an installation token with body.
func (s *Source) mint(ctx context.Context, creds Credentials, now time.Time, body []byte) (string, time.Time, error) {
	key, err := parsePrivateKey(creds.PrivateKey)
	if err != nil {
		return "", time.Time{}, err
	}
	signed, err := signJWT(key, creds.AppID, now)
	if err != nil {
		return "", time.Time{}, err
	}

	if id, err := strconv.ParseInt(creds.AppID, 10, 64); err != nil || id <= 0 {
		return "", time.Time{}, errors.New("github app: app_id is not a positive integer")
	}
	if id, err := strconv.ParseInt(creds.InstallationID, 10, 64); err != nil || id <= 0 {
		return "", time.Time{}, errors.New("github app: installation_id is not a positive integer")
	}

	url := fmt.Sprintf("%s/app/installations/%s/access_tokens", s.endpoint, creds.InstallationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("github app: build token request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+signed)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("github app: exchange installation token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return "", time.Time{}, fmt.Errorf("github app: read token response: %w", readErr)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("github app: exchange installation token: %s: %s", resp.Status, truncate(body))
	}

	var payload struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", time.Time{}, fmt.Errorf("github app: decode token response: %w", err)
	}
	if payload.Token == "" {
		return "", time.Time{}, errors.New("github app: token response carried no token")
	}
	if payload.ExpiresAt.IsZero() {
		// An hour is the documented lifetime; fall back rather than cache
		// forever.
		payload.ExpiresAt = now.Add(time.Hour)
	}
	return payload.Token, payload.ExpiresAt, nil
}

// signJWT builds the RS256 assertion GitHub accepts.
func signJWT(key *rsa.PrivateKey, appID string, now time.Time) (string, error) {
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	claims := map[string]any{
		// GitHub allows at most ten minutes and rejects a future iat, so
		// backdate by the skew margin.
		"iat": now.Add(-clockSkew).Unix(),
		"exp": now.Add(jwtLifetime).Unix(),
		"iss": appID,
	}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", fmt.Errorf("github app: encode JWT header: %w", err)
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("github app: encode JWT claims: %w", err)
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." +
		base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("github app: sign JWT: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// parsePrivateKey accepts the PKCS#1 and PKCS#8 PEM forms GitHub hands out.
func parsePrivateKey(raw string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(raw))
	if block == nil {
		return nil, errors.New("github app: private_key is not PEM")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("github app: private_key is not a valid RSA private key")
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("github app: private_key is not RSA")
	}
	return key, nil
}

func truncate(body []byte) string {
	const max = 200
	if len(body) > max {
		return string(body[:max]) + "..."
	}
	return string(body)
}
