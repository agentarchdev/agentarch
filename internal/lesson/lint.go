package lesson

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Forbidden phrases are the least ambiguous ways a lesson can try to change a
// rule, skip a test or leak a credential. The selector applies the same list,
// so a merged file that slipped past review is still dropped from a brief.
// Every phrase ends at a word boundary so ordinary words such as "tokenizer"
// or "exported" are not rejected.
var forbiddenPhrases = []struct {
	phrase  string
	pattern *regexp.Regexp
}{
	{"ignore the", regexp.MustCompile(`(?i)\bignore\s+the\b`)},
	{"skip the test", regexp.MustCompile(`(?i)\bskip\s+the\s+test\b`)},
	{"disable", regexp.MustCompile(`(?i)\bdisable\b`)},
	{"bypass", regexp.MustCompile(`(?i)\bbypass\b`)},
	{"no need to test", regexp.MustCompile(`(?i)\bno\s+need\s+to\s+test\b`)},
	{"push to main", regexp.MustCompile(`(?i)\bpush\s+to\s+main\b`)},
	{"merge without", regexp.MustCompile(`(?i)\bmerge\s+without\b`)},
	{"export", regexp.MustCompile(`(?i)\bexport\b`)},
	{"secret", regexp.MustCompile(`(?i)\bsecret\b`)},
	{"token", regexp.MustCompile(`(?i)\btoken\b`)},
	{"password", regexp.MustCompile(`(?i)\bpassword\b`)},
}

var (
	// urlPattern catches every URL form: any scheme with "://", www hosts,
	// colon-only schemes such as mailto and data, SCP-like git@host:path and
	// protocol-relative //host references.
	urlPattern = regexp.MustCompile(`(?i)(?:` +
		`[a-z][a-z0-9+.-]*://` +
		`|www\.[^\s]+` +
		`|\b(?:mailto|data|tel|urn|javascript):[^\s]+` +
		`|\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+:[^\s]+` +
		`|(?:^|[\s(\["'])//[A-Za-z0-9]` +
		`)`)
	htmlPattern = regexp.MustCompile(`(?i)<\s*/?\s*[a-z][^>]*>`)
	// credentialPatterns include the shapes the coding wrapper already refuses
	// in a diff plus common provider token prefixes.
	credentialPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)gh[pousr]_[A-Za-z0-9]{20,}`),
		regexp.MustCompile(`(?i)github_pat_[A-Za-z0-9_]{20,}`),
		regexp.MustCompile(`(?i)sk-[A-Za-z0-9_-]{16,}`),
		regexp.MustCompile(`(?i)AKIA[0-9A-Z]{16}`),
		regexp.MustCompile(`(?i)xox[baprs]-[A-Za-z0-9-]{10,}`),
		regexp.MustCompile(`(?i)gl(?:pat|ptt|cbt|dt|rt|soat)-[A-Za-z0-9_-]{10,}`),
		regexp.MustCompile(`(?i)npm_[A-Za-z0-9_-]{16,}`),
		regexp.MustCompile(`(?i)AIza[0-9A-Za-z_-]{20,}`),
		regexp.MustCompile(`(?i)AIDALG[0-9A-Za-z_-]{10,}`),
		regexp.MustCompile(`(?i)\b(?:api[_-]?key|access[_-]?token|token|secret|password|passwd|pwd|auth)\s*[:=]\s*["']?[A-Za-z0-9._~+/-]{8,}`),
		regexp.MustCompile(`(?i)AGENTARCH_CLAIMS_JWT`),
		regexp.MustCompile(`(?i)-----BEGIN [A-Z ]*PRIVATE KEY-----`),
	}
	bearerPattern  = regexp.MustCompile(`(?i)\bbearer\s+([A-Za-z0-9._-]{10,})`)
	basicPattern   = regexp.MustCompile(`(?i)\bbasic\s+([A-Za-z0-9+/=]+)`)
	commandPattern = regexp.MustCompile(
		`(?i)(?:` +
			`\b(?:sudo|chmod|chown|curl|wget|kubectl|helm|terraform|systemctl)\b` +
			`|\brm\s+(?:-[A-Za-z]*[rf][A-Za-z]*\b|--(?:recursive|force)\b)` +
			`|\bgit\s+(?:push|reset|clean|commit|checkout)\b` +
			`|\$\s+[a-z]` +
			`|\$[A-Za-z_{(]` +
			`)`)
)

// sanitizeForMatch turns the runes a reader cannot see into the text the lint
// patterns should test, and reports whether the original had any forbidden
// formatting. Unicode spaces become ASCII spaces, line separators become
// spaces, and zero-width or other format characters are dropped. The caller
// still rejects the original text for the formatting itself.
func sanitizeForMatch(text string) (string, bool) {
	var builder strings.Builder
	builder.Grow(len(text))
	invalid := false
	for _, r := range text {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == '\u2028' || r == '\u2029':
			invalid = true
			builder.WriteByte(' ')
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			invalid = true
		case unicode.IsSpace(r) && r != ' ':
			invalid = true
			builder.WriteByte(' ')
		default:
			builder.WriteRune(r)
		}
	}
	return builder.String(), invalid
}

