package runs

import (
	"context"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

func TestPostgresStoreRecentCardStageRunsFiltersTerminalCardRuns(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	store := NewPostgresStore(db.Pool)
	ctx := context.Background()
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	seed := func(id string, terminal bool, modify func(*Run)) {
		t.Helper()
		run := Run{
			ID: id, WorkspaceID: "ws", Status: StatusPending,
			ExternalRef: &ExternalRef{Provider: "github", Board: "7", Item: "PVTI_1"},
			Stage:       "development", Attempt: 1,
			CreatedAt: base, UpdatedAt: base,
		}
		if modify != nil {
			modify(&run)
		}
		created, err := store.Create(ctx, run, "idem-"+id, "hash-"+id, func(context.Context) (string, error) {
			return "sk-" + id, nil
		})
		if err != nil {
			t.Fatalf("Create %s: %v", id, err)
		}
		if terminal {
			updated := created.Run
			updated.Status = StatusSucceeded
			if updated.UpdatedAt.Equal(base) {
				updated.UpdatedAt = base.Add(time.Minute)
			}
			if err := store.Update(ctx, updated); err != nil {
				t.Fatalf("Update %s: %v", id, err)
			}
		}
	}
	seed("card-run", true, nil)
	seed("card-child", true, func(r *Run) { r.Parent = "parent" })
	seed("card-no-stage", true, func(r *Run) { r.Stage = "" })
	seed("card-no-ref", true, func(r *Run) { r.ExternalRef = nil })
	seed("card-old", true, func(r *Run) { r.CreatedAt = base.Add(-48 * time.Hour); r.UpdatedAt = base.Add(-48 * time.Hour) })
	seed("card-pending", false, nil)

	got, err := store.RecentCardStageRuns(ctx, base, base.Add(time.Hour))
	if err != nil {
		t.Fatalf("RecentCardStageRuns: %v", err)
	}
	if len(got) != 1 || got[0].ID != "card-run" {
		t.Fatalf("runs = %+v, want only card-run", got)
	}
}
