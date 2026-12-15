// Package claims mints and publishes the short-lived JWT a run's agent pod
// presents alongside its virtual key.
//
// The token is signed with ES256 so the public half fits in a JWKS document
// and any workload that trusts the control plane can verify it without a
// shared secret. Claims carry the run identifiers the gateway will need when
// tool authorization lands; in this slice the token proves the run's identity
// but no component validates it yet.
package claims

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// Defaults for the token's identifying fields.
const (
	DefaultIssuer   = "agentarch-control-plane"
	DefaultAudience = "agentarch-agent"
	algorithm       = "ES256"
)

// Claims is one run's token payload.
type Claims struct {
	Issuer      string    `json:"iss"`
	Audience    string    `json:"aud"`
	Subject     string    `json:"sub"`
	IssuedAt    time.Time `json:"iat"`
	ExpiresAt   time.Time `json:"exp"`
	JTI         string    `json:"jti,omitempty"`
	RunID       string    `json:"run_id"`
	WorkspaceID string    `json:"workspace_id"`
	ProjectID   string    `json:"project_id"`
	SpecID      string    `json:"spec_id"`
	Agent       string    `json:"agent"`
	// Requester fields identify the principal that asked for the run. They
	// are additive and omitempty so old tokens and tests stay unchanged.
	RequesterKind       string `json:"requester_kind,omitempty"`
	RequesterID         string `json:"requester_id,omitempty"`
	RequesterLogin      string `json:"requester_login,omitempty"`
	RequesterActorType  string `json:"requester_actor_type,omitempty"`
	RequesterResolution string `json:"requester_resolution,omitempty"`
}

// Signer mints run tokens. The control plane depends on this interface so a
// non-ECDSA implementation can replace it without moving the call site.
type Signer interface {
	Sign(Claims) (string, error)
}

// ES256 signs and verifies tokens with an ECDSA P-256 key.
type ES256 struct {
	key      *ecdsa.PrivateKey
	kid      string
	issuer   string
	audience string
}

var _ Signer = (*ES256)(nil)

// NewES256 builds a signer. Issuer and audience fall back to the package
// defaults when empty.
func NewES256(key *ecdsa.PrivateKey, issuer, audience string) (*ES256, error) {
	if key == nil {
		return nil, errors.New("claims: private key is required")
	}
	if key.Curve != elliptic.P256() {
		return nil, errors.New("claims: private key must be a P-256 key")
	}
	if issuer == "" {
		issuer = DefaultIssuer
	}
	if audience == "" {
		audience = DefaultAudience
	}
	kid, err := keyID(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	return &ES256{key: key, kid: kid, issuer: issuer, audience: audience}, nil
}

// GenerateKey returns a fresh P-256 key, used when no configured key exists in
// local development.
func GenerateKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

// ParsePEM parses a PKCS#8 or SEC1 EC private key in PEM form.
func ParsePEM(raw []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("claims: private key is not PEM encoded")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		ecdsaKey, ok := key.(*ecdsa.PrivateKey)
		if !ok {
			return nil, errors.New("claims: private key is not an ECDSA key")
		}
		return ecdsaKey, nil
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("claims: parse private key: %w", err)
	}
	return key, nil
}

// Sign returns a compact JWS. Empty Issuer, Audience, IssuedAt, and ExpiresAt
// are filled from the signer's configuration and a one-hour lifetime.
func (s *ES256) Sign(c Claims) (string, error) {
	if c.RunID == "" {
		return "", errors.New("claims: run id is required")
	}
	if c.Issuer == "" {
		c.Issuer = s.issuer
	}
	if c.Audience == "" {
		c.Audience = s.audience
	}
	if c.Subject == "" {
		c.Subject = c.RunID
	}
	if c.IssuedAt.IsZero() {
		c.IssuedAt = time.Now().UTC()
	} else {
		c.IssuedAt = c.IssuedAt.UTC()
	}
	if c.ExpiresAt.IsZero() {
		c.ExpiresAt = c.IssuedAt.Add(time.Hour)
	} else {
		c.ExpiresAt = c.ExpiresAt.UTC()
	}
	if !c.ExpiresAt.After(c.IssuedAt) {
		return "", errors.New("claims: expiry must be after issued-at")
	}

	headerJSON, err := json.Marshal(map[string]string{
		"alg": algorithm,
		"kid": s.kid,
		"typ": "JWT",
	})
	if err != nil {
		return "", fmt.Errorf("claims: encode header: %w", err)
	}
	payloadJSON, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("claims: encode payload: %w", err)
	}

	signingInput := b64(headerJSON) + "." + b64(payloadJSON)
	digest := sha256.Sum256([]byte(signingInput))
	r, sig, err := ecdsa.Sign(rand.Reader, s.key, digest[:])
	if err != nil {
		return "", fmt.Errorf("claims: sign token: %w", err)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	sig.FillBytes(signature[32:])
	return signingInput + "." + b64(signature), nil
}