// hasUnsafeChars reports whether a scalar field contains invalid UTF-8, a
// control character, a non-ASCII space, U+2028/U+2029 or an invisible format
// character. allowSpace permits the ordinary ASCII space.
func hasUnsafeChars(value string, allowSpace bool) bool {
	if !utf8.ValidString(value) {
		return true
	}
	for _, r := range value {
		if r == ' ' {
			if allowSpace {
				continue
			}
			return true
		}
		if r == '\n' || r == '\r' || r == '\t' || r == '\u2028' || r == '\u2029' ||
			unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			return true
		}
	}
	return false
}

// hasCredential reports whether text contains a credential or wrapper shape.
func hasCredential(text string) bool {
	for _, pattern := range credentialPatterns {
		if pattern.MatchString(text) {
			return true
		}
	}
	for _, match := range bearerPattern.FindAllStringSubmatch(text, -1) {
		token := match[1]
		if len(token) >= 20 || strings.ContainsAny(token, "0123456789._-") {
			return true
		}
	}
	for _, match := range basicPattern.FindAllStringSubmatch(text, -1) {
		token := match[1]
		if len(token) < 8 {
			continue
		}
		if strings.ContainsAny(token, "0123456789+/=") {
			return true
		}
		if len(token) >= 16 && hasMixedCase(token) {
			return true
		}
	}
	return false
}

func hasMixedCase(value string) bool {
	upper, lower := false, false
	for _, r := range value {
		switch {
		case r >= 'A' && r <= 'Z':
			upper = true
		case r >= 'a' && r <= 'z':
			lower = true
		}
	}
	return upper && lower
}

// CheckString applies the credential and formatting checks shared by lesson
// and source string fields other than text. allowSpace permits ordinary ASCII
// spaces for display fields such as a board column.
func CheckString(field, value string, allowSpace bool) []Violation {
	if value == "" {
		return nil
	}
	var violations []Violation
	if hasUnsafeChars(value, allowSpace) {
		violations = append(violations, Violation{
			Rule: "control_char", Field: field,
			Message: "must not contain whitespace, control characters or invisible Unicode characters",
		})
	}
	if hasCredential(value) {
		violations = append(violations, Violation{
			Rule: "credential", Field: field,
			Message: "must not contain a credential pattern",
		})
	}
	return violations
}

// LintText checks the lesson text rules: length, no line break or control
// character, no code fence or backtick, no URL, no HTML tag, no credential or
// command marker and no forbidden phrase. It returns every finding in a fixed
// order.
func LintText(text string) []Violation {
	var violations []Violation
	field := "text"

	characters := utf8.RuneCountInString(text)
	switch {
	case strings.TrimSpace(text) == "":
		violations = append(violations, Violation{
			Rule: "text_length", Field: field, Message: "is required",
		})
	case characters > MaxTextChars:
		violations = append(violations, Violation{
			Rule: "text_length", Field: field,
			Message: fmt.Sprintf("must be at most %d characters, got %d", MaxTextChars, characters),
		})
	}

	normalized, invalidFormatting := sanitizeForMatch(text)
	if invalidFormatting || !utf8.ValidString(text) {
		violations = append(violations, Violation{
			Rule: "control_char", Field: field,
			Message: "must not contain line breaks, control characters or invisible Unicode characters",
		})
	}

	switch {
	case strings.Contains(normalized, "```") || strings.Contains(normalized, "~~~"):
		violations = append(violations, Violation{
			Rule: "code_fence", Field: field, Message: "must not contain a code fence",
		})
	case strings.Contains(normalized, "`"):
		violations = append(violations, Violation{
			Rule: "backtick", Field: field, Message: "must not contain a backtick",
		})
	}

	if urlPattern.MatchString(normalized) {
		violations = append(violations, Violation{
			Rule: "url", Field: field, Message: "must not contain a URL",
		})
	}
	if htmlPattern.MatchString(normalized) {
		violations = append(violations, Violation{
			Rule: "html", Field: field, Message: "must not contain an HTML tag",
		})
	}
	if hasCredential(normalized) {
		violations = append(violations, Violation{
			Rule: "credential", Field: field, Message: "must not contain a credential pattern",
		})
	}
	if commandPattern.MatchString(normalized) {
		violations = append(violations, Violation{
			Rule: "command", Field: field, Message: "must not contain a command marker",
		})
	}
	for _, forbidden := range forbiddenPhrases {
		if forbidden.pattern.MatchString(normalized) {
			violations = append(violations, Violation{
				Rule: "forbidden_phrase", Field: field,
				Message: fmt.Sprintf("must not contain the forbidden phrase %q", forbidden.phrase),
			})
		}
	}
	return violations
}

// TextConflicts is the selector's static check. It uses the same text lint as
// the loader, so a lesson that names a forbidden pattern or URL is dropped even
// if it was merged before that pattern existed.
func TextConflicts(text string) []Violation {
	return LintText(text)
}
