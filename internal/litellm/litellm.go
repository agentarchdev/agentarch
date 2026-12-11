// Package litellm talks to the LiteLLM proxy's key-management API.
//
// The slice needs three calls: mint a run-scoped virtual key, inspect its
// spend, and delete it. Phase 2 ships the interface and a stub; the HTTP
// client lands in Phase 3 behind the same interface.
package litellm

import (
	"context"
	"errors"
	"time"
)

// ErrNotImplemented is returned by Stub. It is never wrapped, so callers can
// test for it with errors.Is.
var ErrNotImplemented = errors.New("litellm: key client not implemented")

// Client is the control plane's whole view of LiteLLM.
type Client interface {
	// Generate mints a virtual key.
	Generate(ctx context.Context, req GenerateRequest) (Generated, error)
	// Info reports a key's spend and limits.
	Info(ctx context.Context, key string) (KeyInfo, error)
	// Delete removes a key. Deleting an already absent key is not an error.
	Delete(ctx context.Context, key string) error
}

// GenerateRequest is the subset of /key/generate the slice uses.
type GenerateRequest struct {
	// Alias is the run identifier sent to LiteLLM, conventionally run-<id>.
	Alias string
	// UserID owns the key's spend.
	UserID string
	// Models restricts the key to the run's model.
	Models []string
	// MaxBudget is the run's hard cap in US dollars.
	MaxBudget float64
	// Duration is the key TTL. It must be shorter than the budget window.
	Duration time.Duration
	// Metadata carries the analytics identifiers on the v1 path.
	Metadata map[string]string
}

// Generated is a freshly minted key.
type Generated struct {
	Key     string
	Alias   string
	Expires time.Time
}

// KeyInfo is the spend and limit state of an existing key.
type KeyInfo struct {
	Alias     string
	Spend     float64
	MaxBudget float64
	Expires   time.Time
}

// Stub is a Client with no proxy behind it. Every method reports
// ErrNotImplemented instead of fabricating success.
type Stub struct{}

var _ Client = Stub{}

// Generate implements Client.
func (Stub) Generate(context.Context, GenerateRequest) (Generated, error) {
	return Generated{}, ErrNotImplemented
}

// Info implements Client.
func (Stub) Info(context.Context, string) (KeyInfo, error) {
	return KeyInfo{}, ErrNotImplemented
}

// Delete implements Client.
func (Stub) Delete(context.Context, string) error {
	return ErrNotImplemented
}
