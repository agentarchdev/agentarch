// Package webhook verifies a provider delivery and turns it into a typed card
// event.
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

// Headers the platform reads. GitHub sends both a SHA-256 and a legacy SHA-1
// signature; only the SHA-256 one is accepted.
const (
	SignatureHeader = "X-Hub-Signature-256"
	DeliveryHeader  = "X-GitHub-Delivery"
	EventHeader     = "X-GitHub-Event"
)

// EventProjectsV2Item and EventIssueComment are the events the board surface
// acts on. An organization webhook also sends `ping` when it is created and
// may send other events; a delivery for any other event is accepted and
// ignored.
const (
	EventProjectsV2Item = "projects_v2_item"
	EventIssueComment   = "issue_comment"
)

// ErrSignature reports a delivery whose signature does not match its body.
// The handler answers it as unauthorized and does no work.
var ErrSignature = errors.New("webhook: signature does not match the body")

// Verify checks an X-Hub-Signature-256 value against the exact bytes received.
//
// The raw body is used, never a re-encoded form: a decoder that reformats JSON
// changes the bytes and would make a valid delivery fail.
func Verify(secret []byte, header string, body []byte) error {
	if len(secret) == 0 {
		return errors.New("webhook: no secret is configured")
	}
	value := strings.TrimSpace(header)
	if value == "" {
		return ErrSignature
	}
	const prefix = "sha256="
	if !strings.HasPrefix(value, prefix) {
		return ErrSignature
	}
	provided, err := hex.DecodeString(strings.TrimPrefix(value, prefix))
	if err != nil || len(provided) != sha256.Size {
		return ErrSignature
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	if !hmac.Equal(provided, mac.Sum(nil)) {
		return ErrSignature
	}
	return nil
}

// Sign returns the header value for a body. Tests and the acceptance harness
// use it; the platform itself only verifies.
func Sign(secret []byte, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}
