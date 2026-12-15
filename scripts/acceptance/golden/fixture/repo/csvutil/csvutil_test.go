package csvutil

import "testing"

func TestParseLine(t *testing.T) {
	got := ParseLine("a, b ,c")
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("ParseLine = %v", got)
	}
	got = ParseLine("")
	if len(got) != 1 || got[0] != "" {
		t.Fatalf("ParseLine empty = %v", got)
	}
}
