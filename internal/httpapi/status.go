package httpapi

import (
	"context"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
)

type workspaceStatus struct {
	Workspace  string             `json:"workspace"`
	Version    string             `json:"version,omitempty"`
	Provenance factory.Provenance `json:"provenance,omitzero"`
	Error      string             `json:"error,omitempty"`
}

type systemStatusResponse struct {
	Service         string            `json:"service"`
	Version         string            `json:"version"`
	Status          string            `json:"status"`
	Reasons         []string          `json:"reasons,omitempty"`
	CheckedAt       time.Time         `json:"checked_at"`
	Workspaces      []workspaceStatus `json:"workspaces"`
	WorkspacesError string            `json:"workspaces_error,omitempty"`
}

func (h *handlers) systemStatusFor(ctx context.Context) systemStatusResponse {
	version := strings.TrimSpace(h.deps.Version)
	if version == "" {
		version = "unknown"
	}
	readiness := evaluateReadiness(ctx, ReadinessConfig{
		Checks:  h.deps.StatusChecks,
		Timeout: DefaultReadinessTimeout,
	})
	response := systemStatusResponse{
		Service:    "control-plane",
		Version:    version,
		Status:     readiness.Status,
		Reasons:    readiness.Reasons,
		CheckedAt:  time.Now().UTC(),
		Workspaces: []workspaceStatus{},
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
		}
		response.Workspaces = append(response.Workspaces, entry)
	}
	return response
}
