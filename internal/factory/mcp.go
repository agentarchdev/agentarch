package factory

import (
	"net/url"
	"sort"
	"strings"
)

// MCPServer is one workspace MCP endpoint from mcp.yaml.
//
// Credential is a slot name, never a Secret name: the platform resolves it to
// agento-mcp-<workspace>-<slot>, so a configuration pull request cannot point
// a run at another workspace's Secret.
type MCPServer struct {
	Endpoint   string `yaml:"endpoint" json:"endpoint"`
	Transport  string `yaml:"transport" json:"transport"`
	Credential string `yaml:"credential" json:"credential,omitempty"`
}

// mcpFile is the strict on-disk shape of mcp.yaml.
type mcpFile struct {
	Servers map[string]MCPServer `yaml:"servers"`
}

// validateMCPServers checks transports, endpoints and slot names. HTTP and SSE
// are the only transports: stdio would be a command from the tree running with
// the platform's identity.
func validateMCPServers(file string, servers map[string]MCPServer, allowedHosts []string) []error {
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)

	var errs []error
	for _, name := range names {
		server := servers[name]
		field := "servers." + name
		if err := validateName(file, field, name); err != nil {
			errs = append(errs, err)
		}
		switch server.Transport {
		case "":
			errs = append(errs, fieldError(file, field+".transport", "is required"))
		case "http", "sse":
		default:
			errs = append(errs, fieldError(file, field+".transport",
				"must be \"http\" or \"sse\", got %q", server.Transport))
		}
		errs = append(errs, validateMCPEndpoint(file, field+".endpoint", server.Endpoint, allowedHosts)...)
		if server.Credential != "" {
			if err := validateName(file, field+".credential", server.Credential); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errs
}

func validateMCPEndpoint(file, field, endpoint string, allowedHosts []string) []error {
	if strings.TrimSpace(endpoint) == "" {
		return []error{fieldError(file, field, "is required")}
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Hostname() == "" {
		return []error{fieldError(file, field, "must be an https URL")}
	}
	if parsed.Scheme != "https" {
		return []error{fieldError(file, field, "must be an https URL")}
	}
	if parsed.User != nil {
		// A URL carrying a user or password would put a credential in the
		// snapshot; the slot field is the only credential the tree names.
		return []error{fieldError(file, field,
			"must not contain credentials; name a credential slot instead")}
	}
	host := parsed.Hostname()
	for _, allowed := range allowedHosts {
		if strings.EqualFold(strings.TrimSpace(allowed), host) {
			return nil
		}
	}
	// An empty allow-list approves no host: a deployment must name the
	// internal servers it allows instead of failing open.
	return []error{fieldError(file, field, "host %q is not in MCP_ALLOWED_HOSTS", host)}
}
