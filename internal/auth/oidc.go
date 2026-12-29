package auth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/principal"
)

// OIDC verification limits.
const (
	// DefaultOIDCKeyCacheTTL is how long a fetched JWKS is used before it is
	// refreshed.
	DefaultOIDCKeyCacheTTL = 5 * time.Minute
	// DefaultOIDCRefreshInterval bounds how often a forced JWKS refresh, such
	// as one triggered by an unknown key id, may reach the provider.
	DefaultOIDCRefreshInterval = 10 * time.Second
	// DefaultOIDCClockSkew is the leeway applied to exp and nbf checks.
	DefaultOIDCClockSkew = 30 * time.Second
	// DefaultOIDCRolesClaims are the claim paths read into principal roles
	// when OIDC_ROLES_CLAIMS is unset. They cover common Okta group claims,
	// plain role claims, and Keycloak realm roles; Keycloak client roles can
	// be named explicitly, e.g. resource_access.<client>.roles.
	DefaultOIDCRolesClaims = "roles,groups,realm_access.roles"

	maxTokenBytes      = 64 * 1024
	maxJWKSBytes       = 1 << 20
	maxDiscoveryBytes  = 256 * 1024
	maxPrincipalIDRune = 128
	maxLoginRunes      = 128
	maxDisplayRunes    = 128
	maxEmailRunes      = 254
	minRSABits         = 2048
	maxOIDCRedirects   = 3
)

// OIDCConfig configures an OIDC/JWT verifier.
type OIDCConfig struct {
	// Issuer is the OIDC issuer URL. It is normalized once here (surrounding
	// whitespace and trailing slashes removed), then compared byte-for-byte
	// with the token iss and the discovery document issuer.
	Issuer string
	// Audience is the audience every token must include.
	Audience string
	// JWKSURL is an optional explicit JWKS endpoint. When empty the verifier
	// discovers jwks_uri from <Issuer>/.well-known/openid-configuration.
	JWKSURL string
	// RolesClaims are dotted paths whose string or string-array values become
	// the caller's roles. Empty uses DefaultOIDCRolesClaims.
	RolesClaims []string
	// RequireHTTPS requires https for the issuer, explicit JWKS URL, and
	// discovered jwks_uri. Production configuration sets it.
	RequireHTTPS bool

	// HTTPClient fetches discovery and JWKS documents. Nil uses a client with
	// a 10 second timeout. Redirects are restricted to the original origin
	// and a small number of hops regardless of the supplied client.
	HTTPClient *http.Client
	// Now returns the current time. Nil uses time.Now.
	Now func() time.Time
	// KeyCacheTTL is how long fetched signing keys stay current. Values below
	// or equal to zero use DefaultOIDCKeyCacheTTL.
	KeyCacheTTL time.Duration
	// RefreshInterval is the minimum time between two JWKS fetches, including
	// a refresh forced by an unknown key id. Values below or equal to zero
	// use DefaultOIDCRefreshInterval.
	RefreshInterval time.Duration
	// ClockSkew is the leeway allowed for exp and nbf. Values below zero
	// disable leeway; zero uses DefaultOIDCClockSkew.
	ClockSkew time.Duration
}

// OIDCVerifier verifies bearer JWTs issued by an OIDC provider. It validates
// the signature against the provider's JWKS, then expiry, nbf, exact issuer,
// audience, and a stable subject, and maps the identity to a platform
// principal. Provider I/O runs outside the cache lock, redirects are limited
// to the original origin, and the issuer/JWKS can require HTTPS. It never logs
// or includes the token in an error.
type OIDCVerifier struct {
	issuer          string
	audience        string
	explicitJWKSURL string
	roleClaims      []string
	client          *http.Client
	now             func() time.Time
	cacheTTL        time.Duration
	refreshInterval time.Duration
	clockSkew       time.Duration
	requireHTTPS    bool

	mu                sync.Mutex
	discoveredJWKSURI string
	discoveryAt       time.Time
	keys              []jwkKey
	keysAt            time.Time
	lastRefresh       time.Time
	refreshing        bool
	refreshDone       chan struct{}
	lastRefreshErr    error
}

