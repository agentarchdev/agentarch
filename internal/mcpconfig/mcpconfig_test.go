package mcpconfig

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSecretNameIsDerivedFromWorkspaceAndSlot(t *testing.T) {
	if got := SecretName("ws-alpha", "github"); got != "agentarch-mcp-ws-alpha-github" {
		t.Fatalf("SecretName() = %q, want the platform-owned name", got)
	}
}

func TestBuildRendersTheCommonShape(t *testing.T) {
	servers := map[string]Server{
		"github": {
			Endpoint:   "https://mcp.acme.internal/github",
			Transport:  "http",
			Credential: "github",
		},
		"docs": {
			Endpoint:  "https://mcp.acme.internal/docs",
			Transport: "sse",
		},
	}
	rendered, err := Build("ws-alpha", servers, map[string]string{"github": "s3cret-token"})
	if err != nil {
		t.Fatalf("Build() unexpected error: %v", err)
	}

	var doc struct {
		Servers map[string]struct {
			URL     string            `json:"url"`
			Type    string            `json:"type"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(rendered, &doc); err != nil {
		t.Fatalf("rendered document is not JSON: %v", err)
	}
	github := doc.Servers["github"]
	if github.URL != "https://mcp.acme.internal/github" || github.Type != "http" {
		t.Fatalf("github entry = %+v, want the declared url and transport", github)
	}
	if got := github.Headers[AuthorizationHeader]; got != "Bearer s3cret-token" {
		t.Fatalf("Authorization = %q, want the resolved bearer token", got)
	}
	docs := doc.Servers["docs"]
	if docs.Headers != nil {
		t.Fatalf("docs headers = %v, want none without a credential slot", docs.Headers)
	}
	if !strings.Contains(string(rendered), "Bearer ") {
		t.Fatal("the rendered document does not carry a bearer header")
	}
}

func TestBuildRefusesAnEmptyToken(t *testing.T) {
	_, err := Build("ws", map[string]Server{
		"github": {
			Endpoint:   "https://mcp.acme.internal/github",
			Transport:  "http",
			Credential: "github",
		},
	}, map[string]string{"github": ""})
	if err == nil {
		t.Fatal("Build() succeeded with an empty token, want an error")
	}
	for _, want := range []string{`mcp server "github"`, CredentialKey, SecretName("ws", "github")} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want %q", err, want)
		}
	}
}
