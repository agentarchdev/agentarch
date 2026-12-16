package prmarker

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestMarkersAreDeliveryAndRunScopedAndDistinct(t *testing.T) {
	key := Key("o/r", 7, strings.Repeat("a", 40))
	start := Started(key)
	skip1 := Skipped(key, "d1")
	skip2 := Skipped(key, "d2")
	terminal1 := CardStopped(key, "d1")
	terminal2 := CardStopped(key, "d2")
	runStop1 := RunStopped(key, "run-1")
	runStop2 := RunStopped(key, "run-2")

	markers := []string{start, skip1, skip2, terminal1, terminal2, runStop1, runStop2}
	seen := map[string]bool{}
	for _, marker := range markers {
		if seen[marker] {
			t.Fatalf("marker %q collides with an earlier marker", marker)
		}
		seen[marker] = true
		if !strings.HasPrefix(marker, "pr-fix") {
			t.Fatalf("marker %q lacks the pr-fix prefix", marker)
		}
		if got := utf8.RuneCountInString(marker); got > MaxMarkerRunes {
			t.Fatalf("marker %q is %d runes, want <= %d", marker, got, MaxMarkerRunes)
		}
	}
	// Retrying the same delivery or the same run yields the same marker.
	if got := Skipped(key, "d1"); got != skip1 {
		t.Fatalf("Skipped(d1) not deterministic: %q vs %q", got, skip1)
	}
	if got := RunStopped(key, "run-1"); got != runStop1 {
		t.Fatalf("RunStopped(run-1) not deterministic: %q vs %q", got, runStop1)
	}
	// The started marker is not a substring of a stop or skip marker, so the
	// substring-based comment dedupe never treats one as the other.
	for _, other := range []string{skip1, terminal1, runStop1} {
		if strings.Contains(other, start) {
			t.Fatalf("start marker %q is contained in %q", start, other)
		}
	}
}

func TestLongKeyStillProducesBoundedDistinctMarkers(t *testing.T) {
	key := Key(strings.Repeat("owner", 40)+"/"+strings.Repeat("repo", 40), 123456789, strings.Repeat("b", 40))
	key2 := key + "x"
	markers := []string{
		Started(key), Started(key2),
		Skipped(key, "d1"), CardStopped(key, "d1"),
		RunStopped(key, "run-1"), RunStopped(key, "run-2"),
	}
	seen := map[string]bool{}
	for _, marker := range markers {
		if seen[marker] {
			t.Fatalf("marker %q collides", marker)
		}
		seen[marker] = true
		if got := utf8.RuneCountInString(marker); got > MaxMarkerRunes {
			t.Fatalf("marker %q is %d runes, want <= %d", marker, got, MaxMarkerRunes)
		}
	}
	if !strings.HasPrefix(Skipped(key, "d1"), "pr-fix-skip:") || !strings.HasPrefix(RunStopped(key, "run-1"), "pr-fix-stop:") {
		t.Fatal("long-key markers lost their prefix")
	}
}
