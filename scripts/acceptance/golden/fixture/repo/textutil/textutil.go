// Package textutil holds small string helpers for the golden fixture.
package textutil

import "strings"

// NormalizeSpace collapses runs of whitespace and trims the ends.
func NormalizeSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// Truncate limits s to max bytes and appends an ellipsis when it cuts.
func Truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}

// Initials returns the upper-case first characters of whitespace-separated words.
func Initials(name string) string {
	var b strings.Builder
	start := true
	for _, r := range name {
		if r == ' ' || r == '\t' || r == '\n' {
			start = true
			continue
		}
		if start {
			b.WriteRune(r)
			start = false
		}
	}
	return strings.ToUpper(b.String())
}

// SnakeCase lower-cases s and turns runs of spaces, hyphens and underscores
// into one underscore.
func SnakeCase(s string) string {
	var b strings.Builder
	previousSeparator := false
	for _, r := range strings.TrimSpace(s) {
		switch r {
		case ' ', '-', '_':
			if !previousSeparator && b.Len() > 0 {
				b.WriteByte('_')
				previousSeparator = true
			}
		default:
			b.WriteRune(r)
			previousSeparator = false
		}
	}
	return strings.ToLower(b.String())
}

// ReverseWords reverses the order of whitespace-separated words.
func ReverseWords(s string) string {
	fields := strings.Fields(s)
	out := make([]string, len(fields))
	for i := range fields {
		out[len(fields)-1-i] = fields[i]
	}
	return strings.Join(out, " ")
}
