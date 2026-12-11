// Package keys holds the virtual-key contract shared by platform services.
//
// LiteLLM returns keys with the sk- prefix, so sk- is canonical. The legacy
// sk_usr and sk_run spellings are aliases and metadata only; they are never
// minted.
package keys

import "strings"

const (
	// CanonicalPrefix is the prefix LiteLLM returns for virtual keys.
	CanonicalPrefix = "sk-"
	// UserAlias is the legacy user-scoped spelling.
	UserAlias = "sk_usr"
	// RunAlias is the legacy run-scoped spelling.
	RunAlias = "sk_run"
)

// Canonical rewrites a legacy alias prefix to the canonical sk- prefix.
// Keys that already use sk- or carry no known prefix are returned unchanged.
func Canonical(key string) string {
	for _, alias := range []string{UserAlias, RunAlias} {
		if rest, ok := strings.CutPrefix(key, alias); ok {
			return CanonicalPrefix + strings.TrimPrefix(rest, "_")
		}
	}
	return key
}

// IsVirtual reports whether key carries the canonical or a legacy alias prefix.
func IsVirtual(key string) bool {
	return strings.HasPrefix(key, CanonicalPrefix) ||
		strings.HasPrefix(key, UserAlias) ||
		strings.HasPrefix(key, RunAlias)
}