// JWKS returns the public half of the signing key in JWKS form.
func (s *ES256) JWKS() JWKS {
	size := (s.key.Curve.Params().BitSize + 7) / 8
	x := make([]byte, size)
	y := make([]byte, size)
	s.key.PublicKey.X.FillBytes(x)
	s.key.PublicKey.Y.FillBytes(y)
	return JWKS{Keys: []JWK{{
		Kty: "EC",
		Crv: "P-256",
		X:   b64(x),
		Y:   b64(y),
		Kid: s.kid,
		Use: "sig",
		Alg: algorithm,
	}}}
}

// JWK is one public key in a JWKS document.
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	Kid string `json:"kid"`
	Use string `json:"use,omitempty"`
	Alg string `json:"alg,omitempty"`
}

// JWKS is the /.well-known/jwks.json payload.
type JWKS struct {
	Keys []JWK `json:"keys"`
}

// Verify checks a compact JWS against the first matching key, then enforces
// the token's expiry. It returns the decoded claims.
func (j JWKS) Verify(token string) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Claims{}, errors.New("claims: token must have three parts")
	}

	headerJSON, err := unb64(parts[0])
	if err != nil {
		return Claims{}, fmt.Errorf("claims: decode header: %w", err)
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return Claims{}, fmt.Errorf("claims: decode header: %w", err)
	}
	if header.Alg != algorithm {
		return Claims{}, fmt.Errorf("claims: unsupported algorithm %q", header.Alg)
	}

	var key *JWK
	for i := range j.Keys {
		if j.Keys[i].Kid == header.Kid {
			key = &j.Keys[i]
			break
		}
	}
	if key == nil {
		return Claims{}, fmt.Errorf("claims: no key for kid %q", header.Kid)
	}
	publicKey, err := key.publicKey()
	if err != nil {
		return Claims{}, err
	}

	signature, err := unb64(parts[2])
	if err != nil {
		return Claims{}, fmt.Errorf("claims: decode signature: %w", err)
	}
	if len(signature) != 64 {
		return Claims{}, errors.New("claims: ES256 signature must be 64 bytes")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(signature[:32])
	s := new(big.Int).SetBytes(signature[32:])
	if !ecdsa.Verify(publicKey, digest[:], r, s) {
		return Claims{}, errors.New("claims: signature does not verify")
	}

	payloadJSON, err := unb64(parts[1])
	if err != nil {
		return Claims{}, fmt.Errorf("claims: decode payload: %w", err)
	}
	var c Claims
	if err := json.Unmarshal(payloadJSON, &c); err != nil {
		return Claims{}, fmt.Errorf("claims: decode payload: %w", err)
	}
	if !c.ExpiresAt.IsZero() && time.Now().UTC().After(c.ExpiresAt) {
		return Claims{}, errors.New("claims: token has expired")
	}
	return c, nil
}

func (k JWK) publicKey() (*ecdsa.PublicKey, error) {
	if k.Kty != "EC" || k.Crv != "P-256" {
		return nil, fmt.Errorf("claims: unsupported key type %q/%q", k.Kty, k.Crv)
	}
	xBytes, err := unb64(k.X)
	if err != nil {
		return nil, fmt.Errorf("claims: decode x: %w", err)
	}
	yBytes, err := unb64(k.Y)
	if err != nil {
		return nil, fmt.Errorf("claims: decode y: %w", err)
	}
	return &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(xBytes),
		Y:     new(big.Int).SetBytes(yBytes),
	}, nil
}

// keyID is a stable fingerprint of the public key, so a rotated key publishes
// a new kid without coordination.
func keyID(pub *ecdsa.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("claims: marshal public key: %w", err)
	}
	sum := sha256.Sum256(der)
	return fmt.Sprintf("%x", sum[:8]), nil
}

func b64(raw []byte) string {
	return base64.RawURLEncoding.EncodeToString(raw)
}

func unb64(raw string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(raw)
}
