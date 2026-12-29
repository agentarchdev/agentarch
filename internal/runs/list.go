package runs

import (
	"context"
	"sort"
	"strings"

	"github.com/agentarchdev/agentarch/internal/cardref"
)

// ListFilter selects stored runs for the read-only runs list. Empty fields
// match everything; Limit bounds the newest-first result.
type ListFilter struct {
	WorkspaceID string
	Status      Status
	Kind        string
	Repository  string
	CardKey     string
	Limit       int
}

// Lister is the optional filtered-list capability of a Store. The HTTP
// handler and MCP server fall back to All plus FilterRuns when a store does
// not implement it.
type Lister interface {
	List(ctx context.Context, filter ListFilter) ([]Run, error)
}

// RunView is the read model used by the runs list and the MCP tools. It is
// the public Run read plus the workspace, repository and agent metadata
// needed to tell runs apart; it never carries a virtual key, instructions,
// feedback or other hidden execution payloads.
type RunView struct {
	Run
	WorkspaceID string `json:"workspace_id,omitempty"`
	ProjectID   string `json:"project_id,omitempty"`
	SpecID      string `json:"spec_id,omitempty"`
	Agent       string `json:"agent,omitempty"`
	Model       string `json:"model,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Repository  string `json:"repository,omitempty"`
	CardKey     string `json:"card_key,omitempty"`
}

// ViewOf builds the read model for one run.
func ViewOf(r Run) RunView {
	view := RunView{
		Run:         r,
		WorkspaceID: r.WorkspaceID,
		ProjectID:   r.ProjectID,
		SpecID:      r.SpecID,
		Agent:       r.Agent,
		Model:       r.Model,
		Kind:        r.Definition.Kind,
		Repository:  r.Repository,
	}
	if r.WorkspaceID != "" && r.ProjectID != "" && r.SpecID != "" {
		view.CardKey = cardref.Ref{Workspace: r.WorkspaceID, Project: r.ProjectID, Item: r.SpecID}.Key()
	}
	return view
}

// FilterRuns applies filter in memory, returns the newest runs first, and
// bounds the result to filter.Limit when positive.
func FilterRuns(all []Run, filter ListFilter) []Run {
	workspace := strings.TrimSpace(filter.WorkspaceID)
	status := filter.Status
	kind := strings.TrimSpace(filter.Kind)
	repository := strings.ToLower(strings.TrimSpace(filter.Repository))
	cardKey := strings.TrimSpace(filter.CardKey)
	matched := make([]Run, 0, len(all))
	for _, run := range all {
		if workspace != "" && run.WorkspaceID != workspace {
			continue
		}
		if status != "" && run.Status != status {
			continue
		}
		if kind != "" && run.Definition.Kind != kind {
			continue
		}
		if repository != "" && !strings.EqualFold(run.Repository, repository) {
			continue
		}
		if cardKey != "" && ViewOf(run).CardKey != cardKey {
			continue
		}
		matched = append(matched, run)
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if !matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].CreatedAt.After(matched[j].CreatedAt)
		}
		return matched[i].ID < matched[j].ID
	})
	if filter.Limit > 0 && len(matched) > filter.Limit {
		matched = matched[:filter.Limit]
	}
	return matched
}

// List implements Lister for the in-memory store.
func (s *MemoryStore) List(ctx context.Context, filter ListFilter) ([]Run, error) {
	all, err := s.All(ctx)
	if err != nil {
		return nil, err
	}
	return FilterRuns(all, filter), nil
}
