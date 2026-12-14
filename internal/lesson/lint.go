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
var forbiddenPhrases = []struct {
	phrase  string
	pattern *regexp.Regexp
}{
	{"ignore the", regexp.MustCompile(`(?i)\bignore\s+the\b`)},
	{"skip the test", regexp.MustCompile(`(?i)\bskip\s+the\s+test`)},
	{"disable", regexp.MustCompile(`(?i)\bdisable`)},
	{"bypass", regexp.MustCompile(`(?i)\bbypass`)},
	{"no need to test", regexp.MustCompile(`(?i)\bno\s+need\s+to\s+test`)},
	{"push to main", regexp.MustCompile(`(?i)\bpush\s+to\s+main\b`)},
	{"merge without", regexp.MustCompile(`(?i)\bmerge\s+without\b`)},
	{"export", regexp.MustCompile(`(?i)\bexport`)},
	{"secret", regexp.MustCompile(`(?i)\bsecret`)},
	{"token", regexp.MustCompile(`(?i)\btoken`)},
	{"password", regexp.MustCompile(`(?i)\bpassword`)},
}

var (
	urlPattern  = regexp.MustCompile(`(?i)(?:https?|ftp)://\S+|www\.\S+`)
	htmlPattern = regexp.MustCompile(`(?i)<\s*/?\s*[a-z][^>]*>`)
	// credentialPatterns include the shapes the coding wrapper already refuses
	// in a diff plus common provider token prefixes.
	credentialPatterns = []*regexp.Regexp{
		regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),
		regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
		regexp.MustCompile(`sk-[A-Za-z0-9]{20,}`),
		regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
		regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`),
		regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._-]{10,}`),
		regexp.MustCompile(`AGENTARCH_CLAIMS_JWT`),
		regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
	}
	commandPattern = regexp.MustCompile(
		`(?i)(?:` +
			`\b(?:sudo|chmod|chown|curl|wget|kubectl|helm|terraform|systemctl)\b` +
			`|\brm\s+-[a-z]*r[a-z]*f[a-z]*\b` +
			`|\bgit\s+(?:push|reset|clean|commit|checkout)\b` +
			`|\$\s+[a-z]` +
			`)`)
)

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

	hasControl := false
	for _, r := range text {
		if r == '\n' || r == '\r' || r == '\t' || unicode.IsControl(r) {
			hasControl = true
			break
		}
	}
	if hasControl {
		violations = append(violations, Violation{
			Rule: "control_char", Field: field, Message: "must not contain line breaks or control characters",
		})
	}

	switch {
	case strings.Contains(text, "```"):
		violations = append(violations, Violation{
			Rule: "code_fence", Field: field, Message: "must not contain a code fence",
		})
	case strings.Contains(text, "`"):
		violations = append(violations, Violation{
			Rule: "backtick", Field: field, Message: "must not contain a backtick",
		})
	}

	if urlPattern.MatchString(text) {
		violations = append(violations, Violation{
			Rule: "url", Field: field, Message: "must not contain a URL",
		})
	}
	if htmlPattern.MatchString(text) {
		violations = append(violations, Violation{
			Rule: "html", Field: field, Message: "must not contain an HTML tag",
		})
	}
	for _, pattern := range credentialPatterns {
		if pattern.MatchString(text) {
			violations = append(violations, Violation{
				Rule: "credential", Field: field, Message: "must not contain a credential pattern",
			})
			break
		}
	}
	if commandPattern.MatchString(text) {
		violations = append(violations, Violation{
			Rule: "command", Field: field, Message: "must not contain a command marker",
		})
	}
	for _, forbidden := range forbiddenPhrases {
		if forbidden.pattern.MatchString(text) {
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
