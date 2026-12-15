// Package timeutil holds small clock and calendar helpers for the golden
// fixture.
package timeutil

import (
	"fmt"
	"strings"
	"time"
)

// FormatClock formats a whole number of seconds as M:SS.
func FormatClock(seconds int) string {
	if seconds < 0 {
		seconds = 0
	}
	minutes := seconds / 60
	secs := seconds % 60
	return fmt.Sprintf("%d:%02d", minutes, secs)
}

// ParseClock parses M:SS or H:MM:SS into whole seconds.
func ParseClock(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty clock")
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, fmt.Errorf("invalid clock %q", s)
	}
	total := 0
	for _, part := range parts {
		if part == "" {
			return 0, fmt.Errorf("invalid clock %q", s)
		}
		value := 0
		for _, r := range part {
			if r < '0' || r > '9' {
				return 0, fmt.Errorf("invalid clock %q", s)
			}
			value = value*10 + int(r-'0')
		}
		total = total*60 + value
	}
	return total, nil
}

// IsWeekend reports whether t is a Saturday or Sunday.
func IsWeekend(t time.Time) bool {
	weekday := t.Weekday()
	return weekday == time.Saturday || weekday == time.Sunday
}