var (
	_ Verifier              = (*OIDCVerifier)(nil)
	_ IdentityVerifier      = (*OIDCVerifier)(nil)
	_ GrantIdentityVerifier = (*OIDCVerifier)(nil)
)

// IdentityVerifier is a Verifier that also returns the authenticated principal.
// requireAuth attaches the returned principal to the request context.
type IdentityVerifier interface {
	Verifier
	VerifyIdentity(r *http.Request) (principal.Principal, error)
}

// GrantIdentityVerifier verifies a request and returns both identity and the
// OIDC scopes/roles used for route authorization.
type GrantIdentityVerifier interface {
	Verifier
	VerifyIdentityWithGrants(r *http.Request) (principal.Principal, principal.Grants, error)
}

// NewOIDC builds a verifier from validated configuration. Construction does
// not contact the provider; discovery and JWKS are fetched lazily on the first
// request and refreshed when the cache expires or an unknown key id arrives.
func NewOIDC(cfg OIDCConfig) (*OIDCVerifier, error) {
	issuer, err := normalizeIssuerURL(cfg.Issuer, cfg.RequireHTTPS)
	if err != nil {
		return nil, fmt.Errorf("auth: invalid OIDC issuer: %w", err)
	}
	audience := strings.TrimSpace(cfg.Audience)
	if audience == "" {
		return nil, errors.New("auth: OIDC audience is required")
	}
	if strings.ContainsAny(audience, "\r\n\x00") {
		return nil, errors.New("auth: OIDC audience contains a control character")
	}
	jwksURL := strings.TrimSpace(cfg.JWKSURL)
	if jwksURL != "" {
		if err := validateHTTPURL(jwksURL, cfg.RequireHTTPS); err != nil {
			return nil, fmt.Errorf("auth: invalid OIDC JWKS URL: %w", err)
		}
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	} else {
		cloned := *client
		client = &cloned
	}
	priorCheckRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := checkProviderRedirect(req, via, maxOIDCRedirects); err != nil {
			return err
		}
		if priorCheckRedirect != nil {
			return priorCheckRedirect(req, via)
		}
		return nil
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	cacheTTL := cfg.KeyCacheTTL
	if cacheTTL <= 0 {
		cacheTTL = DefaultOIDCKeyCacheTTL
	}
	refreshInterval := cfg.RefreshInterval
	if refreshInterval <= 0 {
		refreshInterval = DefaultOIDCRefreshInterval
	}
	skew := cfg.ClockSkew
	if skew == 0 {
		skew = DefaultOIDCClockSkew
	}
	if skew < 0 {
		skew = 0
	}
	roleClaims := normalizeRoleClaims(cfg.RolesClaims)
	return &OIDCVerifier{
		issuer:          issuer,
		audience:        audience,
		explicitJWKSURL: jwksURL,
		roleClaims:      roleClaims,
		client:          client,
		now:             now,
		cacheTTL:        cacheTTL,
		refreshInterval: refreshInterval,
		clockSkew:       skew,
		requireHTTPS:    cfg.RequireHTTPS,
	}, nil
}

// Verify implements Verifier.
func (v *OIDCVerifier) Verify(r *http.Request) error {
	_, err := v.VerifyIdentity(r)
	return err
}

// VerifyIdentity implements IdentityVerifier. Every missing, malformed,
// expired, wrong-issuer, wrong-audience, wrong-signature, or unknown-key
// token is reported as ErrUnauthorized without echoing token material.
func (v *OIDCVerifier) VerifyIdentity(r *http.Request) (principal.Principal, error) {
	p, _, err := v.VerifyIdentityWithGrants(r)
	return p, err
}

