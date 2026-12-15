// Package pathutil holds small slash-separated path helpers for the golden
// fixture.
package pathutil

import "strings"

// Join joins non-empty parts with single slashes and trims outer slashes.
func Join(parts ...string) string {
	clean := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.Trim(part, "/")
		if part != "" {
			clean = append(clean, part)
		}
	}
	return strings.Join(clean, "/")
}

// Base returns the final element of p.
func Base(p string) string {
	index := strings.LastIndex(p, "/")
	if index < 0 {
		return p
	}
	return p[index+1:]
}

// Ext returns the suffix beginning at the first dot in p.
func Ext(p string) string {
	index := strings.Index(p, ".")
	if index < 0 {
		return ""
	}
	return p[index:]
}

// CleanSlashes collapses repeated slashes into one.
func CleanSlashes(p string) string {
	var b strings.Builder
	previousSlash := false
	for _, r := range p {
		if r == '/' {
			if previousSlash {
				continue
			}
			previousSlash = true
		} else {
			previousSlash = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// NormalizePath trims surrounding spaces and collapses repeated slashes.
func NormalizePath(p string) string {
	p = strings.TrimSpace(p)
	var b strings.Builder
	previousSlash := false
	for _, r := range p {
		if r == '/' {
			if previousSlash {
				continue
			}
			previousSlash = true
		} else {
			previousSlash = false
		}
		b.WriteRune(r)
	}
	return b.String()
}
