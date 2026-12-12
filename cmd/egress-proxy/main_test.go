package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadHostsCombinesFileAndEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts.txt")
	if err := os.WriteFile(path, []byte("# platform\n\ngithub.com\n"), 0o644); err != nil {
		t.Fatalf("write hosts: %v", err)
	}
	hosts, err := loadHosts(path, " api.github.com , proxy.golang.org ")
	if err != nil {
		t.Fatalf("loadHosts: %v", err)
	}
	want := []string{"github.com", "api.github.com", "proxy.golang.org"}
	if len(hosts) != len(want) {
		t.Fatalf("hosts = %v, want %v", hosts, want)
	}
	for i := range want {
		if hosts[i] != want[i] {
			t.Fatalf("hosts = %v, want %v", hosts, want)
		}
	}
}

func TestLoadHostsMissingFileFailsWithoutEnvironment(t *testing.T) {
	if _, err := loadHosts(filepath.Join(t.TempDir(), "absent"), ""); err == nil {
		t.Fatal("loadHosts with no file and no environment: want error, got nil")
	}
}

func TestLoadHostsMissingFileUsesEnvironment(t *testing.T) {
	hosts, err := loadHosts(filepath.Join(t.TempDir(), "absent"), "github.com")
	if err != nil {
		t.Fatalf("loadHosts: %v", err)
	}
	if len(hosts) != 1 || hosts[0] != "github.com" {
		t.Fatalf("hosts = %v, want [github.com]", hosts)
	}
}

func TestSplitListDropsEmptyEntries(t *testing.T) {
	got := splitList(" , github.com,, api.github.com ,")
	want := []string{"github.com", "api.github.com"}
	if len(got) != len(want) {
		t.Fatalf("splitList = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("splitList = %v, want %v", got, want)
		}
	}
	if entries := splitList(""); len(entries) != 0 {
		t.Fatalf("splitList(\"\") = %v, want empty", entries)
	}
}