// VerifyIdentityWithGrants verifies the bearer token and returns the mapped
// principal plus verified scopes and roles.
func (v *OIDCVerifier) VerifyIdentityWithGrants(r *http.Request) (principal.Principal, principal.Grants, error) {
	if v == nil || r == nil {
		return principal.Principal{}, principal.Grants{}, ErrUnauthorized
	}
	token, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		return principal.Principal{}, principal.Grants{}, ErrUnauthorized
	}
	if len(token) > maxTokenBytes {
		return principal.Principal{}, principal.Grants{}, unauthorized("token too large")
	}
	return v.verifyToken(r.Context(), token)
}

func (v *OIDCVerifier) verifyToken(ctx context.Context, token string) (principal.Principal, principal.Grants, error) {
	p, grants, err := v.verifyTokenIdentity(ctx, token)
	return p, grants, err
}

func (v *OIDCVerifier) verifyTokenIdentity(ctx context.Context, token string) (principal.Principal, principal.Grants, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return principal.Principal{}, principal.Grants{}, unauthorized("malformed token")
	}
	headerBytes, err := decodeBase64URL(parts[0])
	if err != nil {
		return principal.Principal{}, principal.Grants{}, unauthorized("malformed token header")
	}
	var header struct {
		Alg  string          `json:"alg"`
		Kid  string          `json:"kid"`
		Crit json.RawMessage `json:"crit"`
	}
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return principal.Principal{}, principal.Grants{}, unauthorized("malformed token header")
	}
	if len(bytes.TrimSpace(header.Crit)) > 0 && string(bytes.TrimSpace(header.Crit)) != "null" {
		return principal.Principal{}, principal.Grants{}, unauthorized("unsupported critical header")
	}
	alg, ok := lookupAlg(header.Alg)
	if !ok {
		return principal.Principal{}, principal.Grants{}, unauthorized("unsupported signing algorithm")
	}
	payload, err := decodeBase64URL(parts[1])
	if err != nil {
		return principal.Principal{}, principal.Grants{}, unauthorized("malformed token payload")
	}
	signature, err := decodeBase64URL(parts[2])
	if err != nil || len(signature) == 0 {
		return principal.Principal{}, principal.Grants{}, unauthorized("malformed token signature")
	}
	signingInput := []byte(parts[0] + "." + parts[1])

	keys, err := v.keysFor(ctx, false)
	if err != nil {
		return principal.Principal{}, principal.Grants{}, unauthorized("signing keys unavailable")
	}
	if !hasKey(keys, header.Kid) {
		// A key rotation can introduce a kid this cache has never seen. Force a
		// refresh, bounded by the refresh interval, then try once more.
		if refreshed, refreshErr := v.keysFor(ctx, true); refreshErr == nil {
			keys = refreshed
		}
	}
	if !verifyWithAnyKey(keys, header.Kid, alg, signingInput, signature) {
		return principal.Principal{}, principal.Grants{}, unauthorized("invalid signature or unknown key")
	}

	return v.principalFromClaims(payload)
}

func hasKey(keys []jwkKey, kid string) bool {
	if kid == "" {
		return len(keys) > 0
	}
	for _, key := range keys {
		if key.kid == kid {
			return true
		}
	}
	return false
}

func verifyWithAnyKey(keys []jwkKey, kid string, alg algSpec, input, signature []byte) bool {
	for _, key := range keys {
		if kid != "" && key.kid != kid {
			continue
		}
		if !key.matchesAlg(alg) {
			continue
		}
		if key.verify(alg, input, signature) {
			return true
		}
	}
	return false
}

