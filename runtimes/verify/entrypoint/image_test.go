package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The verify runner's checks run in a read-only root filesystem with an
// emptyDir at /home/agent. The image must keep Go's per-run caches under
// HOME and fall back from the module proxy to direct VCS fetches on proxy
// errors (for example a storage.googleapis.com redirect the egress proxy
// refuses), without disabling checksum verification or widening egress.
func TestVerifyImageUsesWritableGoCachesAndProxyFallback(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "Dockerfile"))
	if err != nil {
		t.Fatalf("read verify Dockerfile: %v", err)
	}
	text := string(raw)
	finalFrom := strings.LastIndex(text, "\nFROM ")
	if finalFrom < 0 {
		t.Fatal("verify Dockerfile has no FROM stage")
	}
	finalStage := dockerfileDirectives(text[finalFrom:])
	for _, want := range []string{
		"GOMODCACHE=/home/agent/go/pkg/mod",
		"GOCACHE=/home/agent/.cache/go-build",
		"GOPROXY=https://proxy.golang.org|direct",
		"HOME=/home/agent",
	} {
		if !strings.Contains(finalStage, want) {
			t.Fatalf("verify Dockerfile final stage missing %q:\n%s", want, finalStage)
		}
	}
	if strings.Contains(finalStage, "GOSUMDB=off") {
		t.Fatal("verify Dockerfile disables checksum verification")
	}
	if strings.Contains(finalStage, "storage.googleapis.com") {
		t.Fatal("verify Dockerfile names storage.googleapis.com directly instead of using the proxy fallback")
	}
}

func dockerfileDirectives(stage string) string {
	var directives []string
	for _, line := range strings.Split(stage, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		directives = append(directives, line)
	}
	return strings.Join(directives, "\n")
}
