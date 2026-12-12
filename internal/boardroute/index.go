// Package boardroute resolves a board event to the workspace that owns the
// board.
//
// A webhook arrives without a workspace id, so the platform needs one index
// from (provider, project) to workspace. The index is a read model built from
// published snapshots; it is not a second source of truth. One project may
// belong to at most one workspace: two workspaces claiming one board is a
// configuration error, because neither could trust which policy applies.
package boardroute

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/agentarchdev/agentarch/internal/factory"
)

// Key is one board on one provider.
type Key struct {
	Provider string
	Project  string
}

// Entry is what the webhook needs to start a card: which workspace owns the
// board, and the policy that workspace published.
type Entry struct {
	Workspace     string
	PolicyVersion string
	Squad         *factory.Squad
}

// Index is a read model from a board to its workspace. It is safe for
// concurrent use.
type Index struct {
	mu      sync.RWMutex
	entries map[Key]Entry
}

// Load reads each workspace's current snapshot and builds the index. A
// workspace with no board, or with no squad, contributes no route: nothing
// could be triggered for it.
func Load(ctx context.Context, provider string, workspaces []string, snapshots factory.Provider) (*Index, error) {
	if snapshots == nil {
		return nil, fmt.Errorf("boardroute: no snapshot provider")
	}
	names := append([]string(nil), workspaces...)
	sort.Strings(names)
	built := make([]factory.Snapshot, 0, len(names))
	for _, workspace := range names {
		if strings.TrimSpace(workspace) == "" {
			continue
		}
		snapshot, err := snapshots.Current(ctx, workspace)
		if err != nil {
			return nil, fmt.Errorf("boardroute: read workspace %q: %w", workspace, err)
		}
		built = append(built, snapshot)
	}
	return Build(provider, built)
}

// Build assembles an index from snapshots. Two workspaces claiming one project
// is an error that names both.
func Build(provider string, snapshots []factory.Snapshot) (*Index, error) {
	index := &Index{entries: make(map[Key]Entry, len(snapshots))}
	owners := make(map[Key]string, len(snapshots))
	for _, snapshot := range snapshots {
		board := snapshot.Settings.Board
		if board == nil || snapshot.Squad == nil {
			continue
		}
		project := strings.TrimSpace(board.ProjectNumber)
		if project == "" {
			continue
		}
		key := Key{Provider: provider, Project: project}
		if owner, taken := owners[key]; taken {
			return nil, fmt.Errorf(
				"boardroute: project %s on %s is claimed by workspace %q and workspace %q; one board belongs to one workspace",
				project, provider, owner, snapshot.Workspace,
			)
		}
		owners[key] = snapshot.Workspace
		squad := *snapshot.Squad
		index.entries[key] = Entry{
			Workspace:     snapshot.Workspace,
			PolicyVersion: snapshot.Version,
			Squad:         &squad,
		}
	}
	return index, nil
}

// Lookup returns the workspace that owns the board.
func (i *Index) Lookup(provider, project string) (Entry, bool) {
	if i == nil {
		return Entry{}, false
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	entry, ok := i.entries[Key{Provider: provider, Project: strings.TrimSpace(project)}]
	return entry, ok
}

// Len reports how many boards are routed.
func (i *Index) Len() int {
	if i == nil {
		return 0
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return len(i.entries)
}
