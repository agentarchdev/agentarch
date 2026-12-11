package runs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func testRun(id string) Run {
	now := time.Now().UTC()
	return Run{
		ID:          id,
		WorkspaceID: "ws-1",
		ProjectID:   "proj-1",
		SpecID:      "spec-1",
		Agent:       "coder",
		Model:       "deepseek-chat",
		Status:      StatusPending,
		KeyAlias:    "run-" + id,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
}

func TestMemoryStoreCreate(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	run := testRun("run-1")

	mintCalls := 0
	mint := func(context.Context) (string, error) {
		mintCalls++
		return "sk-one", nil
	}

	created, err := store.Create(ctx, run, "idem-1", "hash-1", mint)
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	if created.Replayed {
		t.Fatal("Create() reported a replay for a new run")
	}
	if created.Key != "sk-one" {
		t.Fatalf("Create() key = %q, want sk-one", created.Key)
	}

	stored, err := store.Get(ctx, run.ID)
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if stored.ID != run.ID || stored.Status != StatusPending {
		t.Fatalf("Get() = %+v, want the stored pending run", stored)
	}

	replayed, err := store.Create(ctx, run, "idem-1", "hash-1", mint)
	if err != nil {
		t.Fatalf("replay Create() unexpected error: %v", err)
	}
	if !replayed.Replayed {
		t.Fatal("replay Create() did not report a replay")
	}
	if replayed.Key != "sk-one" {
		t.Fatalf("replay Create() key = %q, want the original key", replayed.Key)
	}
	if mintCalls != 1 {
		t.Fatalf("mint called %d times, want 1", mintCalls)
	}

	if _, err := store.Create(ctx, run, "idem-1", "hash-2", mint); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("conflicting Create() error = %v, want ErrIdempotencyConflict", err)
	}
}

func TestMemoryStorePreservesExternalRef(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	run := testRun("run-ref")
	run.ExternalRef = &ExternalRef{Provider: "github", Board: "7", Item: "PVTI_1"}

	created, err := store.Create(ctx, run, "idem-ref", "hash-ref", func(context.Context) (string, error) {
		return "sk-ref", nil
	})
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	if created.Run.ExternalRef == nil || *created.Run.ExternalRef != *run.ExternalRef {
		t.Fatalf("Create() external ref = %+v, want %+v", created.Run.ExternalRef, run.ExternalRef)
	}

	stored, err := store.Get(ctx, run.ID)
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if stored.ExternalRef == nil || *stored.ExternalRef != *run.ExternalRef {
		t.Fatalf("Get() external ref = %+v, want %+v", stored.ExternalRef, run.ExternalRef)
	}
}

func TestMemoryStoreUnknownRun(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	if _, err := store.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() error = %v, want ErrNotFound", err)
	}
	if _, err := store.Key(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Key() error = %v, want ErrNotFound", err)
	}
	if err := store.Update(ctx, testRun("missing")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Update() error = %v, want ErrNotFound", err)
	}
}

func TestStatusTerminal(t *testing.T) {
	tests := []struct {
		status Status
		want   bool
	}{
		{status: StatusPending},
		{status: StatusRunning},
		{status: StatusWaitingForApproval},
		{status: StatusSucceeded, want: true},
		{status: StatusFailed, want: true},
		{status: StatusCanceled, want: true},
		{status: StatusBudgetExhausted, want: true},
	}

	for _, tt := range tests {
		t.Run(string(tt.status), func(t *testing.T) {
			if got := tt.status.Terminal(); got != tt.want {
				t.Fatalf("%q.Terminal() = %v, want %v", tt.status, got, tt.want)
			}
		})
	}
}

func TestMemoryStoreReleaseIdempotencyAllowsFreshRetry(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	run := testRun("run-release")

	mintCalls := 0
	mint := func(context.Context) (string, error) {
		mintCalls++
		return fmt.Sprintf("sk-%d", mintCalls), nil
	}

	first, err := store.Create(ctx, run, "idem-release", "hash", mint)
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	if err := store.ReleaseIdempotency(ctx, run.ID, "idem-release"); err != nil {
		t.Fatalf("ReleaseIdempotency() unexpected error: %v", err)
	}

	// The run and its key stay so an unrevoked key remains discoverable.
	if _, err := store.Get(ctx, run.ID); err != nil {
		t.Fatalf("Get() after ReleaseIdempotency error = %v", err)
	}
	if got, err := store.Key(ctx, run.ID); err != nil || got != first.Key {
		t.Fatalf("Key() after ReleaseIdempotency = %q, %v, want %q", got, err, first.Key)
	}

	// The same key and body mint a fresh run instead of replaying the old one.
	next := testRun("run-release-2")
	created, err := store.Create(ctx, next, "idem-release", "hash", mint)
	if err != nil {
		t.Fatalf("Create() after ReleaseIdempotency unexpected error: %v", err)
	}
	if created.Replayed {
		t.Fatal("Create() after ReleaseIdempotency replayed the failed run")
	}
	if created.Run.ID != next.ID {
		t.Fatalf("Create() run = %q, want %q", created.Run.ID, next.ID)
	}
	if created.Key == first.Key {
		t.Fatalf("Create() key = %q, want a newly minted key", created.Key)
	}
	if mintCalls != 2 {
		t.Fatalf("mint calls = %d, want 2", mintCalls)
	}
}

func TestMemoryStoreCreateRecoversDanglingIdempotency(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	run := testRun("run-dangling")

	mintCalls := 0
	mint := func(context.Context) (string, error) {
		mintCalls++
		return fmt.Sprintf("sk-%d", mintCalls), nil
	}

	if _, err := store.Create(ctx, run, "idem-dangling", "hash", mint); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	// A partial cleanup leaves the idempotency record without its run.
	if err := store.Discard(ctx, run.ID, "some-other-key"); err != nil {
		t.Fatalf("Discard() unexpected error: %v", err)
	}

	next := testRun("run-dangling-2")
	created, err := store.Create(ctx, next, "idem-dangling", "hash", mint)
	if err != nil {
		t.Fatalf("Create() after a dangling idempotency record error = %v, want a fresh run", err)
	}
	if created.Replayed {
		t.Fatal("Create() after a dangling idempotency record replayed a missing run")
	}
	if created.Run.ID != next.ID {
		t.Fatalf("Create() run = %q, want %q", created.Run.ID, next.ID)
	}
	if created.Key != "sk-2" {
		t.Fatalf("Create() key = %q, want a newly minted key", created.Key)
	}
}

func TestMemoryStoreDiscardAllowsFreshRetry(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	run := testRun("run-discard")

	mintCalls := 0
	mint := func(context.Context) (string, error) {
		mintCalls++
		return fmt.Sprintf("sk-%d", mintCalls), nil
	}

	if _, err := store.Create(ctx, run, "idem-discard", "hash", mint); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	if err := store.Discard(ctx, run.ID, "idem-discard"); err != nil {
		t.Fatalf("Discard() unexpected error: %v", err)
	}
	if _, err := store.Get(ctx, run.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() after Discard error = %v, want ErrNotFound", err)
	}

	created, err := store.Create(ctx, run, "idem-discard", "hash", mint)
	if err != nil {
		t.Fatalf("Create() after Discard unexpected error: %v", err)
	}
	if created.Replayed {
		t.Fatal("Create() after Discard replayed the discarded run")
	}
	if created.Key != "sk-2" {
		t.Fatalf("Create() after Discard key = %q, want a newly minted key", created.Key)
	}
	if mintCalls != 2 {
		t.Fatalf("mint calls = %d, want 2", mintCalls)
	}
}
