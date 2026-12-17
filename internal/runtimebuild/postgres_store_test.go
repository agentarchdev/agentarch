package runtimebuild

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

func testPreparedBuild(runtime, requestHash string) PreparedBuild {
	digest := "sha256:" + strings.Repeat("a", 64)
	return PreparedBuild{
		Repository:      "acme/agentarch-config",
		RecipeCommit:    strings.Repeat("c", 40),
		RecipePath:      RecipeFileName(runtime),
		Runtime:         runtime,
		RecipeDigest:    digest,
		RecipeYAML:      "name: " + runtime + "\nbase: ghcr.io/agentarchdev/agentarch/harness-base@" + digest + "\n",
		BaseImage:       "ghcr.io/agentarchdev/agentarch/harness-base",
		BaseDigest:      digest,
		Platforms:       []string{"linux/amd64", "linux/arm64"},
		Trigger:         TriggerRequest,
		ImageRepository: "ghcr.io/agentarchdev/agentarch/runtimes/" + runtime,
		RequestedBy:     RequestedBy{Subject: "subject-1", Login: "alice"},
		RequestHash:     requestHash,
	}
}

func TestPostgresStoreBuildLifecycleAndIdempotency(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()
	store := NewPostgresStore(db.Pool)
	now := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)

	prepared := testPreparedBuild("workbench", "hash-1")
	build, created, err := store.CreateBuild(ctx, prepared, "idem-1", now)
	if err != nil || !created {
		t.Fatalf("CreateBuild: created=%v err=%v", created, err)
	}
	if !strings.HasPrefix(build.ID, "rb_") || build.Status != StatusQueued || build.Stage != StageQueued {
		t.Fatalf("unexpected build record: %+v", build)
	}
	got, err := store.GetBuild(ctx, build.ID)
	if err != nil || got.ID != build.ID || got.RecipeYAML != prepared.RecipeYAML {
		t.Fatalf("GetBuild: %+v err=%v", got, err)
	}

	// Same Idempotency-Key and same request hash replays the record.
	replay, created, err := store.CreateBuild(ctx, prepared, "idem-1", now.Add(time.Second))
	if err != nil || created || replay.ID != build.ID {
		t.Fatalf("idempotent replay: created=%v id=%s err=%v", created, replay.ID, err)
	}
	// Same key with a different body is a conflict.
	other := prepared
	other.RequestHash = "hash-different"
	if _, _, err := store.CreateBuild(ctx, other, "idem-1", now); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("idempotency conflict err=%v, want ErrIdempotencyConflict", err)
	}
	// Same content under another key returns the existing record without spending a build.
	sameContent, created, err := store.CreateBuild(ctx, prepared, "idem-2", now.Add(2*time.Second))
	if err != nil || created || sameContent.ID != build.ID {
		t.Fatalf("content duplicate: created=%v id=%s err=%v", created, sameContent.ID, err)
	}
	// The content-duplicate key is bound to its request body too.
	if _, _, err := store.CreateBuild(ctx, other, "idem-2", now); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("content-duplicate key reuse err=%v, want ErrIdempotencyConflict", err)
	}
	// Different content for the same active runtime conflicts.
	conflict := testPreparedBuild("workbench", "hash-2")
	conflict.RecipeDigest = "sha256:" + strings.Repeat("b", 64)
	if _, _, err := store.CreateBuild(ctx, conflict, "idem-3", now); !errors.Is(err, ErrActiveConflict) {
		t.Fatalf("active runtime conflict err=%v, want ErrActiveConflict", err)
	}

	// Concurrency bounds claiming to one build at a time.
	claimed, ok, err := store.ClaimQueued(ctx, "worker-1", now, time.Minute, 1)
	if err != nil || !ok || claimed.ID != build.ID || claimed.LeaseOwner != "worker-1" {
		t.Fatalf("ClaimQueued: ok=%v build=%+v err=%v", ok, claimed, err)
	}
	if _, ok, err := store.ClaimQueued(ctx, "worker-2", now, time.Minute, 1); err != nil || ok {
		t.Fatalf("second ClaimQueued ok=%v err=%v, want no claim at concurrency 1", ok, err)
	}

	list, err := store.ListBuilds(ctx, ListFilter{Limit: 10, Runtime: "workbench", Status: StatusQueued})
	if err != nil || len(list.Items) != 1 || list.Items[0].ID != build.ID {
		t.Fatalf("ListBuilds: %+v err=%v", list, err)
	}
	filtered, err := store.ListBuilds(ctx, ListFilter{Limit: 10, Status: StatusFailed})
	if err != nil || len(filtered.Items) != 0 {
		t.Fatalf("ListBuilds status filter: %+v err=%v", filtered, err)
	}

	canceled, err := store.CancelBuild(ctx, build.ID, now.Add(3*time.Second))
	if err != nil || canceled.Status != StatusCanceled || canceled.TerminalAt == nil {
		t.Fatalf("CancelBuild: %+v err=%v", canceled, err)
	}
	if _, err := store.CancelBuild(ctx, build.ID, now); !errors.Is(err, ErrNotCancelable) {
		t.Fatalf("terminal cancel err=%v, want ErrNotCancelable", err)
	}
	// A terminal record no longer blocks a new build for the runtime.
	next, created, err := store.CreateBuild(ctx, conflict, "idem-4", now.Add(4*time.Second))
	if err != nil || !created || next.Recipe.Name != "workbench" {
		t.Fatalf("post-cancel create: created=%v id=%s err=%v", created, next.ID, err)
	}
}

func TestPostgresStoreBaseStateSweepLease(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()
	store := NewPostgresStore(db.Pool)
	now := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)

	state, err := store.GetBaseState(ctx)
	if err != nil || state.CurrentBaseDigest != "" {
		t.Fatalf("initial GetBaseState: %+v err=%v", state, err)
	}
	claimed, err := store.ClaimBaseSweep(ctx, "worker-1", now, time.Minute)
	if err != nil || !claimed {
		t.Fatalf("ClaimBaseSweep: claimed=%v err=%v", claimed, err)
	}
	if claimed, err := store.ClaimBaseSweep(ctx, "worker-2", now, time.Minute); err != nil || claimed {
		t.Fatalf("concurrent ClaimBaseSweep: claimed=%v err=%v", claimed, err)
	}
	digest := "sha256:" + strings.Repeat("d", 64)
	applied := now.Add(time.Second)
	if err := store.CompleteBaseSweep(ctx, "worker-1", applied, BaseState{
		CurrentBaseDigest: digest, LastSeenDigest: digest, AppliedAt: &applied,
	}); err != nil {
		t.Fatalf("CompleteBaseSweep: %v", err)
	}
	state, err = store.GetBaseState(ctx)
	if err != nil || state.CurrentBaseDigest != digest || state.LastSeenDigest != digest || state.AppliedAt == nil {
		t.Fatalf("updated GetBaseState: %+v err=%v", state, err)
	}
	// The same worker can claim again and release the sweep lease.
	if claimed, err := store.ClaimBaseSweep(ctx, "worker-1", applied.Add(time.Second), time.Minute); err != nil || !claimed {
		t.Fatalf("re-claim: claimed=%v err=%v", claimed, err)
	}
	if err := store.ReleaseBaseSweep(ctx, "worker-1"); err != nil {
		t.Fatalf("ReleaseBaseSweep: %v", err)
	}
}
