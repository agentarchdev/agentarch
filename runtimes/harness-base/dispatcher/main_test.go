package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveRoleSelectsCodingAndVerify(t *testing.T) {
	for _, role := range []string{"coding", "verify"} {
		got, err := resolveRole(func(key string) string {
			if key == envRunnerRole {
				return role
			}
			return ""
		})
		if err != nil {
			t.Fatalf("resolveRole(%q) unexpected error: %v", role, err)
		}
		if got != role {
			t.Fatalf("resolveRole(%q) = %q", role, got)
		}
	}
}

func TestResolveRoleRefusesMissingOrUnknown(t *testing.T) {
	for _, raw := range []string{"", "shell", "CODING", "verify "} {
		_, err := resolveRole(func(key string) string {
			if key == envRunnerRole {
				return raw
			}
			return ""
		})
		if err == nil {
			t.Fatalf("resolveRole(%q) succeeded, want refusal", raw)
		}
	}
}

func TestDispatcherWrappersAreDistinctInstalledBinaries(t *testing.T) {
	if wrapperForRole["coding"] == wrapperForRole["verify"] {
		t.Fatal("coding and verify roles resolve to the same wrapper")
	}
	for role, binary := range wrapperForRole {
		if !strings.HasPrefix(binary, "/usr/local/bin/agentarch-") {
			t.Fatalf("role %q wrapper = %q, want an installed wrapper binary", role, binary)
		}
	}
}

func TestHarnessBaseDockerfileContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "Dockerfile"))
	if err != nil {
		t.Fatalf("read harness-base Dockerfile: %v", err)
	}
	text := string(raw)
	finalFrom := strings.LastIndex(text, "\nFROM ")
	if finalFrom < 0 {
		t.Fatal("harness-base Dockerfile has no final FROM stage")
	}
	finalStage := text[finalFrom:]
	directives := dockerfileDirectives(finalStage)
	for _, want := range []string{
		"COPY --from=build /out/agentarch-harness /usr/local/bin/agentarch-harness",
		"COPY --from=build /out/agentarch-verify /usr/local/bin/agentarch-verify",
		"COPY --from=build /out/agentarch-dispatcher /usr/local/bin/agentarch-dispatcher",
		"ENTRYPOINT [\"/usr/local/bin/agentarch-dispatcher\"]",
		"USER 65534:65534",
		"HOME=/home/agent",
		"opencode",
		"git",
	} {
		if !strings.Contains(directives, want) {
			t.Fatalf("harness-base final stage missing %q:\n%s", want, directives)
		}
	}
	// The base must stay generic: no language toolchains, package managers for
	// languages, or repository caches in the final stage.
	for _, forbidden := range []string{
		"golang", "go mod download", "/usr/local/go", "helm", "python3",
		"nodejs", "npm", "/opt/agentarch/charts", "GOMODCACHE", "GOCACHE",
	} {
		if strings.Contains(directives, forbidden) {
			t.Fatalf("harness-base final stage contains %q; the base must carry no language toolchains or repository caches:\n%s", forbidden, directives)
		}
	}
	if !strings.Contains(text, "FROM --platform=$BUILDPLATFORM") {
		t.Fatal("harness-base build stage must run on the builder architecture and cross-compile")
	}
}

func TestHarnessBaseWorkflowPublishesMultiArchDigest(t *testing.T) {
	path := filepath.Join("..", "..", "..", ".github", "workflows", "harness-base-image.yml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read harness-base workflow: %v", err)
	}
	text := string(raw)
	for _, want := range []string{
		"runtimes/harness-base/Dockerfile",
		"platforms: linux/amd64,linux/arm64",
		"provenance: mode=max",
		"sbom: true",
		"ghcr.io/agentarchdev/agentarch/harness-base",
		"manifest inspect",
		"cosign sign",
		"workflow_dispatch",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("harness-base workflow missing %q", want)
		}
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
