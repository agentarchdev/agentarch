package egressproxy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadHostsSkipsCommentsAndBlanks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts.txt")
	content := "# the platform's internet\n\ngithub.com\n  api.github.com  \n\n# a comment\nobjects.githubusercontent.com\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write hosts: %v", err)
	}
	hosts, err := ReadHosts(path)
	if err != nil {
		t.Fatalf("ReadHosts: %v", err)
	}
	want := []string{"github.com", "api.github.com", "objects.githubusercontent.com"}
	if len(hosts) != len(want) {
		t.Fatalf("hosts = %v, want %v", hosts, want)
	}
	for i := range want {
		if hosts[i] != want[i] {
			t.Fatalf("hosts = %v, want %v", hosts, want)
		}
	}
}

func TestReadHostsMissingFileFails(t *testing.T) {
	if _, err := ReadHosts(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("ReadHosts on a missing file: want error, got nil")
	}
}
