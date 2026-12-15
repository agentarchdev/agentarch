package timeutil

import (
	"testing"
	"time"
)

func TestFormatClockShort(t *testing.T) {
	if got := FormatClock(59); got != "0:59" {
		t.Fatalf("FormatClock(59) = %q", got)
	}
	if got := FormatClock(3599); got != "59:59" {
		t.Fatalf("FormatClock(3599) = %q", got)
	}
}

func TestParseClock(t *testing.T) {
	if got, err := ParseClock("2:30"); err != nil || got != 150 {
		t.Fatalf("ParseClock(2:30) = %d, %v", got, err)
	}
	if got, err := ParseClock("1:02:03"); err != nil || got != 3723 {
		t.Fatalf("ParseClock(1:02:03) = %d, %v", got, err)
	}
	for _, bad := range []string{"", "12", "1:2:3:4", "1:x"} {
		if _, err := ParseClock(bad); err == nil {
			t.Fatalf("ParseClock(%q) should fail", bad)
		}
	}
}

func TestIsWeekend(t *testing.T) {
	saturday := time.Date(2026, time.December, 5, 12, 0, 0, 0, time.UTC)
	monday := time.Date(2026, time.December, 7, 12, 0, 0, 0, time.UTC)
	if !IsWeekend(saturday) {
		t.Fatal("Saturday should be a weekend")
	}
	if IsWeekend(monday) {
		t.Fatal("Monday should not be a weekend")
	}
}
