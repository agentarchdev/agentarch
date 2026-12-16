package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The coding harness pod runs as uid 65534 on a read-only root filesystem with
// a writable emptyDir at HOME. The baked module cache is a read-only seed:
// the working cache must live under HOME, and the local module-proxy seed plus
// proxy/direct fallback must let external Go repositories download their own
// dependencies without changing the egress allow-list or disabling sumdb.
func TestCodingImageUsesWritableModuleCacheSeededFromBakedProxy(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "Dockerfile"))
	if err != nil {
		t.Fatalf("read coding Dockerfile: %v", err)
	}
	text := string(raw)
	finalFrom := strings.LastIndex(text, "\nFROM ")
	if finalFrom < 0 {
		t.Fatal("coding Dockerfile has no FROM stage")
	}
	finalStage := dockerfileDirectives(text[finalFrom:])
	for _, want := range []string{
		"COPY --from=build /opt/agentarch/gomodcache /opt/agentarch/gomodcache",
		"GOMODCACHE=/home/agent/go/pkg/mod",
		"GOCACHE=/home/agent/.cache/go-build",
		"GOPROXY=file:///opt/agentarch/gomodcache/cache/download,https://proxy.golang.org|direct",
		"HOME=/home/agent",
	} {
		if !strings.Contains(finalStage, want) {
			t.Fatalf("coding Dockerfile final stage missing %q:\n%s", want, finalStage)
		}
	}
	if strings.Contains(finalStage, "GOMODCACHE=/opt/agentarch/gomodcache") {
		t.Fatal("coding Dockerfile final stage still uses the read-only baked cache as GOMODCACHE")
	}
	if strings.Contains(finalStage, "GOSUMDB=off") {
		t.Fatal("coding Dockerfile disables module checksum verification")
	}
	if strings.Contains(finalStage, "storage.googleapis.com") {
		t.Fatal("coding Dockerfile names storage.googleapis.com directly instead of using the proxy fallback")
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
