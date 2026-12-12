// Package auth authenticates control-plane requests.
//
// The slice ships one implementation: a static bearer token compared in
// constant time. User-facing routes use CONTROL_PLANE_DEV_AUTH_TOKEN; the
// internal revoke route uses INTERNAL_SERVICE_TOKEN. Keycloak replaces the
// user-facing verifier behind the same Verifier interface.
package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"github.com/agentarchdev/agentarch/internal/config"
)

// ErrUnauthorized is returned when a request carries no usable bearer token.
var ErrUnauthorized = errors.New("auth: unauthorized")

// Verifier decides whether a request may proceed.
type Verifier interface {
	// Verify returns nil when r carries a valid credential and ErrUnauthorized
	// otherwise.
	Verify(r *http.Request) error
}

// DevVerifier compares a bearer token against one configured value. It does
// not implement rotation, expiry, or claims; it exists so the authorization
// path and its tests are real before Keycloak arrives.
type DevVerifier struct {
	// want is the SHA-256 of the configured token. Hashing both sides keeps
	// the comparison constant-time even when the lengths differ.
	want    [sha256.Size]byte
	enabled bool
}

var _ Verifier = (*DevVerifier)(nil)

// NewDev returns the user-facing development verifier. An empty token disables
// it: every request is rejected. It fails when token is set while environment
// is production, because a shared static token must not authenticate users
// there.
func NewDev(token, environment string) (*DevVerifier, error) {
	if token != "" && strings.EqualFold(strings.TrimSpace(environment), config.EnvProduction) {
		return nil, errors.New("CONTROL_PLANE_DEV_AUTH_TOKEN must not be set when AGENTARCH_ENV=production")
	}
	return NewInternal(token), nil
}

// NewInternal returns a verifier for the internal service token. The token is
// issued into the cluster, so it has no production guard; an empty value
// disables the verifier and rejects every request.
func NewInternal(token string) *DevVerifier {
	if token == "" {
		return &DevVerifier{}
	}
	return &DevVerifier{want: sha256.Sum256([]byte(token)), enabled: true}
}

// Verify implements Verifier.
func (v *DevVerifier) Verify(r *http.Request) error {
	if v == nil || !v.enabled {
		return ErrUnauthorized
	}
	token, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		return ErrUnauthorized
	}
	got := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(got[:], v.want[:]) != 1 {
		return ErrUnauthorized
	}
	return nil
}

func bearerToken(header string) (string, bool) {
	scheme, rest, found := strings.Cut(header, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token := strings.TrimSpace(rest)
	if token == "" {
		return "", false
	}
	return token, true
}
