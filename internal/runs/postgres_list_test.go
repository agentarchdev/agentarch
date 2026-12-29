package runs

import (
	"context"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

func TestPostgresStoreListFiltersNewestFirst(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	store := NewPostgresStore(db.Pool)
	ctx := context.Background()
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	mk := func(id, workspace, project, item, repo, kind string, status Status, at time.Time) Run {
		run := contractRun(id, workspace)
		run.ProjectID = project
		run.SpecID = item
		run.Repository = repo
		run.Definition = AgentConfig{Name: "agent-" + kind, Kind: kind}
		run.ExternalRef = &ExternalRef{Provider: "github", Board: project, Item: item}
		run.Status = status
		run.CreatedAt = at
		run.UpdatedAt = at
		return run
	}
	runs := []Run{
		mk("run-old", "ws-1", "7", "PVTI_1", "Owner/Repo", "coding", StatusSucceeded, base),
		mk("run-new", "ws-1", "7", "PVTI_1", "owner/repo", "verify", StatusRunning, base.Add(time.Hour)),
		mk("run-other", "ws-2", "9", "PVTI_9", "owner/other", "coding", StatusFailed, base.Add(2*time.Hour)),
	}
	for i, run := range runs {
		if _, err := store.Create(ctx, run, "idem-list-"+run.ID, "hash-list-"+run.ID,
			func(context.Context) (string, error) { return "sk-list-" + run.ID, nil }); err != nil {
			t.Fatalf("Create(%d): %v", i, err)
		}
	}

	cases := []struct {
		name   string
		filter ListFilter
		want   []string
	}{
		{"all", ListFilter{}, []string{"run-other", "run-new", "run-old"}},
		{"workspace", ListFilter{WorkspaceID: "ws-1"}, []string{"run-new", "run-old"}},
		{"status", ListFilter{Status: StatusRunning}, []string{"run-new"}},
		{"kind", ListFilter{Kind: "coding"}, []string{"run-other", "run-old"}},
		{"repository case-insensitive", ListFilter{Repository: "OWNER/REPO"}, []string{"run-new", "run-old"}},
		{"card", ListFilter{CardKey: "card-ws-1-7-PVTI_1"}, []string{"run-new", "run-old"}},
		{"limit", ListFilter{WorkspaceID: "ws-1", Limit: 1}, []string{"run-new"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := store.List(ctx, tc.filter)
			if err != nil {
				t.Fatalf("List() error: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("List() ids = %v, want %v", runIDs(got), tc.want)
			}
			for i, want := range tc.want {
				if got[i].ID != want {
					t.Fatalf("List() ids = %v, want %v", runIDs(got), tc.want)
				}
			}
		})
	}
}

func runIDs(list []Run) []string {
	ids := make([]string, 0, len(list))
	for _, run := range list {
		ids = append(ids, run.ID)
	}
	return ids
}
