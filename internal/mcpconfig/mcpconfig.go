// Package mcpconfig is the platform-owned half of MCP server configuration.
//
// The tree names endpoints, transports and credential slots in mcp.yaml. The
// platform resolves each slot to a Secret it owns and renders the common
// {"mcpServers":{…}} document the agent pod reads through AGENTARCH_MCP_CONFIG.
// A slot name is never a Secret name, so a configuration pull request cannot
// point a run at another workspace's Secret.
package mcpconfig

import (
	"encoding/json"
	"fmt"
	"sort"
)

const (
	// SecretPrefix begins every platform-owned MCP credential Secret.
	SecretPrefix = "agentarch-mcp-"
	// CredentialKey is the Secret key holding the server's token.
	CredentialKey = "token"
	// AuthorizationHeader is the header the rendered document sets.
	AuthorizationHeader = "Authorization"
	// BearerPrefix precedes the token in the Authorization header.
	BearerPrefix = "Bearer "
)

// Server is one MCP endpoint from mcp.yaml. Credential is a slot name, never
// a Secret name: the platform resolves it with SecretName.
//
// The type lives here so the loader and the runtime adapter share one shape
// without either depending on the other.
type Server struct {
	Endpoint   string `yaml:"endpoint" json:"endpoint"`
	Transport  string `yaml:"transport" json:"transport"`
	Credential string `yaml:"credential" json:"credential,omitempty"`
}

// SecretName is the platform-owned Secret for one workspace's credential
// slot. The tree never writes this name.
func SecretName(workspace, slot string) string {
	return SecretPrefix + workspace + "-" + slot
}

// document is the common MCP configuration shape. Most clients read url and
// headers; type preserves the transport the tree chose.
type document struct {
	Servers map[string]entry `json:"mcpServers"`
}

type entry struct {
	URL     string            `json:"url"`
	Type    string            `json:"type,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// Build renders mcp.json from the declared servers and the resolved tokens,
// keyed by server name. A server that names a credential must have a token;
// silently rendering an unauthenticated server would hide a broken Secret.
func Build(workspace string, servers map[string]Server, tokens map[string]string) ([]byte, error) {
	if len(servers) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)

	doc := document{Servers: make(map[string]entry, len(servers))}
	for _, name := range names {
		server := servers[name]
		rendered := entry{URL: server.Endpoint, Type: server.Transport}
		if server.Credential != "" {
			token := tokens[name]
			if token == "" {
				return nil, fmt.Errorf(
					`mcp server %q needs key %q in Secret %s, which is empty`,
					name, CredentialKey, SecretName(workspace, server.Credential),
				)
			}
			rendered.Headers = map[string]string{
				AuthorizationHeader: BearerPrefix + token,
			}
		}
		doc.Servers[name] = rendered
	}
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("render mcp.json: %w", err)
	}
	return encoded, nil
}
