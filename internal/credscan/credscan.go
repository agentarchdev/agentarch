// Package credscan recognizes and redacts credential-shaped text.
//
// It is shared by the pull-request diff redactor, the durable run metadata
// validation and the rejection record validation so every boundary uses the
// same token shapes and the same PEM/certificate handling.
package credscan

import (
	"regexp"
	"strings"
)

// RedactedMarker replaces every credential-shaped substring.
const RedactedMarker = "[redacted]"

var credentialPatterns = []*regexp.Regexp{
	// JWTs (three base64url segments).
	regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`),
	// The shapes the coding wrapper already refuses to push.
	regexp.MustCompile(`ghp_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`AGENTARCH_CLAIMS_JWT`),
	// Common provider prefixes. Each is a complete token shape, not a word, so
	// ordinary prose is not rewritten.
	regexp.MustCompile(`gh[ousra]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`sk-proj-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`glpat-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
	regexp.MustCompile(`ASIA[0-9A-Z]{16}`),
	regexp.MustCompile(`AIza[0-9A-Za-z_-]{35}`),
	regexp.MustCompile(`npm_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`pypi-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`hf_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/=-]{20,}`),
	// URLs carrying userinfo, for example https://user:secret@example.invalid
	// or https://token@example.invalid. A bare URL has no @ before its path.
	regexp.MustCompile(`(?i)https?://[^/\s@:]+:[^/\s@]+@`),
	regexp.MustCompile(`(?i)https?://[^/\s@:]+@`),
}

var (
	pemBeginRE = regexp.MustCompile(`(?i)-----BEGIN ([A-Z0-9 ]+)-----`)
	base64RE   = regexp.MustCompile(`^[A-Za-z0-9+/]+={0,2}$`)
)

// Redact replaces every credential-shaped substring with [redacted]. Complete
// and truncated/partial private-key and certificate PEM blocks are removed,
// including armored body fragments that appear without a BEGIN header.
func Redact(text string) string {
	if text == "" {
		return text
	}
	out := redactPEMBlocks(text)
	out = redactArmoredBodyLines(out)
	for _, pattern := range credentialPatterns {
		out = pattern.ReplaceAllString(out, RedactedMarker)
	}
	return out
}

// Contains reports whether text carries any credential shape Redact would
// replace.
func Contains(text string) bool {
	return text != "" && Redact(text) != text
}

func sensitivePEMLabel(label string) bool {
	upper := strings.ToUpper(strings.TrimSpace(label))
	return strings.Contains(upper, "PRIVATE KEY") || strings.Contains(upper, "CERTIFICATE")
}

func redactPEMBlocks(text string) string {
	var out strings.Builder
	rest := text
	for {
		loc := pemBeginRE.FindStringSubmatchIndex(rest)
		if loc == nil {
			out.WriteString(rest)
			return out.String()
		}
		label := rest[loc[2]:loc[3]]
		if !sensitivePEMLabel(label) {
			// Keep the non-sensitive header (for example a public key) and
			// continue scanning after it.
			out.WriteString(rest[:loc[1]])
			rest = rest[loc[1]:]
			continue
		}
		out.WriteString(rest[:loc[0]])
		out.WriteString(RedactedMarker)
		suffix := rest[loc[1]:]
		end := pemEndIndex(suffix, label)
		if end < 0 {
			// A BEGIN header without its END marker covers the remainder of
			// the patch: either it was truncated or the patch started inside
			// the block. Replacing through the end keeps the armored body out.
			return out.String()
		}
		rest = suffix[end:]
	}
}

// pemEndIndex returns the byte offset just after the matching END marker, or
// -1 when the header has no matching end in the remaining text.
func pemEndIndex(text, label string) int {
	re := regexp.MustCompile(`(?i)-----END ` + regexp.QuoteMeta(strings.TrimSpace(label)) + `-----`)
	loc := re.FindStringIndex(text)
	if loc == nil {
		return -1
	}
	return loc[1]
}

// redactArmoredBodyLines catches truncated key/certificate bodies whose BEGIN
// header was itself cut off. PEM armor is base64, so a long base64-only line
// (or a run of adjacent ones) is treated as a body fragment.
func redactArmoredBodyLines(text string) string {
	lines := strings.SplitAfter(text, "\n")
	type candidate struct {
		text   string // trimmed token without the diff marker/newline
		basic  bool
		strong bool
	}
	candidates := make([]candidate, len(lines))
	for i, line := range lines {
		content := strings.TrimSuffix(line, "\n")
		content = strings.TrimSuffix(content, "\r")
		token, basic, strong := armoredLineCandidate(content)
		candidates[i] = candidate{text: token, basic: basic, strong: strong}
	}
	var out strings.Builder
	for i, line := range lines {
		c := candidates[i]
		use := c.basic && (c.strong || (i > 0 && candidates[i-1].basic) || (i+1 < len(candidates) && candidates[i+1].basic))
		if !use {
			out.WriteString(line)
			continue
		}
		replaced := strings.Replace(line, c.text, RedactedMarker, 1)
		if replaced == line {
			out.WriteString(line)
			continue
		}
		out.WriteString(replaced)
	}
	return out.String()
}

func armoredLineCandidate(content string) (token string, basic, strong bool) {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return "", false, false
	}
	// Unified diff lines carry one prefix byte before the content.
	body := trimmed
	if len(body) > 1 && (body[0] == '+' || body[0] == '-' || body[0] == ' ') {
		candidate := strings.TrimSpace(body[1:])
		if base64RE.MatchString(candidate) {
			body = candidate
		}
	}
	if len(body) < 40 || !base64RE.MatchString(body) {
		return "", false, false
	}
	var upper, lower, digit bool
	for _, r := range body {
		switch {
		case r >= 'A' && r <= 'Z':
			upper = true
		case r >= 'a' && r <= 'z':
			lower = true
		case r >= '0' && r <= '9':
			digit = true
		}
	}
	if !upper || !lower {
		return "", false, false
	}
	hasSymbol := strings.ContainsAny(body, "+/=")
	basic = true
	switch {
	case strings.HasPrefix(body, "MII"):
		strong = true
	case strings.HasSuffix(body, "=") && len(body) >= 40:
		strong = true
	case len(body) >= 64 && (digit || hasSymbol):
		strong = true
	case digit && hasSymbol:
		strong = true
	}
	return body, basic, strong
}
