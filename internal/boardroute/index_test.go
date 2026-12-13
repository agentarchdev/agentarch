package boardroute

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/factory"
)

func snapshot(workspace, project string, withSquad bool) factory.Snapshot {
	out := factory.Snapshot{
		Workspace: workspace,
		Version:   "v-" + workspace,
		Settings: factory.Settings{
			Board: &factory.BoardSettings{Provider: "github", ProjectNumber: project},
		},
	}
	if withSquad {
		out.Squad = &factory.Squad{
			Leader: "lead",
			Stages: []factory.SquadStage{{Column: "development", Action: factory.SquadActionAgent, Role: "writer"}},
		}
		// A published snapshot always defines the agent its squad leads with:
		// squad validation refuses a leader the workspace does not have.
		out.Agents = map[string]factory.SnapshotAgent{
			"lead": {Name: "lead", Model: "deepseek-flash", Instructions: "plan the card"},
		}
	}
	return out
}

// The leader's model and instructions are pinned with the squad, so a publish
// during a card's life cannot change who plans it.
func TestBuildPinsTheLeaderAgent(t *testing.T) {
	index, err := Build("github", []factory.Snapshot{snapshot("ws-a", "7", true)})
	if err != nil {
		t.Fatalf("Build() unexpected error: %v", err)
	}
	entry, ok := index.Lookup("github", "7")
	if !ok {
		t.Fatal("project 7 has no route")
	}
	if entry.Leader.Name != "lead" || entry.Leader.Model != "deepseek-flash" ||
		entry.Leader.Instructions != "plan the card" {
		t.Fatalf("entry.Leader = %+v, want the pinned leader agent", entry.Leader)
	}
}

// A squad whose leader the snapshot does not define cannot plan a card, so the
// route refuses rather than pinning an empty model.
func TestBuildRefusesALeaderItsSnapshotDoesNotDefine(t *testing.T) {
	broken := snapshot("ws-a", "7", true)
	broken.Agents = nil
	if _, err := Build("github", []factory.Snapshot{broken}); err == nil {
		t.Fatal("Build() accepted a squad whose leader agent is not defined")
	}
}

func TestBuildRoutesOneProjectToOneWorkspace(t *testing.T) {
	index, err := Build("github", []factory.Snapshot{
		snapshot("ws-a", "7", true),
		snapshot("ws-b", "8", true),
	})
	if err != nil {
		t.Fatalf("Build() unexpected error: %v", err)
	}
	entry, ok := index.Lookup("github", "7")
	if !ok {
		t.Fatal("project 7 has no route")
	}
	if entry.Workspace != "ws-a" || entry.PolicyVersion != "v-ws-a" || entry.Squad == nil {
		t.Fatalf("entry = %+v, want ws-a's policy", entry)
	}
	if _, ok := index.Lookup("github", "8"); !ok {
		t.Fatal("project 8 has no route")
	}
	if _, ok := index.Lookup("github", "9"); ok {
		t.Fatal("an unknown project resolved")
	}
	if _, ok := index.Lookup("gitlab", "7"); ok {
		t.Fatal("the provider is not part of the key")
	}
}

func TestBuildRefusesTwoWorkspacesOnOneProject(t *testing.T) {
	_, err := Build("github", []factory.Snapshot{
		snapshot("ws-a", "7", true),
		snapshot("ws-b", "7", true),
	})
	if err == nil {
		t.Fatal("Build() accepted two workspaces on one project")
	}
	for _, want := range []string{"ws-a", "ws-b", "7"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error does not name %q: %v", want, err)
		}
	}
}

// A workspace without a squad could not act on a card, so it contributes no
// route instead of routing to a workspace that would ignore the event.
func TestBuildSkipsWorkspacesWithoutASquad(t *testing.T) {
	index, err := Build("github", []factory.Snapshot{
		snapshot("ws-a", "7", false),
		snapshot("ws-b", "8", true),
	})
	if err != nil {
		t.Fatalf("Build() unexpected error: %v", err)
	}
	if _, ok := index.Lookup("github", "7"); ok {
		t.Fatal("a workspace without a squad got a route")
	}
	if index.Len() != 1 {
		t.Fatalf("index has %d routes, want one", index.Len())
	}
}

type fakeProvider struct {
	snapshots map[string]factory.Snapshot
	err       error
}

func (f fakeProvider) Current(_ context.Context, workspace string) (factory.Snapshot, error) {
	if f.err != nil {
		return factory.Snapshot{}, f.err
	}
	snapshot, ok := f.snapshots[workspace]
	if !ok {
		return factory.Snapshot{}, fmt.Errorf("%w: workspace %q is unpublished", factory.ErrNotConfigured, workspace)
	}
	return snapshot, nil
}

func TestLoadReadsTheAllowList(t *testing.T) {
	provider := fakeProvider{snapshots: map[string]factory.Snapshot{
		"ws-a": snapshot("ws-a", "7", true),
		"ws-b": snapshot("ws-b", "8", true),
	}}
	index, err := Load(context.Background(), "github", []string{"ws-a"}, provider)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if index.Len() != 1 {
		t.Fatalf("index has %d routes, want only the allow-listed workspace", index.Len())
	}
	if _, ok := index.Lookup("github", "7"); !ok {
		t.Fatal("the allow-listed workspace has no route")
	}
	if _, ok := index.Lookup("github", "8"); ok {
		t.Fatal("a workspace outside the allow-list got a route")
	}
}

func TestLoadSurfacesASnapshotFailure(t *testing.T) {
	provider := fakeProvider{err: errors.New("no snapshot")}
	if _, err := Load(context.Background(), "github", []string{"ws-a"}, provider); err == nil {
		t.Fatal("Load() ignored a snapshot failure")
	}
}

// A refresh picks up a workspace published after start, and a failed refresh
// keeps the routes that already worked.
func TestReloadPicksUpANewWorkspaceAndKeepsRoutesOnFailure(t *testing.T) {
	provider := fakeProvider{snapshots: map[string]factory.Snapshot{
		"ws-a": snapshot("ws-a", "7", true),
	}}
	index, err := Load(context.Background(), "github", []string{"ws-a", "ws-b"}, provider)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if _, ok := index.Lookup("github", "8"); ok {
		t.Fatal("project 8 routed before its workspace was published")
	}

	provider.snapshots["ws-b"] = snapshot("ws-b", "8", true)
	if err := index.Reload(context.Background(), "github", []string{"ws-a", "ws-b"}, provider); err != nil {
		t.Fatalf("Reload() unexpected error: %v", err)
	}
	if _, ok := index.Lookup("github", "8"); !ok {
		t.Fatal("Reload() did not pick up the new workspace")
	}

	provider.err = errors.New("no snapshot")
	if err := index.Reload(context.Background(), "github", []string{"ws-a", "ws-b"}, provider); err == nil {
		t.Fatal("Reload() ignored a read failure")
	}
	if _, ok := index.Lookup("github", "7"); !ok {
		t.Fatal("a failed Reload() dropped the routes that worked")
	}
}

func TestNilIndexLookupIsSafe(t *testing.T) {
	var index *Index
	if _, ok := index.Lookup("github", "7"); ok {
		t.Fatal("a nil index resolved a project")
	}
	if index.Len() != 0 {
		t.Fatal("a nil index has routes")
	}
}