func (v *OIDCVerifier) principalFromClaims(payload []byte) (principal.Principal, principal.Grants, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var claims map[string]any
	if err := decoder.Decode(&claims); err != nil || claims == nil {
		return principal.Principal{}, principal.Grants{}, unauthorized("malformed token claims")
	}
	if decoder.More() {
		return principal.Principal{}, principal.Grants{}, unauthorized("malformed token claims")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return principal.Principal{}, principal.Grants{}, unauthorized("malformed token claims")
	}

	iss, ok := claims["iss"].(string)
	if !ok || iss != v.issuer {
		return principal.Principal{}, principal.Grants{}, unauthorized("issuer mismatch")
	}
	if !audienceMatches(claims["aud"], v.audience) {
		return principal.Principal{}, principal.Grants{}, unauthorized("audience mismatch")
	}
	now := v.now()
	exp, ok := numericClaim(claims["exp"])
	if !ok {
		return principal.Principal{}, principal.Grants{}, unauthorized("missing or invalid exp")
	}
	if now.After(time.Unix(exp, 0).Add(v.clockSkew)) {
		return principal.Principal{}, principal.Grants{}, unauthorized("token expired")
	}
	if raw, present := claims["nbf"]; present {
		nbf, ok := numericClaim(raw)
		if !ok {
			return principal.Principal{}, principal.Grants{}, unauthorized("invalid nbf")
		}
		if now.Add(v.clockSkew).Before(time.Unix(nbf, 0)) {
			return principal.Principal{}, principal.Grants{}, unauthorized("token not yet valid")
		}
	}
	sub, ok := claims["sub"].(string)
	sub = strings.TrimSpace(sub)
	if !ok || sub == "" || utf8.RuneCountInString(sub) > maxPrincipalIDRune || containsControl(sub) {
		return principal.Principal{}, principal.Grants{}, unauthorized("missing or invalid subject")
	}

	// Attribution trust boundary: sub is the stable identity and is always
	// the authoritative id/actor_id. preferred_username, name, and email are
	// provider-asserted display claims. An email becomes login only when the
	// provider explicitly marks it verified; an unverified email is retained
	// in email but never becomes login, actor_login, or approved_by.
	// preferred_username is used as login when present, so operators must
	// trust how their provider assigns that claim.
	email := cleanClaimString(claims["email"], maxEmailRunes)
	emailVerified, _ := claims["email_verified"].(bool)
	preferred := cleanClaimString(claims["preferred_username"], maxLoginRunes)
	display := cleanClaimString(claims["name"], maxDisplayRunes)
	if display == "" {
		given := cleanClaimString(claims["given_name"], maxDisplayRunes)
		family := cleanClaimString(claims["family_name"], maxDisplayRunes)
		display = strings.TrimSpace(given + " " + family)
		if utf8.RuneCountInString(display) > maxDisplayRunes {
			display = truncateRunes(display, maxDisplayRunes)
		}
	}
	login := preferred
	if login == "" && emailVerified && email != "" {
		login = email
	}
	if login == "" {
		login = sub
	}
	if display == "" {
		display = login
	}
	granted := principal.Authenticated(sub, login, email, display)
	grants := principal.Grants{
		Scopes: extractScopes(claims),
		Roles:  extractRoles(claims, v.roleClaims),
	}
	return granted, grants, nil
}

const (
	maxGrantValues = 128
	maxGrantRunes  = 128
)

func normalizeRoleClaims(raw []string) []string {
	if len(raw) == 0 {
		raw = strings.Split(DefaultOIDCRolesClaims, ",")
	}
	var out []string
	seen := make(map[string]bool)
	for _, item := range raw {
		path := strings.TrimSpace(item)
		if path == "" || seen[path] {
			continue
		}
		if !validClaimPath(path) {
			continue
		}
		seen[path] = true
		out = append(out, path)
	}
	if len(out) == 0 {
		for _, path := range strings.Split(DefaultOIDCRolesClaims, ",") {
			out = append(out, strings.TrimSpace(path))
		}
	}
	return out
}

func validClaimPath(path string) bool {
	for _, segment := range strings.Split(path, ".") {
		if segment == "" || len(segment) > 64 {
			return false
		}
		for _, r := range segment {
			if !(r == '_' || r == '-' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
				return false
			}
		}
	}
	return true
}

