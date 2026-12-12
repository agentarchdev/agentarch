package factory

import (
	"strings"
	"testing"
)

const validMCP = `servers:
  github:
    endpoint: https://mcp.acme.internal/github
    transport: http
    credential: github
`

func TestLoadMCPServers(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{"ws/mcp.yaml": validMCP}))
	tree, err := Load(root, LoadOptions{MCPHosts: []string{"mcp.acme.internal"}})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	server, ok := tree.Workspaces[0].MCPServers["github"]
	if !ok {
		t.Fatal("mcp server was not loaded")
	}
	if server.Endpoint != "https://mcp.acme.internal/github" ||
		server.Transport != "http" || server.Credential != "github" {
		t.Fatalf("server = %+v, want the declared shape", server)
	}
	snapshot, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	if snapshot.MCPServers["github"].Endpoint != server.Endpoint {
		t.Fatalf("snapshot servers = %+v, want the declared server", snapshot.MCPServers)
	}
}

func TestLoadMCPServersRejectsBadShapes(t *testing.T) {
	tests := []struct {
		name      string
		servers   string
		hosts     []string
		wantField string
		wantText  string
	}{
		{
			name:      "stdio",
			servers:   "servers:\n  github:\n    endpoint: https://mcp.acme.internal/github\n    transport: stdio\n",
			hosts:     []string{"mcp.acme.internal"},
			wantField: "servers.github.transport",
			wantText:  `must be "http" or "sse", got "stdio"`,
		},
		{
			name:      "non-https",
			servers:   "servers:\n  github:\n    endpoint: http://mcp.acme.internal/github\n    transport: http\n",
			hosts:     []string{"mcp.acme.internal"},
			wantField: "servers.github.endpoint",
			wantText:  "must be an https URL",
		},
		{
			name:      "host not allowed",
			servers:   "servers:\n  github:\n    endpoint: https://litellm/v1\n    transport: http\n",
			hosts:     []string{"mcp.acme.internal"},
			wantField: "servers.github.endpoint",
			wantText:  `host "litellm" is not in MCP_ALLOWED_HOSTS`,
		},
		{
			name:      "no allow-list approves no host",
			servers:   "servers:\n  github:\n    endpoint: https://mcp.acme.internal/github\n    transport: sse\n",
			hosts:     nil,
			wantField: "servers.github.endpoint",
			wantText:  "is not in MCP_ALLOWED_HOSTS",
		},
		{
			name:      "bad credential slot",
			servers:   "servers:\n  github:\n    endpoint: https://mcp.acme.internal/github\n    transport: http\n    credential: GitHub Slot\n",
			hosts:     []string{"mcp.acme.internal"},
			wantField: "servers.github.credential",
			wantText:  "must match",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := writeTree(t, workspaceFiles(map[string]string{"ws/mcp.yaml": tt.servers}))
			_, err := Load(root, LoadOptions{MCPHosts: tt.hosts})
			if err == nil {
				t.Fatal("Load() succeeded, want an error")
			}
			finding := fieldFinding(t, err, tt.wantField)
			if finding == nil {
				t.Fatalf("error = %v, want field %q", err, tt.wantField)
			}
			if !strings.Contains(finding.Problem, tt.wantText) {
				t.Fatalf("problem = %q, want %q", finding.Problem, tt.wantText)
			}
		})
	}
}

func TestLoadMCPServersRejectsAnUnknownKey(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/mcp.yaml": "servers:\n  github:\n    endpoint: https://mcp.acme.internal/github\n    transport: http\n    url: https://other\n",
	}))
	_, err := Load(root, LoadOptions{MCPHosts: []string{"mcp.acme.internal"}})
	if err == nil {
		t.Fatal("Load() succeeded, want an unknown-key error")
	}
	if !strings.Contains(err.Error(), `field "servers.github.url"`) {
		t.Fatalf("error = %v, want the nested path", err)
	}
}

func TestMCPChangeMovesTheDigest(t *testing.T) {
	digest := func(endpoint string) string {
		servers := "servers:\n  github:\n    endpoint: " + endpoint + "\n    transport: http\n"
		root := writeTree(t, workspaceFiles(map[string]string{"ws/mcp.yaml": servers}))
		tree, err := Load(root, LoadOptions{MCPHosts: []string{"mcp.acme.internal", "mcp2.acme.internal"}})
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		snapshot, err := BuildSnapshot(tree.Workspaces[0])
		if err != nil {
			t.Fatalf("BuildSnapshot() unexpected error: %v", err)
		}
		return snapshot.Version
	}
	if digest("https://mcp.acme.internal/github") == digest("https://mcp2.acme.internal/github") {
		t.Fatal("an MCP endpoint change did not change the digest")
	}
}

func TestLoadMCPServersRejectsDuplicateAndBadNames(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "duplicate server",
			yaml: "servers:\n  github:\n    endpoint: https://mcp.acme.internal/a\n    transport: http\n" +
				"  github:\n    endpoint: https://mcp.acme.internal/b\n    transport: http\n",
			want: "already defined",
		},
		{
			name: "bad server name",
			yaml: "servers:\n  GitHub Server:\n    endpoint: https://mcp.acme.internal/github\n    transport: http\n",
			want: "servers.GitHub Server",
		},
		{
			name: "credentials in the endpoint",
			yaml: "servers:\n  github:\n    endpoint: https://user:pass@mcp.acme.internal/github\n    transport: http\n",
			want: "must not contain credentials",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := writeTree(t, workspaceFiles(map[string]string{"ws/mcp.yaml": tt.yaml}))
			_, err := Load(root, LoadOptions{MCPHosts: []string{"mcp.acme.internal"}})
			if err == nil {
				t.Fatal("Load() succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}
