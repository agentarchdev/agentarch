package checkstatus

import (
	"context"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

func TestPostgresStoreRecordsAndListsCheckStatuses(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	store := NewPostgresStore(db.Pool)
	ctx := context.Background()
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	if err := store.Record(ctx, Observation{
		Repository: "Owner/Repo", HeadSHA: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		Name: "unit", Status: "in_progress", ObservedAt: base, DeliveryID: "d-1",
	}); err != nil {
		t.Fatalf("Record pending: %v", err)
	}
	if err := store.Record(ctx, Observation{
		Repository: "owner/repo", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Name: "unit", Status: "completed", Conclusion: "success", App: "ci", ObservedAt: base.Add(time.Minute), DeliveryID: "d-2",
	}); err != nil {
		t.Fatalf("Record completed: %v", err)
	}
	// An older redelivery must not overwrite the newer completed status.
	if err := store.Record(ctx, Observation{
		Repository: "owner/repo", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Name: "unit", Status: "completed", Conclusion: "failure", ObservedAt: base.Add(time.Second), DeliveryID: "d-old",
	}); err != nil {
		t.Fatalf("Record older: %v", err)
	}
	if err := store.Record(ctx, Observation{
		Repository: "owner/repo", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Name: "lint", Status: "completed", Conclusion: "skipped", ObservedAt: base.Add(2 * time.Minute), DeliveryID: "d-3",
	}); err != nil {
		t.Fatalf("Record lint: %v", err)
	}

	checks, err := store.List(ctx, "OWNER/REPO", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(checks) != 2 || checks[0].Name != "lint" || checks[1].Name != "unit" {
		t.Fatalf("checks = %+v", checks)
	}
	if checks[1].Status != "completed" || checks[1].Conclusion != "success" || checks[1].App != "ci" {
		t.Fatalf("unit check = %+v, want completed success from newest observation", checks[1])
	}
	readiness := Evaluate([]string{"unit", "lint"}, checks)
	if readiness.Ready || len(readiness.Skipped) != 1 || readiness.Skipped[0] != "lint" {
		t.Fatalf("readiness = %+v, want lint skipped and not ready", readiness)
	}
}

func TestRuntimeRoleCanUpsertAndReadCheckStatuses(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	runtimePool := db.RuntimePool(t, pgtest.RuntimeRole())
	store := NewPostgresStore(runtimePool)
	ctx := context.Background()
	obs := Observation{
		Repository: "owner/repo", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Name: "unit", Status: "completed", Conclusion: "success", ObservedAt: time.Now().UTC(),
	}
	if err := store.Record(ctx, obs); err != nil {
		t.Fatalf("runtime Record: %v", err)
	}
	obs.Conclusion = "failure"
	if err := store.Record(ctx, obs); err != nil {
		t.Fatalf("runtime upsert: %v", err)
	}
	checks, err := store.List(ctx, obs.Repository, obs.HeadSHA)
	if err != nil || len(checks) != 1 || checks[0].Conclusion != "failure" {
		t.Fatalf("runtime List = %+v err=%v", checks, err)
	}
}