func addGrantValue(out []string, seen map[string]bool, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" || len(out) >= maxGrantValues || utf8.RuneCountInString(value) > maxGrantRunes {
		return out
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return out
		}
	}
	if seen[value] {
		return out
	}
	seen[value] = true
	return append(out, value)
}

func extractGrantValues(raw any) []string {
	switch value := raw.(type) {
	case string:
		return strings.Fields(value)
	case []any:
		var out []string
		for _, item := range value {
			if text, ok := item.(string); ok {
				out = append(out, strings.TrimSpace(text))
			}
		}
		return out
	case []string:
		return value
	default:
		return nil
	}
}

func extractScopes(claims map[string]any) []string {
	var out []string
	seen := make(map[string]bool)
	for _, key := range []string{"scope", "scp"} {
		raw, present := claims[key]
		if !present {
			continue
		}
		for _, value := range extractGrantValues(raw) {
			out = addGrantValue(out, seen, value)
		}
	}
	if out == nil {
		out = []string{}
	}
	return out
}

func claimAtPath(claims map[string]any, path string) (any, bool) {
	var current any = claims
	for _, segment := range strings.Split(path, ".") {
		object, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = object[segment]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

func extractRoles(claims map[string]any, paths []string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, path := range paths {
		raw, ok := claimAtPath(claims, path)
		if !ok {
			continue
		}
		for _, value := range extractGrantValues(raw) {
			out = addGrantValue(out, seen, value)
		}
	}
	if out == nil {
		out = []string{}
	}
	return out
}

func (v *OIDCVerifier) keysFor(ctx context.Context, forceRefresh bool) ([]jwkKey, error) {
	v.mu.Lock()
	now := v.now()
	if !forceRefresh && len(v.keys) > 0 && now.Sub(v.keysAt) < v.cacheTTL {
		keys := v.keys
		v.mu.Unlock()
		return keys, nil
	}
	if v.refreshing {
		// One request owns provider I/O. Other requests that can verify with
		// cached keys use them immediately, including an expired cache on the
		// non-forced path, rather than waiting behind the network fetch.
		// Requests that need the refreshed keys wait for that single fetch.
		if !forceRefresh && len(v.keys) > 0 {
			keys := v.keys
			v.mu.Unlock()
			return keys, nil
		}
		done := v.refreshDone
		v.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		v.mu.Lock()
		defer v.mu.Unlock()
		if len(v.keys) > 0 {
			return v.keys, nil
		}
		if v.lastRefreshErr != nil {
			return nil, v.lastRefreshErr
		}
		return nil, errors.New("auth: JWKS refresh failed")
	}
	if !v.lastRefresh.IsZero() && now.Sub(v.lastRefresh) < v.refreshInterval {
		if len(v.keys) > 0 {
			keys := v.keys
			v.mu.Unlock()
			return keys, nil
		}
		v.mu.Unlock()
		return nil, errors.New("auth: JWKS refresh rate limited")
	}

	uri := v.explicitJWKSURL
	needDiscovery := false
	if uri == "" {
		if v.discoveredJWKSURI == "" || now.Sub(v.discoveryAt) >= v.cacheTTL {
			needDiscovery = true
		} else {
			uri = v.discoveredJWKSURI
		}
	}
	v.lastRefresh = now
	v.refreshing = true
	v.lastRefreshErr = nil
	done := make(chan struct{})
	v.refreshDone = done
	v.mu.Unlock()

	var discovered string
	var keys []jwkKey
	var err error
	if needDiscovery {
		discovered, err = v.discover(ctx)
		if err == nil {
			uri = discovered
		}
	}
	if err == nil {
		keys, err = v.fetchKeys(ctx, uri)
	}

	v.mu.Lock()
	if err == nil {
		finished := v.now()
		if needDiscovery {
			v.discoveredJWKSURI = discovered
			v.discoveryAt = finished
		}
		v.keys = keys
		v.keysAt = finished
		v.lastRefreshErr = nil
	} else {
		v.lastRefreshErr = err
	}
	v.refreshing = false
	close(done)
	v.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return keys, nil
}

func (v *OIDCVerifier) discover(ctx context.Context) (string, error) {
	endpoint := v.issuer + "/.well-known/openid-configuration"
	body, err := v.getJSON(ctx, endpoint, maxDiscoveryBytes, "application/json")
	if err != nil {
		return "", err
	}
	var document struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return "", fmt.Errorf("auth: decode OIDC discovery: %w", err)
	}
	if document.Issuer != v.issuer {
		return "", errors.New("auth: OIDC discovery issuer does not match configured issuer")
	}
	jwksURI := strings.TrimSpace(document.JWKSURI)
	if err := validateHTTPURL(jwksURI, v.requireHTTPS); err != nil {
		return "", fmt.Errorf("auth: invalid OIDC discovery jwks_uri: %w", err)
	}
	return jwksURI, nil
}

func (v *OIDCVerifier) fetchKeys(ctx context.Context, uri string) ([]jwkKey, error) {
	body, err := v.getJSON(ctx, uri, maxJWKSBytes, "application/json")
	if err != nil {
		return nil, err
	}
	var document struct {
		Keys []rawJWK `json:"keys"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, fmt.Errorf("auth: decode JWKS: %w", err)
	}
	keys := make([]jwkKey, 0, len(document.Keys))
	for _, raw := range document.Keys {
		key, ok := parseJWK(raw)
		if ok {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("auth: JWKS contains no usable signing keys")
	}
	return keys, nil
}

func (v *OIDCVerifier) getJSON(ctx context.Context, endpoint string, limit int64, accept string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("auth: build provider request: %w", err)
	}
	req.Header.Set("Accept", accept)
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("auth: provider request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auth: provider answered status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("auth: read provider response: %w", err)
	}
	if int64(len(body)) > limit {
		return nil, errors.New("auth: provider response too large")
	}
	return body, nil
}

// rawJWK is the subset of RFC 7517 the verifier consumes.
type rawJWK struct {
	Kty    string   `json:"kty"`
	Kid    string   `json:"kid"`
	Use    string   `json:"use"`
	Alg    string   `json:"alg"`
	KeyOps []string `json:"key_ops"`
	N      string   `json:"n"`
	E      string   `json:"e"`
	Crv    string   `json:"crv"`
	X      string   `json:"x"`
	Y      string   `json:"y"`
}

type jwkKey struct {
	kid string
	alg string
	rsa *rsa.PublicKey
	ec  *ecdsa.PublicKey
	ed  ed25519.PublicKey
}

func parseJWK(raw rawJWK) (jwkKey, bool) {
	if raw.Use != "" && raw.Use != "sig" {
		return jwkKey{}, false
	}
	if len(raw.KeyOps) > 0 && !containsString(raw.KeyOps, "verify") {
		return jwkKey{}, false
	}
	key := jwkKey{kid: raw.Kid, alg: raw.Alg}
	if raw.Alg != "" {
		if _, ok := lookupAlg(raw.Alg); !ok {
			return jwkKey{}, false
		}
	}
	switch raw.Kty {
	case "RSA":
		nBytes, err := decodeBase64URL(raw.N)
		if err != nil || len(nBytes) == 0 {
			return jwkKey{}, false
		}
		eBytes, err := decodeBase64URL(raw.E)
		if err != nil || len(eBytes) == 0 || len(eBytes) > 4 {
			return jwkKey{}, false
		}
		n := new(big.Int).SetBytes(nBytes)
		e := new(big.Int).SetBytes(eBytes)
		if n.BitLen() < minRSABits || !e.IsInt64() || e.Int64() < 3 || e.Int64() > 1<<31-1 || e.Bit(0) == 0 {
			return jwkKey{}, false
		}
		key.rsa = &rsa.PublicKey{N: n, E: int(e.Int64())}
	case "EC":
		var curve elliptic.Curve
		switch raw.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return jwkKey{}, false
		}
		xBytes, err := decodeBase64URL(raw.X)
		if err != nil {
			return jwkKey{}, false
		}
		yBytes, err := decodeBase64URL(raw.Y)
		if err != nil {
			return jwkKey{}, false
		}
		size := (curve.Params().BitSize + 7) / 8
		if len(xBytes) != size || len(yBytes) != size {
			return jwkKey{}, false
		}
		x := new(big.Int).SetBytes(xBytes)
		y := new(big.Int).SetBytes(yBytes)
		if !curve.IsOnCurve(x, y) {
			return jwkKey{}, false
		}
		key.ec = &ecdsa.PublicKey{Curve: curve, X: x, Y: y}
	case "OKP":
		if raw.Crv != "Ed25519" {
			return jwkKey{}, false
		}
		xBytes, err := decodeBase64URL(raw.X)
		if err != nil || len(xBytes) != ed25519.PublicKeySize {
			return jwkKey{}, false
		}
		key.ed = ed25519.PublicKey(xBytes)
	default:
		return jwkKey{}, false
	}
	// If the JWK declares an algorithm, it must agree with the key material.
	if key.alg != "" {
		alg, _ := lookupAlg(key.alg)
		if !key.matchesAlg(alg) {
			return jwkKey{}, false
		}
	}
	return key, true
}

type algFamily int

const (
	algRSA algFamily = iota + 1
	algEC
	algEdDSA
)

type algSpec struct {
	name   string
	family algFamily
	pkcs1  bool // RSA PKCS#1 v1.5 when true, PSS when false
	hash   crypto.Hash
	curve  elliptic.Curve
}

func lookupAlg(name string) (algSpec, bool) {
	switch name {
	case "RS256":
		return algSpec{name: name, family: algRSA, pkcs1: true, hash: crypto.SHA256}, true
	case "RS384":
		return algSpec{name: name, family: algRSA, pkcs1: true, hash: crypto.SHA384}, true
	case "RS512":
		return algSpec{name: name, family: algRSA, pkcs1: true, hash: crypto.SHA512}, true
	case "PS256":
		return algSpec{name: name, family: algRSA, pkcs1: false, hash: crypto.SHA256}, true
	case "PS384":
		return algSpec{name: name, family: algRSA, pkcs1: false, hash: crypto.SHA384}, true
	case "PS512":
		return algSpec{name: name, family: algRSA, pkcs1: false, hash: crypto.SHA512}, true
	case "ES256":
		return algSpec{name: name, family: algEC, hash: crypto.SHA256, curve: elliptic.P256()}, true
	case "ES384":
		return algSpec{name: name, family: algEC, hash: crypto.SHA384, curve: elliptic.P384()}, true
	case "ES512":
		return algSpec{name: name, family: algEC, hash: crypto.SHA512, curve: elliptic.P521()}, true
	case "EdDSA":
		return algSpec{name: name, family: algEdDSA}, true
	default:
		return algSpec{}, false
	}
}

func (k jwkKey) matchesAlg(alg algSpec) bool {
	if k.alg != "" && k.alg != alg.name {
		return false
	}
	switch alg.family {
	case algRSA:
		return k.rsa != nil
	case algEC:
		return k.ec != nil && k.ec.Curve == alg.curve
	case algEdDSA:
		return len(k.ed) == ed25519.PublicKeySize
	default:
		return false
	}
}

func (k jwkKey) verify(alg algSpec, input, signature []byte) bool {
	if !k.matchesAlg(alg) {
		return false
	}
	switch alg.family {
	case algEdDSA:
		return ed25519.Verify(k.ed, input, signature)
	case algRSA:
		digest, _ := hashInput(alg.hash, input)
		if alg.pkcs1 {
			return rsa.VerifyPKCS1v15(k.rsa, alg.hash, digest, signature) == nil
		}
		return rsa.VerifyPSS(k.rsa, alg.hash, digest, signature, &rsa.PSSOptions{
			SaltLength: rsa.PSSSaltLengthEqualsHash,
			Hash:       alg.hash,
		}) == nil
	case algEC:
		digest, _ := hashInput(alg.hash, input)
		size := (k.ec.Curve.Params().BitSize + 7) / 8
		if len(signature) != 2*size {
			return false
		}
		r := new(big.Int).SetBytes(signature[:size])
		s := new(big.Int).SetBytes(signature[size:])
		return ecdsa.Verify(k.ec, digest, r, s)
	default:
		return false
	}
}

func hashInput(h crypto.Hash, input []byte) ([]byte, hash.Hash) {
	var fn hash.Hash
	switch h {
	case crypto.SHA256:
		fn = sha256.New()
	case crypto.SHA384:
		fn = sha512.New384()
	case crypto.SHA512:
		fn = sha512.New()
	default:
		return nil, nil
	}
	_, _ = fn.Write(input)
	return fn.Sum(nil), fn
}

func decodeBase64URL(value string) ([]byte, error) {
	value = strings.TrimRight(strings.TrimSpace(value), "=")
	if value == "" {
		return nil, errors.New("empty base64url value")
	}
	return base64.RawURLEncoding.DecodeString(value)
}

func numericClaim(raw any) (int64, bool) {
	switch value := raw.(type) {
	case json.Number:
		n, err := value.Int64()
		if err != nil {
			f, ferr := value.Float64()
			if ferr != nil {
				return 0, false
			}
			return int64(f), true
		}
		return n, true
	case float64:
		return int64(value), true
	default:
		return 0, false
	}
}

func audienceMatches(raw any, want string) bool {
	switch value := raw.(type) {
	case string:
		return value == want
	case []any:
		for _, entry := range value {
			if s, ok := entry.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

func cleanClaimString(raw any, limit int) string {
	value, ok := raw.(string)
	if !ok {
		return ""
	}
	value = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, value))
	if utf8.RuneCountInString(value) > limit {
		value = truncateRunes(value, limit)
	}
	return value
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return string(runes[:limit])
}

func containsControl(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return true
		}
	}
	return false
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func unauthorized(reason string) error {
	return fmt.Errorf("%w: %s", ErrUnauthorized, reason)
}

func normalizeIssuerURL(raw string, requireHTTPS bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("issuer is required")
	}
	if err := validateHTTPURL(raw, requireHTTPS); err != nil {
		return "", err
	}
	parsed, _ := url.Parse(raw)
	if parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
		return "", errors.New("issuer must not contain credentials, query, or fragment")
	}
	return strings.TrimRight(raw, "/"), nil
}

func validateHTTPURL(raw string, requireHTTPS bool) error {
	if raw == "" {
		return errors.New("URL is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return errors.New("must be an absolute http or https URL")
	}
	if parsed.User != nil {
		return errors.New("must not contain credentials")
	}
	switch parsed.Scheme {
	case "https":
	case "http":
		if requireHTTPS {
			return errors.New("must use https")
		}
	default:
		return errors.New("must be an absolute http or https URL")
	}
	return nil
}

// checkProviderRedirect limits discovery and JWKS fetches to a small number
// of same-origin redirects, so a redirect cannot downgrade HTTPS or send the
// fetch to another host.
func checkProviderRedirect(req *http.Request, via []*http.Request, maxRedirects int) error {
	if len(via) > maxRedirects {
		return errors.New("auth: too many provider redirects")
	}
	if len(via) == 0 || via[0].URL == nil || req == nil || req.URL == nil {
		return errors.New("auth: invalid provider redirect")
	}
	origin := via[0].URL
	if !strings.EqualFold(req.URL.Scheme, origin.Scheme) ||
		!strings.EqualFold(req.URL.Host, origin.Host) {
		return errors.New("auth: cross-origin provider redirect refused")
	}
	if req.URL.User != nil {
		return errors.New("auth: provider redirect must not contain credentials")
	}
	return nil
}
