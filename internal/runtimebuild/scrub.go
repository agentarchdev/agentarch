package runtimebuild

import (
	"regexp"
	"strings"
)

// Runtime build logs and failure messages are stored in Postgres and served by
// the API. Before either happens they pass through Scrub, which masks the
// token-like patterns the platform's other redaction checks use and never
// echoes a matched value. The workflow also scrubs its bounded excerpt before
// uploading the result artifact.
var scrubPatterns = []struct {
	pattern *regexp.Regexp
	mask    string
}{
	{regexp.MustCompile(`(?i)docker\s+login[^\n]*`), "docker login [redacted]"},
	{regexp.MustCompile(`(?i)authorization:\s*(bearer|basic|token)\s+[^\s"']+`), "Authorization: [redacted]"},
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{12,}`), "[redacted bearer]"},
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`), "[redacted private key]"},
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`), "[redacted private key]"},
	{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9_]{8,}`), "[redacted github token]"},
	{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{8,}`), "[redacted github token]"},
	{regexp.MustCompile(`(^|[^A-Za-z0-9])sk[-_][A-Za-z0-9_-]{8,}`), "${1}[redacted api key]"},
	{regexp.MustCompile(`AKIA[0-9A-Z]{16}`), "[redacted aws key]"},
	{regexp.MustCompile(`AIza[0-9A-Za-z_-]{30,}`), "[redacted google key]"},
	{regexp.MustCompile(`(?i)password[=:]\s*\S+`), "password=[redacted]"},
	{regexp.MustCompile(`(?i)token[=:]\s*[A-Za-z0-9._~+/=-]{12,}`), "token=[redacted]"},
}

// Scrub masks credential-like material in text. It is deterministic and
// bounded: the caller truncates before or after as needed.
func Scrub(text string) string {
	if text == "" {
		return text
	}
	out := text
	for _, rule := range scrubPatterns {
		out = rule.pattern.ReplaceAllString(out, rule.mask)
	}
	return out
}

// ScrubAndBound scrubs text and bounds it to max bytes.
func ScrubAndBound(text string, max int) string {
	return Truncate(Scrub(text), max)
}

// IsSecretLike keeps parity with the recipe validator's secret detection for
// workflow result messages before they are stored.
func IsSecretLike(text string) bool {
	for _, rule := range scrubPatterns {
		if rule.pattern.MatchString(text) {
			return true
		}
	}
	return false
}

// TrimTail keeps the last max bytes of a log (build failures are usually at
// the end), prefixed with a marker when truncated.
func TrimTail(text string, max int) string {
	if max <= 0 || len(text) <= max {
		return text
	}
	trimmed := text[len(text)-max:]
	if idx := strings.IndexByte(trimmed, '\n'); idx >= 0 && idx < len(trimmed)/2 {
		trimmed = trimmed[idx+1:]
	}
	return "...(truncated)...\n" + trimmed
}
