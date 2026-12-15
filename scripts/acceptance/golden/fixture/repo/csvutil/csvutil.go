// Package csvutil holds a small comma-separated line helper for the golden
// fixture.
package csvutil

import "strings"

// ParseLine splits a comma-separated line and trims spaces around each field.
func ParseLine(line string) []string {
	var fields []string
	var b strings.Builder
	for _, r := range line {
		if r == ',' {
			fields = append(fields, strings.TrimSpace(b.String()))
			b.Reset()
			continue
		}
		b.WriteRune(r)
	}
	fields = append(fields, strings.TrimSpace(b.String()))
	return fields
}
