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
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/lesson"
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
	ProjectNumber string
	PolicyVersion string
	Squad         *factory.Squad
	// Leader is the resolved agent the squad's leader stages call, pinned with
	// the squad. Its model and instructions travel to the card, so a publish
	// mid-card cannot change who plans the card or with which prompt.
	Leader factory.SnapshotAgent
	// FailureColumn is the board's failure column from the same snapshot. A
	// card needs it to read a failed move: a stage's own on_failure wins, and
	// this is the column the run's own handoff falls back to.
	FailureColumn string
	// SuccessColumn is the board's success column from the same snapshot, the
	// fallback when a stage declares no on_success.
	SuccessColumn string
	// Lessons are the workspace's validated lessons from the same snapshot.
	// A card carries them to both leader turns and coding runs.
	Lessons []lesson.Lesson
	// Members is the workspace's optional people directory from the same
	// snapshot. The hook resolves a sender through it, pinning the principal
	// on the event so a later publish cannot rewrite who acted.
	Members factory.MemberDirectory
	// Policy is the workspace's run policy from the same snapshot, used to
	// check lesson text for contradictions with the current bounds.
	Policy *factory.Policy
	// RequiredChecks are the workspace's declared required check names from
	// the same snapshot, used for review-gate evidence.
	RequiredChecks []string
	// PullColumns are the board columns the optional backlog puller may pull.
	PullColumns []string
	// Workflows are the workspace's specialist workflow definitions pinned with
	// the snapshot so a card starts the definition it was published with.
	Workflows map[string]factory.Workflow
}

// Index is a read model from a board to its workspace. It is safe for
// concurrent use.
type Index struct {
	mu      sync.RWMutex
	entries map[Key]Entry
}

// Load reads each workspace's current snapshot and builds the index. A
// workspace with no board, or with no squad, contributes no route: nothing
// could be triggered for it. A workspace that has not been published yet is
// the same: the platform is waiting for its first sync, which is not an error.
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
		if errors.Is(err, factory.ErrNotConfigured) {
			continue
		}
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
		// The squad validator refuses a leader the workspace does not define,
		// so a snapshot that reaches here with one is an inconsistent read
		// rather than a policy a card could act on.
		leader, ok := snapshot.Agent(snapshot.Squad.Leader)
		if !ok {
			return nil, fmt.Errorf(
				"boardroute: workspace %q names leader agent %q, which its snapshot does not define",
				snapshot.Workspace, snapshot.Squad.Leader,
			)
		}
		owners[key] = snapshot.Workspace
		squad := *snapshot.Squad
		lessons := append([]lesson.Lesson(nil), snapshot.Lessons...)
		var members factory.MemberDirectory
		if snapshot.Members != nil {
			members = *snapshot.Members
		}
		var pullColumns []string
		if board.Pull != nil {
			for _, column := range board.Pull.Columns {
				if trimmed := strings.TrimSpace(column); trimmed != "" {
					pullColumns = append(pullColumns, trimmed)
				}
			}
		}
		index.entries[key] = Entry{
			Workspace:      snapshot.Workspace,
			ProjectNumber:  project,
			PolicyVersion:  snapshot.Version,
			Squad:          &squad,
			Leader:         leader,
			FailureColumn:  board.FailureColumn,
			SuccessColumn:  board.SuccessColumn,
			Lessons:        lessons,
			Members:        members,
			Policy:         snapshot.Settings.Policy,
			RequiredChecks: snapshot.Settings.RequiredChecks(),
			PullColumns:    pullColumns,
			Workflows:      copyWorkflows(snapshot.Workflows),
		}
	}
	return index, nil
}

func copyWorkflows(workflows map[string]factory.Workflow) map[string]factory.Workflow {
	if len(workflows) == 0 {
		return nil
	}
	copied := make(map[string]factory.Workflow, len(workflows))
	for name, workflow := range workflows {
		item := workflow
		item.Agents = append([]string(nil), workflow.Agents...)
		item.Triggers = append([]factory.WorkflowTrigger(nil), workflow.Triggers...)
		copied[name] = item
	}
	return copied
}

// Reload rebuilds the index from the published snapshots and replaces the
// entries in one step. A failed read leaves the previous routes in place, so a
// transient API error does not silently stop routing every delivery. It
// reports the error for the caller to log.
func (i *Index) Reload(ctx context.Context, provider string, workspaces []string, snapshots factory.Provider) error {
	next, err := Load(ctx, provider, workspaces, snapshots)
	if err != nil {
		return err
	}
	if i == nil {
		return nil
	}
	i.mu.Lock()
	i.entries = next.entries
	i.mu.Unlock()
	return nil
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

// Entries returns the routed boards ordered by provider, project, workspace.
func (i *Index) Entries() []Entry {
	if i == nil {
		return nil
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	keys := make([]Key, 0, len(i.entries))
	for key := range i.entries {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(a, b int) bool {
		if keys[a].Provider != keys[b].Provider {
			return keys[a].Provider < keys[b].Provider
		}
		if keys[a].Project != keys[b].Project {
			return keys[a].Project < keys[b].Project
		}
		return i.entries[keys[a]].Workspace < i.entries[keys[b]].Workspace
	})
	out := make([]Entry, 0, len(keys))
	for _, key := range keys {
		out = append(out, i.entries[key])
	}
	return out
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
