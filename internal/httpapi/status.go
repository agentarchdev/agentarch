package httpapi

import (
	"context"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/principal"
)

type workspaceStatus struct {
	Workspace           string             `json:"workspace"`
	Version             string             `json:"version,omitempty"`
	Provenance          factory.Provenance `json:"provenance,omitzero"`
	ConfigCreatedAt     *time.Time         `json:"config_created_at,omitempty"`
	RetainedVersions    int                `json:"retained_versions,omitempty"`
	ConfigVersionsError string             `json:"config_versions_error,omitempty"`
	Error               string             `json:"error,omitempty"`
}

type systemStatusResponse struct {
	Service         string             `json:"service"`
	Version         string             `json:"version"`
	Status          string             `json:"status"`
	Reasons         []string           `json:"reasons,omitempty"`
	Dependencies    []dependencyStatus `json:"dependencies,omitempty"`
	CheckedAt       time.Time          `json:"checked_at"`
	StartedAt       *time.Time         `json:"started_at,omitempty"`
	UptimeSeconds   float64            `json:"uptime_seconds,omitempty"`
	Workspaces      []workspaceStatus  `json:"workspaces"`
	WorkspacesError string             `json:"workspaces_error,omitempty"`
}

type whoamiResponse struct {
	Principal           principal.Principal `json:"principal"`
	Scopes              []string            `json:"scopes"`
	Roles               []string            `json:"roles"`
	WriteAllowed        bool                `json:"write_allowed"`
	RequiredWriteScopes []string            `json:"required_write_scopes,omitempty"`
	RequiredWriteRoles  []string            `json:"required_write_roles,omitempty"`
}

func (h *handlers) whoamiFor(ctx context.Context) whoamiResponse {
	caller, _ := principal.FromContext(ctx)
	grants := principal.GrantsFromContext(ctx)
	scopes := append([]string(nil), grants.Scopes...)
	roles := append([]string(nil), grants.Roles...)
	if scopes == nil {
		scopes = []string{}
	}
	if roles == nil {
		roles = []string{}
	}
	return whoamiResponse{
		Principal:           caller,
		Scopes:              scopes,
		Roles:               roles,
		WriteAllowed:        grants.AllowsWrite(h.deps.WriteAuth.Scopes, h.deps.WriteAuth.Roles),
		RequiredWriteScopes: append([]string(nil), h.deps.WriteAuth.Scopes...),
		RequiredWriteRoles:  append([]string(nil), h.deps.WriteAuth.Roles...),
	}
}

func (h *handlers) systemStatusFor(ctx context.Context) systemStatusResponse {
	version := strings.TrimSpace(h.deps.Version)
	if version == "" {
		version = "unknown"
	}
	readiness, dependencies := evaluateReadiness(ctx, ReadinessConfig{
		Checks:  h.deps.StatusChecks,
		Timeout: DefaultReadinessTimeout,
	})
	now := time.Now().UTC()
	response := systemStatusResponse{
		Service:      "control-plane",
		Version:      version,
		Status:       readiness.Status,
		Reasons:      readiness.Reasons,
		Dependencies: dependencies,
		CheckedAt:    now,
		Workspaces:   []workspaceStatus{},
	}
	if !h.deps.StartedAt.IsZero() {
		started := h.deps.StartedAt.UTC()
		response.StartedAt = &started
		if uptime := now.Sub(started).Seconds(); uptime > 0 {
			response.UptimeSeconds = uptime
		}
	}
	if h.deps.Factory == nil {
		response.WorkspacesError = "the factory snapshot provider is not configured"
		return response
	}
	seen := make(map[string]bool)
	var ids []string
	for _, workspace := range h.deps.Workspaces {
		if name := strings.TrimSpace(workspace); name != "" && !seen[name] {
			seen[name] = true
			ids = append(ids, name)
		}
	}
	if len(ids) == 0 {
		for name := range h.deps.Repositories {
			if workspace := strings.TrimSpace(name); workspace != "" && !seen[workspace] {
				seen[workspace] = true
				ids = append(ids, workspace)
			}
		}
	}
	for _, workspace := range ids {
		entry := workspaceStatus{Workspace: workspace}
		snapshot, err := h.deps.Factory.Current(ctx, workspace)
		if err != nil {
			entry.Error = err.Error()
		} else {
			entry.Version = snapshot.Version
			entry.Provenance = snapshot.Provenance
			if lister, ok := h.deps.Factory.(factory.VersionLister); ok {
				versions, listErr := lister.ListVersions(ctx, workspace)
				if listErr != nil {
					entry.ConfigVersionsError = listErr.Error()
				} else {
					entry.RetainedVersions = len(versions)
					for _, item := range versions {
						if item.Current {
							created := item.CreatedAt
							entry.ConfigCreatedAt = &created
							break
						}
					}
				}
			}
		}
		response.Workspaces = append(response.Workspaces, entry)
	}
	return response
}
