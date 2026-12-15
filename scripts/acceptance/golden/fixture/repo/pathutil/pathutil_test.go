package pathutil

import "testing"

func TestJoin(t *testing.T) {
	if got := Join("a/", "/b", "c"); got != "a/b/c" {
		t.Fatalf("Join = %q", got)
	}
	if got := Join("", "/"); got != "" {
		t.Fatalf("Join empty = %q", got)
	}
}

func TestBase(t *testing.T) {
	if got := Base("a/b/c.txt"); got != "c.txt" {
		t.Fatalf("Base = %q", got)
	}
	if got := Base("plain"); got != "plain" {
		t.Fatalf("Base plain = %q", got)
	}
}

func TestExt(t *testing.T) {
	if got := Ext("notes.txt"); got != ".txt" {
		t.Fatalf("Ext = %q", got)
	}
	if got := Ext("notes"); got != "" {
		t.Fatalf("Ext none = %q", got)
	}
}

func TestCleanSlashes(t *testing.T) {
	if got := CleanSlashes("/a//b///c"); got != "/a/b/c" {
		t.Fatalf("CleanSlashes = %q", got)
	}
}

func TestNormalizePath(t *testing.T) {
	if got := NormalizePath("  /a//b/  "); got != "/a/b/" {
		t.Fatalf("NormalizePath = %q", got)
	}
}
