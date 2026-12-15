package textutil

import "testing"

func TestNormalizeSpace(t *testing.T) {
	if got := NormalizeSpace("  hello   world  "); got != "hello world" {
		t.Fatalf("NormalizeSpace = %q", got)
	}
}

func TestTruncateASCII(t *testing.T) {
	if got := Truncate("abcdefgh", 5); got != "ab..." {
		t.Fatalf("Truncate short = %q", got)
	}
	if got := Truncate("abc", 5); got != "abc" {
		t.Fatalf("Truncate full = %q", got)
	}
}

func TestInitials(t *testing.T) {
	if got := Initials("ada lovelace"); got != "AL" {
		t.Fatalf("Initials = %q", got)
	}
	if got := Initials("  grace   hopper "); got != "GH" {
		t.Fatalf("Initials with extra spaces = %q", got)
	}
}

func TestSnakeCase(t *testing.T) {
	if got := SnakeCase("  Hello World  "); got != "hello_world" {
		t.Fatalf("SnakeCase = %q", got)
	}
}

func TestReverseWords(t *testing.T) {
	if got := ReverseWords("one two three"); got != "three two one" {
		t.Fatalf("ReverseWords = %q", got)
	}
}
